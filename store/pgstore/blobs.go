package pgstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/internal/digestio"
	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/pgstore/internal/pgdb"
)

// Blobs holds artifact content outside Postgres, under keys the store
// chooses (ADR 0028; Morris: Cloud Storage). It has the shape of
// maestro-cms's store.ObjectStore and store.Lister, so a host wraps an
// object store it already has in a few lines. The store writes every key
// once, never reuses one, and only under its prefix ([WithBlobs]); it
// verifies content against its digest while streaming it in and out, so a
// Blobs needs no integrity checks of its own. Implementations are safe for
// concurrent use; store/pgstore/blobtest checks one.
type Blobs interface {
	// Put writes the bytes read from r to key, overwriting any object
	// there. When reading r fails, Put returns an error; an object it
	// may have written then is never named, and the sweep removes it.
	Put(ctx context.Context, key string, r io.Reader) error
	// Get returns a reader over the object at key, [ErrBlobNotFound] if
	// there is none. The caller closes the reader.
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	// Delete removes the object at key, [ErrBlobNotFound] if there is
	// none.
	Delete(ctx context.Context, key string) error
	// Exists reports whether an object exists at key.
	Exists(ctx context.Context, key string) (bool, error)
	// List calls fn once for every object whose key begins with prefix,
	// in ascending key order, and stops at the first error fn returns,
	// which it returns unchanged.
	List(ctx context.Context, prefix string, fn func(BlobInfo) error) error
}

// BlobInfo describes one listed object.
type BlobInfo struct {
	Created time.Time
	Key     string
	Size    int64
}

// ErrBlobNotFound is returned by a [Blobs] for a key with no object.
var ErrBlobNotFound = errors.New("pgstore: blob not found")

// errSwept is an upload whose object the sweep removed (or is removing)
// before the upload could record it. Unclassified, so indeterminate: the
// caller uploads again.
var errSwept = errors.New("pgstore: the uploaded object was swept before it was recorded; upload again")

// WithBlobs keeps artifact content in b instead of Postgres (ADR 0028),
// every object under prefix, which nothing else may write under: the
// sweep deletes what the database does not name there. Content already
// in Postgres stays there and is read as before. prefix must be non-empty;
// end it with a separator ("maestro-agents/artifacts/").
func WithBlobs(b Blobs, prefix string) Option {
	return func(s *Store) { s.blobs, s.prefix = b, prefix }
}

// WithLogger sets the logger the sweep reports what it leaves to. The
// default discards.
func WithLogger(l *slog.Logger) Option { return func(s *Store) { s.log = l } }

var (
	_ store.Uploader       = (*Store)(nil)
	_ store.ArtifactOpener = (*Store)(nil)
)

// Uploads implements store.Uploader: true with a blob backend.
func (s *Store) Uploads() bool { return s.blobs != nil }

// Upload implements store.Uploader (ADR 0028). It checks the fence, then
// streams r to a fresh object through a digest and size check (or, when
// the digest is already stored, only through the check: the upload proves
// possession), then records the instance's pin under the digest's lock,
// after seeing the object is still there and not being deleted. Content
// that fails the check is ErrInvalid and its object deleted. An object
// left by a failure after it was written is never named, and the sweep
// removes it.
func (s *Store) Upload(ctx context.Context, f store.Fence, digest string, size int64, r io.Reader) error {
	if err := s.checkUpload(ctx, f, digest, size); err != nil {
		return err
	}
	key, err := s.writeUpload(ctx, digest, size, r)
	if err != nil {
		return err
	}
	err = s.recordUpload(ctx, f, digest, key, size)
	if errors.Is(err, store.ErrOwnership) && key != "" {
		// Definitely not recorded: the object is ours to remove.
		s.deleteQuietly(ctx, key)
	}
	return err
}

