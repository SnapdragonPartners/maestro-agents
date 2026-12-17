package standalone

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/SnapdragonPartners/maestro-llms/llms"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/bundle"
	"github.com/SnapdragonPartners/maestro-agents/internal/storecore"
)

// AppProgram is a launcher's executable for the app host (ADR 0032, item
// 4): the bundles it links, and optional extra model providers, policy and
// redactor, as Program has them.
type AppProgram struct {
	// Providers adds or replaces model providers, as Program.Providers.
	Providers map[llms.ProviderID]Provider
	// Policy is the policy hook every tool call passes; nil allows every
	// call.
	Policy agent.Policy
	// Redactor edits each telemetry event before it leaves; nil clears
	// each event's Detail.
	Redactor agent.Redactor
	// getenv reads the environment; nil is os.Getenv. Tests set it.
	getenv func(string) string
	// configDir is the user's configuration folder; nil is
	// os.UserConfigDir. Tests set it.
	configDir func() (string, error)
	// setupAt, set by tests, fails a setup at a point.
	setupAt func(point string) error
	// Name and Version name the executable, for logs.
	Name    string
	Version string
	// goos overrides runtime.GOOS in tests.
	goos string
	// Bundles are the agent modules the executable links.
	Bundles []bundle.Bundle
	// heartbeat overrides heartbeatInterval in tests.
	heartbeat time.Duration
}

// hostNamespacePrefix starts the host's own namespaces, which no agent's
// may (ADR 0032, items 6 and 8).
const hostNamespacePrefix = "maestro-agents."

// MaxAgentNameBytes is the longest agent name.
const MaxAgentNameBytes = 32

// SharedConfig is the settings every agent of a workspace shares (ADR
// 0032, item 5): ADR 0017's, with the same types and checks, except the
// store, which is always the file store at .maestro-agents/store, and
// telemetry, whose sink is none or store.
type SharedConfig struct {
	Model *ModelConfig `json:"model,omitempty"`
	Log   LogConfig    `json:"log,omitzero"`
	// Credentials declares the credentials the host provides; a secrets
	// file must be named by an absolute path outside the workspace.
	Credentials CredentialsConfig `json:"credentials,omitzero"`
	// Principal is whose authority runs act under; empty is the host's
	// own.
	Principal string          `json:"principal,omitempty"`
	Telemetry TelemetryConfig `json:"telemetry,omitzero"`
	// Concurrency caps the activations of every agent together; zero is
	// one.
	Concurrency int `json:"concurrency,omitempty"`
	// MaxInputBytes bounds an input file; zero is DefaultMaxInputBytes.
	MaxInputBytes int64 `json:"max_input_bytes,omitempty"`
}

// WorkspaceConfig is a workspace's configuration,
// <workspace>/.maestro-agents/config.json (ADR 0032, items 5 and 6).
type WorkspaceConfig struct {
	// Agents are the configured agents, keyed by name.
	Agents map[string]AgentConfig `json:"agents"`
	SharedConfig
}

// AgentConfig is one agent's entry (ADR 0032, item 6).
type AgentConfig struct {
	// AgentType names an agent type some bundle lists in Agents.
	AgentType string `json:"agent_type"`
	// DisplayName is the agent's folder name; empty is the bundle's
	// Agent.Title, else the agent's name.
	DisplayName string `json:"display_name,omitempty"`
	// Namespace is the agent's object-store namespace; empty is the
	// agent's name.
	Namespace string `json:"namespace,omitempty"`
	// Config is the instance configuration; absent is the bundle's
	// Agent.Config, else JSON null.
	Config json.RawMessage `json:"config,omitempty"`
	// Environment is reserved for execution environments (#56): any value
	// is refused, so no configuration written today means something else
	// when it gets a meaning.
	Environment json.RawMessage `json:"environment,omitempty"`
	Trigger     AgentTrigger    `json:"trigger"`
	Budgets     BudgetsConfig   `json:"budgets,omitzero"`
}

