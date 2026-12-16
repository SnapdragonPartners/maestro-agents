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
)

// A symbolic link in place of the store's folder is refused before the
// file store, which works by path, would follow it.
func TestWorkspaceStoreLinkRefused(t *testing.T) {
	unixOnly(t, "symbolic links")
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(dir, ".maestro-agents", "store")); err != nil {
		t.Fatal(err)
	}
	err := openWSErr(wsProgram(newWSAgent()), dir)
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("open = %v", err)
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Fatalf("the store wrote through the link: %v", entries)
	}
}

// A credentials path through a link followed by ".." is judged where the
// open lands, not where the cleaned spelling points.
func TestCredentialsLinkThenDotDot(t *testing.T) {
	unixOnly(t, "symbolic links")
	ws := t.TempDir()
	if err := os.Mkdir(filepath.Join(ws, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(filepath.Join(ws, "sub"), filepath.Join(outside, "l")); err != nil {
		t.Fatal(err)
	}
	// outside/l/../s.json opens ws/s.json; cleaned, it reads outside/s.json.
	file := filepath.Join(outside, "l") + "/../s.json"
	if err := credentialsOutside(file, ws); err == nil {
		t.Fatal("a path that opens inside the workspace was accepted")
	}
	writeFile(t, filepath.Join(ws, "s.json"), "{}")
	if err := credentialsOutside(file, ws); err == nil {
		t.Fatal("an existing file inside the workspace was accepted")
	}
}

// An open that fails at the layout reserves nothing: retried with another
// display name, it opens.
func TestFailedOpenBindsNothing(t *testing.T) {
	p := wsProgram(newWSAgent())
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	if err := os.MkdirAll(filepath.Join(dir, "Reader Agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "Reader Agent", "Outputs"), "a file, not a folder")
	if err := openWSErr(p, dir); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("first open = %v", err)
	}
	a := folder("reader")
	a["display_name"] = "Elsewhere"
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": a}))
	if err := openWSErr(p, dir); err != nil {
		t.Fatalf("the failed open reserved the old folder: %v", err)
	}
}

// A destination another spelling of which this run already took is taken:
// the second publication gets its own file (hard links stand in for a
// case-insensitive volume's aliases).
func TestOutputTakenByIdentity(t *testing.T) {
	f := newSinkFixture(t, "same")
	out := func(n string) string { return filepath.Join(f.dir, "Outputs", n) }
	writeFile(t, out("A"), "same")
	if err := os.Link(out("A"), out("B")); err != nil {
		t.Fatal(err)
	}
	if err := f.run(context.Background(), artifact("A", "same"), artifact("B", "same")); err != nil {
		t.Fatal(err)
	}
	if !fileIs(out("B ("+sum("same")[:12]+")"), "same")() {
		t.Fatalf("outputs = %v; the second publication shares the first's file", visible(t, filepath.Join(f.dir, "Outputs")))
	}
}

// A copied marker that is not a regular entry for its run is an error,
// and the sweep keeps the run pending; a temporary file an interrupted
// copy left is reclaimed at open.
func TestCopiedMarkerAndTemps(t *testing.T) {
	w := newWSAgent()
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	ws := openWS(t, wsProgram(w), dir)
	sink := ws.h.sink
	run := "intake.r"
	if err := os.Mkdir(filepath.Join(dir, filepath.FromSlash(sink.copiedDir()), ledgerName(run)), 0o700); err != nil {
		t.Fatal(err)
	}
	if done, err := sink.copied(run); done || err == nil {
		t.Fatalf("copied = %v, %v for a directory marker", done, err)
	}
	if err := sink.recordPending(run, run); err == nil {
		t.Fatal("recordPending past an invalid marker")
	}
	writeFile(t, filepath.Join(dir, filepath.FromSlash(sink.copiedDir()), ledgerName("intake.other")), `{"run":"intake.wrong"}`)
	if done, err := sink.copied("intake.other"); done || err == nil {
		t.Fatalf("copied = %v, %v for another run's entry", done, err)
	}
	_ = ws.Close()
	outputs := filepath.Join(dir, "Reader Agent", "Outputs")
	stale := filepath.Join(outputs, tempPrefix+strings.Repeat("ab", tempRandomBytes))
	writeFile(t, stale, "half a copy")
	// An operator's own dotfiles, even ones that look like ours, stay. The
	// uppercase one's digits differ from the stale file's: on a
	// case-insensitive volume the same digits would be the same file.
	mine := []string{".tmp-manual-draft", tempPrefix + "draft", tempPrefix + strings.Repeat("CD", tempRandomBytes)}
	for _, m := range mine {
		writeFile(t, filepath.Join(outputs, m), "the operator's")
	}
	if err := os.RemoveAll(filepath.Join(dir, filepath.FromSlash(sink.copiedDir()), ledgerName(run))); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, filepath.FromSlash(sink.copiedDir()), ledgerName("intake.other"))); err != nil {
		t.Fatal(err)
	}
	openWS(t, wsProgram(w), dir)
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an abandoned temporary file stayed: %v", err)
	}
	for _, m := range mine {
		if !fileIs(filepath.Join(outputs, m), "the operator's")() {
			t.Fatalf("the operator's %s was reclaimed", m)
		}
	}
}

// The reserved environment key is refused by validation too, for a
// configuration built in Go.
func TestEnvironmentRefusedInGo(t *testing.T) {
	p := wsProgram(newWSAgent())
	c := &WorkspaceConfig{Agents: map[string]AgentConfig{"a": {
		AgentType: "reader", Trigger: AgentTrigger{Kind: "folder"}, Environment: json.RawMessage(`{}`),
	}}}
	if err := c.Validate(&p); err == nil || !strings.Contains(err.Error(), "agents.a.environment is reserved") {
		t.Fatalf("Validate = %v", err)
	}
	if _, err := OpenWorkspaceConfig(context.Background(), p, t.TempDir(), c, io.Discard); err == nil {
		t.Fatal("OpenWorkspaceConfig accepted a reserved key")
	}
}
