package standalone

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/blocks"
	"github.com/SnapdragonPartners/maestro-agents/bundle"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// wsAgent is the workspace tests' agent type: it reads its input with
// Env.OpenInput and publishes it upper-cased as out.txt; an input starting
// "ask" also opens a review request handled by "handle"; "dup" publishes
// .report and _report with the same bytes; "block" waits for shutdown.
type wsAgent struct {
	mu       sync.Mutex
	payloads []json.RawMessage
	configs  []json.RawMessage
	running  int
	most     int
	started  chan string
}

func newWSAgent() *wsAgent { return &wsAgent{started: make(chan string, 64)} }

func (w *wsAgent) typ(name string) *agent.Type[struct{}] {
	return &agent.Type[struct{}]{
		Name: name, Version: "1", Triggers: []string{agent.TriggerFolder}, Initial: "read",
		Config:   json.RawMessage(`{"type":"object","properties":{"greeting":{"type":"string"}},"additionalProperties":false}`),
		Requests: []agent.RequestKind{{Kind: agent.RequestReview, Handler: "handle"}},
		States: []agent.State[struct{}]{
			{Name: "read", Next: []string{"done"}, Code: func(ctx context.Context, env *agent.Env, d struct{}) (agent.Transition[struct{}], error) {
				return w.read(ctx, env, d)
			}},
			{Name: "done", End: agent.EndChanged},
		},
	}
}

// quiet is typ without the request kinds it declares, for a program that has
// lost the handler.
func (w *wsAgent) quiet(name string) *agent.Type[struct{}] {
	t := w.typ(name)
	t.Requests = nil
	return t
}