// AgentTrigger is an agent's trigger: a folder watch of its inbox, whose
// folder the layout fixes (ADR 0032, items 7 and 9).
type AgentTrigger struct {
	// Kind is agent.TriggerFolder, the only kind.
	Kind string `json:"kind"`
	// Pattern selects the inbox's files by name; empty is DefaultPattern.
	Pattern string `json:"pattern,omitempty"`
	// PollInterval is how often the inbox is scanned; zero is
	// DefaultPollInterval.
	PollInterval Duration `json:"poll_interval,omitempty"`
}

// ParseWorkspaceConfig strictly decodes a workspace configuration (exact
// keys, no repeats anywhere, ADR 0017 item 5) and refuses the reserved
// environment key. It does not validate the result: Validate does. It
// resolves no path: the bytes do not know their workspace.
func ParseWorkspaceConfig(data []byte) (*WorkspaceConfig, error) {
	var c WorkspaceConfig
	if err := decodeStrict(data, &c); err != nil {
		return nil, fmt.Errorf("workspace config: %w", err)
	}
	var errs []error
	for _, name := range sortedKeys(c.Agents) {
		if c.Agents[name].Environment != nil {
			errs = append(errs, fmt.Errorf("agents.%s.environment is reserved for execution environments (#56)", name))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("workspace config: %w", err)
	}
	return &c, nil
}

// resolvedAgent is one agent's entry with its defaults applied.
type resolvedAgent struct {
	name, agentType, namespace, displayName, bundle string
	config                                          json.RawMessage
	trigger                                         TriggerConfig
	budgets                                         BudgetsConfig
}

// resolved is a validated workspace configuration: the program the core
// runs (the bundles' registry, their handlers as its submitted types) and
// the agents.
type resolved struct {
	prog   *Program
	agents []resolvedAgent
}

// Validate checks the configuration against the program (ADR 0032, items
// 5 to 7), reporting every problem, each named by its path. It reads no
// credential and opens nothing.
func (c *WorkspaceConfig) Validate(p *AppProgram) error {
	_, err := c.resolve(p)
	return err
}

// program builds the core's Program from the bundles.
func (p *AppProgram) program() (*Program, map[string]bundleAgent, error) {
	reg := agent.NewRegistry()
	if err := bundle.Register(reg, p.Bundles...); err != nil {
		return nil, nil, fmt.Errorf("bundles: %w", err)
	}
	agents := map[string]bundleAgent{}
	var handlers []string
	for i := range p.Bundles {
		b := &p.Bundles[i]
		for _, a := range b.Agents {
			agents[a.Type.TypeName()] = bundleAgent{bundle: b.Name, agent: a}
		}
		for _, h := range b.Handlers {
			handlers = append(handlers, h.TypeName())
		}
	}
	slices.Sort(handlers)
	return &Program{
		Registry: reg, Providers: p.Providers, Policy: p.Policy, Redactor: p.Redactor,
		Name: p.Name, Submitted: handlers, getenv: p.getenv, goos: p.goos, heartbeat: p.heartbeat,
	}, agents, nil
}

// bundleAgent is an agent type a bundle lists, with its bundle's name.
type bundleAgent struct {
	bundle string
	agent  bundle.Agent
}

func (c *WorkspaceConfig) resolve(p *AppProgram) (*resolved, error) {
	prog, types, err := p.program()
	if err != nil {
		return nil, err
	}
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if len(c.Agents) == 0 {
		add("agents: no agent is configured")
	}
	out := &resolved{prog: prog}
	namespaces := map[string]string{}
	folders := make([]resolvedAgent, 0, len(c.Agents))
	for _, name := range sortedKeys(c.Agents) {
		e := c.Agents[name]
		ra, aerrs := resolveAgent(prog, types, name, &e)
		for _, err := range aerrs {
			errs = append(errs, fmt.Errorf("agents.%s.%w", name, err))
		}
		if other, ok := namespaces[ra.namespace]; ok && ra.namespace != "" {
			add("agents.%s.namespace %q is agent %q's too: a namespace is the confinement between agents", name, ra.namespace, other)
		}
		namespaces[ra.namespace] = name
		for i := range folders {
			if f := &folders[i]; ra.displayName != "" && strings.EqualFold(f.displayName, ra.displayName) {
				add("agents.%s.display_name %q is agent %q's folder (ignoring case)", name, ra.displayName, f.name)
			}
		}
		folders = append(folders, ra)
		out.agents = append(out.agents, ra)
	}
	configured := map[string]bool{}
	configuredTypes := make([]string, 0, len(out.agents))
	for i := range out.agents {
		ra := &out.agents[i]
		if configured[ra.agentType] {
			continue
		}
		configured[ra.agentType] = true
		configuredTypes = append(configuredTypes, ra.agentType)
		if m, ok := prog.Registry.Manifest(ra.agentType); ok && c.Model == nil {
			// Without a route, a type with a model state is refused once;
			// the route's own checks are the shared settings'.
			errs = append(errs, validateModel(prog, nil, &c.Credentials, &m)...)
		}
	}
	errs = append(errs, checkSubmitted(prog, func(t string) bool { return configured[t] }, c.Model, &c.Credentials, "configured as an agent")...)
	errs = append(errs, checkHandlers(prog, configuredTypes, "(no linked bundle lists it as a handler)")...)
	errs = append(errs, c.validateShared(prog)...)
	if err := errors.Join(errs...); err != nil {
		return nil, err //nolint:wrapcheck // each problem names its path
	}
	return out, nil
}

// validateShared checks the shared settings (ADR 0032, item 5).
func (c *WorkspaceConfig) validateShared(p *Program) []error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if c.Model != nil {
		// The route's own checks, once; each type's need for it is
		// checked with its agent or handler.
		errs = append(errs, validateModel(p, c.Model, &c.Credentials, &agent.Manifest{})...)
	}
	errs = append(errs, c.Credentials.validate(p.os())...)
	if f := c.Credentials.File; f != "" && !filepath.IsAbs(f) {
		add("credentials.file %q must be an absolute path outside the workspace", f)
	}
	switch c.Telemetry.Sink {
	case "", SinkNone, SinkStore:
		errs = append(errs, c.Telemetry.validate()...)
	default:
		add("telemetry.sink %q is not none or store", c.Telemetry.Sink)
	}
	errs = append(errs, c.Log.validate()...)
	if c.Concurrency < 0 {
		add("concurrency %d is negative", c.Concurrency)
	}
	if c.MaxInputBytes < 0 {
		add("max_input_bytes %d is negative", c.MaxInputBytes)
	}
	return errs
}

