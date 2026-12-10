package standalone

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/filestore"
)

// The bindings record (ADR 0032, item 8): an object in the host's own
// namespace, written by a fenced commit on the host's own instance, which
// has no '.' and so is no agent's.
const (
	bindingsNamespace = hostNamespacePrefix + "host"
	bindingsKey       = "bindings"
	bindingsInstance  = "maestro-agents-host"
	bindingsLease     = time.Minute
)

// bindings binds every agent name ever configured to its namespace, agent
// type and display name for the store's life, and names the store.
type bindings struct {
	Agents map[string]binding `json:"agents"`
	// StoreID is drawn when the record is first written: the Outputs
	// ledger is kept per store (ADR 0032, item 11).
	StoreID string `json:"store_id"`
}

type binding struct {
	Namespace   string `json:"namespace"`
	AgentType   string `json:"agent_type"`
	DisplayName string `json:"display_name"`
}

// errBindings is wrapped by every refusal the bindings make.
var errBindings = errors.New("the workspace's store binds its agents otherwise")

// bindAgents reads the store's bindings, refuses every configured agent
// that conflicts with them, adds the new ones, and returns the record. A
// store without one is accepted only if new (filestore.Empty), and an
// agent getting its first binding must have an empty inbox. sameFile is
// os.SameFile, replaced in tests.
func bindAgents(ctx context.Context, st store.Store, w *os.Root, agents []resolvedAgent, owner string, sameFile func(a, b fs.FileInfo) bool) error {
	_, commit, err := checkBindings(ctx, st, w, agents, sameFile)
	if err != nil {
		return err
	}
	return commit(owner)
}

// checkBindings is bindAgents without the write: it returns the record
// with the new agents added and a commit that writes it (a no-op when
// nothing is new), so the caller can check the layout first and bind
// nothing for an open that fails (ADR 0032, item 8).
func checkBindings(ctx context.Context, st store.Store, w *os.Root, agents []resolvedAgent, sameFile func(a, b fs.FileInfo) bool) (*bindings, func(owner string) error, error) {
	b, version, found, err := loadBindings(ctx, st)
	if err != nil {
		return nil, nil, err
	}
	var errs []error
	added := make([]string, 0, len(agents))
	for i := range agents {
		a := &agents[i]
		errs = append(errs, conflicts(b, a, w, agents, sameFile)...)
		if _, ok := b.Agents[a.name]; ok {
			continue
		}
		if err := emptyInbox(w, a.displayName); err != nil {
			errs = append(errs, fmt.Errorf("agents.%s: %w", a.name, err))
		}
		added = append(added, a.name)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, nil, fmt.Errorf("%w:\n%w", errBindings, err)
	}
	if found && len(added) == 0 {
		return b, func(string) error { return nil }, nil
	}
	for i := range agents {
		a := &agents[i]
		if _, ok := b.Agents[a.name]; !ok {
			b.Agents[a.name] = binding{Namespace: a.namespace, AgentType: a.agentType, DisplayName: a.displayName}
		}
	}
	return b, func(owner string) error { return writeBindings(ctx, st, b, version, owner) }, nil
}

// loadBindings reads the store's bindings and their version; a store with
// none gets a fresh record, with a new identity, only if it is new.
func loadBindings(ctx context.Context, st store.Store) (b *bindings, version uint64, found bool, err error) {
	obj, found, err := st.Object(ctx, bindingsNamespace, bindingsKey)
	if err != nil {
		return nil, 0, false, fmt.Errorf("read the bindings: %w", err)
	}
	b = &bindings{}
	if found {
		if err := json.Unmarshal(obj.JSON, b); err != nil || b.StoreID == "" {
			return nil, 0, false, fmt.Errorf("%w: the bindings record does not decode", errBindings)
		}
	} else {
		empty, err := filestore.Empty(ctx, st)
		if err != nil {
			return nil, 0, false, fmt.Errorf("judge the store: %w", err)
		}
		if !empty {
			return nil, 0, false, fmt.Errorf("%w: the store has no app-host bindings and is not new; another host wrote it", errBindings)
		}
		var id [16]byte
		_, _ = rand.Read(id[:])
		b.StoreID = hex.EncodeToString(id[:])
	}
	if b.Agents == nil {
		b.Agents = map[string]binding{}
	}
	return b, obj.Version, found, nil
}

