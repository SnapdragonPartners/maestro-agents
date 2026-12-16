//go:build unix

package filestore

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/store"
)

// A stored artifact's path holding a FIFO or a symbolic link fails the
// streamed open at once, rather than blocking under the engine's lock or
// following the link.
func TestOpenArtifactNotRegular(t *testing.T) {
	dir := t.TempDir()
	s := openT(t, dir, nil)
	defer func() { _ = s.Close() }()
	op, _ := s.(store.ArtifactOpener)
	for name, create := range map[string]func(path string) error{
		"fifo": func(p string) error { return syscall.Mkfifo(p, 0o600) },
		"link": func(p string) error { return os.Symlink(filepath.Join(dir, "LOCK"), p) },
	} {
		t.Run(name, func(t *testing.T) {
			content := []byte("artifact " + name)
			d := sum(content)
			commitOps(t, s, store.PutArtifactOp(store.Artifact{Digest: d, MediaType: "text/plain", Content: content}))
			p := filepath.Join(dir, "artifacts", d)
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			if err := create(p); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, rc, err := op.OpenArtifact(context.Background(), instA, d)
				if err == nil {
					_ = rc.Close()
				}
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("OpenArtifact opened a non-regular file")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("OpenArtifact blocked")
			}
		})
	}
}

// A record the engine reads under its lock (an artifact's metadata, say)
// that is a FIFO fails at once rather than blocking every writer.
func TestReadRecordFIFO(t *testing.T) {
	dir := t.TempDir()
	s := openT(t, dir, nil)
	defer func() { _ = s.Close() }()
	content := []byte("artifact")
	d := sum(content)
	commitOps(t, s, store.PutArtifactOp(store.Artifact{Digest: d, MediaType: "text/plain", Content: content}))
	meta := filepath.Join(dir, "artifacts", d+".json")
	if err := os.Remove(meta); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(meta, 0o600); err != nil {
		t.Fatal(err)
	}
	op, _ := s.(store.ArtifactOpener)
	done := make(chan error, 1)
	go func() {
		_, rc, err := op.OpenArtifact(context.Background(), instA, d)
		if err == nil {
			_ = rc.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("OpenArtifact read a FIFO as metadata")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("OpenArtifact blocked on a metadata FIFO")
	}
}

// A FIFO where the store keeps a directory fails what lists or syncs it at
// once, Empty at a workspace's first open included, rather than blocking
// under the store's lock.
func TestDirectoryFIFO(t *testing.T) {
	dir := t.TempDir()
	s := openT(t, dir, nil)
	defer func() { _ = s.Close() }()
	p := filepath.Join(dir, "telemetry")
	if err := os.RemoveAll(p); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	b := &backend{root: root}
	for name, do := range map[string]func() error{
		"empty": func() error { _, err := Empty(context.Background(), s); return err },
		"sync":  func() error { return b.syncDir("telemetry") },
	} {
		t.Run(name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() { done <- do() }()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("a FIFO was taken for a directory")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("blocked on a FIFO")
			}
		})
	}
}
