package standalone

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/filestore"
)

// The workspace's layout (ADR 0032, items 5 and 7).
const (
	workspaceHidden = ".maestro-agents"
	workspaceConfig = workspaceHidden + "/config.json"
	workspaceStore  = workspaceHidden + "/store"
	workspaceLedger = workspaceHidden + "/outputs"
	inboxFolder     = "Inbox"
	outputsFolder   = "Outputs"
)

// ErrNotConfigured is OpenWorkspace's error for a workspace with no
// configuration file: PR B's setup case (ADR 0032, item 4).
var ErrNotConfigured = errors.New("standalone: the workspace has no configuration")

// Workspace is the app host opened in process (ADR 0032, item 4): the
// configured agents of linked bundles over one store, each with its
// folder's Inbox watched and its publications copied into its Outputs.
// Submit and Respond are safe for concurrent use and beside Run, which
// shares their per-instance locks and admission; one Run runs at a time.
// Close comes after Run, Submit and Respond have returned.
type Workspace struct {
	h       *host
	cleanup func()
	w       *os.Root
	info    []AgentInfo
	// watching is set while Run runs.
	watching atomic.Bool
}

// AgentInfo describes a configured agent (ADR 0032, item 4).
type AgentInfo struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	AgentType   string `json:"agent_type"`
	Bundle      string `json:"bundle"`
	Namespace   string `json:"namespace"`
}

// OpenWorkspace reads dir's configuration, .maestro-agents/config.json,
// and opens the workspace from it (OpenWorkspaceConfig). With no
// configuration it returns ErrNotConfigured. The host logs to stderr.
func OpenWorkspace(ctx context.Context, p AppProgram, dir string, stderr io.Writer) (*Workspace, error) { //nolint:gocritic // hugeParam: called once per workspace
	w, abs, err := openWorkspaceRoot(&p, dir)
	if err != nil {
		return nil, err
	}
	cfg, err := readWorkspaceConfig(w)
	if err != nil {
		_ = w.Close()
		return nil, err
	}
	return openWorkspace(ctx, &p, w, abs, cfg, stderr)
}

// OpenWorkspaceConfig opens the workspace in dir from a configuration
// already parsed, whatever dir's configuration file holds (ADR 0032, item
// 15: setup opens a candidate before publishing it). It validates the
// configuration, creates the agents' folders, opens the store, holding
// its lock until Close, and checks and writes the agents' bindings. Its
// refusals are usage errors; nothing has run.
func OpenWorkspaceConfig(ctx context.Context, p AppProgram, dir string, cfg *WorkspaceConfig, stderr io.Writer) (*Workspace, error) { //nolint:gocritic // hugeParam: called once per workspace
	w, abs, err := openWorkspaceRoot(&p, dir)
	if err != nil {
		return nil, err
	}
	return openWorkspace(ctx, &p, w, abs, cfg, stderr)
}

// openWorkspaceRoot opens the workspace folder as the root every file
// operation goes through.
func openWorkspaceRoot(p *AppProgram, dir string) (*os.Root, string, error) {
	if goos := cmp.Or(p.goos, runtime.GOOS); goos == "windows" {
		// The file store cannot lock there (ADR 0017, item 9).
		return nil, "", errors.New("standalone: the app host does not run on windows")
	}
	if dir == "" {
		return nil, "", errors.New("standalone: the workspace folder is required")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, "", fmt.Errorf("standalone: workspace %s: %w", dir, err)
	}
	fi, err := os.Lstat(abs)
	if err != nil {
		return nil, "", fmt.Errorf("standalone: workspace: %w", err)
	}
	if !fi.IsDir() {
		return nil, "", fmt.Errorf("standalone: workspace %s is not a directory (a symbolic link is refused)", abs)
	}
	w, err := os.OpenRoot(abs)
	if err != nil {
		return nil, "", fmt.Errorf("standalone: workspace: %w", err)
	}
	return w, abs, nil
}

