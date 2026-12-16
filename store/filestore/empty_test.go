package filestore

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/memstore"
)

func empty(t *testing.T, s store.Store) bool {
	t.Helper()
	ok, err := Empty(context.Background(), s)
	if err != nil {
		t.Fatalf("Empty: %v", err)
	}
	return ok
}

// Empty is true for a new store, an interrupted first open's (reopened),
// and one where an instance was claimed and released with nothing
// committed; any record makes it false (ADR 0032, item 8).
func TestEmpty(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := openT(t, dir, nil)
	if !empty(t, s) {
		t.Fatal("a new store is not empty")
	}
	_ = s.Close()
	s = openT(t, dir, nil) // the links marker is written at the first open
	defer func() { _ = s.Close() }()
	if !empty(t, s) {
		t.Fatal("a reopened new store is not empty")
	}
	own, err := s.Claim(ctx, "host", "owner", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !empty(t, s) {
		t.Fatal("a claim alone made the store not empty")
	}
	if err := s.Release(ctx, own.Fence()); err != nil {
		t.Fatal(err)
	}
	if !empty(t, s) {
		t.Fatal("a claim and release made the store not empty")
	}
	if _, err := Empty(ctx, memstore.New()); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("Empty(memory store) = %v, want ErrInvalid: the engine is shared, the backend is not", err)
	}
	if _, err := Empty(ctx, noEngine{s}); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("Empty(another store) = %v, want ErrInvalid", err)
	}
}

type noEngine struct{ store.Store }

func TestEmptyAfterEachRecordKind(t *testing.T) {
	ctx := context.Background()
	content := []byte("artifact")
	for name, write := range map[string]func(t *testing.T, s store.Store){
		"trigger": func(t *testing.T, s store.Store) {
			if _, err := s.EnqueueTrigger(ctx, store.Trigger{Instance: instA, ID: "t", Kind: "folder", Payload: json.RawMessage(`{}`)}); err != nil {
				t.Fatal(err)
			}
		},
		"run": func(t *testing.T, s store.Store) {
			if _, _, err := s.CreateRun(ctx, store.Run{ID: "r", Instance: instA, AgentType: "a", TriggerID: "t"}); err != nil {
				t.Fatal(err)
			}
		},
		"object": func(t *testing.T, s store.Store) {
			commitOps(t, s, store.PutObjectJSON("ns", "k", 0, json.RawMessage(`1`)))
		},
		"artifact": func(t *testing.T, s store.Store) {
			commitOps(t, s, store.PutArtifactOp(store.Artifact{Digest: sum(content), MediaType: "text/plain", Content: content}))
		},
		"telemetry": func(t *testing.T, s store.Store) {
			tel, ok := s.(store.Telemetry)
			if !ok {
				t.Skip("no telemetry")
			}
			if err := tel.AppendEvents(ctx, []store.Event{{Run: "r", Seq: 1, Kind: "run_started", Payload: json.RawMessage(`{}`)}}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := openT(t, t.TempDir(), nil)
			defer func() { _ = s.Close() }()
			write(t, s)
			if empty(t, s) {
				t.Fatalf("a store with a %s is empty", name)
			}
		})
	}
}

// commitOps commits ops on instance A under a fresh claim.
func commitOps(t *testing.T, s store.Store, ops ...store.Op) {
	t.Helper()
	ctx := context.Background()
	own, err := s.Claim(ctx, instA, "owner", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(ctx, own.Fence(), append(ops, store.ReleaseOp())); err != nil {
		t.Fatal(err)
	}
}

// An artifact's file changed on disk fails OpenArtifact's read rather
// than reaching io.EOF (ADR 0028's ArtifactOpener contract).
func TestOpenArtifactCorrupted(t *testing.T) {
	dir := t.TempDir()
	s := openT(t, dir, nil)
	defer func() { _ = s.Close() }()
	content := []byte("the artifact's content")
	d := sum(content)
	commitOps(t, s, store.PutArtifactOp(store.Artifact{Digest: d, MediaType: "text/plain", Content: content}))
	for name, bad := range map[string][]byte{"truncated": content[:5], "changed": []byte("THE artifact's content")} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(dir, "artifacts", d), bad, 0o600); err != nil {
				t.Fatal(err)
			}
			op, _ := s.(store.ArtifactOpener)
			_, rc, err := op.OpenArtifact(context.Background(), instA, d)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rc.Close() }()
			if _, err := io.ReadAll(rc); err == nil {
				t.Fatal("a corrupted artifact read to io.EOF")
			}
		})
	}
}