// conflicts names every way agent a conflicts with the bindings.
func conflicts(b *bindings, a *resolvedAgent, w *os.Root, configured []resolvedAgent, sameFile func(a, b fs.FileInfo) bool) []error {
	var errs []error
	add := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("agents.%s: "+format, append([]any{a.name}, args...)...))
	}
	if own, ok := b.Agents[a.name]; ok {
		if own.Namespace != a.namespace {
			add("namespace %q, but the store binds it to namespace %q", a.namespace, own.Namespace)
		}
		if own.AgentType != a.agentType {
			add("agent type %q, but the store binds it to agent type %q", a.agentType, own.AgentType)
		}
		if own.DisplayName != a.displayName {
			add("display name %q, but the store binds it to display name %q", a.displayName, own.DisplayName)
		}
	}
	mine, mineErr := w.Lstat(a.displayName)
	for _, other := range sortedKeys(b.Agents) {
		if other == a.name {
			continue
		}
		ob := b.Agents[other]
		if ob.Namespace == a.namespace {
			add("namespace %q is bound to agent %q", a.namespace, other)
		}
		if strings.EqualFold(ob.DisplayName, a.displayName) {
			add("display name %q is bound to agent %q (ignoring case)", a.displayName, other)
			continue
		}
		if mineErr != nil || configuredFolder(configured, ob.DisplayName) {
			continue // the configuration's own folders are compared at open
		}
		if theirs, err := w.Lstat(ob.DisplayName); err == nil && sameFile(mine, theirs) {
			add("folder %q is agent %q's folder %q on this volume", a.displayName, other, ob.DisplayName)
		}
	}
	return errs
}

// configuredFolder reports whether a display name is a configured agent's.
func configuredFolder(agents []resolvedAgent, name string) bool {
	for i := range agents {
		if agents[i].displayName == name {
			return true
		}
	}
	return false
}

// emptyInbox refuses an inbox holding anything but dotfiles: a new agent
// must not process files left for another (ADR 0032, item 8).
func emptyInbox(w *os.Root, displayName string) error {
	inbox := path.Join(displayName, inboxFolder)
	fi, err := w.Lstat(inbox)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("check the inbox: %w", err)
	case fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir():
		return fmt.Errorf("%s is not a directory (a symbolic link is refused)", inbox)
	}
	d, err := w.Open(inbox)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check the inbox: %w", err)
	}
	defer func() { _ = d.Close() }()
	names, err := d.Readdirnames(-1)
	if err != nil {
		return fmt.Errorf("check the inbox: %w", err)
	}
	for _, n := range names {
		if !strings.HasPrefix(n, ".") {
			return fmt.Errorf("the agent is new to this store, but its inbox %s/Inbox holds files (%q): empty it first", displayName, n)
		}
	}
	return nil
}

// writeBindings commits the record under a claim of the host's instance,
// as agent.StageInput stages an input: claim, commit, release. The
// commit expects the version read, so a racing writer conflicts.
func writeBindings(ctx context.Context, st store.Store, b *bindings, version uint64, owner string) error {
	data, err := json.Marshal(b)
	if err != nil {
		return fmt.Errorf("encode the bindings: %w", err)
	}
	own, err := st.Claim(ctx, bindingsInstance, owner, bindingsLease)
	if err != nil {
		return fmt.Errorf("claim the host's instance: %w", err)
	}
	f := own.Fence()
	if err := st.Commit(ctx, f, []store.Op{store.PutObjectJSON(bindingsNamespace, bindingsKey, version, data), store.ReleaseOp()}); err != nil {
		_ = st.Release(context.WithoutCancel(ctx), f)
		return fmt.Errorf("write the bindings: %w", err)
	}
	return nil
}
