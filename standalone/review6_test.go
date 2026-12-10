package standalone

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/filestore"
)

// A workspace path with a link followed by ".." opens the folder the
// filesystem resolves it to, not the one its cleaned spelling names.
func TestWorkspacePathLinkThenDotDot(t *testing.T) {
	unixOnly(t, "symbolic links")
	a, x := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(a, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeWSConfig(t, filepath.Join(a, "ws"), wsConfig(map[string]any{"right": folder("reader")}))
	writeWSConfig(t, filepath.Join(x, "ws"), wsConfig(map[string]any{"wrong": folder("reader")}))
	if err := os.Symlink(filepath.Join(a, "sub"), filepath.Join(x, "l")); err != nil {
		t.Fatal(err)
	}
	ws := openWS(t, wsProgram(newWSAgent()), filepath.Join(x, "l")+"/../ws")
	if got := ws.Agents(); len(got) != 1 || got[0].Name != "right" {
		t.Fatalf("opened agents %+v; want the workspace the path resolves to", got)
	}
	// A link as the last component is still refused.
	if err := os.Symlink(filepath.Join(a, "ws"), filepath.Join(x, "link")); err != nil {
		t.Fatal(err)
	}
	if err := openWSErr(wsProgram(newWSAgent()), filepath.Join(x, "link")); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("a linked workspace: %v", err)
	}
}

// A control folder others can reach is refused, whether the
// configuration is read from it or given parsed.
func TestWorkspaceControlFolderOwnerOnly(t *testing.T) {
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	if err := os.Chmod(filepath.Join(dir, ".maestro-agents"), 0o777); err != nil { //nolint:gosec // G302: the case under test
		t.Fatal(err)
	}
	if err := openWSErr(wsProgram(newWSAgent()), dir); err == nil || !strings.Contains(err.Error(), "owner-only") {
		t.Fatalf("OpenWorkspace = %v", err)
	}
	c, err := parseWS(t, wsConfig(map[string]any{"intake": folder("reader")}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenWorkspaceConfig(context.Background(), wsProgram(newWSAgent()), dir, c, io.Discard); err == nil || !strings.Contains(err.Error(), "owner-only") {
		t.Fatalf("OpenWorkspaceConfig = %v", err)
	}
}

// A store written before artifact links is refused without being
// migrated: the app host never upgrades a store it does not adopt.
func TestWorkspaceDoesNotMigrateLegacyStore(t *testing.T) {
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	storeDir := filepath.Join(dir, ".maestro-agents", "store")
	st, err := filestore.Open(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	own, err := st.Claim(ctx, "old", "test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	content := []byte("legacy")
	if err := st.Commit(ctx, own.Fence(), []store.Op{store.PutArtifactOp(store.Artifact{Digest: sum("legacy"), MediaType: "text/plain", Content: content}), store.ReleaseOp()}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	// Back to the layout before links: no marker, no links.
	for _, p := range []string{filepath.Join(storeDir, "format"), filepath.Join(storeDir, "instances", "old", "artifacts")} {
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := openWSErr(wsProgram(newWSAgent()), dir); !errors.Is(err, filestore.ErrMigrationRequired) {
		t.Fatalf("open = %v; want ErrMigrationRequired", err)
	}
	if _, err := os.Stat(filepath.Join(storeDir, "format", "artifact-links.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refused store was migrated: %v", err)
	}
}

// A pending export of a run the host no longer serves (its type gone) is
// left alone, entry and all.
func TestSweepLeavesUnservedRuns(t *testing.T) {
	w := newWSAgent()
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	ws := openWS(t, wsProgram(w), dir)
	ctx := context.Background()
	run := "intake.gone"
	if _, _, err := ws.h.st.CreateRun(ctx, store.Run{ID: run, Instance: run, AgentType: "removed-handler", TriggerID: "t", TriggerKind: SubmittedKind, Trigger: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	own, err := ws.h.st.Claim(ctx, run, "test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.h.st.Commit(ctx, own.Fence(), []store.Op{store.UpdateRunOp(store.RunUpdate{Run: run, ExpectVersion: 1, Status: store.StatusSucceeded}), store.ReleaseOp()}); err != nil {
		t.Fatal(err)
	}
	sink := ws.h.sink
	if err := sink.recordPending(run, run); err != nil {
		t.Fatal(err)
	}
	sink.sweep(ctx, ws.h)
	if done, _ := sink.copied(run); done {
		t.Fatal("an unserved run was exported")
	}
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(sink.pendingDir()), ledgerName(run))); err != nil {
		t.Fatalf("its pending entry was dropped: %v", err)
	}
}

// A copy that fails part way keeps what it placed: retried after the
// operator cleared the name that pushed a publication to its digest name,
// it neither copies that publication again nor loses the rest.
func TestRetriedCopyKeepsPlacements(t *testing.T) {
	w := newWSAgent()
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	ws := openWS(t, wsProgram(w), dir)
	out := filepath.Join(dir, "Reader Agent", "Outputs")
	writeFile(t, filepath.Join(out, "report.txt"), "an older report")
	failing := true
	ws.h.sink.link = func(r *os.Root, oldname, newname string) error {
		if failing && strings.HasSuffix(newname, "notes.txt") {
			return errors.New("injected failure")
		}
		return r.Link(oldname, newname)
	}
	stop := runWS(t, ws)
	writeFile(t, filepath.Join(dir, "Reader Agent", "Inbox", "p.txt"), "pair")
	digestName := "report (" + sum("report.txt of pair")[:12] + ").txt"
	eventually(t, "the first placement", fileIs(filepath.Join(out, digestName), "report.txt of pair"))
	stop()
	if err := os.Remove(filepath.Join(out, "report.txt")); err != nil {
		t.Fatal(err)
	}
	failing = false
	ws.h.sink.sweep(context.Background(), ws.h)
	got := visible(t, out)
	want := []string{"notes.txt", digestName}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("outputs after the retry = %v, want %v", got, want)
	}
}
