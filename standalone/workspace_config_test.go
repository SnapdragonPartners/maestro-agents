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

func parseWS(t *testing.T, cfg map[string]any) (*WorkspaceConfig, error) {
	t.Helper()
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return ParseWorkspaceConfig(data)
}

// Decoding is strict, and the reserved environment key is refused with a
// message naming #56 (ADR 0032, item 6).
func TestParseWorkspaceConfig(t *testing.T) {
	for name, tc := range map[string]struct{ data, want string }{
		"repeated agent": {`{"agents":{"a":{"agent_type":"reader"},"a":{"agent_type":"reader"}}}`, `"a" is repeated`},
		"unknown key":    {`{"agents":{"a":{"agent_type":"reader","colour":"red"}}}`, "colour"},
		"store":          {`{"store":{"kind":"file","dir":"x"},"agents":{}}`, "store"},
		"trigger dir":    {`{"agents":{"a":{"agent_type":"reader","trigger":{"kind":"folder","dir":"/x"}}}}`, "dir"},
		"environment":    {`{"agents":{"a":{"agent_type":"reader","environment":{}}}}`, "agents.a.environment is reserved for execution environments (#56)"},
		"repeated deep":  {`{"agents":{"a":{"agent_type":"reader","config":{"x":1,"x":2}}}}`, `"x" is repeated`},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseWorkspaceConfig([]byte(tc.data)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse = %v; want %q", err, tc.want)
			}
		})
	}
}

// Validation names every problem by its path, all at once (ADR 0032,
// items 5 to 7).
func TestWorkspaceConfigValidate(t *testing.T) {
	p := wsProgram(newWSAgent())
	agentWith := func(edit func(map[string]any)) map[string]any {
		a := folder("reader")
		edit(a)
		return a
	}
	for name, tc := range map[string]struct {
		cfg  map[string]any
		want []string
	}{
		"no agents":        {map[string]any{"agents": map[string]any{}}, []string{"agents: no agent is configured"}},
		"bad name":         {wsConfig(map[string]any{"Intake": folder("reader")}), []string{"agents.Intake.name"}},
		"long name":        {wsConfig(map[string]any{strings.Repeat("a", 33): folder("reader")}), []string{"longer than 32"}},
		"name with dot":    {wsConfig(map[string]any{"a.b": folder("reader")}), []string{"[a-z0-9-]"}},
		"no type":          {wsConfig(map[string]any{"a": agentWith(func(a map[string]any) { delete(a, "agent_type") })}), []string{"agents.a.agent_type is required"}},
		"unknown type":     {wsConfig(map[string]any{"a": folder("nope")}), []string{`agents.a.agent_type "nope" is not an agent type of any linked bundle`}},
		"handler as agent": {wsConfig(map[string]any{"a": folder("handle")}), []string{`agents.a.agent_type "handle" is a handler`}},
		"host namespace":   {wsConfig(map[string]any{"a": agentWith(func(a map[string]any) { a["namespace"] = "maestro-agents.x" })}), []string{"starts the host's own namespaces"}},
		"shared namespace": {wsConfig(map[string]any{"a": folder("reader"), "b": agentWith(func(a map[string]any) { a["namespace"] = "a" })}), []string{`agents.b.namespace "a" is agent "a"'s too`}},
		"folder clash": {wsConfig(map[string]any{
			"a": agentWith(func(a map[string]any) { a["display_name"] = "Same" }),
			"b": agentWith(func(a map[string]any) { a["display_name"] = "same" }),
		}), []string{`agents.b.display_name "same" is agent "a"'s folder`}},
		"bad folder":    {wsConfig(map[string]any{"a": agentWith(func(a map[string]any) { a["display_name"] = "a/b" })}), []string{`agents.a.display_name "a/b"`}},
		"no trigger":    {wsConfig(map[string]any{"a": map[string]any{"agent_type": "reader"}}), []string{"agents.a.trigger.kind is required"}},
		"one_shot":      {wsConfig(map[string]any{"a": agentWith(func(a map[string]any) { a["trigger"] = map[string]any{"kind": "one_shot"} })}), []string{`trigger.kind "one_shot" is not folder`}},
		"bad pattern":   {wsConfig(map[string]any{"a": agentWith(func(a map[string]any) { a["trigger"] = map[string]any{"kind": "folder", "pattern": "x/*"} })}), []string{"names a path"}},
		"fast poll":     {wsConfig(map[string]any{"a": agentWith(func(a map[string]any) { a["trigger"] = map[string]any{"kind": "folder", "poll_interval": "1ms"} })}), []string{"poll_interval"}},
		"bad config":    {wsConfig(map[string]any{"a": agentWith(func(a map[string]any) { a["config"] = map[string]any{"greeting": 1} })}), []string{"agents.a.config:"}},
		"bad budgets":   {wsConfig(map[string]any{"a": agentWith(func(a map[string]any) { a["budgets"] = map[string]any{"turns": -1} })}), []string{"agents.a.budgets.turns"}},
		"jsonl":         {map[string]any{"telemetry": map[string]any{"sink": "jsonl", "path": "/x"}, "agents": map[string]any{"a": folder("reader")}}, []string{`telemetry.sink "jsonl" is not none or store`}},
		"relative cred": {map[string]any{"credentials": map[string]any{"file": "secrets.json"}, "agents": map[string]any{"a": folder("reader")}}, []string{"credentials.file \"secrets.json\" must be an absolute path"}},
		"negatives": {map[string]any{"concurrency": -1, "max_input_bytes": -1, "agents": map[string]any{"a": folder("reader")}},
			[]string{"concurrency -1 is negative", "max_input_bytes -1 is negative"}},
		"every problem at once": {wsConfig(map[string]any{"a": folder("nope"), "B": folder("reader")}), []string{"agents.a.agent_type", "agents.B.name"}},
	} {
		t.Run(name, func(t *testing.T) {
			c, err := parseWS(t, tc.cfg)
			if err != nil {
				t.Fatal(err)
			}
			err = c.Validate(&p)
			for _, want := range tc.want {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("Validate = %v; want %q", err, want)
				}
			}
		})
	}
	c, err := parseWS(t, wsConfig(map[string]any{"a": folder("reader")}))
	if err != nil || c.Validate(&p) != nil {
		t.Fatalf("a valid configuration: %v, %v", err, c.Validate(&p))
	}
}

