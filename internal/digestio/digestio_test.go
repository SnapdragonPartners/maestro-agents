package digestio

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"testing"
	"testing/iotest"
)

func digestOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestReaderAcceptsMatchingContent(t *testing.T) {
	content := bytes.Repeat([]byte("abc"), 10000)
	got, err := io.ReadAll(NewReader(iotest.HalfReader(bytes.NewReader(content)), digestOf(content), int64(len(content))))
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("ReadAll = %d bytes, %v", len(got), err)
	}
	if err := iotest.TestReader(NewReader(bytes.NewReader(content), digestOf(content), int64(len(content))), content); err != nil {
		t.Fatal(err)
	}
}

func TestReaderEmptyContent(t *testing.T) {
	got, err := io.ReadAll(NewReader(bytes.NewReader(nil), digestOf(nil), 0))
	if err != nil || len(got) != 0 {
		t.Fatalf("ReadAll = %q, %v", got, err)
	}
}

func TestReaderRefusesMismatch(t *testing.T) {
	content := []byte("hello, world")
	cases := map[string]struct {
		src    []byte
		digest string
		size   int64
	}{
		"short":         {content[:5], digestOf(content), int64(len(content))},
		"long":          {append(append([]byte{}, content...), 'x'), digestOf(content), int64(len(content))},
		"other digest":  {content, digestOf([]byte("other")), int64(len(content))},
		"declared less": {content, digestOf(content), 3},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := NewReader(bytes.NewReader(c.src), c.digest, c.size)
			_, err := io.ReadAll(r)
			if !errors.Is(err, ErrMismatch) {
				t.Fatalf("ReadAll error = %v, want ErrMismatch", err)
			}
			if _, again := r.Read(make([]byte, 1)); !errors.Is(again, ErrMismatch) {
				t.Fatalf("second Read error = %v, want ErrMismatch", again)
			}
		})
	}
}

func TestReaderPassesSourceErrors(t *testing.T) {
	boom := errors.New("boom")
	_, err := io.ReadAll(NewReader(iotest.ErrReader(boom), digestOf(nil), 0))
	if !errors.Is(err, boom) {
		t.Fatalf("error = %v, want boom", err)
	}
}

type closeCounter struct {
	io.Reader
	closed int
}

func (c *closeCounter) Close() error { c.closed++; return nil }

func TestReadCloserCloses(t *testing.T) {
	src := &closeCounter{Reader: bytes.NewReader([]byte("x"))}
	rc := NewReadCloser(src, digestOf([]byte("x")), 1)
	if _, err := io.ReadAll(rc); err != nil {
		t.Fatal(err)
	}
	if err := rc.Close(); err != nil || src.closed != 1 {
		t.Fatalf("Close = %v, closed %d", err, src.closed)
	}
}

func TestVerify(t *testing.T) {
	content := []byte("hello, world")
	r := NewReader(bytes.NewReader(content), digestOf(content), int64(len(content)))
	if _, err := r.Read(make([]byte, 3)); err != nil {
		t.Fatal(err)
	}
	if err := r.Verify(); err != nil {
		t.Fatalf("Verify after a partial read = %v", err)
	}
	if err := r.Verify(); err != nil {
		t.Fatalf("second Verify = %v", err)
	}
	long := NewReader(bytes.NewReader(append(append([]byte{}, content...), '!')), digestOf(content), int64(len(content)))
	if _, err := io.CopyN(io.Discard, long, int64(len(content))); err != nil {
		t.Fatal(err)
	}
	if err := long.Verify(); !errors.Is(err, ErrMismatch) {
		t.Fatalf("Verify of a long source = %v, want ErrMismatch", err)
	}
}
