package store

import (
	"context"
	"io"
)

// Uploader is a store that accepts artifact content ahead of the commit
// that links it, streamed, so no caller needs a whole artifact in memory
// (ADR 0028). A caller finds it by type assertion and asks Uploads first.
type Uploader interface {
	// Uploads reports whether the store accepts uploads: a store may
	// implement Uploader and have them off (the Postgres store without a
	// blob backend).
	Uploads() bool

	// Upload reads exactly size bytes of content for digest from r, for
	// the fenced instance's later commits, which link it with a
	// put_artifact carrying [Artifact.Uploaded]. The upload is proof that
	// the instance holds the content, needed even when the content is
	// already stored for another instance. It checks the fence
	// ([ErrOwnership]) and verifies the content against digest and size
	// ([ErrInvalid] when they differ, or when the store does not accept
	// uploads). Repeating an upload is harmless. Content no commit links
	// is removed eventually. Any other error is indeterminate: upload
	// again.
	Upload(ctx context.Context, f Fence, digest string, size int64, r io.Reader) error
}

// ArtifactOpener is a store that streams an artifact's content (ADR 0028),
// with [Reader.Artifact]'s rules: a digest not linked to the instance
// returns [ErrNotFound]. The caller closes the reader. It reads exactly
// the metadata's Size bytes, and returns an error instead of [io.EOF] when
// the content does not match the metadata, so a reader that reaches
// io.EOF has read the artifact as stored.
type ArtifactOpener interface {
	OpenArtifact(ctx context.Context, instance, digest string) (ArtifactMeta, io.ReadCloser, error)
}
