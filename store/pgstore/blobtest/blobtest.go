// Package blobtest checks a [pgstore.Blobs] (Run) and provides one in
// memory for tests (Memory). A host proves its own backend, over Cloud
// Storage or anything else, with Run (ADR 0028).
package blobtest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/store/pgstore"
)

// Memory is a [pgstore.Blobs] in memory. A failed read of Put's reader
// stores nothing. Safe for concurrent use; the zero value is not usable:
// use NewMemory.
type Memory struct {
	objects map[string]memObject
	Now     func() time.Time
	mu      sync.Mutex
}

type memObject struct {
	created time.Time
	data    []byte
}

var _ pgstore.Blobs = (*Memory)(nil)

// NewMemory returns an empty Memory.
func NewMemory() *Memory { return &Memory{objects: map[string]memObject{}} }

func (m *Memory) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// Put implements pgstore.Blobs.
func (m *Memory) Put(ctx context.Context, key string, r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("blobtest: put %s: %w", key, err)
	}
	if err := ctx.Err(); err != nil {
		return err //nolint:wrapcheck // the context's own error
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = memObject{data: data, created: m.now()}
	return nil
}

// Get implements pgstore.Blobs.
func (m *Memory) Get(_ context.Context, key string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[key]
	if !ok {
		return nil, fmt.Errorf("blobtest: get %s: %w", key, pgstore.ErrBlobNotFound)
	}
	return io.NopCloser(bytes.NewReader(o.data)), nil
}

// Delete implements pgstore.Blobs.
func (m *Memory) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.objects[key]; !ok {
		return fmt.Errorf("blobtest: delete %s: %w", key, pgstore.ErrBlobNotFound)
	}
	delete(m.objects, key)
	return nil
}

// Exists implements pgstore.Blobs.
func (m *Memory) Exists(_ context.Context, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.objects[key]
	return ok, nil
}

// List implements pgstore.Blobs. It calls fn without holding its lock, so
// fn may call the Memory.
func (m *Memory) List(_ context.Context, prefix string, fn func(pgstore.BlobInfo) error) error {
	m.mu.Lock()
	var infos []pgstore.BlobInfo
	for k, o := range m.objects {
		if strings.HasPrefix(k, prefix) {
			infos = append(infos, pgstore.BlobInfo{Key: k, Size: int64(len(o.data)), Created: o.created})
		}
	}
	m.mu.Unlock()
	slices.SortFunc(infos, func(a, b pgstore.BlobInfo) int { return strings.Compare(a.Key, b.Key) })
	for _, info := range infos {
		if err := fn(info); err != nil {
			return err
		}
	}
	return nil
}

// Keys returns every key held, sorted.
func (m *Memory) Keys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	keys := make([]string, 0, len(m.objects))
	for k := range m.objects {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// Run checks a Blobs against the contract pgstore relies on. open returns
// a backend that holds nothing under the prefix it is given; Run writes
// only under that prefix.
func Run(t *testing.T, open func(t *testing.T) pgstore.Blobs, prefix string) {
	t.Helper()
	for _, c := range []struct {
		fn   func(ctx context.Context, t *testing.T, b pgstore.Blobs, key func(string) string)
		name string
	}{
		{testRoundTrip, "PutGetRoundTrip"},
		{testOverwrite, "PutOverwrites"},
		{testFailedRead, "FailedReadIsAnError"},
		{testAbsent, "Absent"},
		{testDelete, "DeleteAndExists"},
		{testList, "ListByPrefixInOrder"},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.fn(t.Context(), t, open(t), func(name string) string { return prefix + name })
		})
	}
}

