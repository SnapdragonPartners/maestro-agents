package standalone

import (
	"context"
	"encoding/json"
	"os"
	"strings"
)

// agentConf is one configured agent, as the core runs it (ADR 0032, item
// 4): ADR 0017's host has one, unnamed, built from its Config; the app
// host one per entry of its workspace configuration.
type agentConf struct {
	// inbox is the app host's watched folder, held as a root; nil for ADR
	// 0017's host, which watches trigger.Dir by path.
	inbox *os.Root
	// name is the agent's name, the prefix of its instances (ADR 0032,
	// item 8); "" for ADR 0017's host, whose instances have none.
	name      string
	agentType string
	namespace string
	// displayName is the app host's folder name for the agent.
	displayName string
	// config is the instance configuration, JSON null if absent.
	config  json.RawMessage
	trigger TriggerConfig
	budgets BudgetsConfig
}

// prefix is what the agent's instance IDs start with.
func (a *agentConf) prefix() string {
	if a.name == "" {
		return ""
	}
	return a.name + "."
}

// singleAgent is ADR 0017's host's one agent.
func singleAgent(c *Config) *agentConf {
	return &agentConf{
		agentType: c.AgentType, namespace: c.Namespace, config: c.instanceConfig(),
		budgets: c.Budgets, trigger: c.Trigger,
	}
}

// agentOf returns the agent an instance's runs run under: ADR 0017's
// host's one agent for every instance, the app host's agent named by the
// instance's prefix (ADR 0032, item 8), or none.
func (h *host) agentOf(instance string) (*agentConf, bool) {
	if h.agents == nil {
		h.oneOnce.Do(func() { h.one = singleAgent(h.cfg) })
		return h.one, true
	}
	name, _, ok := strings.Cut(instance, ".")
	if !ok {
		return nil, false
	}
	a, ok := h.agents[name]
	return a, ok
}

// serves reports whether the host runs a run (ADR 0017 item 9, ADR 0021
// item 4, ADR 0032 item 8): its instance names a configured agent, and its
// type is that agent's or a submitted one.
func (h *host) serves(instance, agentType string) bool {
	a, ok := h.agentOf(instance)
	return ok && (agentType == a.agentType || h.submitted[agentType])
}

// principal is whose authority the host's runs act under.
func (h *host) principal() string {
	if h.cfg != nil {
		return h.cfg.Principal
	}
	return h.appPrincipal
}

// admission caps the app host's activations together (ADR 0032, item 4):
// one slot per activation, nil (no cap beyond the watch's own) for ADR
// 0017's host. The rule: an operation that may activate takes the
// instance's lock, then a slot, at its start, and holds both to its end;
// an activation takes none, and a slot's holder never waits for a lock.
type admission chan struct{}

// acquire waits for a slot, or for ctx to end.
func (a admission) acquire(ctx context.Context) error {
	if a == nil {
		return nil
	}
	select {
	case a <- struct{}{}:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx) //nolint:wrapcheck // the caller names the wait
	}
}

// tryAcquire takes a slot if one is free.
func (a admission) tryAcquire() bool {
	if a == nil {
		return true
	}
	select {
	case a <- struct{}{}:
		return true
	default:
		return false
	}
}

// release returns a slot.
func (a admission) release() {
	if a != nil {
		<-a
	}
}
