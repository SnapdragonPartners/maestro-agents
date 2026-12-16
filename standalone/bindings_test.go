package standalone

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/filestore"
	"github.com/SnapdragonPartners/maestro-agents/store/memstore"
)

func readBindings(t *testing.T, ws *Workspace) (bindings, uint64) {
	t.Helper()
	obj, ok, err := ws.Store().Object(context.Background(), bindingsNamespace, bindingsKey)
	if err != nil || !ok {
		t.Fatalf("bindings: %v, %v", ok, err)
	}
	var b bindings
	if err := json.Unmarshal(obj.JSON, &b); err != nil {
		t.Fatal(err)
	}
	return b, obj.Version
}

func openWSErr(p AppProgram, dir string) error {
	ws, err := OpenWorkspace(context.Background(), p, dir, io.Discard)
	if err == nil {
		_ = ws.Close()
	}
	return err
}

// The first open writes the bindings; a reopen with the same agents
// writes nothing, and the store's identity is stable (ADR 0032, item 8).
func TestBindingsWrittenOnce(t *testing.T) {
	p := wsProgram(newWSAgent())
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	ws := openWS(t, p, dir)
	b, v := readBindings(t, ws)
	if b.StoreID == "" || b.Agents["intake"] != (binding{Namespace: "intake", AgentType: "reader", DisplayName: "Reader Agent"}) {
		t.Fatalf("bindings = %+v", b)
	}
	_ = ws.Close()
	ws = openWS(t, p, dir)
	b2, v2 := readBindings(t, ws)
	if v2 != v || b2.StoreID != b.StoreID {
		t.Fatalf("reopen rewrote the bindings: v%d→v%d, %s→%s", v, v2, b.StoreID, b2.StoreID)
	}
}

// Each way an agent conflicts with its binding, or with another name's,
// is refused with every conflict named; a removed agent re-added as it
// was is accepted.
func TestBindingsConflicts(t *testing.T) {
	p := wsProgram(newWSAgent())
	with := func(typ string, edit func(map[string]any)) map[string]any {
		a := folder(typ)
		edit(a)
		return a
	}
	first := map[string]any{"intake": folder("reader"), "notes": folder("other")}
	for name, tc := range map[string]struct {
		agents map[string]any
		want   string // "" accepts
	}{
		"same":              {first, ""},
		"notes removed":     {map[string]any{"intake": folder("reader")}, ""},
		"namespace changed": {map[string]any{"intake": with("reader", func(a map[string]any) { a["namespace"] = "elsewhere" })}, `namespace "elsewhere", but the store binds it to namespace "intake"`},
		"type changed":      {map[string]any{"intake": folder("other")}, `agent type "other", but the store binds it to agent type "reader"`},
		"display changed":   {map[string]any{"intake": with("reader", func(a map[string]any) { a["display_name"] = "Moved" })}, `display name "Moved", but the store binds it`},
		"namespace reused":  {map[string]any{"intake": folder("reader"), "fresh": with("other", func(a map[string]any) { a["namespace"] = "notes" })}, `namespace "notes" is bound to agent "notes"`},
		"folder reused":     {map[string]any{"intake": folder("reader"), "fresh": with("other", func(a map[string]any) { a["display_name"] = "NOTES" })}, `display name "NOTES" is bound to agent "notes"`},
		"folders swapped": {map[string]any{
			"intake": with("reader", func(a map[string]any) { a["display_name"] = "notes" }),
			"notes":  with("other", func(a map[string]any) { a["display_name"] = "Reader Agent" }),
		}, "display name"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeWSConfig(t, dir, wsConfig(first))
			if err := openWSErr(p, dir); err != nil {
				t.Fatal(err)
			}
			writeWSConfig(t, dir, wsConfig(tc.agents))
			err := openWSErr(p, dir)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.want != "" && (!errors.Is(err, errBindings) || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("open = %v; want %q", err, tc.want)
			}
		})
	}
}

