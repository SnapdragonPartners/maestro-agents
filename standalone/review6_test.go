package standalone

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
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

// A pending entry naming another instance than its run's is left alone: the
// sweep would hold the wrong instance's lock while it copied (PR #61).
func TestSweepLeavesEntryOfAnotherInstance(t *testing.T) {
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	ws := openWS(t, wsProgram(newWSAgent()), dir)
	ctx := context.Background()
	run := "intake.mismatch"
	if _, _, err := ws.h.st.CreateRun(ctx, store.Run{ID: run, Instance: run, AgentType: "reader", TriggerID: "t", TriggerKind: agent.TriggerFolder, Trigger: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	own, err := ws.h.st.Claim(ctx, run, "test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err = ws.h.st.Commit(ctx, own.Fence(), []store.Op{store.UpdateRunOp(store.RunUpdate{Run: run, ExpectVersion: 1, Status: store.StatusSucceeded}), store.ReleaseOp()}); err != nil {
		t.Fatal(err)
	}
	sink := ws.h.sink
	if err = sink.recordPending(run, "intake.other"); err != nil {
		t.Fatal(err)
	}
	pending := filepath.Join(dir, filepath.FromSlash(sink.pendingDir()), ledgerName(run))
	before, err := os.ReadFile(pending)
	if err != nil {
		t.Fatal(err)
	}
	sink.sweep(ctx, ws.h)
	if done, _ := sink.copied(run); done {
		t.Fatal("copied under another instance's lock")
	}
	// The copy after an activation holds the right lock, and refuses it too.
	r, err := ws.h.st.Run(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	if err = sink.copyRun(ctx, ws.h, &r); err == nil {
		t.Fatal("an entry of another instance was used")
	}
	after, err := os.ReadFile(pending)
	if err != nil {
		t.Fatalf("the entry was dropped: %v", err)
	}
	if string(after) != string(before) {
		t.Fatalf("the entry changed: %s, then %s", before, after)
	}
}

// The host's log handlers escape control characters, so a run ID or an
// error's text can never forge a log line (CodeQL go/log-injection).
func TestLogValuesCannotForgeLines(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		var logs bytes.Buffer
		newLogger(&LogConfig{Format: format}, &logs).Warn("standalone: x", "run", "a\nlevel=ERROR msg=forged\r\n")
		if n := bytes.Count(logs.Bytes(), []byte("\n")); n != 1 || bytes.ContainsRune(logs.Bytes(), '\r') {
			t.Errorf("%s: one record wrote %d lines: %q", format, n, logs.String())
		}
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

// A crash between an output's link and its record leaves the intent: the
// retry finds the linked file and keeps it rather than copying again.
func TestRetryAfterLinkBeforeRecord(t *testing.T) {
	w := newWSAgent()
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	ws := openWS(t, wsProgram(w), dir)
	out := filepath.Join(dir, "Reader Agent", "Outputs")
	writeFile(t, filepath.Join(out, "report.txt"), "an older report")
	crashed := false
	ws.h.sink.link = func(r *os.Root, oldname, newname string) error {
		if err := r.Link(oldname, newname); err != nil {
			return err
		}
		if !crashed && strings.Contains(newname, "report (") {
			crashed = true
			return errors.New("injected crash after the link")
		}
		return nil
	}
	stop := runWS(t, ws)
	writeFile(t, filepath.Join(dir, "Reader Agent", "Inbox", "p.txt"), "pair")
	digestName := "report (" + sum("report.txt of pair")[:12] + ").txt"
	eventually(t, "the linked report", fileIs(filepath.Join(out, digestName), "report.txt of pair"))
	stop()
	if err := os.Remove(filepath.Join(out, "report.txt")); err != nil {
		t.Fatal(err)
	}
	ws.h.sink.sweep(context.Background(), ws.h)
	got := visible(t, out)
	want := []string{"notes.txt", digestName}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("outputs after the retry = %v, want %v", got, want)
	}
}

// A pending entry at its largest (the most publications, each with the
// longest name and characters JSON escapes) is written and read back.
func TestLedgerEntryAtItsLargest(t *testing.T) {
	w := newWSAgent()
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	ws := openWS(t, wsProgram(w), dir)
	sink := ws.h.sink
	e := ledgerEntry{Run: "intake.big", Instance: "intake.big", Placed: map[int]string{}, Intent: map[int]outputIntent{}}
	name := strings.Repeat("&\" ", 180/6) + strings.Repeat("x", 180%6)
	for i := range 1024 {
		e.Placed[i] = name + " (" + strings.Repeat("f", 12) + "-999999).txt"
	}
	e.Intent[1023] = outputIntent{Name: e.Placed[1023], Reused: true}
	if err := sink.writePending(&e); err != nil {
		t.Fatal(err)
	}
	got, err := sink.readEntry(sink.pendingDir(), "intake.big")
	if err != nil || len(got.Placed) != 1024 {
		t.Fatalf("readEntry = %d placed, %v", len(got.Placed), err)
	}
}

// Something other than a valid entry at a pending entry's name refuses
// the run rather than letting it start with an unreadable ledger.
func TestRecordPendingValidatesExisting(t *testing.T) {
	w := newWSAgent()
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	ws := openWS(t, wsProgram(w), dir)
	sink := ws.h.sink
	if err := os.Mkdir(filepath.Join(dir, filepath.FromSlash(sink.pendingDir()), ledgerName("intake.d")), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := sink.recordPending("intake.d", "intake.d"); err == nil {
		t.Fatal("a directory at the pending entry's name was accepted")
	}
	if err := sink.recordPending("intake.e", "intake.e"); err != nil {
		t.Fatal(err)
	}
	if err := sink.recordPending("intake.e", "intake.e"); err != nil {
		t.Fatalf("a valid pending entry refused: %v", err)
	}
	if err := sink.recordPending("intake.e", "intake.other"); err == nil {
		t.Fatal("an entry for another instance was reused")
	}
}

// A destination reused because it already holds the publication's bytes
// is recorded like a link: a retry after the record failed keeps it.
func TestRetryKeepsReusedDestination(t *testing.T) {
	w := newWSAgent()
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	ws := openWS(t, wsProgram(w), dir)
	out := filepath.Join(dir, "Reader Agent", "Outputs")
	digestName := "report (" + sum("report.txt of pair")[:12] + ").txt"
	writeFile(t, filepath.Join(out, "report.txt"), "an older report")
	writeFile(t, filepath.Join(out, digestName), "report.txt of pair")
	var failed atomic.Bool
	ws.h.sink.failWrite = func(e *ledgerEntry) error {
		if _, placed := e.Placed[0]; placed && failed.CompareAndSwap(false, true) {
			return errors.New("injected ledger failure")
		}
		return nil
	}
	stop := runWS(t, ws)
	writeFile(t, filepath.Join(dir, "Reader Agent", "Inbox", "p.txt"), "pair")
	eventually(t, "the failed record", failed.Load)
	stop()
	if err := os.Remove(filepath.Join(out, "report.txt")); err != nil {
		t.Fatal(err)
	}
	ws.h.sink.sweep(context.Background(), ws.h)
	got := visible(t, out)
	want := []string{"notes.txt", digestName}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("outputs after the retry = %v, want %v", got, want)
	}
}