// checkUpload refuses an upload the store cannot take, and, before any
// byte is stored, one whose fence has moved; the record step checks the
// fence again under the lock.
func (s *Store) checkUpload(ctx context.Context, f store.Fence, digest string, size int64) error {
	if err := s.begin(ctx, "upload"); err != nil {
		return err
	}
	if s.blobs == nil {
		return fmt.Errorf("%w: this store has no blob backend and accepts no uploads", store.ErrInvalid)
	}
	if err := ident("instance", f.Instance); err != nil {
		return err
	}
	if !validDigest(digest) {
		return fmt.Errorf("%w: artifact digest %q is not lowercase hex SHA-256", store.ErrInvalid, digest)
	}
	if size < 0 {
		return fmt.Errorf("%w: negative artifact size %d", store.ErrInvalid, size)
	}
	own, err := s.q.GetOwnership(ctx, f.Instance)
	if err != nil {
		return dbErr("read ownership", err)
	}
	if !fenceMatches(own.Owner, own.Epoch, f) {
		return errOwnership(f, own.Owner, own.Epoch)
	}
	return nil
}

// writeUpload streams the content through its check to a fresh object, and
// returns the object's key; when the digest is already stored it only
// checks the content (a proof of possession) and returns no key. Content
// that fails the check is ErrInvalid, its object deleted.
func (s *Store) writeUpload(ctx context.Context, digest string, size int64, r io.Reader) (string, error) {
	stored, err := s.q.ArtifactStored(ctx, digest)
	if err != nil {
		return "", dbErr("look up artifact", err)
	}
	v := digestio.NewReader(r, digest, size)
	if stored {
		if verr := v.Verify(); verr != nil {
			return "", uploadErr(digest, verr)
		}
		return "", nil
	}
	key := s.newKey(digest)
	perr := s.blobs.Put(ctx, key, v)
	verr := v.Verify()
	if perr == nil && verr == nil {
		return key, nil
	}
	s.deleteQuietly(ctx, key)
	if perr == nil || errors.Is(verr, digestio.ErrMismatch) {
		return "", uploadErr(digest, verr)
	}
	return "", fmt.Errorf("pgstore: upload %s: %w", digest, perr)
}

// recordUpload records the instance's pin under the digest's lock, after
// checking the fence and that the object, if any, is still there and not
// being deleted.
func (s *Store) recordUpload(ctx context.Context, f store.Fence, digest, key string, size int64) error {
	return s.inTx(ctx, func(q *pgdb.Queries) error {
		own, err := q.LockInstanceShared(ctx, f.Instance)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return dbErr("lock instance", err)
		}
		if !fenceMatches(own.Owner, own.Epoch, f) {
			return errOwnership(f, own.Owner, own.Epoch)
		}
		if err = q.LockDigest(ctx, digestLockKey(digest)); err != nil {
			return dbErr("lock digest", err)
		}
		if key != "" {
			if err = s.checkUnswept(ctx, q, key); err != nil {
				return err
			}
		}
		now, err := s.now(ctx, q)
		if err != nil {
			return err
		}
		if err = q.UpsertPin(ctx, pgdb.UpsertPinParams{
			Digest: digest, Instance: f.Instance, BlobKey: sql.NullString{String: key, Valid: key != ""}, Size: size, PinnedAt: now,
		}); err != nil {
			return dbErr("pin upload", err)
		}
		return nil
	})
}

// checkUnswept refuses to record an object a sweep has tombstoned or
// deleted. Under the digest's lock, a key with no tombstone and an object
// present cannot be deleted by any sweep from here on, since a sweep
// tombstones a key under the same lock, only when nothing names it, before
// it sends a delete.
func (s *Store) checkUnswept(ctx context.Context, q *pgdb.Queries, key string) error {
	tomb, err := q.TombstoneExists(ctx, key)
	if err != nil {
		return dbErr("look up tombstone", err)
	}
	if tomb {
		return errSwept
	}
	ok, err := s.blobs.Exists(ctx, key)
	if err != nil {
		return fmt.Errorf("pgstore: check the uploaded object: %w", err)
	}
	if !ok {
		return errSwept
	}
	return nil
}

// uploadErr classifies a failed check of uploaded content.
func uploadErr(digest string, err error) error {
	if errors.Is(err, digestio.ErrMismatch) {
		return fmt.Errorf("%w: upload %s: %w", store.ErrInvalid, digest, err)
	}
	return fmt.Errorf("pgstore: upload %s: reading the content: %w", digest, err)
}

// newKey returns a key never used before for digest's content:
// <prefix><digest>/<128 random bits in hex>.
func (s *Store) newKey(digest string) string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails
	return s.prefix + digest + "/" + hex.EncodeToString(b[:])
}