// readWorkspaceConfig reads and parses the configuration through the
// workspace's root.
func readWorkspaceConfig(w *os.Root) (*WorkspaceConfig, error) {
	if fi, err := w.Lstat(workspaceHidden); errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotConfigured
	} else if err != nil {
		return nil, fmt.Errorf("standalone: workspace: %w", err)
	} else if !fi.IsDir() {
		return nil, fmt.Errorf("standalone: %s is not a directory (a symbolic link is refused)", workspaceHidden)
	}
	f, err := openInRoot(w, workspaceConfig)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotConfigured
	}
	if err != nil {
		return nil, fmt.Errorf("standalone: %s: %w", workspaceConfig, err)
	}
	data, err := readLimited(f, maxConfigBytes)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("standalone: %s: %w", workspaceConfig, err)
	}
	cfg, err := ParseWorkspaceConfig(data)
	if err != nil {
		return nil, fmt.Errorf("standalone: %s: %w", workspaceConfig, err)
	}
	return cfg, nil
}

// openWorkspace builds the app host. It owns w: closed on failure, and by
// the workspace's Close.
func openWorkspace(ctx context.Context, p *AppProgram, w *os.Root, abs string, cfg *WorkspaceConfig, stderr io.Writer) (ws *Workspace, err error) {
	var cleanup func()
	defer func() {
		if err != nil {
			if cleanup != nil {
				cleanup()
			}
			_ = w.Close()
		}
	}()
	r, err := cfg.resolve(p)
	if err != nil {
		return nil, fmt.Errorf("standalone: the workspace configuration is invalid:\n%w", err)
	}
	if err = credentialsOutside(cfg.Credentials.File, abs); err != nil {
		return nil, err
	}
	if err = ensureDir(w, workspaceHidden); err != nil {
		return nil, fmt.Errorf("standalone: %w", err)
	}
	h, cleanup, err := setupCore(r.prog, &cfg.SharedConfig, stderr, func() error { return nil },
		func() (store.Store, error) { //nolint:contextcheck // filestore.Open takes no context
			return filestore.Open(filepath.Join(abs, filepath.FromSlash(workspaceStore)), filestore.WithLegacyArtifactLinks(agent.ArtifactReferences)) //nolint:wrapcheck // the caller says it was the store
		})
	if err != nil {
		return nil, fmt.Errorf("standalone: %w", err)
	}
	if _, ok := h.st.(store.ArtifactOpener); !ok {
		return nil, errors.New("standalone: the store does not stream artifacts, which copying outputs needs")
	}
	b, err := bindAgents(ctx, h.st, w, r.agents, h.owner, os.SameFile)
	if err != nil {
		return nil, fmt.Errorf("standalone: %w", err)
	}
	ws = &Workspace{h: h, w: w}
	if err = ws.layout(r, b, rootLink); err != nil {
		closeInboxes(h)
		return nil, err
	}
	ws.cleanup = func() {
		cleanup()
		closeInboxes(h)
	}
	h.slots = make(admission, max(cfg.Concurrency, 1))
	h.appPrincipal, h.appConcurrency = cfg.Principal, cfg.Concurrency
	h.sink.sweep(ctx, h) // pending outputs, before anything runs (ADR 0032, item 11)
	h.logger.Info("standalone: workspace opened", "program", p.Name, "version", p.Version, "agents", len(r.agents), "store_id", b.StoreID)
	return ws, nil
}

