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
	"sync"
	"sync/atomic"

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
// configuration file: SetupWorkspace makes one (ADR 0032, item 15).
var ErrNotConfigured = errors.New("standalone: the workspace has no configuration")

// Workspace is the app host opened in process (ADR 0032, item 4): the
// configured agents of linked bundles over one store, each with its
// folder's Inbox watched and its publications copied into its Outputs.
// Its other methods are safe for concurrent use and beside Run, which
// shares their per-instance locks and admission; one Run runs at a time.
// Close comes after Run and every other method have returned.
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
	return openWorkspace(ctx, &p, w, abs, cfg, stderr, nil)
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
	return openWorkspace(ctx, &p, w, abs, cfg, stderr, nil)
}

// openWorkspaceRoot opens the workspace folder as the root every file
// operation goes through.
func openWorkspaceRoot(p *AppProgram, dir string) (*os.Root, string, error) {
	if goos := cmp.Or(p.goos, runtime.GOOS); goos == "windows" {
		// The file store cannot lock there (ADR 0017, item 9).
		return nil, "", errors.New("standalone: the app host does not run on windows")
	}
	abs, err := ResolveWorkspace(dir)
	if err != nil {
		return nil, "", err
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

// ResolveWorkspace is a workspace folder's absolute path, resolved as the
// host resolves it: a link before a ".." is followed first. A process that
// names the folder more than once resolves it once and uses the result.
func ResolveWorkspace(dir string) (string, error) {
	if dir == "" {
		return "", errors.New("standalone: the workspace folder is required")
	}
	abs, err := resolveWorkspacePath(dir)
	if err != nil {
		return "", fmt.Errorf("standalone: workspace %s: %w", dir, err)
	}
	return abs, nil
}

// resolveWorkspacePath makes dir absolute in filesystem order: every
// component but the last resolved as an open resolves it (a link before
// a ".." is followed first, which filepath.Abs's cleaning would not do),
// the last kept as written, so the caller's check refuses it if it is a
// link.
func resolveWorkspacePath(dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err //nolint:wrapcheck // the caller names the folder
		}
		dir = wd + string(filepath.Separator) + dir
	}
	dir = strings.TrimRight(dir, string(filepath.Separator))
	i := strings.LastIndexByte(dir, filepath.Separator)
	base := dir[i+1:]
	if base == "" || base == "." || base == ".." {
		// The last component names a directory by its parent: resolve all
		// of it (it cannot be a link itself).
		r, err := filepath.EvalSymlinks(dir + string(filepath.Separator))
		if err != nil {
			return "", err //nolint:wrapcheck // the caller names the folder
		}
		return r, nil
	}
	parent := dir[:i]
	if parent == "" {
		parent = string(filepath.Separator)
	}
	p, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", err //nolint:wrapcheck // the caller names the folder
	}
	return filepath.Join(p, base), nil
}

