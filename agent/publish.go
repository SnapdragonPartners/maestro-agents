package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/SnapdragonPartners/maestro-agents/internal/digestio"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

const (
	// PublishInlineBytes is the most content Env.Publish keeps in memory
	// for the commit when the store takes uploads; larger content is
	// uploaded ahead of it (ADR 0029, item 1).
	PublishInlineBytes = 1 << 20
	// MaxPublished is the most artifacts one run may publish (ADR 0029,
	// item 3).
	MaxPublished = 1024
	// MaxPublicationName is the longest name, in bytes, a publication may
	// have; its media type is held to the same length.
	MaxPublicationName = 255
)

// ErrInvalidPublication reports a publication's name or media type that
// ADR 0029 item 3 refuses, or a publication the runtime did not make.
var ErrInvalidPublication = errors.New("agent: invalid publication")

// ArtifactPublished is the payload of an artifact_published entry (ADR
// 0029, item 2), committed with the artifact's put_artifact, after the
// transition or result entry that carried the publication.
type ArtifactPublished struct {
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	Clock
}

// Publication is an artifact for people to download (ADR 0024 item 10,
// ADR 0029), made only by PublishBytes or Env.Publish, which hash its
// content. A code state returns it in Transition.Publish, an atomic local
// transaction in Result.Publish; the runtime commits it with the step.
type Publication struct {
	name      string
	mediaType string
	digest    string
	content   []byte
	size      int64
	uploaded  bool
}

// Name returns the publication's name, the download's file name.
func (p *Publication) Name() string { return p.name }

// MediaType returns the publication's media type.
func (p *Publication) MediaType() string { return p.mediaType }

// Digest returns the content's digest, lowercase hex SHA-256.
func (p *Publication) Digest() string { return p.digest }

// Size returns the content's size in bytes.
func (p *Publication) Size() int64 { return p.size }

// PublishBytes returns a publication of content already in memory (ADR
// 0029, item 1). A name or media type ADR 0029 item 3 refuses returns an
// error wrapping ErrInvalidPublication.
func PublishBytes(name, mediaType string, content []byte) (Publication, error) {
	if err := checkPublication(name, mediaType); err != nil {
		return Publication{}, err
	}
	sum := sha256.Sum256(content)
	return Publication{
		name: name, mediaType: mediaType, digest: hex.EncodeToString(sum[:]),
		content: bytes.Clone(content), size: int64(len(content)),
	}, nil
}

// Publish returns a publication of the content open opens (ADR 0029, item
// 1), never requiring all of it in memory when the store takes uploads.
// It reads the content once to hash it, keeping it if it is at most
// PublishInlineBytes or the store takes no uploads; otherwise it opens the
// content again and uploads it under the activation's fence, so open may
// be called twice, and each opening must read the same bytes.
//
// A name or media type ADR 0029 item 3 refuses returns an error wrapping
// ErrInvalidPublication. An error from open or its reader, or content that
// differs between readings, is returned as is: the agent's. So is the
// upload's refusal as invalid (store.ErrInvalid: content over the store's
// limit, say) by a store that still takes uploads, since uploading it
// again would be refused again: it fails the run. The store's other
// failures to take the upload are returned wrapped in a *ReadError, so
// they end the activation with a store failure (ADR 0003, item 15), or
// with ErrOwnershipLost when the store refused the activation's fence.
func (e *Env) Publish(ctx context.Context, name, mediaType string, open func() (io.ReadCloser, error)) (Publication, error) {
	if err := checkPublication(name, mediaType); err != nil {
		return Publication{}, err
	}
	if open == nil {
		return Publication{}, fmt.Errorf("%w: %q has no content to open", ErrInvalidPublication, name)
	}
	if err := ctx.Err(); err != nil {
		return Publication{}, fmt.Errorf("agent: publish %q: %w", name, err)
	}
	p := Publication{name: name, mediaType: mediaType}
	r, err := firstReading(ctx, open, e.uploads)
	if err != nil {
		return Publication{}, fmt.Errorf("agent: publish %q: %w", name, err)
	}
	p.digest, p.size, p.uploaded = r.digest, r.size, r.upload
	if !p.uploaded {
		p.content = r.content
		return p, nil
	}
	if err := e.upload(ctx, open, &p); err != nil {
		return Publication{}, err
	}
	return p, nil
}

// uploads reports whether the run's store takes uploads (ADR 0028).
func (e *Env) uploads() bool {
	return e.uploader != nil && e.uploader.Uploads()
}

// reading is what a first reading of content found (firstReading).
type reading struct {
	digest  string
	content []byte
	size    int64
	upload  bool
}

