package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/internal/digestio"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// stageLease is the lease StageInput claims an instance for; it renews it
// every third of that while the content uploads. A variable for tests.
var stageLease = time.Minute //nolint:gochecknoglobals // only tests change it (export_test.go)

// stageAttempts bounds StageInput's uploads when the store's sweep removes
// an upload before the commit links it (ADR 0028), as the wire client's
// commit does.
const stageAttempts = 3

// ErrStageClaim wraps the claim StageInput could not take or keep: a
// store.ErrNotClaimable for an instance with a live owner, which the host
// retries later, or ErrOwnershipLost.
var ErrStageClaim = errors.New("agent: staging needs the instance's claim")

// StageInput stores an input's bytes on an instance, linked to it, ahead
// of the run that reads them (ADR 0031, item 7), and returns the reference
// a host puts in that run's trigger payload's "input" member, read by
// StoreInputSource under the source name StoreSource. It is for a host
// whose inputs live in its store (a database through the Postgres store's
// blobs, say): each run reads only what its own instance links.
//
// Like Env.Publish it never needs the whole content in memory when the
// store takes uploads: it reads open's content once to hash it, keeping it
// if it is at most PublishInlineBytes or the store takes no uploads, and
// otherwise opens it again and uploads it, so each opening must read the
// same bytes. Under one claim of the instance by owner, it uploads (if
// so), commits the artifact (with Uploaded for an upload, which links it;
// an upload alone is only held until the store's sweep), and releases. The
// reference is returned only once that commit is confirmed.
//
// An error from open or its reader, or content that changed between
// readings, is returned as is. A claim refused because the instance has a
// live owner wraps ErrStageClaim and store.ErrNotClaimable: try again
// later. A claim lost while staging wraps ErrStageClaim and
// ErrOwnershipLost. Any other store error is returned wrapped; when
// store.IsDefinite(err) is false it is indeterminate, the artifact may be
// linked, and staging again is safe. A release that fails after the commit is
// confirmed still returns the reference, with no error: the lease expires.
func StageInput(ctx context.Context, st store.Store, instance, owner, name, mediaType string, open func() (io.ReadCloser, error)) (Input, error) {
	if open == nil {
		return Input{}, fmt.Errorf("%w: no content to open", ErrInvalidInput)
	}
	in := Input{Source: StoreSource, Key: digestKey(zeroDigest), SHA256: zeroDigest, Name: name, MediaType: mediaType}
	if err := in.Check(); err != nil {
		return Input{}, err
	}
	up, _ := st.(store.Uploader)
	uploads := func() bool { return up != nil && up.Uploads() }
	r, err := firstReading(ctx, open, uploads)
	if err != nil {
		return Input{}, fmt.Errorf("agent: stage input: %w", err)
	}
	in.SHA256, in.Key, in.Size = r.digest, digestKey(r.digest), r.size
	own, err := st.Claim(ctx, instance, owner, stageLease)
	if err != nil {
		if errors.Is(err, store.ErrNotClaimable) {
			return Input{}, fmt.Errorf("%w: %w", ErrStageClaim, err)
		}
		return Input{}, fmt.Errorf("agent: stage input: claim %s: %w", instance, err)
	}
	f := own.Fence()
	life, stop := context.WithCancel(ctx)
	lost := heartbeatStage(life, st, f)
	err = commitStaged(ctx, st, up, f, open, &r, mediaType)
	stop()
	// The commit is fenced: if a renewal failed, the commit was refused
	// or landed while the claim was still ours, so only its error counts.
	<-lost
	if err != nil {
		if errors.Is(err, store.ErrOwnership) {
			return Input{}, fmt.Errorf("%w: %w: %w", ErrStageClaim, ErrOwnershipLost, err)
		}
		releaseStaged(ctx, st, f)
		return Input{}, err
	}
	releaseStaged(ctx, st, f)
	return in, nil
}

// zeroDigest stands in for the digest while StageInput checks the name and
// media type before reading anything.
const zeroDigest = "0000000000000000000000000000000000000000000000000000000000000000"

// commitStaged links the first reading's content to the fenced instance:
// in the commit, or uploaded ahead of it and committed as uploaded, again
// if the store's sweep took the upload first.
func commitStaged(ctx context.Context, st store.Store, up store.Uploader, f store.Fence, open func() (io.ReadCloser, error), r *reading, mediaType string) error {
	a := store.Artifact{Digest: r.digest, MediaType: mediaTypeOr(mediaType)}
	if !r.upload {
		a.Content = r.content
		if err := st.Commit(ctx, f, []store.Op{store.PutArtifactOp(a)}); err != nil {
			return fmt.Errorf("agent: stage input: commit: %w", err)
		}
		return nil
	}
	a.Uploaded = true
	for attempt := 1; ; attempt++ {
		srcErr, uerr, openErr := uploadAgain(ctx, up, f, open, r.digest, r.size)
		switch {
		case errors.Is(srcErr, digestio.ErrMismatch):
			return fmt.Errorf("agent: stage input: the content changed between readings: %w", srcErr)
		case srcErr != nil:
			return fmt.Errorf("agent: stage input: read content: %w", srcErr)
		case uerr != nil:
			return fmt.Errorf("agent: stage input: upload: %w", uerr)
		case openErr != nil:
			return fmt.Errorf("agent: stage input: %w", openErr)
		}
		err := st.Commit(ctx, f, []store.Op{store.PutArtifactOp(a)})
		var ce *store.ConflictError
		if attempt < stageAttempts && errors.As(err, &ce) && ce.Kind == store.OpPutArtifact {
			continue // the sweep took the upload: upload again
		}
		if err != nil {
			return fmt.Errorf("agent: stage input: commit: %w", err)
		}
		return nil
	}
}

// mediaTypeOr is an artifact's media type: the input's, or bytes.
func mediaTypeOr(mt string) string {
	if mt == "" {
		return "application/octet-stream"
	}
	return mt
}

// heartbeatStage renews the staging claim until ctx ends, then signals
// that it has stopped.
func heartbeatStage(ctx context.Context, st store.Store, f store.Fence) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(stageLease / 3)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			// ctx ends the renewal too, so StageInput never waits on a
			// stalled one once its commit has returned.
			if _, _, err := st.Heartbeat(ctx, f, stageLease); errors.Is(err, store.ErrOwnership) {
				return // the commit will be refused for the fence
			}
		}
	}()
	return done
}

// releaseTimeout bounds releaseStaged, so a stalled store never holds a
// confirmed staging back from returning. A variable for tests.
var releaseTimeout = 10 * time.Second //nolint:gochecknoglobals // only tests change it (export_test.go)

// releaseStaged releases the staging claim, even after ctx has ended but
// for at most releaseTimeout; a failure is not StageInput's to report,
// since the lease expires.
func releaseStaged(ctx context.Context, st store.Store, f store.Fence) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	_ = st.Release(rctx, f)
}