// layout creates and checks each agent's folders, opens its inbox, probes
// its Outputs for hard links, and builds the Outputs copy and its ledger
// (ADR 0032, items 7, 9 and 11).
func (ws *Workspace) layout(r *resolved, b *bindings, link func(*os.Root, string, string) error) error {
	h, w := ws.h, ws.w
	h.agents = map[string]*agentConf{}
	sink := &outputSink{w: w, outputs: map[string]string{}, link: link, logger: h.logger}
	type seen struct {
		fi   fs.FileInfo
		name string
	}
	folders := make([]seen, 0, len(r.agents))
	for i := range r.agents {
		ra := &r.agents[i]
		inbox, outbox := path.Join(ra.displayName, inboxFolder), path.Join(ra.displayName, outputsFolder)
		for _, d := range []string{ra.displayName, inbox, outbox} {
			if err := ensureDir(w, d); err != nil {
				return fmt.Errorf("standalone: agents.%s: %w", ra.name, err)
			}
		}
		fi, err := w.Lstat(ra.displayName)
		if err != nil {
			return fmt.Errorf("standalone: agents.%s: %w", ra.name, err)
		}
		for _, f := range folders {
			if os.SameFile(f.fi, fi) {
				return fmt.Errorf("standalone: agents %s and %s have the same folder on this volume", f.name, ra.name)
			}
		}
		folders = append(folders, seen{fi, ra.name})
		in, _ := w.Lstat(inbox)
		out, _ := w.Lstat(outbox)
		if in == nil || out == nil || os.SameFile(in, out) {
			return fmt.Errorf("standalone: agents.%s: its Inbox and Outputs must be different folders", ra.name)
		}
		if err = probeLinks(w, outbox, link); err != nil {
			return fmt.Errorf("standalone: agents.%s: %w", ra.name, err)
		}
		root, err := w.OpenRoot(inbox)
		if err != nil {
			return fmt.Errorf("standalone: agents.%s: open the inbox: %w", ra.name, err)
		}
		h.agents[ra.name] = &agentConf{
			inbox: root, name: ra.name, agentType: ra.agentType, namespace: ra.namespace,
			displayName: ra.displayName, config: ra.config, trigger: ra.trigger, budgets: ra.budgets,
		}
		sink.outputs[ra.name] = outbox
		ws.info = append(ws.info, AgentInfo{
			Name: ra.name, DisplayName: ra.displayName, AgentType: ra.agentType, Bundle: ra.bundle, Namespace: ra.namespace,
		})
	}
	sink.ledger = path.Join(workspaceLedger, b.StoreID)
	for _, d := range []string{workspaceLedger, sink.ledger, sink.pendingDir(), sink.copiedDir()} {
		if err := ensureDir(w, d); err != nil {
			return fmt.Errorf("standalone: %w", err)
		}
	}
	h.sink = sink
	return nil
}

func closeInboxes(h *host) {
	for _, a := range h.agents {
		if a.inbox != nil {
			_ = a.inbox.Close()
		}
	}
}

// credentialsOutside refuses a secrets file inside the workspace, with
// symbolic links resolved (ADR 0032, item 5): the model key is never in
// it, so copying a workspace never carries it.
func credentialsOutside(file, workspace string) error {
	if file == "" {
		return nil
	}
	target := resolveExisting(file)
	ws := resolveExisting(workspace)
	rel, err := filepath.Rel(ws, target)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("standalone: credentials.file %s is inside the workspace; the model key must be kept outside it", file)
	}
	return nil
}

// resolveExisting resolves symbolic links in p's longest existing prefix.
func resolveExisting(p string) string {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	parent := filepath.Dir(p)
	if parent == p {
		return p
	}
	return filepath.Join(resolveExisting(parent), filepath.Base(p))
}

// Run watches every agent's inbox and runs the scheduler until ctx ends
// or the store must be reopened, and returns run's exit code (ADR 0017,
// items 21 and 22). A second Run while one runs returns ErrWatching.
func (ws *Workspace) Run(ctx context.Context) (int, error) {
	if !ws.watching.CompareAndSwap(false, true) {
		return ExitUsage, ErrWatching
	}
	defer ws.watching.Store(false)
	return ws.h.watch(ctx), nil
}

// Submit makes and activates a run of a handler on an agent's instance,
// as Host.Submit does; an instance that names no configured agent is
// ErrInvalid (ADR 0032, item 10).
func (ws *Workspace) Submit(ctx context.Context, s Submission) (Report, error) {
	return ws.h.submit(ctx, s)
}

// Respond answers a request, as Host.Respond does; a request whose run
// the workspace does not serve is ErrInvalid (ADR 0032, item 10).
func (ws *Workspace) Respond(ctx context.Context, a Answer) (Report, error) {
	return ws.h.respond(ctx, a)
}

// Agents are the configured agents, in name order.
func (ws *Workspace) Agents() []AgentInfo { return append([]AgentInfo(nil), ws.info...) }

// Store is the workspace's store, for reading what the runs wrote.
func (ws *Workspace) Store() store.Reader { return ws.h.st }

// Close releases the store, its lock and the telemetry sink. It is
// idempotent.
func (ws *Workspace) Close() error {
	if ws.cleanup != nil {
		ws.cleanup()
		ws.cleanup = nil
		_ = ws.w.Close()
	}
	return nil
}