// firstReading reads content once to hash it (ADR 0029, item 1, shared by
// StageInput, ADR 0031): it keeps the content if it is at most
// PublishInlineBytes or uploads reports false, and otherwise hashes the
// rest without keeping it, reporting upload, so the content is opened
// again to upload it. The reading stops when ctx ends, whether or not the
// content watches the context itself. Kept content is never nil.
func firstReading(ctx context.Context, open func() (io.ReadCloser, error), uploads func() bool) (reading, error) {
	var r reading
	h := sha256.New()
	var buf bytes.Buffer
	err := readContent(open, func(rc io.Reader) error {
		rc = &ctxReader{done: ctx.Err, r: rc}
		n, err := io.Copy(io.MultiWriter(h, &buf), io.LimitReader(rc, PublishInlineBytes+1))
		if err != nil || n <= PublishInlineBytes {
			return err //nolint:wrapcheck // readContent adds the context
		}
		w := io.Writer(h)
		if r.upload = uploads(); r.upload {
			// Released now: the rest of a large content is still to be
			// hashed, and then uploaded.
			buf = bytes.Buffer{}
		} else {
			w = io.MultiWriter(h, &buf)
		}
		m, err := io.Copy(w, rc)
		r.size = n + m
		return err //nolint:wrapcheck // readContent adds the context
	})
	if err != nil {
		return reading{}, err
	}
	r.digest = hex.EncodeToString(h.Sum(nil))
	if !r.upload {
		r.content, r.size = buf.Bytes(), int64(buf.Len())
		if r.content == nil {
			r.content = []byte{}
		}
	}
	return r, nil
}

// uploadAgain opens content again and uploads it under f, checked against
// the first reading's digest and size as it streams. It returns the
// content's own failure (digestio.ErrMismatch when it changed between
// readings) apart from the store's: the source's failure is taken when
// Upload returns, before the content is closed, since a store may still
// be reading it on another goroutine (an HTTP transport after an early
// error response), and a read the close interrupts is cleanup, not the
// content's failure. openErr is open's or close's error.
func uploadAgain(ctx context.Context, up store.Uploader, f store.Fence, open func() (io.ReadCloser, error), digest string, size int64) (srcErr, uerr, openErr error) {
	openErr = readContent(open, func(rc io.Reader) error {
		src := &sourceReader{r: digestio.NewReader(rc, digest, size)}
		uerr = up.Upload(ctx, f, digest, size, src)
		srcErr = src.stop()
		return nil
	})
	return srcErr, uerr, openErr
}

// upload opens p's content again and uploads it under the activation's
// fence (uploadAgain), classifying the content's failure apart from the
// store's, so a read the close interrupts never turns the store's error
// into the agent's.
func (e *Env) upload(ctx context.Context, open func() (io.ReadCloser, error), p *Publication) error {
	srcErr, uerr, err := uploadAgain(ctx, e.uploader, e.fence, open, p.digest, p.size)
	switch {
	case errors.Is(srcErr, digestio.ErrMismatch):
		return fmt.Errorf("agent: publish %q: the content changed between readings: %w", p.name, srcErr)
	case srcErr != nil:
		return fmt.Errorf("agent: publish %q: read content: %w", p.name, srcErr)
	case errors.Is(uerr, store.ErrInvalid) && e.uploads():
		// A store that takes uploads refused this one (content over its
		// limit, say): the agent's, failing the run, as an invalid read
		// is (readErr), since uploading it again would be refused again.
		return fmt.Errorf("agent: publish %q: the store refused its upload: %w", p.name, uerr)
	case uerr != nil:
		// The store's failure, whatever closing the content then
		// returned; and a refusal from a store that now says it takes no
		// uploads, whose step re-runs and keeps the content for the
		// commit instead.
		return &ReadError{Err: fmt.Errorf("upload of %q (%s): %w", p.name, p.digest, uerr)}
	case err != nil:
		return fmt.Errorf("agent: publish %q: %w", p.name, err)
	}
	return nil
}

// readContent opens content, passes it to read and closes it, returning
// the first error.
func readContent(open func() (io.ReadCloser, error), read func(io.Reader) error) (err error) {
	rc, err := open()
	if err != nil {
		return fmt.Errorf("open content: %w", err)
	}
	if rc == nil {
		return errors.New("open content: no reader")
	}
	defer func() {
		if cerr := rc.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("close content: %w", cerr)
		}
	}()
	if err := read(rc); err != nil {
		return fmt.Errorf("read content: %w", err)
	}
	return nil
}

// ctxReader fails each read once done reports an error (a context's
// Err), so a reading stops at the next read after its context ends.
type ctxReader struct {
	done func() error
	r    io.Reader
}

func (c *ctxReader) Read(b []byte) (int, error) {
	if err := c.done(); err != nil {
		return 0, err
	}
	return c.r.Read(b) //nolint:wrapcheck // a reader passes its source's errors through
}

// sourceReader records the first error its source returns other than
// io.EOF, until stopped. A store may read it on another goroutine (an
// HTTP transport), even after Upload returns, so the record is guarded,
// and a read after stop records nothing and fails.
type sourceReader struct {
	r       io.Reader
	err     error
	mu      sync.Mutex
	stopped bool
}

