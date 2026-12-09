package pgstore_test

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
)

// agent.StageInput over the Postgres store with blobs (ADR 0031, item 7):
// large content streams to the backend and the commit links it to the
// instance, so the instance reads it, another does not, and a sweep past
// its grace keeps it.
func TestStageInputWithBlobs(t *testing.T) {
	fx := newBlobStore(t, nil)
	ctx := context.Background()
	content := bytes.Repeat([]byte("P"), 2*agent.PublishInlineBytes)
	open := func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(content)), nil }
	in, err := agent.StageInput(ctx, fx.s, "inst-1", "stager", "in.pdf", "application/pdf", open)
	if err != nil {
		t.Fatalf("StageInput: %v", err)
	}
	if in.SHA256 != digestOf(content) || in.Key != "sha256:"+digestOf(content) {
		t.Fatalf("reference = %+v", in)
	}
	if n := count(t, `SELECT count(*) FROM maestro_agents.artifacts WHERE content IS NULL`); n != 1 {
		t.Fatalf("%d blob-backed artifacts, want 1", n)
	}
	wantArtifact(t, fx.s, "inst-1", content)
	if _, _, err := fx.s.Artifact(ctx, "inst-2", in.SHA256); err == nil {
		t.Fatal("another instance reads the staged input")
	}
	fx.clk.Advance(2 * time.Hour)
	if _, err := fx.s.Sweep(ctx, time.Hour); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	wantArtifact(t, fx.s, "inst-1", content)
}