// parseKey returns the digest a key under the store's prefix names, or
// false for a key the store did not write.
func (s *Store) parseKey(key string) (string, bool) {
	rest, ok := strings.CutPrefix(key, s.prefix)
	if !ok {
		return "", false
	}
	digest, nonce, ok := strings.Cut(rest, "/")
	if !ok || !validDigest(digest) || len(nonce) != 32 {
		return "", false
	}
	if _, err := hex.DecodeString(nonce); err != nil {
		return "", false
	}
	return digest, true
}

// digestLockKey is the per-digest advisory lock's key: the digest's first
// 8 bytes. The digest is already a SHA-256, so keys spread evenly; two
// digests sharing one only serialize with each other.
func digestLockKey(digest string) int64 {
	b, _ := hex.DecodeString(digest[:16])    // validDigest has checked it
	return int64(binary.BigEndian.Uint64(b)) //nolint:gosec // a lock key: wrapping is intended
}

// deleteQuietly removes an object the store wrote and never named, even
// when the caller's context is done (bounded by its own timeout): a
// failure leaves it to the sweep.
func (s *Store) deleteQuietly(ctx context.Context, key string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	_ = s.blobs.Delete(ctx, key)
}

// OpenArtifact implements store.ArtifactOpener: the artifact's content
// streamed from the blob backend, or from its row, checked against its
// digest and size as it is read, wherever it is kept, so a reader that
// reaches io.EOF has read the artifact as stored. A blob that is missing
// or does not match
// is an error, never store.ErrNotFound: a linked digest's content cannot
// be missing in a sound deployment.
func (s *Store) OpenArtifact(ctx context.Context, instance, digest string) (store.ArtifactMeta, io.ReadCloser, error) {
	a, err := s.linkedArtifact(ctx, instance, digest)
	if err != nil {
		return store.ArtifactMeta{}, nil, err
	}
	meta := store.ArtifactMeta{Digest: a.Digest, MediaType: a.MediaType, Size: a.Size}
	if !a.BlobKey.Valid {
		if a.Content == nil {
			return store.ArtifactMeta{}, nil, fmt.Errorf("pgstore: artifact %s has no content", digest)
		}
		return meta, digestio.NewReadCloser(io.NopCloser(bytes.NewReader(a.Content)), a.Digest, a.Size), nil
	}
	if s.blobs == nil {
		return store.ArtifactMeta{}, nil, fmt.Errorf("pgstore: artifact %s is in a blob backend, and this store has none (WithBlobs)", digest)
	}
	rc, err := s.blobs.Get(ctx, a.BlobKey.String)
	if err != nil {
		return store.ArtifactMeta{}, nil, fmt.Errorf("pgstore: artifact %s: reading its blob: %w", digest, err)
	}
	return meta, digestio.NewReadCloser(rc, a.Digest, a.Size), nil
}

// SweepResult counts what a sweep removed.
type SweepResult struct {
	// Pins is the number of stale pins removed.
	Pins int
	// Blobs is the number of objects deleted.
	Blobs int
}

// sweepPage bounds each page of pins or tombstones the sweep reads.
const sweepPage = 500

// Sweep removes what uploads left behind (ADR 0028): pins older than
// grace, then every object under the store's prefix that no artifact and
// no pin names and that was written more than grace ago. The host
// schedules it; any number may run at once. grace must exceed the longest
// time between an upload and the commit that links it: a pin older than
// that is removed, and the commit then conflicts and uploads again.
//
// A delete is recorded as a tombstone before it is sent and the tombstone
// removed only once the object is gone, so an upload never records an
// object a delete still in flight may remove. A failed delete leaves its
// tombstone for the next sweep, and the sweep returns the first error.
func (s *Store) Sweep(ctx context.Context, grace time.Duration) (SweepResult, error) {
	var res SweepResult
	if err := s.begin(ctx, "sweep"); err != nil {
		return res, err
	}
	if s.blobs == nil {
		return res, fmt.Errorf("%w: this store has no blob backend to sweep", store.ErrInvalid)
	}
	if grace <= 0 {
		return res, fmt.Errorf("%w: sweep grace %v must be positive", store.ErrInvalid, grace)
	}
	now, err := s.now(ctx, s.q)
	if err != nil {
		return res, err
	}
	cutoff := now.Add(-grace)
	if res.Pins, err = s.sweepPins(ctx, cutoff); err != nil {
		return res, err
	}
	if err = s.tombstoneUnnamed(ctx, cutoff); err != nil {
		return res, err
	}
	res.Blobs, err = s.deleteTombstoned(ctx)
	return res, err
}