// errUploadReturned fails a read of the content after Upload returned.
var errUploadReturned = errors.New("agent: the upload has returned")

func (s *sourceReader) Read(p []byte) (int, error) {
	s.mu.Lock()
	stopped := s.stopped
	s.mu.Unlock()
	if stopped {
		return 0, errUploadReturned
	}
	n, err := s.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		s.mu.Lock()
		if s.err == nil && !s.stopped {
			s.err = err
		}
		s.mu.Unlock()
	}
	return n, err //nolint:wrapcheck // a pass-through reader
}

// stop ends the record and returns the source's failure, if any.
func (s *sourceReader) stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	return s.err
}

// checkPublication checks a publication's name and media type (ADR 0029,
// item 3).
func checkPublication(name, mediaType string) error {
	if err := checkPublicationName(name); err != nil {
		return err
	}
	if len(mediaType) > MaxPublicationName || !utf8.ValidString(mediaType) {
		return fmt.Errorf("%w: media type of %q must be valid UTF-8 of at most %d bytes", ErrInvalidPublication, name, MaxPublicationName)
	}
	mt, _, err := mime.ParseMediaType(mediaType)
	if err != nil {
		return fmt.Errorf("%w: media type %q of %q: %w", ErrInvalidPublication, mediaType, name, err)
	}
	if typ, sub, ok := strings.Cut(mt, "/"); !ok || typ == "" || sub == "" {
		return fmt.Errorf("%w: media type %q of %q is not type/subtype", ErrInvalidPublication, mediaType, name)
	}
	return nil
}

// checkPublicationName checks a publication's name: a download's file
// name.
func checkPublicationName(name string) error {
	switch {
	case name == "" || len(name) > MaxPublicationName:
		return fmt.Errorf("%w: name %q must be 1 to %d bytes", ErrInvalidPublication, name, MaxPublicationName)
	case !utf8.ValidString(name):
		return fmt.Errorf("%w: name %q is not valid UTF-8", ErrInvalidPublication, name)
	case name == "." || name == "..":
		return fmt.Errorf("%w: name %q is not a file name", ErrInvalidPublication, name)
	}
	for _, r := range name {
		if r == '/' || r == '\\' || unicode.IsControl(r) {
			return fmt.Errorf("%w: name %q holds %q", ErrInvalidPublication, name, r)
		}
	}
	return nil
}

// checkPublished checks a step's publications against each other and the
// run's earlier ones (ADR 0029, item 3).
func (a *activation) checkPublished(pubs []Publication) error {
	if len(a.published)+len(pubs) > MaxPublished {
		return fmt.Errorf("publishing %d more artifacts passes the run's limit of %d (ADR 0029)", len(pubs), MaxPublished)
	}
	for i := range pubs {
		p := &pubs[i]
		if p.digest == "" {
			return fmt.Errorf("publication %d: %w: not made by PublishBytes or Env.Publish", i, ErrInvalidPublication)
		}
		if err := checkPublication(p.name, p.mediaType); err != nil {
			return fmt.Errorf("publication %d: %w", i, err)
		}
		dup := slices.ContainsFunc(a.published, func(s ArtifactStatus) bool { return s.Name == p.name }) ||
			slices.ContainsFunc(pubs[:i], func(q Publication) bool { return q.name == p.name })
		if dup {
			return fmt.Errorf("publication %d: the run already published %q (ADR 0029)", i, p.name)
		}
	}
	return nil
}

// publish adds each publication's put_artifact and artifact_published
// entry to b (ADR 0029, item 2).
func (b *entries) publish(step uint64, pubs []Publication) {
	for i := range pubs {
		p := &pubs[i]
		b.ops = append(b.ops, store.PutArtifactOp(store.Artifact{
			Digest: p.digest, MediaType: p.mediaType, Content: p.content, Uploaded: p.uploaded,
		}))
		b.add(step, EntryArtifactPublished, &ArtifactPublished{Name: p.name, MediaType: p.mediaType, Digest: p.digest, Size: p.size})
	}
}

// publishedWith returns the run's publications with those the
// artifact_published entries in ops add.
func (a *activation) publishedWith(ops []store.Op) []ArtifactStatus {
	out := slices.Clone(a.published)
	for i := range ops {
		e := ops[i].AppendEntry
		if e == nil || e.Kind != EntryArtifactPublished {
			continue
		}
		var p ArtifactPublished
		if json.Unmarshal(e.Payload, &p) == nil {
			out = append(out, p.status())
		}
	}
	return out
}

func (p *ArtifactPublished) status() ArtifactStatus {
	return ArtifactStatus{Name: p.Name, MediaType: p.MediaType, Digest: p.Digest, Size: p.Size}
}