// ownerOnly refuses a control directory others can reach: the
// configuration, the store and the ledger are the workspace owner's
// alone (ADR 0032, item 7).
func ownerOnly(w *os.Root, rel string) error {
	fi, err := w.Lstat(rel)
	if err != nil {
		return fmt.Errorf("check %s: %w", rel, err)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%s is accessible to others (mode %#o); make it owner-only (chmod 700)", rel, perm)
	}
	return nil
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
	if err := ownerOnly(w, workspaceHidden); err != nil {
		return nil, fmt.Errorf("standalone: %w", err)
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
// the workspace's Close. beforeBinding, if not nil, runs once the store's
// lock is held and before anything is written to it: its error ends the
// open.
func openWorkspace(ctx context.Context, p *AppProgram, w *os.Root, abs string, cfg *WorkspaceConfig, stderr io.Writer, beforeBinding func() error) (ws *Workspace, err error) {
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
	// The store's folder is checked through the root before the file
	// store, which works by path, opens it: never a link out of the
	// workspace.
	for _, d := range []string{workspaceHidden, workspaceStore} {
		if err = ensureDir(w, d); err != nil {
			return nil, fmt.Errorf("standalone: %w", err)
		}
	}
	if err = ownerOnly(w, workspaceHidden); err != nil {
		return nil, fmt.Errorf("standalone: %w", err)
	}
	h, cleanup, err := setupCore(r.prog, &cfg.SharedConfig, stderr, func() error { return nil },
		func() (store.Store, error) { //nolint:contextcheck // filestore.Open takes no context
			// No legacy link migration: a store written before artifact
			// links is another host's, which the bindings refuse, so it is
			// never upgraded here (filestore.ErrMigrationRequired).
			return filestore.Open(filepath.Join(abs, filepath.FromSlash(workspaceStore))) //nolint:wrapcheck // the caller says it was the store
		})
	if err != nil {
		return nil, fmt.Errorf("standalone: %w", withoutProviderText(err))
	}
	if _, ok := h.st.(store.ArtifactOpener); !ok {
		return nil, errors.New("standalone: the store does not stream artifacts, which copying outputs needs")
	}
	if beforeBinding != nil {
		if err = beforeBinding(); err != nil {
			return nil, err
		}
	}
	// Bindings are checked, then the layout made and checked, and only
	// then are new bindings committed: an open that fails reserves
	// nothing.
	b, commit, err := checkBindings(ctx, h.st, w, r.agents, os.SameFile)
	if err != nil {
		return nil, fmt.Errorf("standalone: %w", err)
	}
	h.requests, h.wake = newRequestIndex(), make(chan struct{}, 1)
	ws = &Workspace{h: h, w: w}
	if err = ws.layout(r, b, rootLink); err != nil {
		closeInboxes(h)
		return nil, err
	}
	if err = commit(h.owner); err != nil {
		closeInboxes(h)
		return nil, fmt.Errorf("standalone: %w", err)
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

// withoutProviderText replaces a provider's own message, which may quote
// the key (providerError).
func withoutProviderText(err error) error {
	var refused *providerError
	if !errors.As(err, &refused) {
		return err
	}
	return fmt.Errorf("model: provider %q would not start with this model and key: check both (its own message is withheld, since it may quote the key)", refused.provider)
}

// layout creates and checks each agent's folders, opens its inbox, builds
// the Outputs copy and its ledger, and probes each Outputs for hard links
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
		fi, err := prepareFolders(w, ra.displayName)
		if err != nil {
			return fmt.Errorf("standalone: agents.%s: %w", ra.name, err)
		}
		for _, f := range folders {
			if os.SameFile(f.fi, fi) {
				return fmt.Errorf("standalone: agents %s and %s have the same folder on this volume", f.name, ra.name)
			}
		}
		folders = append(folders, seen{fi, ra.name})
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
	for _, d := range []string{workspaceLedger, sink.ledger, sink.pendingDir(), sink.copiedDir(), sink.stagingDir()} {
		if err := ensureDir(w, d); err != nil {
			return fmt.Errorf("standalone: %w", err)
		}
	}
	for _, d := range []string{workspaceHidden, sink.pendingDir(), sink.copiedDir()} {
		if err := reclaimTemps(w, d); err != nil {
			return fmt.Errorf("standalone: %w", err)
		}
	}
	if err := sink.reclaimStages(); err != nil {
		return fmt.Errorf("standalone: %w", err)
	}
	for i := range r.agents {
		name := r.agents[i].name
		if err := probeLinks(w, sink.stagingDir(), sink.outputs[name], link); err != nil {
			return fmt.Errorf("standalone: agents.%s: %w", name, err)
		}
	}
	h.sink = sink
	return nil
}

// prepareFolders makes and checks an agent's folder, Inbox and Outputs:
// directories, never links; Inbox and Outputs different; Outputs cleared
// of an interrupted link probe's file. It returns the agent's folder's information.
func prepareFolders(w *os.Root, display string) (fs.FileInfo, error) {
	// Before anything is made in it: a volume may take a name that is not
	// the control folder's for its own.
	hidden, herr := w.Lstat(workspaceHidden)
	if herr != nil {
		return nil, fmt.Errorf("check %s: %w", workspaceHidden, herr)
	}
	if fi, err := w.Lstat(display); err == nil && os.SameFile(fi, hidden) {
		return nil, fmt.Errorf("its folder %q is, on this volume, the host's own %s", display, workspaceHidden)
	}
	inbox, outbox := path.Join(display, inboxFolder), path.Join(display, outputsFolder)
	for _, d := range []string{display, inbox, outbox} {
		if err := ensureDir(w, d); err != nil {
			return nil, err
		}
	}
	in, ierr := w.Lstat(inbox)
	out, oerr := w.Lstat(outbox)
	if ierr != nil || oerr != nil || os.SameFile(in, out) {
		return nil, errors.New("its Inbox and Outputs must be different folders")
	}
	if err := reclaimTemps(w, outbox); err != nil {
		return nil, err
	}
	fi, err := w.Lstat(display)
	if err != nil {
		return nil, fmt.Errorf("check %s: %w", display, err)
	}
	return fi, nil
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
//
// Containment is judged by directory identity, not spelling, so another
// spelling of the workspace on a case- or normalization-insensitive volume
// is caught: every directory the file's path resolves through, links
// followed as the loader's open follows them, is compared with the
// workspace (os.SameFile).
func credentialsOutside(file, workspace string) error {
	if file == "" {
		return nil
	}
	wsInfo, err := os.Stat(workspace)
	if err != nil {
		return fmt.Errorf("standalone: workspace: %w", err)
	}
	for p := resolvedParent(file); ; p = filepath.Dir(p) {
		if fi, err := os.Stat(p); err == nil && os.SameFile(fi, wsInfo) {
			return fmt.Errorf("standalone: credentials.file %s is inside the workspace; the model key must be kept outside it", file)
		}
		if filepath.Dir(p) == p {
			return nil
		}
	}
}

// resolvedParent is the directory a file's path opens it in, symbolic
// links resolved as an open resolves them: the file itself if it is a
// link resolves to its target's directory. Components are resolved
// before any ".." after them, as the kernel does.
func resolvedParent(file string) string {
	if r, err := filepath.EvalSymlinks(file); err == nil {
		return filepath.Dir(r)
	}
	// The file is absent (the loader will say so): the longest prefix of
	// its path that resolves, cut textually component by component
	// (filepath.Dir would clean a ".." away before a link it follows is
	// resolved). An absent folder is judged by the folder it would be in.
	for p := file; ; {
		i := strings.LastIndexByte(p, filepath.Separator)
		if i <= 0 {
			return string(filepath.Separator)
		}
		p = p[:i]
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
	}
}

// Run watches every agent's inbox and runs the scheduler until ctx ends
// or the store must be reopened, and returns run's exit code (ADR 0017,
// items 21 and 22). A second Run while one runs returns ErrWatching.
func (ws *Workspace) Run(ctx context.Context) (int, error) {
	if !ws.watching.CompareAndSwap(false, true) {
		return ExitUsage, ErrWatching
	}
	defer ws.watching.Store(false)
	// The walk ends with Run however Run ends, so it never reads a store
	// being closed: ctx may outlive a watch that stops on its own.
	ictx, stop := context.WithCancel(ctx)
	var index sync.WaitGroup
	index.Go(func() { ws.h.indexRequests(ictx, DefaultPollInterval) })
	defer index.Wait()
	defer stop()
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

// Check reads one small record, for a health check: an error means the
// store is not answering. It can wait behind a write in progress, whatever
// ctx says, so a caller bounds it by not waiting for it.
func (ws *Workspace) Check(ctx context.Context) error {
	if _, _, err := ws.h.st.Object(ctx, bindingsNamespace, bindingsKey); err != nil {
		return fmt.Errorf("standalone: read the store: %w", err)
	}
	return nil
}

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