// A bundle default configuration that fails its type's schema is
// reported against the agent's config.
func TestWorkspaceBundleDefaultConfigChecked(t *testing.T) {
	p := wsProgram(newWSAgent())
	p.Bundles[1].Agents[0].Config = json.RawMessage(`{"greeting":7}`)
	c, err := parseWS(t, wsConfig(map[string]any{"n": folder("other")}))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(&p); err == nil || !strings.Contains(err.Error(), "agents.n.config:") {
		t.Fatalf("Validate = %v", err)
	}
}

// credentials.file inside the workspace is refused, directly or through a
// symbolic link; outside it is accepted.
func TestCredentialsOutsideWorkspace(t *testing.T) {
	unixOnly(t, "symbolic links")
	ws := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(outside, "into-ws")
	if err := os.Symlink(ws, link); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		file string
		ok   bool
	}{
		"inside":         {filepath.Join(ws, "secrets.json"), false},
		"nested inside":  {filepath.Join(ws, "a", "b.json"), false},
		"through a link": {filepath.Join(link, "secrets.json"), false},
		"outside":        {filepath.Join(outside, "secrets.json"), true},
		"sibling prefix": {ws + "-other/secrets.json", true},
	} {
		t.Run(name, func(t *testing.T) {
			err := credentialsOutside(tc.file, ws)
			if (err == nil) != tc.ok {
				t.Fatalf("credentialsOutside(%s) = %v", tc.file, err)
			}
		})
	}
	// And at open: the workspace refuses to open with one inside.
	writeWSConfig(t, ws, map[string]any{"credentials": map[string]any{"file": filepath.Join(ws, "s.json")}, "agents": map[string]any{"a": folder("reader")}})
	if _, err := OpenWorkspace(context.Background(), wsProgram(newWSAgent()), ws, io.Discard); err == nil || !strings.Contains(err.Error(), "inside the workspace") {
		t.Fatalf("OpenWorkspace = %v", err)
	}
}

// OpenWorkspaceConfig opens from a parsed configuration whatever the
// file holds; OpenWorkspace with a malformed file reports it.
func TestOpenWorkspaceConfig(t *testing.T) {
	dir := t.TempDir()
	c, err := parseWS(t, wsConfig(map[string]any{"a": folder("reader")}))
	if err != nil {
		t.Fatal(err)
	}
	ws, err := OpenWorkspaceConfig(context.Background(), wsProgram(newWSAgent()), dir, c, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".maestro-agents", "config.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenWorkspaceConfig wrote a configuration: %v", err)
	}
	// The store's lock is held until Close.
	if _, err := OpenWorkspaceConfig(context.Background(), wsProgram(newWSAgent()), dir, c, io.Discard); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("a second open = %v", err)
	}
	_ = ws.Close()
	writeFile(t, filepath.Join(dir, ".maestro-agents", "config.json"), `{"agents":`)
	if _, err := OpenWorkspace(context.Background(), wsProgram(newWSAgent()), dir, io.Discard); err == nil || !strings.Contains(err.Error(), "config.json") {
		t.Fatalf("a malformed file = %v", err)
	}
}
