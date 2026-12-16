package bundle_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/bundle"
)

type data struct{}

func typ(name string) *agent.Type[data] {
	return &agent.Type[data]{
		Name:     name,
		Version:  "1",
		Triggers: []string{agent.TriggerFolder},
		Initial:  "go",
		States: []agent.State[data]{
			{Name: "go", Next: []string{"done"}, Code: func(context.Context, *agent.Env, data) (agent.Transition[data], error) {
				return agent.Goto("done", data{}), nil
			}},
			{Name: "done", End: agent.EndChanged},
		},
	}
}

func good() bundle.Bundle {
	return bundle.Bundle{Name: "intake", Version: "v1.2.3", Agents: []bundle.Agent{{Type: typ("a")}}}
}

// Title and configuration are optional: a bundle with neither registers.
func TestRegisterMinimal(t *testing.T) {
	reg := agent.NewRegistry()
	if err := bundle.Register(reg, good()); err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.Manifest("a"); !ok {
		t.Fatal("type not registered")
	}
}

// Register registers every agent and handler type of every bundle.
func TestRegisterAll(t *testing.T) {
	reg := agent.NewRegistry()
	b1 := good()
	b1.Agents = append(b1.Agents, bundle.Agent{Type: typ("b"), Title: "Agent B", Config: json.RawMessage(`{}`)})
	b1.Handlers = []agent.Definition{typ("h")}
	b2 := bundle.Bundle{Name: "other", Version: "1", Agents: []bundle.Agent{{Type: typ("c")}}}
	if err := bundle.Register(reg, b1, b2); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a", "b", "h", "c"} {
		if _, ok := reg.Manifest(n); !ok {
			t.Fatalf("%s not registered", n)
		}
	}
}

func TestCheck(t *testing.T) {
	var nilType *agent.Type[data]
	for name, tc := range map[string]struct {
		edit func(*bundle.Bundle)
		want string
	}{
		"empty name":      {func(b *bundle.Bundle) { b.Name = "" }, "empty"},
		"33-byte name":    {func(b *bundle.Bundle) { b.Name = "a" + strings.Repeat("b", 32) }, "longer than 32"},
		"uppercase":       {func(b *bundle.Bundle) { b.Name = "Intake" }, "lowercase letter"},
		"leading digit":   {func(b *bundle.Bundle) { b.Name = "1intake" }, "lowercase letter"},
		"underscore":      {func(b *bundle.Bundle) { b.Name = "in_take" }, "not [a-z0-9-]"},
		"empty version":   {func(b *bundle.Bundle) { b.Version = "" }, "version is empty"},
		"no agents":       {func(b *bundle.Bundle) { b.Agents = nil }, "no agents"},
		"nil type":        {func(b *bundle.Bundle) { b.Agents[0].Type = nil }, "nil agent type"},
		"typed nil type":  {func(b *bundle.Bundle) { b.Agents[0].Type = nilType }, "nil agent type"},
		"nil handler":     {func(b *bundle.Bundle) { b.Handlers = []agent.Definition{nil} }, "handlers[0]: nil agent type"},
		"agent twice":     {func(b *bundle.Bundle) { b.Agents = append(b.Agents, bundle.Agent{Type: typ("a")}) }, `"a" is listed twice`},
		"agent, handler":  {func(b *bundle.Bundle) { b.Handlers = []agent.Definition{typ("a")} }, `"a" is listed twice`},
		"config not JSON": {func(b *bundle.Bundle) { b.Agents[0].Config = json.RawMessage(`{`) }, "config is not JSON"},
		"bad title":       {func(b *bundle.Bundle) { b.Agents[0].Title = "a/b" }, "title"},
	} {
		t.Run(name, func(t *testing.T) {
			b := good()
			tc.edit(&b)
			err := b.Check()
			if !errors.Is(err, bundle.ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Check = %v; want ErrInvalid with %q", err, tc.want)
			}
			if err := bundle.Register(agent.NewRegistry(), b); !errors.Is(err, bundle.ErrInvalid) {
				t.Fatalf("Register = %v", err)
			}
		})
	}
}

// Check reports every problem at once.
func TestCheckJoinsProblems(t *testing.T) {
	b := bundle.Bundle{Name: "X"}
	err := b.Check()
	for _, want := range []string{"lowercase letter", "version is empty", "no agents"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Check = %v; want %q", err, want)
		}
	}
}

// Two bundles may not share a bundle name or a type name, and a refused
// set registers nothing.
func TestRegisterAcrossBundles(t *testing.T) {
	for name, b2 := range map[string]bundle.Bundle{
		"bundle name": {Name: "intake", Version: "1", Agents: []bundle.Agent{{Type: typ("z")}}},
		"type name":   {Name: "other", Version: "1", Agents: []bundle.Agent{{Type: typ("a")}}},
		"handler":     {Name: "other", Version: "1", Agents: []bundle.Agent{{Type: typ("z")}}, Handlers: []agent.Definition{typ("a")}},
	} {
		t.Run(name, func(t *testing.T) {
			reg := agent.NewRegistry()
			if err := bundle.Register(reg, good(), b2); !errors.Is(err, bundle.ErrInvalid) {
				t.Fatalf("Register = %v", err)
			}
			if _, ok := reg.Manifest("a"); ok {
				t.Fatal("a refused set registered a type")
			}
		})
	}
}

func TestValidFolderName(t *testing.T) {
	for _, ok := range []string{"Addepar Intake", "a", "Résumés", strings.Repeat("x", 100), "a.b", "x (1)"} {
		if err := bundle.ValidFolderName(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	bad := map[string]string{
		"":                       "empty",
		strings.Repeat("x", 101): "longer",
		"\xff":                   "not UTF-8",
		".hidden":                "starts",
		" lead":                  "starts",
		"trail.":                 "ends",
		"trail ":                 "ends",
		"a\tb":                   "control",
		"a\u0085b":               "control",
		"a\x7fb":                 "control",
	}
	for _, c := range `/\:*?"<>|` {
		bad["a"+string(c)+"b"] = "holds"
	}
	for name, want := range bad {
		if err := bundle.ValidFolderName(name); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v; want %q", name, err, want)
		}
	}
}
