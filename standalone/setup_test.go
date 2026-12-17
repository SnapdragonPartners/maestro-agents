package standalone

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/SnapdragonPartners/maestro-llms/llms"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/bundle"
)

const testKey = "sk-test-0123456789"

// setupFixture is an unconfigured workspace and a configuration folder
// whose own parents do not exist yet.
type setupFixture struct {
	p       AppProgram
	dir     string
	secrets string
	logs    bytes.Buffer
}

func newSetupFixture(t *testing.T) *setupFixture {
	t.Helper()
	unixOnly(t, "the app host")
	base := filepath.Join(t.TempDir(), "home", ".config")
	f := &setupFixture{p: wsProgram(newWSAgent()), dir: t.TempDir(), secrets: filepath.Join(base, secretsFolder)}
	f.p.configDir = func() (string, error) { return base, nil }
	return f
}

func setupInput(agents ...string) SetupInput {
	return SetupInput{Provider: "anthropic", Model: "a-model", Key: testKey, Agents: agents}
}

func (f *setupFixture) setup(in SetupInput) (*Workspace, error) {
	return SetupWorkspace(context.Background(), f.p, f.dir, in, &f.logs)
}

func (f *setupFixture) keys(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(f.secrets)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func (f *setupFixture) configured() bool {
	_, err := os.Lstat(filepath.Join(f.dir, filepath.FromSlash(workspaceConfig)))
	return err == nil
}

// Setup opens the workspace, publishes a configuration that opens it
// again, and keeps the key outside it, owner-only.
func TestSetupWorkspace(t *testing.T) {
	f := newSetupFixture(t)
	ws, err := f.setup(setupInput("reader", "other"))
	if err != nil {
		t.Fatal(err)
	}
	if a := ws.Agents(); len(a) != 2 || a[1].DisplayName != "Reader Agent" || a[1].Name != "reader" {
		t.Fatalf("agents = %+v", a)
	}
	if _, err = f.setup(setupInput("reader")); !errors.Is(err, ErrConfigured) {
		t.Fatalf("a second setup = %v", err)
	}
	if err = ws.Close(); err != nil {
		t.Fatal(err)
	}
	keys := f.keys(t)
	if len(keys) != 1 {
		t.Fatalf("secrets files = %v", keys)
	}
	for _, p := range []string{f.secrets, filepath.Join(f.secrets, keys[0])} {
		fi, serr := os.Stat(p)
		if serr != nil {
			t.Fatal(serr)
		}
		if fi.Mode().Perm()&0o077 != 0 {
			t.Fatalf("%s: %v", p, fi.Mode())
		}
	}
	openWS(t, f.p, f.dir)
	err = filepath.WalkDir(f.dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, rerr := os.ReadFile(p)
		if bytes.Contains(data, []byte(testKey)) {
			t.Errorf("%s holds the key", p)
		}
		if isTempName(d.Name()) {
			t.Errorf("%s was left", p)
		}
		return rerr
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(f.logs.String(), testKey) {
		t.Fatal("the key was logged")
	}
}

// A setup that fails before its configuration is published leaves neither
// it nor the key, and the next succeeds, with the same agents or others;
// one that fails after keeps both.
func TestSetupFailures(t *testing.T) {
	for _, point := range []string{setupSecret, setupOpened} {
		f := newSetupFixture(t)
		f.p.setupAt = func(p string) error {
			if p == point {
				return errors.New("injected")
			}
			return nil
		}
		_, err := f.setup(setupInput("reader", "other"))
		if err == nil || strings.Contains(err.Error(), testKey) {
			t.Fatalf("%s: %v", point, err)
		}
		if f.configured() || len(f.keys(t)) != 0 {
			t.Fatalf("%s: configured %v, secrets %v", point, f.configured(), f.keys(t))
		}
		f.p.setupAt = nil
		ws, err := f.setup(setupInput("reader"))
		if err != nil {
			t.Fatalf("%s: the next setup: %v", point, err)
		}
		_ = ws.Close()
	}
	f := newSetupFixture(t)
	f.p.setupAt = func(p string) error {
		if p == setupLinked {
			return errors.New("injected")
		}
		return nil
	}
	if _, err := f.setup(setupInput("reader")); err == nil || !strings.Contains(err.Error(), "restart") {
		t.Fatalf("after the link: %v", err)
	}
	if !f.configured() || len(f.keys(t)) != 1 {
		t.Fatalf("after the link: configured %v, secrets %v", f.configured(), f.keys(t))
	}
	openWS(t, f.p, f.dir) // the store was released
}

// Of setups racing for one workspace, one configures it and its secrets
// file is the only one left.
func TestSetupRace(t *testing.T) {
	f := newSetupFixture(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var won []*Workspace
	for range 4 {
		wg.Go(func() {
			ws, err := SetupWorkspace(context.Background(), f.p, f.dir, setupInput("reader"), &syncDiscard{})
			if err == nil {
				mu.Lock()
				won = append(won, ws)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(won) != 1 || len(f.keys(t)) != 1 {
		t.Fatalf("%d winners, secrets %v", len(won), f.keys(t))
	}
	_ = won[0].Close()
	openWS(t, f.p, f.dir)
}

type syncDiscard struct{}

func (*syncDiscard) Write(b []byte) (int, error) { return len(b), nil }

// A setup that loses to one already finished and closed binds nothing:
// the name it wanted stays free.
func TestSetupLoserReservesNothing(t *testing.T) {
	f := newSetupFixture(t)
	slow := f.p
	slow.setupAt = func(p string) error {
		if p == setupSecret { // past its first check, before its open
			ws, err := f.setup(setupInput("reader"))
			if err != nil {
				return err
			}
			return ws.Close()
		}
		return nil
	}
	if _, err := SetupWorkspace(context.Background(), slow, f.dir, setupInput("other"), &f.logs); !errors.Is(err, ErrConfigured) {
		t.Fatalf("the loser: %v", err)
	}
	if len(f.keys(t)) != 1 {
		t.Fatalf("secrets files = %v", f.keys(t))
	}
	ws := openWS(t, f.p, f.dir)
	b, _, _, err := loadBindings(context.Background(), ws.h.st)
	if err != nil || len(b.Agents) != 1 || b.Agents["reader"].AgentType != "reader" {
		t.Fatalf("bindings = %+v, %v", b, err)
	}
}

// The key is refused a place before it is written: a secrets folder that
// is a link, a file or open to others, or inside the workspace.
func TestSetupSecretsFolder(t *testing.T) {
	for name, prepare := range map[string]func(t *testing.T, f *setupFixture){
		"link": func(t *testing.T, f *setupFixture) {
			if err := os.Symlink(t.TempDir(), f.secrets); err != nil {
				t.Fatal(err)
			}
		},
		"file": func(t *testing.T, f *setupFixture) { writeFile(t, f.secrets, "x") },
		"open to others": func(t *testing.T, f *setupFixture) {
			if err := os.Mkdir(f.secrets, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(f.secrets, 0o750); err != nil { //nolint:gosec // G302: the test's point
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSetupFixture(t)
			if err := os.MkdirAll(filepath.Dir(f.secrets), 0o700); err != nil {
				t.Fatal(err)
			}
			prepare(t, f)
			if _, err := f.setup(setupInput("reader")); err == nil || f.configured() {
				t.Fatalf("setup = %v, configured %v", err, f.configured())
			}
		})
	}
	f := newSetupFixture(t)
	f.p.configDir = func() (string, error) { return f.dir, nil }
	if _, err := f.setup(setupInput("reader")); err == nil || !strings.Contains(err.Error(), "inside the workspace") {
		t.Fatalf("a key inside the workspace: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(f.dir, secretsFolder)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a secrets folder was made in the workspace: %v", err)
	}
}

// Input is checked before anything is written, and no problem quotes the
// key.
func TestSetupInput(t *testing.T) {
	for name, change := range map[string]func(in *SetupInput){
		"no provider":      func(in *SetupInput) { in.Provider = "" },
		"unknown provider": func(in *SetupInput) { in.Provider = "nobody" },
		"no model":         func(in *SetupInput) { in.Model = "" },
		"model with space": func(in *SetupInput) { in.Model = "a model" },
		"model not UTF-8":  func(in *SetupInput) { in.Model = "a\xff" },
		"model too long":   func(in *SetupInput) { in.Model = strings.Repeat("m", maxSetupModel+1) },
		"no key":           func(in *SetupInput) { in.Key = "" },
		"key with newline": func(in *SetupInput) { in.Key = testKey + "\n" },
		"key not ASCII":    func(in *SetupInput) { in.Key = testKey + "é" },
		"key too long":     func(in *SetupInput) { in.Key = strings.Repeat("k", maxSetupKey+1) },
		"key as model":     func(in *SetupInput) { in.Model = in.Key },
		"key in model":     func(in *SetupInput) { in.Model = "m-" + in.Key },
		"no agents":        func(in *SetupInput) { in.Agents = nil },
		"unknown agent":    func(in *SetupInput) { in.Agents = []string{"reader", "nobody"} },
		"repeated agent":   func(in *SetupInput) { in.Agents = []string{"reader", "reader"} },
		"a handler":        func(in *SetupInput) { in.Agents = []string{handlerType().TypeName()} },
	} {
		f := newSetupFixture(t)
		in := setupInput("reader")
		change(&in)
		_, err := f.setup(in)
		if err == nil || strings.Contains(err.Error(), testKey) {
			t.Errorf("%s: %v", name, err)
		}
		if entries, _ := os.ReadDir(f.dir); len(entries) != 0 || len(f.keys(t)) != 0 {
			t.Errorf("%s: something was written", name)
		}
	}
}

// Agents are named for their types alone, validly and apart; a title two
// agents share is told apart; a provider the program supplies needs no
// key; and a bundle's new title does not stop a workspace opening.
func TestSetupNames(t *testing.T) {
	for typ, want := range map[string]string{
		"reader": "reader", "Doc_Reader": "doc-reader-", "9lives": "a-9lives-", "-x": "a--x-", strings.Repeat("long", 12): "longlong",
	} {
		got := setupAgentName(typ)
		if checkAgentName(got) != nil || !strings.HasPrefix(got, want) {
			t.Errorf("setupAgentName(%q) = %q", typ, got)
		}
	}
	if setupAgentName("Doc_Reader") == setupAgentName("doc_reader") {
		t.Error("two types made alike share a name")
	}
	f := newSetupFixture(t)
	w := newWSAgent()
	f.p.Bundles = []bundle.Bundle{{Name: "one", Version: "1", Agents: []bundle.Agent{
		{Type: w.typ("first"), Title: "Agent", Config: json.RawMessage(`{}`)},
		{Type: w.typ("second"), Title: "agent", Config: json.RawMessage(`{}`)},
	}, Handlers: []agent.Definition{handlerType()}}}
	f.p.Providers = map[llms.ProviderID]Provider{"fake": fakeProvider(new(string))}
	o, err := f.p.Setup()
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(o.Providers, func(p SetupProvider) bool { return p.ID == "fake" && !p.NeedsKey }); i < 0 {
		t.Fatalf("providers = %+v", o.Providers)
	}
	ws, err := f.setup(SetupInput{Provider: "fake", Model: "m", Agents: []string{"first", "second"}})
	if err != nil {
		t.Fatal(err)
	}
	if a := ws.Agents(); a[0].DisplayName != "Agent" || a[1].DisplayName != "agent (second)" {
		t.Fatalf("agents = %+v", a)
	}
	_ = ws.Close()
	if len(f.keys(t)) != 0 {
		t.Fatal("a secrets file without a key")
	}
	f.p.Bundles[0].Agents[0].Title = "A new title"
	ws = openWS(t, f.p, f.dir)
	if got := ws.Agents()[0].DisplayName; got != "Agent" {
		t.Fatalf("display name = %q", got)
	}
}

// A provider's own message, which may quote the key in any form, reaches
// neither the error nor the log, at setup or at a later open.
func TestProviderMessageIsWithheld(t *testing.T) {
	f := newSetupFixture(t)
	key := `sk-"quoted"\\key`
	refuse, panics := false, false
	f.p.Providers = map[llms.ProviderID]Provider{"fake": func(_ ModelRoute, s agent.Secret) (llms.ChatClient, error) {
		if panics {
			panic("bad key " + s.Reveal())
		}
		if refuse {
			return nil, fmt.Errorf("bad key %q", s.Reveal())
		}
		return fakeProvider(new(string))(ModelRoute{}, s)
	}}
	in := SetupInput{Provider: "fake", Model: "m", Key: key, Agents: []string{"reader"}}
	safe := func(err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), `"fake" would not start`) || strings.Contains(err.Error()+f.logs.String(), "quoted") {
			t.Fatalf("error %v, logs %s", err, &f.logs)
		}
	}
	refuse = true
	_, err := f.setup(in)
	safe(err)
	panics = true
	_, err = f.setup(in)
	safe(err)
	if left := f.keys(t); len(left) != 0 {
		t.Fatalf("secrets files left: %v", left)
	}
	refuse, panics = false, false
	ws, err := f.setup(in)
	if err != nil {
		t.Fatal(err)
	}
	_ = ws.Close()
	refuse = true
	_, err = OpenWorkspace(context.Background(), f.p, f.dir, &f.logs)
	safe(err)
}

// Setup's folders are valid and apart, as the configuration and the volume
// judge them, whatever titles the bundles gave, and the scratch folder
// they are tried in goes.
func TestSetupFolders(t *testing.T) {
	long := strings.Repeat("t", bundle.MaxFolderNameBytes)
	dir := t.TempDir()
	w, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	rows := []struct{ title, name, want string }{
		{"Reader (three)", "one", "Reader (three)"},
		{"Reader", "two", "Reader"},
		{"Reader", "three", "three"},
		{long, "four", long},
		{strings.ToUpper(long), "five", "five"},
		{"", "six", "six"},
		{"Six", "seven", "Six (seven)"},
		{"eight", "x", "eight"},
		{"", "eight", "eight (2)"},
		{"Caf\u00e9", "c1", "Caf\u00e9"},
	}
	agents := make([]SetupAgent, 0, len(rows))
	titles := map[string]string{}
	for _, r := range rows {
		agents = append(agents, SetupAgent{Type: "type-" + r.name, Name: r.name})
		titles["type-"+r.name] = r.title
	}
	got, err := setupFolders(w, agents, titles, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if got[r.name] != r.want {
			t.Errorf("%s titled %q: folder %q, want %q", r.name, r.title, got[r.name], r.want)
		}
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// What the volume calls taken is taken: a folder already in the scratch
// folder stands in for another spelling of it, the control folder's
// included.
func TestSetupFoldersAskTheVolume(t *testing.T) {
	w, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	for _, d := range []string{"scratch", "scratch/An alias"} {
		if err := w.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := tryFolder(w, "scratch", "An alias", nil); !errors.Is(err, os.ErrExist) {
		t.Fatalf("tryFolder = %v", err)
	}
	if err := tryFolder(w, "scratch", "Another", nil); err != nil {
		t.Fatal(err)
	}
}

// A secrets file the attempt did not create is not its own to remove.
func TestWriteSecretNeverTakesAFile(t *testing.T) {
	unixOnly(t, "the app host")
	file := filepath.Join(t.TempDir(), "workspace.json")
	writeFile(t, file, "another's")
	if created, err := writeSecret(file, testKey); created || err == nil {
		t.Fatalf("writeSecret = %v, %v", created, err)
	}
	if !fileIs(file, "another's")() {
		t.Fatal("the file was changed")
	}
}

// A configuration the next start would refuse to read is not published.
func TestSetupConfigurationSize(t *testing.T) {
	f := newSetupFixture(t)
	in := setupInput("x")
	agents := []SetupAgent{{Type: strings.Repeat("t", maxConfigBytes), Name: "x", Title: "x"}}
	if _, _, err := in.config(agents, nil, f.secrets); err == nil || !strings.Contains(err.Error(), "over") {
		t.Fatalf("config = %v", err)
	}
}

// An agent's folder is never the host's own, however its name reaches it,
// and nothing is made there.
func TestAgentFolderIsNotTheHosts(t *testing.T) {
	dir := t.TempDir()
	w, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	if err := w.Mkdir(workspaceHidden, 0o700); err != nil {
		t.Fatal(err)
	}
	// The name itself stands in for one a volume takes for it.
	if _, err := prepareFolders(w, workspaceHidden); err == nil || !strings.Contains(err.Error(), "the host's own") {
		t.Fatalf("prepareFolders = %v", err)
	}
	if left, _ := os.ReadDir(filepath.Join(dir, workspaceHidden)); len(left) != 0 {
		t.Fatalf("made %v", left)
	}
}

// A workspace provided with its folders, its own folder not writable, is
// set up with those it has, under whichever of an agent's names.
func TestSetupInAProvidedWorkspace(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes any folder")
	}
	for _, folder := range []string{"Reader Agent", "Reader Agent (reader)", "reader"} {
		f := newSetupFixture(t)
		for _, d := range []string{workspaceHidden, folder + "/Inbox", folder + "/Outputs"} {
			if err := os.MkdirAll(filepath.Join(f.dir, filepath.FromSlash(d)), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(f.dir, 0o500); err != nil { //nolint:gosec // G302: a directory
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(f.dir, 0o700) }) //nolint:gosec // G302: a directory
		if _, err := f.setup(setupInput("other")); err == nil {
			t.Fatal("an agent without a folder was set up")
		}
		ws, err := f.setup(setupInput("reader"))
		if err != nil {
			t.Fatal(err)
		}
		if got := ws.Agents()[0].DisplayName; got != folder {
			t.Fatalf("folder = %q, want %q", got, folder)
		}
		_ = ws.Close()
		openWS(t, f.p, f.dir)
	}
}

// An agent is chosen by its name in the configuration, whatever its type
// is called.
func TestSetupChoosesByName(t *testing.T) {
	f := newSetupFixture(t)
	f.p.Bundles[0].Agents[0].Type = newWSAgent().typ("two\nlines")
	o, err := f.p.Setup()
	if err != nil {
		t.Fatal(err)
	}
	ws, err := f.setup(setupInput(o.Agents[0].Name))
	if err != nil {
		t.Fatal(err)
	}
	if a := ws.Agents(); len(a) != 1 || a[0].AgentType != "two\nlines" {
		t.Fatalf("agents = %+v", a)
	}
	_ = ws.Close()
}

// A title whose place in the workspace is not usable is passed over, and
// what is there is left alone.
func TestSetupPassesOverUnusableFolders(t *testing.T) {
	for _, at := range []string{"Reader Agent", "Reader Agent/Inbox", "Reader Agent/Outputs"} {
		f := newSetupFixture(t)
		file := filepath.Join(f.dir, filepath.FromSlash(at))
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, file, "notes")
		ws, err := f.setup(setupInput("reader"))
		if err != nil {
			t.Fatal(err)
		}
		if got := ws.Agents()[0].DisplayName; got != "Reader Agent (reader)" {
			t.Fatalf("%s: folder = %q", at, got)
		}
		_ = ws.Close()
		if !fileIs(file, "notes")() {
			t.Fatalf("%s was changed", at)
		}
	}
}

// A setup after one interrupted before it published keeps the folder the
// store binds, though a better name has come free since, and no other
// agent takes that folder, even if it is gone.
func TestSetupKeepsTheBoundFolder(t *testing.T) {
	for _, gone := range []bool{false, true} {
		f := newSetupFixture(t)
		inTheWay := filepath.Join(f.dir, "Reader Agent")
		writeFile(t, inTheWay, "notes")
		stopped := f.p
		stopped.setupAt = func(p string) error {
			if p == setupOpened {
				return errors.New("stopped")
			}
			return nil
		}
		if _, err := SetupWorkspace(context.Background(), stopped, f.dir, setupInput("reader"), &f.logs); err == nil {
			t.Fatal("the interrupted setup finished")
		}
		if err := os.Remove(inTheWay); err != nil {
			t.Fatal(err)
		}
		const bound = "Reader Agent (reader)"
		if gone {
			if err := os.RemoveAll(filepath.Join(f.dir, bound)); err != nil {
				t.Fatal(err)
			}
		}
		for i := range f.p.Bundles[0].Agents {
			if a := &f.p.Bundles[0].Agents[i]; a.Type.TypeName() == "other" {
				a.Title = bound
			}
		}
		ws, err := f.setup(setupInput("reader", "other"))
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range ws.Agents() {
			if (a.DisplayName == bound) != (a.Name == "reader") {
				t.Errorf("gone %v: %s has folder %q", gone, a.Name, a.DisplayName)
			}
		}
		_ = ws.Close()
		openWS(t, f.p, f.dir)
	}
}