// A store with no bindings is accepted only if new: one another host
// wrote is refused; one where a first open crashed after claiming the
// host's instance, before committing, is still new.
func TestBindingsNewStore(t *testing.T) {
	p := wsProgram(newWSAgent())
	ctx := context.Background()
	storeDir := func(dir string) string { return filepath.Join(dir, ".maestro-agents", "store") }

	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	st, err := filestore.Open(storeDir(dir))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.CreateRun(ctx, store.Run{ID: "sha256-1", Instance: "sha256-1", AgentType: "reader", TriggerID: "t"}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	if err = openWSErr(p, dir); !errors.Is(err, errBindings) || !strings.Contains(err.Error(), "another host wrote it") {
		t.Fatalf("an ADR 0017 store: %v", err)
	}

	dir = t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	st, err = filestore.Open(storeDir(dir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Claim(ctx, bindingsInstance, "crashed", time.Minute); err != nil {
		t.Fatal(err)
	}
	_ = st.Close() // the crash: claimed, never committed or released
	if err := openWSErr(p, dir); err != nil {
		t.Fatalf("an interrupted first open: %v", err)
	}
}

// An agent getting its first binding must have an empty inbox (dotfiles
// aside); an agent already bound opens with files waiting.
func TestBindingsEmptyInbox(t *testing.T) {
	p := wsProgram(newWSAgent())
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	if err := os.MkdirAll(filepath.Join(dir, "Reader Agent", "Inbox"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "Reader Agent", "Inbox", ".DS_Store"), "x")
	if err := openWSErr(p, dir); err != nil {
		t.Fatalf("a dotfile-only inbox: %v", err)
	}
	writeFile(t, filepath.Join(dir, "Reader Agent", "Inbox", "waiting.txt"), "x")
	if err := openWSErr(p, dir); err != nil {
		t.Fatalf("a bound agent with files waiting: %v", err)
	}
	// The store replaced: its bindings lost, the folder's files are not
	// the new store's agent's.
	if err := os.RemoveAll(filepath.Join(dir, ".maestro-agents", "store")); err != nil {
		t.Fatal(err)
	}
	if err := openWSErr(p, dir); !errors.Is(err, errBindings) || !strings.Contains(err.Error(), "waiting.txt") {
		t.Fatalf("a new agent with a populated inbox: %v", err)
	}
}

// A configured agent's folder that is, on the volume, the folder of a
// display name bound to another name is refused (names a volume treats as
// one: Unicode normalization, say).
func TestBindingsRetiredFolderByIdentity(t *testing.T) {
	dir := t.TempDir()
	w, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	for _, d := range []string{"Old", "New"} {
		if err = os.Mkdir(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	st := memstore.New()
	old := &bindings{StoreID: "x", Agents: map[string]binding{"old": {Namespace: "old", AgentType: "reader", DisplayName: "Old"}}}
	if err = writeBindings(context.Background(), st, old, 0, "test"); err != nil {
		t.Fatal(err)
	}
	agents := []resolvedAgent{{name: "new", namespace: "new", agentType: "reader", displayName: "New"}}
	same := func(_, _ fs.FileInfo) bool { return true }
	if _, _, err = checkBindings(context.Background(), st, w, agents, same); !errors.Is(err, errBindings) || !strings.Contains(err.Error(), `agent "old"'s folder "Old"`) {
		t.Fatalf("checkBindings = %v", err)
	}
	_, commit, err := checkBindings(context.Background(), st, w, agents, os.SameFile)
	if err != nil {
		t.Fatalf("distinct folders: %v", err)
	}
	if err := commit("test"); err != nil {
		t.Fatal(err)
	}
}

// A request left open by a run the workspace no longer serves (its agent
// removed) is refused, and no run is made (ADR 0032, item 10).
func TestRespondRefusesUnservedRun(t *testing.T) {
	w := newWSAgent()
	p := wsProgram(w)
	dir := t.TempDir()
	notes := folder("reader")
	notes["display_name"] = "Notes"
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader"), "notes": notes}))
	ws := openWS(t, p, dir)
	stop := runWS(t, ws)
	writeFile(t, filepath.Join(dir, "Notes", "Inbox", "q.txt"), "ask")
	eventually(t, "the asking run's output", fileIs(filepath.Join(dir, "Notes", "Outputs", "out.txt"), "ASK"))
	stop()
	inst := "notes.sha256-" + sum("ask")
	is, err := agent.InstanceStatus(context.Background(), ws.Store(), inst)
	if err != nil || len(is.Requests) != 1 {
		t.Fatalf("requests = %+v, %v", is.Requests, err)
	}
	_ = ws.Close()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	ws = openWS(t, p, dir)
	if _, err := ws.Respond(context.Background(), Answer{Request: is.Requests[0].ID, Value: json.RawMessage(`{"ok":true}`)}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Respond = %v; want ErrInvalid", err)
	}
	if runs := instanceRuns(t, ws, inst); len(runs) != 1 {
		t.Fatalf("runs = %v; Respond made one", runs)
	}
}

// With concurrency 1 and a watched activation holding the slot, a Submit
// waits; one whose context ends while waiting makes no run (ADR 0032,
// item 4).
func TestWorkspaceAdmission(t *testing.T) {
	w := newWSAgent()
	dir := t.TempDir()
	cfg := wsConfig(map[string]any{"intake": folder("reader")})
	cfg["concurrency"] = 1
	writeWSConfig(t, dir, cfg)
	ws := openWS(t, wsProgram(w), dir)
	stop := runWS(t, ws)
	writeFile(t, filepath.Join(dir, "Reader Agent", "Inbox", "b.txt"), "block")
	<-w.started
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := ws.Submit(ctx, Submission{AgentType: "handle", Instance: "intake.free", Payload: json.RawMessage(`{}`)})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Submit = %v; want it to wait for the slot until its deadline", err)
	}
	if runs := instanceRuns(t, ws, "intake.free"); len(runs) != 0 {
		t.Fatalf("a cancelled wait made runs %v", runs)
	}
	stop()
}