// sweepPins removes pins older than cutoff, a digest at a time under its
// lock.
func (s *Store) sweepPins(ctx context.Context, cutoff time.Time) (int, error) {
	removed, after := 0, ""
	for {
		digests, err := s.q.StalePinDigests(ctx, pgdb.StalePinDigestsParams{Cutoff: cutoff, After: after, PageSize: sweepPage})
		if err != nil {
			return removed, dbErr("list stale pins", err)
		}
		for _, d := range digests {
			err := s.inTx(ctx, func(q *pgdb.Queries) error {
				if err := q.LockDigest(ctx, digestLockKey(d)); err != nil {
					return dbErr("lock digest", err)
				}
				n, err := q.DeleteStalePins(ctx, pgdb.DeleteStalePinsParams{Digest: d, Cutoff: cutoff})
				if err != nil {
					return dbErr("remove stale pins", err)
				}
				removed += int(n)
				return nil
			})
			if err != nil {
				return removed, err
			}
		}
		if len(digests) < sweepPage {
			return removed, nil
		}
		after = digests[len(digests)-1]
	}
}

// tombstoneUnnamed records a tombstone for every object under the prefix,
// written before cutoff, that nothing names.
func (s *Store) tombstoneUnnamed(ctx context.Context, cutoff time.Time) error {
	var candidates []string
	err := s.blobs.List(ctx, s.prefix, func(b BlobInfo) error {
		if _, ok := s.parseKey(b.Key); !ok {
			s.logger().WarnContext(ctx, "pgstore: sweep leaves an object it did not write", "key", b.Key)
			return nil
		}
		if !b.Created.Before(cutoff) {
			return nil
		}
		named, err := s.q.BlobKeyNamed(ctx, b.Key)
		if err != nil {
			return dbErr("look up blob key", err)
		}
		if !named {
			candidates = append(candidates, b.Key)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("pgstore: sweep: list blobs: %w", err)
	}
	for _, key := range candidates {
		digest, _ := s.parseKey(key)
		err := s.inTx(ctx, func(q *pgdb.Queries) error {
			if err := q.LockDigest(ctx, digestLockKey(digest)); err != nil {
				return dbErr("lock digest", err)
			}
			named, err := q.BlobKeyNamed(ctx, key)
			if err != nil {
				return dbErr("look up blob key", err)
			}
			if named {
				return nil
			}
			now, err := s.now(ctx, q)
			if err != nil {
				return err
			}
			if err := q.InsertTombstone(ctx, pgdb.InsertTombstoneParams{BlobKey: key, Digest: digest, At: now}); err != nil {
				return dbErr("record tombstone", err)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// deleteTombstoned deletes every tombstoned object, this sweep's and any
// an earlier one left, removing each tombstone once its object is gone.
func (s *Store) deleteTombstoned(ctx context.Context) (int, error) {
	deleted, after := 0, ""
	for {
		page, err := s.q.Tombstones(ctx, pgdb.TombstonesParams{After: after, PageSize: sweepPage})
		if err != nil {
			return deleted, dbErr("list tombstones", err)
		}
		for _, t := range page {
			if err := s.blobs.Delete(ctx, t.BlobKey); err != nil && !errors.Is(err, ErrBlobNotFound) {
				return deleted, fmt.Errorf("pgstore: sweep: delete blob: %w", err)
			}
			ok, err := s.blobs.Exists(ctx, t.BlobKey)
			if err != nil {
				return deleted, fmt.Errorf("pgstore: sweep: check deleted blob: %w", err)
			}
			if ok {
				return deleted, fmt.Errorf("pgstore: sweep: blob %s still exists after its delete", t.BlobKey)
			}
			if err := s.q.DeleteTombstone(ctx, t.BlobKey); err != nil {
				return deleted, dbErr("remove tombstone", err)
			}
			deleted++
		}
		if len(page) < sweepPage {
			return deleted, nil
		}
		after = page[len(page)-1].BlobKey
	}
}

func (s *Store) logger() *slog.Logger {
	if s.log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return s.log
}