func testRoundTrip(ctx context.Context, t *testing.T, b pgstore.Blobs, key func(string) string) {
	content := bytes.Repeat([]byte("0123456789"), 100_000)
	if err := b.Put(ctx, key("a"), bytes.NewReader(content)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if got := readAll(ctx, t, b, key("a")); !bytes.Equal(got, content) {
		t.Fatalf("Get returned %d bytes, want %d", len(got), len(content))
	}
	if err := b.Put(ctx, key("empty"), bytes.NewReader(nil)); err != nil {
		t.Fatalf("Put empty: %v", err)
	}
	if got := readAll(ctx, t, b, key("empty")); len(got) != 0 {
		t.Fatalf("Get empty returned %d bytes", len(got))
	}
}

func testOverwrite(ctx context.Context, t *testing.T, b pgstore.Blobs, key func(string) string) {
	for _, v := range []string{"one", "two"} {
		if err := b.Put(ctx, key("k"), strings.NewReader(v)); err != nil {
			t.Fatalf("Put: %v", err)
		}
	}
	if got := readAll(ctx, t, b, key("k")); string(got) != "two" {
		t.Fatalf("Get = %q, want two", got)
	}
}

func testFailedRead(ctx context.Context, t *testing.T, b pgstore.Blobs, key func(string) string) {
	r := io.MultiReader(strings.NewReader("partial"), errReader{errors.New("boom")})
	if err := b.Put(ctx, key("failed"), r); err == nil {
		t.Fatal("Put with a failing reader returned nil")
	}
}

func testAbsent(ctx context.Context, t *testing.T, b pgstore.Blobs, key func(string) string) {
	if _, err := b.Get(ctx, key("none")); !errors.Is(err, pgstore.ErrBlobNotFound) {
		t.Fatalf("Get = %v, want ErrBlobNotFound", err)
	}
	if err := b.Delete(ctx, key("none")); !errors.Is(err, pgstore.ErrBlobNotFound) {
		t.Fatalf("Delete = %v, want ErrBlobNotFound", err)
	}
	if ok, err := b.Exists(ctx, key("none")); ok || err != nil {
		t.Fatalf("Exists = %v, %v; want false, nil", ok, err)
	}
}

func testDelete(ctx context.Context, t *testing.T, b pgstore.Blobs, key func(string) string) {
	if err := b.Put(ctx, key("d"), strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	if ok, err := b.Exists(ctx, key("d")); !ok || err != nil {
		t.Fatalf("Exists = %v, %v; want true", ok, err)
	}
	if err := b.Delete(ctx, key("d")); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if ok, err := b.Exists(ctx, key("d")); ok || err != nil {
		t.Fatalf("Exists after Delete = %v, %v; want false", ok, err)
	}
}

func testList(ctx context.Context, t *testing.T, b pgstore.Blobs, key func(string) string) {
	before := time.Now().Add(-time.Minute)
	for _, n := range []string{"l/b", "l/a", "l/c/d", "m/x"} {
		if err := b.Put(ctx, key(n), strings.NewReader(n)); err != nil {
			t.Fatal(err)
		}
	}
	var got []pgstore.BlobInfo
	if err := b.List(ctx, key("l/"), func(i pgstore.BlobInfo) error { got = append(got, i); return nil }); err != nil {
		t.Fatalf("List: %v", err)
	}
	want := []string{"l/a", "l/b", "l/c/d"}
	if len(got) != len(want) {
		t.Fatalf("List = %v, want keys %v", got, want)
	}
	for i, info := range got {
		if info.Key != key(want[i]) || info.Size != int64(len(want[i])) || info.Created.Before(before) {
			t.Fatalf("List[%d] = %+v, want key %s with its size and a recent Created", i, info, key(want[i]))
		}
	}
	stop := errors.New("stop")
	calls := 0
	if err := b.List(ctx, key("l/"), func(pgstore.BlobInfo) error { calls++; return stop }); !errors.Is(err, stop) || calls != 1 {
		t.Fatalf("List with a failing fn = %v after %d calls; want stop after 1", err, calls)
	}
}

func readAll(ctx context.Context, t *testing.T, b pgstore.Blobs, key string) []byte {
	t.Helper()
	rc, err := b.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get %s: %v", key, err)
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read %s: %v", key, err)
	}
	return data
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }
