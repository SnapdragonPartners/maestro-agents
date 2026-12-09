package standalone

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/filestore"
)

// A folder or one-shot payload carries the input reference (ADR 0031,
// item 2) beside the deprecated FileTrigger fields (item 8): the folder
// source keyed by base name, the one-shot source by absolute path.
func TestFilePayloadCarriesInput(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "in.txt")
	writeFile(t, path, "hello")
	for _, tc := range []struct {
		source, key string
		noFollow    bool
	}{
		{source: sourceFolder, key: "in.txt", noFollow: true},
		{source: sourceOneShot, key: path},
	} {
		in, err := hashInput(path, 100, tc.noFollow)
		if err != nil {
			t.Fatal(err)
		}
		ref, ok, err := agent.TriggerInput(in.payload)
		if err != nil || !ok || ref.Source != tc.source || ref.Key != tc.key || ref.SHA256 != in.trigger.SHA256 || ref.Size != 5 || ref.Name != "in.txt" {
			t.Fatalf("input = %+v, %t, %v", ref, ok, err)
		}
		ft, err := ParseFileTrigger(in.payload)
		if err != nil || ft != in.trigger {
			t.Fatalf("legacy fields = %+v, %v", ft, err)
		}
	}
}

// The folder source opens only what the watch would take: a base name
// under its folder, never a dotfile, a path or a symbolic link, each
// refused as not found (a FIFO: TestFolderSourceRefusesFIFO).
func TestFolderSource(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "in.txt"), "hello")
	writeFile(t, filepath.Join(dir, ".hidden"), "hidden")
	outside := filepath.Join(t.TempDir(), "secret.txt")
	writeFile(t, outside, "secret")
	src := folderSource{dir: dir}
	open := func(key string) (io.ReadCloser, error) {
		return src.Open(context.Background(), fileOpen(key))
	}
	rc, err := open("in.txt")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	b, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(b) != "hello" {
		t.Fatalf("read %q", b)
	}
	refused := []string{"", ".", "..", ".hidden", "../" + filepath.Base(outside), "sub/in.txt", outside, "missing.txt"}
	if runtimeUnix() {
		if err := os.Symlink(outside, filepath.Join(dir, "link.txt")); err != nil {
			t.Fatal(err)
		}
		refused = append(refused, "link.txt")
	}
	for _, key := range refused {
		if rc, err := open(key); !errors.Is(err, agent.ErrInputNotFound) {
			if rc != nil {
				_ = rc.Close()
			}
			t.Errorf("Open(%q) = %v; want ErrInputNotFound", key, err)
		}
	}
	if _, err := (folderSource{}).Open(context.Background(), fileOpen("in.txt")); !errors.Is(err, agent.ErrInputNotFound) {
		t.Fatalf("a host without a folder: %v", err)
	}
}

// Both file sources open only a file run's own reference: one whose digest
// is not its run's instance, sha256-<hex>, the host never wrote, and is
// refused as not found before any file is touched.
func TestFileSourcesRequireTheRunsIdentity(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "in.txt")
	writeFile(t, path, "hello")
	for _, tc := range []struct {
		src agent.InputSource
		key string
	}{{folderSource{dir: dir}, "in.txt"}, {oneShotSource{}, path}} {
		req := fileOpen(tc.key)
		if rc, err := tc.src.Open(context.Background(), req); err != nil {
			t.Fatalf("Open(own) = %v", err)
		} else {
			_ = rc.Close()
		}
		req.Run.Instance = "sha256-" + strings.Repeat("b", 64)
		if _, err := tc.src.Open(context.Background(), req); !errors.Is(err, agent.ErrInputNotFound) {
			t.Fatalf("Open(another run's) = %v; want ErrInputNotFound", err)
		}
		req.Run.Instance = "inst"
		if _, err := tc.src.Open(context.Background(), req); !errors.Is(err, agent.ErrInputNotFound) {
			t.Fatalf("Open(a non-file instance's) = %v; want ErrInputNotFound", err)
		}
	}
}