func (w *wsAgent) read(ctx context.Context, env *agent.Env, d struct{}) (agent.Transition[struct{}], error) {
	rc, _, err := env.OpenInput(ctx)
	if err != nil {
		return agent.Transition[struct{}]{}, err
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		return agent.Transition[struct{}]{}, err
	}
	w.mu.Lock()
	w.payloads = append(w.payloads, env.Trigger())
	w.configs = append(w.configs, env.Config())
	w.running++
	w.most = max(w.most, w.running)
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.running--
		w.mu.Unlock()
	}()
	w.started <- env.RunID()
	t := agent.Goto("done", d)
	s := string(data)
	switch {
	case strings.HasPrefix(s, "block"):
		<-ctx.Done()
		return agent.Transition[struct{}]{}, ctx.Err()
	case strings.HasPrefix(s, "slow"):
		select {
		case <-time.After(150 * time.Millisecond):
		case <-ctx.Done():
			return agent.Transition[struct{}]{}, ctx.Err()
		}
	case strings.HasPrefix(s, "pair"):
		for _, n := range []string{"report.txt", "notes.txt"} {
			p, perr := agent.PublishBytes(n, "text/plain", []byte(n+" of "+s))
			if perr != nil {
				return agent.Transition[struct{}]{}, perr
			}
			t.Publish = append(t.Publish, p)
		}
		return t, nil
	case strings.HasPrefix(s, "dup"):
		for _, n := range []string{".report", "_report"} {
			p, perr := agent.PublishBytes(n, "text/plain", []byte("same"))
			if perr != nil {
				return agent.Transition[struct{}]{}, perr
			}
			t.Publish = append(t.Publish, p)
		}
		return t, nil
	case strings.HasPrefix(s, "ask"):
		t.Requests = []agent.Request{{
			Kind: agent.RequestReview, Handler: "handle", Title: "Check it",
			Body:           []blocks.Block{blocks.Text("Is it right?")},
			ResponseSchema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`),
		}}
	}
	p, err := agent.PublishBytes("out.txt", "text/plain", bytes.ToUpper(data))
	if err != nil {
		return agent.Transition[struct{}]{}, err
	}
	t.Publish = append(t.Publish, p)
	return t, nil
}

// handler publishes answer.txt with the response's value.
func handlerType() *agent.Type[struct{}] {
	return &agent.Type[struct{}]{
		Name: "handle", Version: "1", Triggers: []string{SubmittedKind}, Initial: "read",
		States: []agent.State[struct{}]{
			{Name: "read", Next: []string{"done"}, Code: func(_ context.Context, env *agent.Env, d struct{}) (agent.Transition[struct{}], error) {
				r, err := agent.DecodeResponse(env)
				if err != nil {
					return agent.Transition[struct{}]{}, err
				}
				p, err := agent.PublishBytes("answer.txt", "text/plain", r.Value)
				if err != nil {
					return agent.Transition[struct{}]{}, err
				}
				t := agent.Goto("done", d)
				t.Publish = []agent.Publication{p}
				return t, nil
			}},
			{Name: "done", End: agent.EndChanged},
		},
	}
}

func wsProgram(w *wsAgent) AppProgram {
	return AppProgram{
		Name: "test", Version: "v0",
		Bundles: []bundle.Bundle{
			{Name: "one", Version: "1", Agents: []bundle.Agent{{Type: w.typ("reader"), Title: "Reader Agent", Config: json.RawMessage(`{}`)}}, Handlers: []agent.Definition{handlerType()}},
			{Name: "two", Version: "1", Agents: []bundle.Agent{{Type: w.typ("other"), Config: json.RawMessage(`{"greeting":"hi"}`)}}},
		},
		heartbeat: time.Second, goos: "linux",
	}
}

// wsConfig is a workspace configuration with the given agents' entries.
func wsConfig(agents map[string]any) map[string]any {
	return map[string]any{"concurrency": 2, "agents": agents}
}

func folder(t string) map[string]any {
	return map[string]any{"agent_type": t, "trigger": map[string]any{"kind": "folder", "poll_interval": "100ms"}}
}

func writeWSConfig(t *testing.T, dir string, cfg map[string]any) {
	t.Helper()
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".maestro-agents"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".maestro-agents", "config.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func openWS(t *testing.T, p AppProgram, dir string) *Workspace {
	t.Helper()
	ws, err := OpenWorkspace(context.Background(), p, dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	return ws
}

// runWS runs the workspace until stop is closed, and returns Run's exit
// code once it has stopped.
func runWS(t *testing.T, ws *Workspace) (stop func() int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		code, err := ws.Run(ctx)
		if err != nil {
			t.Error(err)
		}
		done <- code
	}()
	return func() int {
		cancel()
		return <-done
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func fileIs(path, want string) func() bool {
	return func() bool {
		data, err := os.ReadFile(path)
		return err == nil && string(data) == want
	}
}

// Two agents of two bundles, one file each: runs named for each agent,
// each under its namespace and configuration, payloads with the input
// reference alone, and each publication in its own agent's Outputs (ADR
// 0032, items 7 to 9 and 11).
func TestWorkspaceTwoAgents(t *testing.T) {
	w := newWSAgent()
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader"), "notes": folder("other")}))
	ws := openWS(t, wsProgram(w), dir)
	agents := ws.Agents()
	if len(agents) != 2 || agents[0] != (AgentInfo{Name: "intake", DisplayName: "Reader Agent", AgentType: "reader", Bundle: "one", Namespace: "intake"}) ||
		agents[1].DisplayName != "notes" || agents[1].Bundle != "two" {
		t.Fatalf("Agents = %+v", agents)
	}
	for _, d := range []string{"Reader Agent/Inbox", "Reader Agent/Outputs", "notes/Inbox", "notes/Outputs"} {
		fi, err := os.Stat(filepath.Join(dir, d))
		if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v, %v", d, fi, err)
		}
	}
	stop := runWS(t, ws)
	writeFile(t, filepath.Join(dir, "Reader Agent", "Inbox", "a.txt"), "hello")
	writeFile(t, filepath.Join(dir, "notes", "Inbox", "b.txt"), "world")
	eventually(t, "both outputs", func() bool {
		return fileIs(filepath.Join(dir, "Reader Agent", "Outputs", "out.txt"), "HELLO")() &&
			fileIs(filepath.Join(dir, "notes", "Outputs", "out.txt"), "WORLD")()
	})
	if code := stop(); code != ExitComplete {
		t.Fatalf("exit %d", code)
	}
	runs := instanceRuns(t, ws, "intake.sha256-"+sum("hello"))
	if len(runs) != 1 || runs[0] != "intake.sha256-"+sum("hello") {
		t.Fatalf("intake runs = %v", runs)
	}
	run, err := ws.Store().Run(context.Background(), runs[0])
	if err != nil || run.TriggerID != "sha256:"+sum("hello") || run.TriggerKind != agent.TriggerFolder {
		t.Fatalf("run = %+v, %v", run, err)
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(run.Trigger, &payload); err != nil || len(payload) != 1 || payload["input"] == nil {
		t.Fatalf("payload %s carries more than the input reference", run.Trigger)
	}
	if bytes.Contains(run.Trigger, []byte(dir)) {
		t.Fatalf("payload %s shows a host path", run.Trigger)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	configs := map[string]bool{}
	for _, c := range w.configs {
		configs[string(c)] = true
	}
	if !configs[`{}`] || !configs[`{"greeting":"hi"}`] {
		t.Fatalf("configs = %v; want the bundles' defaults", configs)
	}
}

func sum(s string) string {
	h, _, _ := hashFile(strings.NewReader(s), 1<<20)
	return h
}

func instanceRuns(t *testing.T, ws *Workspace, instance string) []string {
	t.Helper()
	runs, _, err := ws.Store().Runs(context.Background(), instance, store.RunQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range runs {
		ids = append(ids, r.ID)
	}
	return ids
}

// One agent type configured as two agents: the same bytes in both inboxes
// are two runs, each in its own namespace.
func TestWorkspaceSameTypeTwice(t *testing.T) {
	w := newWSAgent()
	dir := t.TempDir()
	b := folder("reader")
	b["display_name"] = "Second"
	writeWSConfig(t, dir, wsConfig(map[string]any{"a": folder("reader"), "b": b}))
	a := folder("reader")
	a["display_name"] = "First"
	writeWSConfig(t, dir, wsConfig(map[string]any{"a": a, "b": b}))
	ws := openWS(t, wsProgram(w), dir)
	stop := runWS(t, ws)
	writeFile(t, filepath.Join(dir, "First", "Inbox", "x.txt"), "same")
	writeFile(t, filepath.Join(dir, "Second", "Inbox", "x.txt"), "same")
	eventually(t, "both outputs", func() bool {
		return fileIs(filepath.Join(dir, "First", "Outputs", "out.txt"), "SAME")() &&
			fileIs(filepath.Join(dir, "Second", "Outputs", "out.txt"), "SAME")()
	})
	stop()
	for _, inst := range []string{"a.sha256-" + sum("same"), "b.sha256-" + sum("same")} {
		if runs := instanceRuns(t, ws, inst); len(runs) != 1 {
			t.Fatalf("%s runs = %v", inst, runs)
		}
	}
}

// A request answered with Respond runs the handler on the requesting
// run's instance, under its agent; its publication lands in that agent's
// Outputs. A submission to an instance naming no agent is ErrInvalid
// (ADR 0032, item 10).
func TestWorkspaceRespond(t *testing.T) {
	w := newWSAgent()
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	ws := openWS(t, wsProgram(w), dir)
	stop := runWS(t, ws)
	writeFile(t, filepath.Join(dir, "Reader Agent", "Inbox", "q.txt"), "ask me")
	inst := "intake.sha256-" + sum("ask me")
	eventually(t, "the asking run's output", fileIs(filepath.Join(dir, "Reader Agent", "Outputs", "out.txt"), "ASK ME"))
	stop()
	is, err := agent.InstanceStatus(context.Background(), ws.Store(), inst)
	if err != nil || len(is.Requests) != 1 {
		t.Fatalf("requests = %+v, %v", is.Requests, err)
	}
	rep, err := ws.Respond(context.Background(), Answer{Request: is.Requests[0].ID, Value: json.RawMessage(`{"ok":true}`), Operator: "op"})
	if err != nil || rep.Status != store.StatusSucceeded {
		t.Fatalf("Respond = %+v, %v", rep, err)
	}
	if !fileIs(filepath.Join(dir, "Reader Agent", "Outputs", "answer.txt"), `{"ok":true}`)() {
		t.Fatal("the handler's publication is not in the agent's Outputs")
	}
	if !strings.HasPrefix(rep.Run, inst+".") {
		t.Fatalf("handler run %s is not on the requesting instance", rep.Run)
	}
	for _, instance := range []string{"nobody.x", "plain"} {
		if _, err = ws.Submit(context.Background(), Submission{AgentType: "handle", Instance: instance, Payload: json.RawMessage(`{}`)}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Submit(%s) = %v; want ErrInvalid", instance, err)
		}
	}
	// A submission carrying a folder input gets no source: its start fails
	// the input_sources check (ADR 0032, item 9).
	payload := `{"input":{"source":"folder","key":"q.txt","sha256":"` + sum("ask me") + `","size":6}}`
	rep, err = ws.Submit(context.Background(), Submission{AgentType: "handle", Instance: "intake.free", Payload: json.RawMessage(payload)})
	if err != nil || rep.Status != store.StatusFailed || rep.Reason.Code != agent.ReasonConfigError {
		t.Fatalf("Submit with an input = %+v, %v", rep, err)
	}
}

// A store's run of an agent removed from the configuration, or of an ADR
// 0017 host (no prefix), is left alone; a resumed run of a configured
// agent runs under its configuration.
func TestWorkspaceLeavesOthersRunsAlone(t *testing.T) {
	w := newWSAgent()
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader"), "notes": folder("other")}))
	ws := openWS(t, wsProgram(w), dir)
	ctx := context.Background()
	for _, r := range []store.Run{
		{ID: "notes.sha256-1", Instance: "notes.sha256-1", AgentType: "other", TriggerID: "t1", TriggerKind: agent.TriggerFolder, Trigger: json.RawMessage(`{}`)},
		{ID: "sha256-2", Instance: "sha256-2", AgentType: "reader", TriggerID: "t2", TriggerKind: agent.TriggerFolder, Trigger: json.RawMessage(`{}`)},
		{ID: "intake.x", Instance: "intake.x", AgentType: "other", TriggerID: "t3", TriggerKind: agent.TriggerFolder, Trigger: json.RawMessage(`{}`)},
	} {
		if _, _, err := ws.h.st.CreateRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	_ = ws.Close()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	ws = openWS(t, wsProgram(w), dir)
	stop := runWS(t, ws)
	writeFile(t, filepath.Join(dir, "Reader Agent", "Inbox", "a.txt"), "fine")
	eventually(t, "the output", fileIs(filepath.Join(dir, "Reader Agent", "Outputs", "out.txt"), "FINE"))
	stop()
	for _, id := range []string{"notes.sha256-1", "sha256-2", "intake.x"} {
		run, err := ws.Store().Run(ctx, id)
		if err != nil || run.Status != store.StatusRunnable {
			t.Fatalf("%s = %+v, %v; want left runnable", id, run, err)
		}
	}
}

// concurrency 1 caps activations across agents: never two at once.
func TestWorkspaceConcurrencyAcrossAgents(t *testing.T) {
	w := newWSAgent()
	dir := t.TempDir()
	cfg := wsConfig(map[string]any{"intake": folder("reader"), "notes": folder("other")})
	cfg["concurrency"] = 1
	writeWSConfig(t, dir, cfg)
	ws := openWS(t, wsProgram(w), dir)
	stop := runWS(t, ws)
	for i, d := range []string{"Reader Agent", "notes", "Reader Agent", "notes"} {
		writeFile(t, filepath.Join(dir, d, "Inbox", string(rune('a'+i))+".txt"), "slow "+string(rune('a'+i)))
	}
	eventually(t, "four runs", func() bool { return len(w.started) == 4 })
	stop()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.most != 1 {
		t.Fatalf("%d activations ran at once", w.most)
	}
}

// A shutdown mid-activation exits 1 and leaves the run runnable.
func TestWorkspaceShutdown(t *testing.T) {
	w := newWSAgent()
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	ws := openWS(t, wsProgram(w), dir)
	stop := runWS(t, ws)
	writeFile(t, filepath.Join(dir, "Reader Agent", "Inbox", "b.txt"), "block")
	<-w.started
	if code := stop(); code != ExitIncomplete {
		t.Fatalf("exit %d", code)
	}
	run, err := ws.Store().Run(context.Background(), "intake.sha256-"+sum("block"))
	if err != nil || run.Status != store.StatusRunnable {
		t.Fatalf("run = %+v, %v", run, err)
	}
}

// Two publications whose names map to one file get two files, and a copy
// retried makes no third (ADR 0032, item 11).
func TestWorkspaceDistinctOutputs(t *testing.T) {
	w := newWSAgent()
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	ws := openWS(t, wsProgram(w), dir)
	stop := runWS(t, ws)
	writeFile(t, filepath.Join(dir, "Reader Agent", "Inbox", "d.txt"), "dup")
	out := filepath.Join(dir, "Reader Agent", "Outputs")
	eventually(t, "two outputs", func() bool { return len(visible(t, out)) == 2 })
	stop()
	want := []string{"_report", "_report (" + sum("same")[:12] + ")"}
	if got := visible(t, out); !slices.Equal(got, want) {
		t.Fatalf("outputs = %v, want %v", got, want)
	}
	run := "intake.sha256-" + sum("dup")
	// Forget the copy and redo it: the same two files stand.
	if err := ws.h.sink.w.Remove(filepath.ToSlash(filepath.Join(ws.h.sink.copiedDir(), ledgerName(run)))); err != nil {
		t.Fatal(err)
	}
	r, err := ws.Store().Run(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.h.sink.copyRun(context.Background(), ws.h, &r); err != nil {
		t.Fatal(err)
	}
	if got := visible(t, out); !slices.Equal(got, want) {
		t.Fatalf("outputs after a retried copy = %v, want %v", got, want)
	}
}

func visible(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			out = append(out, e.Name())
		}
	}
	return out
}

// An output the operator deletes stays deleted across a reopen; a crash
// between a run's commit and its copy (pending, no copied) is copied at
// start-up even with the input gone from the inbox.
func TestWorkspaceOutputsLedger(t *testing.T) {
	w := newWSAgent()
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	ws := openWS(t, wsProgram(w), dir)
	stop := runWS(t, ws)
	in := filepath.Join(dir, "Reader Agent", "Inbox", "a.txt")
	out := filepath.Join(dir, "Reader Agent", "Outputs", "out.txt")
	writeFile(t, in, "first")
	eventually(t, "the output", fileIs(out, "FIRST"))
	stop()
	if err := os.Remove(out); err != nil {
		t.Fatal(err)
	}
	run := "intake.sha256-" + sum("first")
	_ = ws.Close()
	ws = openWS(t, wsProgram(w), dir)
	if _, err := os.Stat(out); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a deleted output came back: %v", err)
	}
	// Simulate the crash: drop the copied entry, write the pending one.
	sink := ws.h.sink
	if err := sink.w.Remove(filepath.ToSlash(filepath.Join(sink.copiedDir(), ledgerName(run)))); err != nil {
		t.Fatal(err)
	}
	if err := sink.recordPending(run, run); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(in); err != nil {
		t.Fatal(err)
	}
	_ = ws.Close()
	openWS(t, wsProgram(w), dir)
	if !fileIs(out, "FIRST")() {
		t.Fatal("a pending run was not copied at start-up")
	}
}

// A pending entry whose run does not exist is dropped by the sweep, but
// not while its instance's lock is held (a run being made).
func TestWorkspaceSweepOrphans(t *testing.T) {
	w := newWSAgent()
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	ws := openWS(t, wsProgram(w), dir)
	sink := ws.h.sink
	pending := filepath.Join(dir, filepath.FromSlash(sink.pendingDir()), ledgerName("intake.gone"))
	if err := sink.recordPending("intake.gone", "intake.gone"); err != nil {
		t.Fatal(err)
	}
	ws.h.locks.tryLock("intake.gone")
	sink.sweep(context.Background(), ws.h)
	if _, err := os.Stat(pending); err != nil {
		t.Fatalf("an entry under a held lock was dropped: %v", err)
	}
	ws.h.locks.unlock("intake.gone")
	sink.sweep(context.Background(), ws.h)
	if _, err := os.Stat(pending); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("an orphan entry stayed: %v", err)
	}
}

// ErrNotConfigured, a symbolic link in place of an agent's folder, and a
// volume without hard links are refused at open.
func TestOpenWorkspaceRefusals(t *testing.T) {
	unixOnly(t, "symbolic links")
	w := newWSAgent()
	if _, err := OpenWorkspace(context.Background(), wsProgram(w), t.TempDir(), io.Discard); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("no configuration: %v", err)
	}
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	if err := os.MkdirAll(filepath.Join(dir, "Reader Agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "Reader Agent", "Inbox")); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenWorkspace(context.Background(), wsProgram(w), dir, io.Discard); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("a linked inbox: %v", err)
	}
	p := wsProgram(w)
	p.goos = "windows"
	if _, err := OpenWorkspace(context.Background(), p, t.TempDir(), io.Discard); err == nil || !strings.Contains(err.Error(), "windows") {
		t.Fatalf("windows: %v", err)
	}
}

// The folder source refuses a reference whose digest is not its run's
// instance under the agent's prefix.
func TestWorkspaceFolderSourceIdentity(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "in.txt"), "x")
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	src := folderSource{root: root, prefix: "intake."}
	digest := sum("x")
	open := func(instance string) error {
		rc, err := src.Open(context.Background(), &agent.InputOpen{
			Run:   agent.RunContext{Instance: instance},
			Input: agent.Input{Source: sourceFolder, Key: "in.txt", SHA256: digest, Size: 1},
		})
		if err == nil {
			_ = rc.Close()
		}
		return err
	}
	if err := open("intake.sha256-" + digest); err != nil {
		t.Fatalf("own reference: %v", err)
	}
	for _, inst := range []string{"sha256-" + digest, "notes.sha256-" + digest} {
		if err := open(inst); !errors.Is(err, agent.ErrInputNotFound) {
			t.Fatalf("%s: %v", inst, err)
		}
	}
	if err := os.Symlink("in.txt", filepath.Join(dir, "link.txt")); err == nil {
		_, err := src.Open(context.Background(), &agent.InputOpen{
			Run:   agent.RunContext{Instance: "intake.sha256-" + digest},
			Input: agent.Input{Source: sourceFolder, Key: "link.txt", SHA256: digest, Size: 1},
		})
		if !errors.Is(err, agent.ErrInputNotFound) {
			t.Fatalf("a linked input: %v", err)
		}
	}
}

// A sweep that runs between a submission's pending entry and its run's
// creation (the instance's lock held) keeps the entry, and the run's
// publication is copied (ADR 0032, item 11).
func TestWorkspaceSweepDuringRunCreation(t *testing.T) {
	w := newWSAgent()
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	ws := openWS(t, wsProgram(w), dir)
	sink := ws.h.sink
	swept, kept := false, 0
	sink.beforeCreate = func() {
		if swept {
			return
		}
		swept = true
		sink.sweep(context.Background(), ws.h)
		entries, err := os.ReadDir(filepath.Join(dir, filepath.FromSlash(sink.pendingDir())))
		if err != nil {
			t.Error(err)
		}
		kept = len(entries)
	}
	rep, err := ws.Submit(context.Background(), Submission{AgentType: "handle", Instance: "intake.s", Payload: json.RawMessage(`{}`)})
	if err != nil || !swept {
		t.Fatalf("Submit = %+v, %v (swept %v)", rep, err, swept)
	}
	if kept != 1 {
		t.Fatalf("the sweep left %d pending entries; want the run's, kept", kept)
	}
	// The handler fails on a payload that is no response, after its run
	// exists: its terminal run is then copied (it published nothing).
	if done, _ := sink.copied(rep.Run); !done {
		t.Fatalf("run %s (%s) was not recorded as copied: its pending entry was lost", rep.Run, rep.Status)
	}
}