// resolveAgent applies an entry's defaults and checks it; each error
// starts with the entry's own key, for the caller to prefix with
// agents.<name>.
func resolveAgent(p *Program, types map[string]bundleAgent, name string, e *AgentConfig) (resolvedAgent, []error) {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	ra := resolvedAgent{
		name: name, agentType: e.AgentType, namespace: e.Namespace, displayName: e.DisplayName,
		config: e.Config, budgets: e.Budgets,
		trigger: TriggerConfig{Kind: e.Trigger.Kind, Pattern: e.Trigger.Pattern, PollInterval: e.Trigger.PollInterval},
	}
	if err := checkAgentName(name); err != nil {
		add("name: %q %v", name, err)
	}
	if e.Environment != nil {
		// Parsing refuses it too; a configuration built in Go meets it
		// here (ADR 0032, item 6).
		add("environment is reserved for execution environments (#56)")
	}
	ba, known := types[e.AgentType]
	switch {
	case e.AgentType == "":
		add("agent_type is required")
	case slices.Contains(p.Submitted, e.AgentType):
		add("agent_type %q is a handler, not an agent type a bundle lists in Agents", e.AgentType)
	case !known:
		add("agent_type %q is not an agent type of any linked bundle", e.AgentType)
	}
	ra.bundle = ba.bundle
	if ra.namespace == "" {
		ra.namespace = name
	}
	if err := storecore.CheckNamespace(ra.namespace); err != nil {
		add("namespace: %v", err)
	} else if strings.HasPrefix(ra.namespace, hostNamespacePrefix) {
		add("namespace %q: %q starts the host's own namespaces", ra.namespace, hostNamespacePrefix)
	}
	if ra.displayName == "" {
		ra.displayName = ba.agent.Title
	}
	if ra.displayName == "" {
		ra.displayName = name
	}
	if err := bundle.ValidFolderName(ra.displayName); err != nil {
		add("display_name %q: %v", ra.displayName, err)
	}
	if len(ra.config) == 0 {
		ra.config = ba.agent.Config
	}
	if len(ra.config) == 0 {
		ra.config = json.RawMessage("null")
	}
	errs = append(errs, checkAgentTrigger(&ra.trigger)...)
	errs = append(errs, ra.budgets.validate()...)
	errs = append(errs, startErrors(p, &ra, known)...)
	return ra, errs
}