// A submitted run's payload is the caller's, so the host passes it no file
// source: an "input" naming one fails the start with config_error, check
// input_sources, and no file is read.
func TestSubmittedRunGetsNoFileSources(t *testing.T) {
	h := openNoteHost(t, &note{})
	secret := filepath.Join(t.TempDir(), "secret.txt")
	writeFile(t, secret, "secret")
	in, err := hashInput(secret, 100, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, src := range []string{sourceOneShot, sourceFolder} {
		ref, _, err := agent.TriggerInput(in.payload)
		if err != nil {
			t.Fatal(err)
		}
		ref.Source = src
		raw, _ := json.Marshal(map[string]any{"text": "x", "input": ref})
		rep, err := h.Submit(context.Background(), Submission{AgentType: "note", Instance: in.instance, Payload: raw})
		if err != nil || rep.Status != store.StatusFailed || rep.Reason.Code != agent.ReasonConfigError || !strings.Contains(rep.Detail, "which the host does not pass") {
			t.Fatalf("%s: %+v, %v", src, rep, err)
		}
	}
}

// fileOpen is a file source's request for key, under a file run's identity:
// its instance is sha256-<the reference's digest>.
func fileOpen(key string) *agent.InputOpen {
	digest := strings.Repeat("a", 64)
	return &agent.InputOpen{Run: agent.RunContext{Instance: instanceIDPrefix + digest}, Input: agent.Input{Key: key, SHA256: digest}}
}

// An agent that reads through Env.OpenInput runs under `run -input`,
// RunInput and the folder watch; an operator's symbolic link and dotfile
// open through the one-shot source as FileTrigger.Read opens them; a file
// changed after its trigger fails the run as the run's.
func TestInputSourcesEndToEnd(t *testing.T) {
	pr := newProbe()
	pr.useInput = true
	p := probeProgram(t, pr)
	dir := t.TempDir()
	path := writeConfig(t, dir, oneShotConfig(dir))
	good := filepath.Join(dir, "good.txt")
	writeFile(t, good, "fine")
	if o := runProgram(context.Background(), p, "run", "-config", path, "-input", good); o.code != ExitComplete {
		t.Fatalf("run -input: exit %d: %s %s", o.code, o.stdout.String(), o.stderr.String())
	}

	h, err := Open(context.Background(), p, path, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	inputs := map[string]string{".hidden.txt": "a dotfile"}
	if runtimeUnix() {
		target := filepath.Join(t.TempDir(), "target.txt")
		writeFile(t, target, "through a link")
		link := filepath.Join(dir, "link.txt")
		if lerr := os.Symlink(target, link); lerr != nil {
			t.Fatal(lerr)
		}
		inputs["link.txt"] = ""
	}
	for name, content := range inputs {
		if content != "" {
			writeFile(t, filepath.Join(dir, name), content)
		}
		rep, rerr := h.RunInput(context.Background(), filepath.Join(dir, name))
		if rerr != nil || rep.Status != store.StatusSucceeded {
			t.Fatalf("RunInput(%s) = %+v, %v", name, rep, rerr)
		}
	}
	_ = h.Close()

	// A file changed after its trigger: the probe's own reading is
	// tampered with first.
	typ := pr.typ()
	read := typ.States[0].Code
	changed := filepath.Join(dir, "changed.txt")
	typ.States[0].Code = func(ctx context.Context, env *agent.Env, d probeData) (agent.Transition[probeData], error) {
		writeFile(t, changed, "tampered")
		return read(ctx, env, d)
	}
	r := agent.NewRegistry()
	if rerr := r.Register(typ); rerr != nil {
		t.Fatal(rerr)
	}
	writeFile(t, changed, "original")
	o := runProgram(context.Background(), Program{Registry: r, getenv: func(string) string { return "" }}, "run", "-config", path, "-input", changed)
	rep := o.report(t)
	if rep.Status != store.StatusFailed || rep.Reason.Code != agent.ReasonStateError || !strings.Contains(rep.Detail, "changed") {
		t.Fatalf("changed input: %+v", rep)
	}

	// The folder watch, in process, with a probe of its own, so the wait
	// sees only the watched file's read.
	wpr := newProbe()
	wpr.useInput = true
	wp := probeProgram(t, wpr)
	inbox := filepath.Join(dir, "inbox")
	if merr := os.Mkdir(inbox, 0o700); merr != nil {
		t.Fatal(merr)
	}
	wdir := t.TempDir()
	wh, err := Open(context.Background(), wp, writeConfig(t, wdir, folderConfig(wdir, inbox, 1)), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer wh.Close() //nolint:errcheck // test
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { code, _ := wh.Watch(ctx); done <- code }()
	watched := filepath.Join(inbox, "a.txt")
	writeFile(t, watched, "watched")
	waitFor(t, wpr.started, 1) // sent only once the read succeeded
	win, err := hashInput(watched, 100, true)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		run, rerr := wh.Store().Run(context.Background(), win.instance)
		if rerr == nil && run.Status == store.StatusSucceeded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("watched run: %+v, %v", run, rerr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if code := <-done; code != ExitComplete {
		t.Fatalf("watch exit %d", code)
	}
	if wpr.readErrs != 0 {
		t.Fatalf("%d failed reads under the watch", wpr.readErrs)
	}
}

// A run made before its payload carried an input (only the FileTrigger
// fields) still runs with an agent that reads FileTrigger, and gives one
// that reads through OpenInput ErrNoInput.
func TestRunWithoutInputMember(t *testing.T) {
	for _, useInput := range []bool{false, true} {
		pr := newProbe()
		pr.useInput = useInput
		p := probeProgram(t, pr)
		dir := t.TempDir()
		path := writeConfig(t, dir, oneShotConfig(dir))
		file := filepath.Join(dir, "old.txt")
		writeFile(t, file, "fine")
		in, err := hashInput(file, 100, false)
		if err != nil {
			t.Fatal(err)
		}
		legacy, _ := json.Marshal(in.trigger)
		func() {
			s := openStoreAt(t, dir)
			defer s.Close() //nolint:errcheck // test
			if _, _, err := s.CreateRun(context.Background(), store.Run{
				ID: in.instance, Instance: in.instance, AgentType: "probe", TriggerID: in.id, TriggerKind: agent.TriggerOneShot, Trigger: legacy,
			}); err != nil {
				t.Fatal(err)
			}
		}()
		o := runProgram(context.Background(), p, "run", "-config", path, "-input", file)
		rep := o.report(t)
		switch {
		case !useInput && (rep.Status != store.StatusSucceeded || !rep.Activated):
			t.Fatalf("FileTrigger agent on a legacy run: %+v", rep)
		case useInput && (rep.Status != store.StatusFailed || !strings.Contains(rep.Detail, "carries no input")):
			t.Fatalf("OpenInput agent on a legacy run: %+v", rep)
		}
	}
}

// runtimeUnix reports a platform with unprivileged symbolic links.
func runtimeUnix() bool { return runtime.GOOS != "windows" }

// openStoreAt opens the file store of a configuration in dir; the caller
// closes it before the program opens it.
func openStoreAt(t testing.TB, dir string) store.Store {
	t.Helper()
	s, err := filestore.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatalf("filestore.Open: %v", err)
	}
	return s
}
