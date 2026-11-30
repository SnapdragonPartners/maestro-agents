// Package digestio checks streamed artifact content against its digest and
// size while it passes, so no caller needs the whole content in memory
// (ADR 0028).
package digestio

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
)

// ErrMismatch reports content that does not match its digest or size.
var ErrMismatch = errors.New("content does not match its digest and size")

// Reader reads exactly size bytes from its source and returns ErrMismatch,
// in place of io.EOF, when the source ends early, runs long, or hashes to
// another digest. So a reader that reaches io.EOF has read the content the
// digest names. It reads at most size+1 bytes from the source.
type Reader struct {
	r      io.Reader
	h      hash.Hash
	err    error
	digest string
	size   int64
	n      int64
}

// NewReader returns a Reader over r for content of the given digest
// (lowercase hex SHA-256) and size.
func NewReader(r io.Reader, digest string, size int64) *Reader {
	return &Reader{r: io.LimitReader(r, size+1), digest: digest, size: size, h: sha256.New()}
}

// Read implements io.Reader.
func (v *Reader) Read(p []byte) (int, error) {
	if v.err != nil {
		return 0, v.err
	}
	n, err := v.r.Read(p)
	if n > 0 {
		v.n += int64(n)
		if v.n > v.size {
			v.err = fmt.Errorf("%w: more than %d bytes", ErrMismatch, v.size)
			return 0, v.err
		}
		v.h.Write(p[:n])
	}
	if errors.Is(err, io.EOF) {
		v.err = v.check()
		return n, v.err
	}
	if err != nil {
		v.err = err
	}
	return n, err //nolint:wrapcheck // a pass-through reader
}

// Verify reports whether the content read so far, and any the source still
// holds, is the content the digest names: nil if so, ErrMismatch if not,
// or the source's error. A consumer that stopped before io.EOF (a backend
// that reads only as many bytes as it expects) is checked by reading the
// rest, at most one byte past size.
func (v *Reader) Verify() error {
	if v.err == nil {
		_, _ = io.Copy(io.Discard, v)
	}
	if errors.Is(v.err, io.EOF) {
		return nil
	}
	return v.err
}

func (v *Reader) check() error {
	if v.n != v.size {
		return fmt.Errorf("%w: %d bytes, want %d", ErrMismatch, v.n, v.size)
	}
	if got := hex.EncodeToString(v.h.Sum(nil)); got != v.digest {
		return fmt.Errorf("%w: digest %s, want %s", ErrMismatch, got, v.digest)
	}
	return io.EOF
}

// ReadCloser is a Reader that closes its source.
type ReadCloser struct {
	*Reader
	io.Closer
}

// NewReadCloser returns a ReadCloser over rc.
func NewReadCloser(rc io.ReadCloser, digest string, size int64) ReadCloser {
	return ReadCloser{Reader: NewReader(rc, digest, size), Closer: rc}
}