// startErrors are the checks an agent's run's start makes
// (agent.Registry.CheckStart): trigger kind, configuration and budgets;
// for an unknown type, the budgets alone.
func startErrors(p *Program, ra *resolvedAgent, known bool) []error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if !known {
		b := ra.budgets.budgets(time.Time{})
		for _, sp := range b.Problems() {
			add("budgets.%s: %s", sp.Budget, sp.Detail)
		}
		return errs
	}
	for _, sp := range p.Registry.CheckStart(ra.agentType, agent.TriggerFolder, ra.config, ra.budgets.budgets(time.Time{})) {
		switch sp.Check {
		case agent.CheckTriggerKind:
			add("trigger.kind: agent type %q does not declare the trigger kind %q", ra.agentType, agent.TriggerFolder)
		case agent.CheckConfig:
			add("config: %s", sp.Detail)
		case agent.CheckBudgets:
			add("budgets.%s: %s", sp.Budget, sp.Detail)
		default:
			add("%s", sp.Detail)
		}
	}
	return errs
}

// checkAgentTrigger checks an agent's trigger: kind folder, its folder
// fixed by the layout (ADR 0032, item 9).
func checkAgentTrigger(t *TriggerConfig) []error {
	switch t.Kind {
	case agent.TriggerFolder:
	case "":
		return []error{fmt.Errorf("trigger.kind is required (%s)", agent.TriggerFolder)}
	default:
		return []error{fmt.Errorf("trigger.kind %q is not %s, the only kind the app host builds", t.Kind, agent.TriggerFolder)}
	}
	var errs []error
	if _, err := filepath.Match(t.pattern(), ""); err != nil {
		errs = append(errs, fmt.Errorf("trigger.pattern %q: %w", t.Pattern, err))
	}
	if strings.ContainsAny(t.Pattern, "/"+string(filepath.Separator)) {
		errs = append(errs, fmt.Errorf("trigger.pattern %q names a path; it matches names in the inbox", t.Pattern))
	}
	if t.PollInterval != 0 && time.Duration(t.PollInterval) < MinPollInterval {
		errs = append(errs, fmt.Errorf("trigger.poll_interval %s is below %s", time.Duration(t.PollInterval), MinPollInterval))
	}
	return errs
}

// checkAgentName checks an agent's name: 1 to MaxAgentNameBytes bytes of
// [a-z0-9-], starting with a letter (ADR 0032, item 6), so it prefixes
// instance IDs without a '.'.
func checkAgentName(name string) error {
	switch {
	case name == "":
		return errors.New("is empty")
	case len(name) > MaxAgentNameBytes:
		return fmt.Errorf("is longer than %d bytes", MaxAgentNameBytes)
	case name[0] < 'a' || name[0] > 'z':
		return errors.New("must start with a lowercase letter")
	}
	for i := range len(name) {
		c := name[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return errors.New("is not [a-z0-9-]")
		}
	}
	return nil
}
