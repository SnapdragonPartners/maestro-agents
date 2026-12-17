package standalone

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/SnapdragonPartners/maestro-llms/llms"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/bundle"
	"github.com/SnapdragonPartners/maestro-agents/store/filestore"
)

// ErrConfigured is SetupWorkspace's error for a workspace that has a
// configuration, or got one from another process meanwhile.
var ErrConfigured = errors.New("standalone: the workspace is already configured")

// The bounds on what setup is given.
const (
	maxSetupModel = 200
	maxSetupKey   = 4096
	// setupModelTimeout bounds each provider attempt of a workspace set
	// up here.
	setupModelTimeout = 5 * time.Minute
	// setupCredential names the model's credential in its secrets file.
	setupCredential = "model"
	// secretsFolder is the host's folder in the user's configuration
	// folder (ADR 0032, item 17).
	secretsFolder = "maestro-agents"
)

// setupProviders are the built-in providers setup offers: those that need
// only a key. The others' routes need an endpoint, which a configuration
// written by hand gives.
func setupProviders() []llms.ProviderID {
	return []llms.ProviderID{llms.ProviderAnthropic, llms.ProviderOpenAI}
}

// SetupInput is what first-run setup asks a person for (ADR 0032, item
// 15).
type SetupInput struct {
	// Provider is one of SetupOptions.Providers.
	Provider string
	// Model is the model's name, as the provider spells it.
	Model string
	// Key is the API key; empty only for a provider that needs none.
	Key string
	// Agents are the agents to configure, each by its SetupAgent.Name.
	Agents []string
}

// SetupOptions is what setup can offer for a program.
type SetupOptions struct {
	Providers []SetupProvider
	Agents    []SetupAgent
}

// SetupProvider is a model provider setup offers.
type SetupProvider struct {
	ID string
	// NeedsKey is false for a provider the program supplies, which may
	// take its credentials another way.
	NeedsKey bool
}

// SetupAgent is a linked agent setup can configure.
type SetupAgent struct {
	// Type is the agent type and Bundle the module that has it.
	Type, Bundle string
	// Name is the agent's name in the configuration setup makes, and Title
	// what to show for it: its folder's name too, unless the volume or
	// another agent has that name already.
	Name, Title string
}

// The points of a setup at which tests fail it.
const (
	setupSecret = "secret written"
	setupOpened = "opened"
	setupLinked = "linked"
)

// Setup lists what first-run setup can offer for the program, its agents
// in the bundles' order. Each agent's name depends on its type alone, so
// setup after an interrupted one matches any bindings that one wrote.
func (p *AppProgram) Setup() (SetupOptions, error) {
	if _, _, err := p.program(); err != nil {
		return SetupOptions{}, err
	}
	var o SetupOptions
	for _, id := range setupProviders() {
		if p.Providers[id] == nil {
			o.Providers = append(o.Providers, SetupProvider{ID: string(id), NeedsKey: true})
		}
	}
	for _, id := range (&Program{Providers: p.Providers}).providerNames() {
		if p.Providers[llms.ProviderID(id)] != nil {
			o.Providers = append(o.Providers, SetupProvider{ID: id})
		}
	}
	names := map[string]string{}
	for i := range p.Bundles {
		b := &p.Bundles[i]
		for _, a := range b.Agents {
			t := a.Type.TypeName()
			name := setupAgentName(t)
			if other, ok := names[name]; ok {
				return SetupOptions{}, fmt.Errorf("standalone: agent types %q and %q would both be named %q", other, t, name)
			}
			names[name] = t
			o.Agents = append(o.Agents, SetupAgent{Type: t, Bundle: b.Name, Name: name, Title: cmp.Or(a.Title, name)})
		}
	}
	return o, nil
}

// maxFolderTries bounds the names tried for one agent's folder.
const maxFolderTries = 100

// boundFolders reads the folder of every agent the workspace's store binds
// already, by the agent's name: those an interrupted setup chose, which are
// fixed for the store's life whatever the workspace has now. A workspace
// without a store has none. The store is closed again: the open that
// follows checks the bindings under its own lock.
func boundFolders(ctx context.Context, w *os.Root, abs string) (_ map[string]string, err error) {
	for _, d := range []string{workspaceHidden, workspaceStore} {
		if _, err = w.Lstat(d); errors.Is(err, fs.ErrNotExist) {
			return map[string]string{}, nil
		}
		// As openWorkspace checks it: never a link out of the workspace.
		if err = ensureDir(w, d); err != nil {
			return nil, fmt.Errorf("standalone: %w", err)
		}
	}
	if err = ownerOnly(w, workspaceHidden); err != nil {
		return nil, fmt.Errorf("standalone: %w", err)
	}
	st, err := filestore.Open(filepath.Join(abs, filepath.FromSlash(workspaceStore))) //nolint:contextcheck // filestore.Open takes no context
	if err != nil {
		return nil, fmt.Errorf("standalone: store: %w", err)
	}
	defer func() {
		if cerr := st.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("standalone: store: %w", cerr)
		}
	}()
	b, _, _, err := loadBindings(ctx, st)
	if err != nil {
		return nil, fmt.Errorf("standalone: %w", err)
	}
	out := map[string]string{}
	for name, own := range b.Agents {
		out[name] = own.DisplayName
	}
	return out, nil
}

// setupFolders names each linked agent's folder, by the agent's name: the
// one the store binds it to, if it does; otherwise its title, or, when that
// is taken or it has none, the first free of the title with its name, its
// name, and its name numbered. It names every linked agent, not only the
// chosen, so an agent's folder does not depend on the choice.
//
// Which names are one folder is the volume's to say: it may ignore case,
// or how an accented letter is spelled, or more. So a name the workspace
// has is judged by what is there, and the others are tried in a scratch
// folder, beside one with the control folder's name. That folder is made
// in the workspace itself, as the agents' will be, since the rule can be a
// folder's own, passed on to those made in it (ext4). A workspace that
// lets nothing be made in it has only the folders it was provided with.
func setupFolders(w *os.Root, agents []SetupAgent, titles, bound map[string]string) (_ map[string]string, err error) {
	scratch := tempName(".")
	err = w.Mkdir(scratch, workspaceDirPerm)
	switch {
	case errors.Is(err, fs.ErrPermission):
		scratch = ""
	case err != nil:
		return nil, fmt.Errorf("standalone: name the agents' folders: %w", err)
	default:
		defer func() {
			if rerr := w.RemoveAll(scratch); rerr != nil && err == nil {
				err = fmt.Errorf("standalone: name the agents' folders: %w", rerr)
			}
		}()
		if err = w.Mkdir(path.Join(scratch, workspaceHidden), workspaceDirPerm); err != nil {
			return nil, fmt.Errorf("standalone: name the agents' folders: %w", err)
		}
	}
	out, err := takeBound(w, scratch, bound)
	if err != nil {
		return nil, err
	}
	for _, a := range agents {
		if _, ok := out[a.Name]; ok {
			continue
		}
		var last error
		for name := range folderNames(titles[a.Type], a.Name) {
			if last = tryFolder(w, scratch, name, out); last == nil {
				out[a.Name] = name
				break
			}
		}
		if last != nil && scratch != "" {
			return nil, fmt.Errorf("standalone: no folder name for agent %s: %w", a.Name, last)
		}
		// With nothing to be made, an agent without a folder is refused
		// only if it was chosen, when the workspace opens.
		if last != nil {
			out[a.Name] = a.Name
		}
	}
	return out, nil
}

// takeBound starts the names taken with the bound ones, in the scratch
// folder too, if there is one: a bound folder may be gone from the
// workspace, and its name is taken all the same.
func takeBound(w *os.Root, scratch string, bound map[string]string) (map[string]string, error) {
	out := map[string]string{}
	for name, folder := range bound {
		out[name] = folder
		if scratch == "" {
			continue
		}
		if err := w.Mkdir(path.Join(scratch, folder), workspaceDirPerm); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("standalone: name the agents' folders: %w", err)
		}
	}
	return out, nil
}

// tryFolder takes a folder name if the configuration tells it from those
// taken, and the workspace has a usable folder of its own there or the
// scratch folder shows that one can be made.
func tryFolder(w *os.Root, scratch, name string, taken map[string]string) error {
	if err := bundle.ValidFolderName(name); err != nil {
		return err //nolint:wrapcheck // the caller names the agent
	}
	for _, t := range taken {
		if strings.EqualFold(t, name) {
			return fmt.Errorf("%q is taken", name)
		}
	}
	there, err := w.Lstat(name)
	switch {
	case err == nil:
		return usableFolder(w, name, there, taken)
	case !errors.Is(err, fs.ErrNotExist):
		return err //nolint:wrapcheck // the caller names the agent
	case scratch == "":
		return fmt.Errorf("the workspace has no folder %q, and none can be made in it", name)
	}
	return w.Mkdir(path.Join(scratch, name), workspaceDirPerm) //nolint:wrapcheck // the caller names the agent
}

// usableFolder refuses what the workspace has at name unless it is a
// folder, neither the host's own nor one another agent's name reaches,
// whose Inbox and Outputs are folders or absent.
func usableFolder(w *os.Root, name string, there fs.FileInfo, taken map[string]string) error {
	if !there.IsDir() {
		return fmt.Errorf("the workspace has a %q that is not a folder", name)
	}
	others := []string{workspaceHidden}
	for _, t := range taken {
		others = append(others, t)
	}
	for _, o := range others {
		if fi, err := w.Lstat(o); err == nil && os.SameFile(fi, there) {
			return fmt.Errorf("%q is the folder %q", name, o)
		}
	}
	for _, sub := range []string{inboxFolder, outputsFolder} {
		fi, err := w.Lstat(path.Join(name, sub))
		if err == nil && !fi.IsDir() {
			return fmt.Errorf("%s/%s is not a folder", name, sub)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err //nolint:wrapcheck // the caller names the agent
		}
	}
	return nil
}

// folderNames yields the names an agent's folder may have, best first.
func folderNames(title, name string) iter.Seq[string] {
	return func(yield func(string) bool) {
		if title != "" && (!yield(title) || !yield(title+" ("+name+")")) {
			return
		}
		if !yield(name) {
			return
		}
		for n := 2; n <= maxFolderTries; n++ {
			if !yield(fmt.Sprintf("%s (%d)", name, n)) {
				return
			}
		}
	}
}

// titles are the linked agents' titles, by type.
func (p *AppProgram) titles() map[string]string {
	out := map[string]string{}
	for i := range p.Bundles {
		for _, a := range p.Bundles[i].Agents {
			out[a.Type.TypeName()] = a.Title
		}
	}
	return out
}

// setupAgentName names an agent for its type: the type's own name if it
// is a valid agent name; otherwise one made from it, ended by 8 hex of
// its SHA-256 so that two types made alike stay apart.
func setupAgentName(agentType string) string {
	if checkAgentName(agentType) == nil {
		return agentType
	}
	name := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			return r
		}
		return '-'
	}, strings.ToLower(agentType))
	if name == "" || name[0] < 'a' || name[0] > 'z' {
		name = "a-" + name
	}
	sum := sha256.Sum256([]byte(agentType))
	suffix := "-" + hex.EncodeToString(sum[:4])
	return name[:min(len(name), MaxAgentNameBytes-len(suffix))] + suffix
}

// SetupWorkspace configures a workspace that has no configuration and
// returns it open (ADR 0032, item 15). In order: it checks the input and
// the configuration it makes; writes the key to a secrets file of its own
// in the user's configuration folder, never in the workspace; opens the
// workspace, which takes the store's lock; and only then publishes the
// configuration, never replacing one. A failure before that removes the
// secrets file and leaves no configuration. A failure after it, when the
// published file may not be durable, keeps the secrets file. No error
// holds the key.
func SetupWorkspace(ctx context.Context, p AppProgram, dir string, in SetupInput, stderr io.Writer) (*Workspace, error) { //nolint:gocritic // hugeParam: called once per workspace
	agents, err := in.check(&p)
	if err != nil {
		return nil, err
	}
	w, abs, err := openWorkspaceRoot(&p, dir)
	if err != nil {
		return nil, err
	}
	a, err := newSetupAttempt(ctx, &p, w, abs, &in, agents)
	if err != nil {
		_ = w.Close()
		return nil, err
	}
	ws, published, err := a.run(ctx, stderr)
	if err != nil && !published && a.wrote {
		err = errors.Join(err, removeSecret(a.secrets))
	}
	return ws, err //nolint:wrapcheck // each says what failed
}

// setupAttempt is one attempt to set a workspace up: a valid
// configuration, its file's bytes, and where its key goes, if it has one.
type setupAttempt struct {
	p       *AppProgram
	w       *os.Root
	cfg     *WorkspaceConfig
	abs     string
	secrets string
	key     string
	data    []byte
	// wrote says the attempt created its secrets file, so it is its own to
	// remove.
	wrote bool
}

// newSetupAttempt makes an attempt, having judged everything that can be
// before the key is written anywhere.
func newSetupAttempt(ctx context.Context, p *AppProgram, w *os.Root, abs string, in *SetupInput, agents []SetupAgent) (*setupAttempt, error) {
	if err := notConfigured(w); err != nil {
		return nil, err
	}
	a := &setupAttempt{p: p, w: w, abs: abs, key: in.Key}
	var err error
	if a.secrets, err = p.secretsPath(abs, in.Key); err != nil {
		return nil, err
	}
	o, err := p.Setup()
	if err != nil {
		return nil, err
	}
	bound, err := boundFolders(ctx, w, abs)
	if err != nil {
		return nil, err
	}
	folders, err := setupFolders(w, o.Agents, p.titles(), bound)
	if err != nil {
		return nil, err
	}
	if a.cfg, a.data, err = in.config(agents, folders, a.secrets); err != nil {
		return nil, err
	}
	if err = a.cfg.Validate(p); err != nil {
		return nil, fmt.Errorf("standalone: the configuration is invalid:\n%w", err)
	}
	if a.secrets == "" {
		return a, nil
	}
	if err = credentialsOutside(a.secrets, abs); err != nil {
		return nil, err
	}
	if err = prepareSecretsFolder(filepath.Dir(a.secrets)); err != nil {
		return nil, err
	}
	return a, nil
}

// run writes the key, opens the workspace and publishes its
// configuration. It closes the workspace it does not return, and reports
// whether the configuration was put in place.
func (a *setupAttempt) run(ctx context.Context, stderr io.Writer) (_ *Workspace, published bool, err error) {
	if a.secrets != "" {
		a.wrote, err = writeSecret(a.secrets, a.key)
	}
	if err == nil {
		err = a.p.setupReached(setupSecret)
	}
	if err != nil {
		_ = a.w.Close()
		return nil, false, err
	}
	ws, err := openWorkspace(ctx, a.p, a.w, a.abs, a.cfg, stderr, func() error { return notConfigured(a.w) })
	if err != nil {
		return nil, false, err
	}
	if err = a.p.setupReached(setupOpened); err == nil {
		published, err = ws.publish(a.p, a.data)
	}
	if err != nil {
		_ = ws.Close()
		return nil, published, err
	}
	return ws, true, nil
}

func (p *AppProgram) setupReached(point string) error {
	if p.setupAt == nil {
		return nil
	}
	return p.setupAt(point)
}

// check checks the input, reporting every problem, none quoting the key,
// and returns the chosen agents.
func (in *SetupInput) check(p *AppProgram) ([]SetupAgent, error) {
	o, err := p.Setup()
	if err != nil {
		return nil, err
	}
	agents, aerr := in.chosen(o.Agents)
	if err := errors.Join(in.checkModel(o.Providers), aerr); err != nil {
		return nil, err //nolint:wrapcheck // each says what to do
	}
	return agents, nil
}

// ModelHoldsKey reports whether the key was also given in the model's
// name, which is written to the workspace and shown: a page must not show
// that name again.
func (in *SetupInput) ModelHoldsKey() bool {
	return in.Key != "" && strings.Contains(in.Model, in.Key)
}

func (in *SetupInput) checkModel(providers []SetupProvider) error {
	var errs []error
	i := slices.IndexFunc(providers, func(p SetupProvider) bool { return p.ID == in.Provider })
	if i < 0 {
		errs = append(errs, errors.New("choose a model provider"))
	}
	if in.Model == "" || len(in.Model) > maxSetupModel || !utf8.ValidString(in.Model) ||
		strings.ContainsFunc(in.Model, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) }) {
		errs = append(errs, errors.New("name the model as its provider spells it, without spaces"))
	}
	if in.ModelHoldsKey() {
		errs = append(errs, errors.New("the API key was given as the model's name: name the model"))
	}
	switch {
	case in.Key == "" && i >= 0 && providers[i].NeedsKey:
		errs = append(errs, errors.New("give the API key"))
	case len(in.Key) > maxSetupKey || strings.ContainsFunc(in.Key, func(r rune) bool { return r <= ' ' || r > '~' }):
		errs = append(errs, errors.New("the API key has a space or a character no key has, or is too long: copy it again"))
	}
	return errors.Join(errs...) //nolint:wrapcheck // each says what to do
}

// chosen are the agents the input names, in the program's order.
func (in *SetupInput) chosen(all []SetupAgent) ([]SetupAgent, error) {
	chosen := map[string]bool{}
	for _, name := range in.Agents {
		if chosen[name] {
			return nil, errors.New("an agent is chosen twice")
		}
		chosen[name] = true
	}
	var agents []SetupAgent
	for _, a := range all {
		if chosen[a.Name] {
			agents = append(agents, a)
		}
	}
	switch {
	case len(chosen) == 0:
		return nil, errors.New("choose at least one agent")
	case len(agents) != len(chosen):
		return nil, errors.New("a chosen agent is not one this program has")
	}
	return agents, nil
}

// config is the configuration the input makes and its file's bytes: it is
// parsed back from them, so what is opened is what is published.
func (in *SetupInput) config(agents []SetupAgent, folders map[string]string, secrets string) (*WorkspaceConfig, []byte, error) {
	c := WorkspaceConfig{Agents: map[string]AgentConfig{}}
	c.Model = &ModelConfig{Provider: in.Provider, Name: in.Model, Timeout: Duration(setupModelTimeout)}
	if secrets != "" {
		c.Model.Credential, c.Credentials.File = setupCredential, secrets
	}
	c.Telemetry.Sink = SinkStore
	for _, a := range agents {
		// The folder is stated, since the bindings fix it and a bundle's
		// title may change; the instance configuration is not, so it
		// follows the bundle's default.
		c.Agents[a.Name] = AgentConfig{AgentType: a.Type, DisplayName: folders[a.Name], Trigger: AgentTrigger{Kind: agent.TriggerFolder}}
	}
	data, err := json.MarshalIndent(&c, "", "  ")
	if err != nil {
		return nil, nil, fmt.Errorf("standalone: encode the configuration: %w", err)
	}
	data = append(data, '\n')
	if len(data) > maxConfigBytes {
		// What the next start reads, so never more than it will.
		return nil, nil, fmt.Errorf("standalone: the configuration would be %d bytes, over %d", len(data), maxConfigBytes)
	}
	cfg, err := ParseWorkspaceConfig(data)
	if err != nil {
		return nil, nil, fmt.Errorf("standalone: %w", err)
	}
	return cfg, data, nil
}

// notConfigured refuses a workspace with anything at its configuration's
// name.
func notConfigured(w *os.Root) error {
	_, err := w.Lstat(workspaceConfig)
	switch {
	case err == nil:
		return ErrConfigured
	case errors.Is(err, fs.ErrNotExist):
		return nil
	}
	return fmt.Errorf("standalone: workspace: %w", err)
}

// publish makes data the workspace's configuration, durably and without
// replacing one. It reports whether the file was put in place, which it
// may be beside an error: then it may not be durable.
func (ws *Workspace) publish(p *AppProgram, data []byte) (published bool, err error) {
	tmp := tempName(workspaceHidden)
	f, err := ws.w.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false, fmt.Errorf("standalone: write the configuration: %w", err)
	}
	defer func() { _ = ws.w.Remove(tmp) }()
	if err = writeSynced(f, data); err != nil {
		return false, fmt.Errorf("standalone: write the configuration: %w", err)
	}
	err = ws.w.Link(tmp, workspaceConfig)
	if errors.Is(err, fs.ErrExist) {
		return false, ErrConfigured
	}
	if err != nil {
		return false, fmt.Errorf("standalone: publish the configuration: %w", err)
	}
	if err = p.setupReached(setupLinked); err == nil {
		err = syncDir(ws.w, workspaceHidden)
	}
	if err != nil {
		return true, fmt.Errorf("standalone: the configuration was written but may not survive a power loss; restart to use it: %w", err)
	}
	return true, nil
}

// writeSynced writes data to f, syncs it and closes it.
func writeSynced(f *os.File, data []byte) error {
	_, err := f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err //nolint:wrapcheck // the caller says what it wrote
}

// secretsPath is a secrets file's path for one attempt to set up the
// workspace at abs (ADR 0032, item 17), or none without a key.
func (p *AppProgram) secretsPath(abs, key string) (string, error) {
	if key == "" {
		return "", nil
	}
	base := p.configDir
	if base == nil {
		base = os.UserConfigDir
	}
	dir, err := base()
	if err != nil {
		return "", fmt.Errorf("standalone: no user configuration folder for the API key: %w", err)
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("standalone: the user configuration folder %q is not an absolute path", dir)
	}
	sum := sha256.Sum256([]byte(abs))
	var attempt [8]byte
	_, _ = rand.Read(attempt[:])
	return filepath.Join(dir, secretsFolder, "workspace-"+hex.EncodeToString(sum[:8])+"-"+hex.EncodeToString(attempt[:])+".json"), nil
}

// prepareSecretsFolder makes the secrets folder and any missing parents,
// owner-only, and refuses one that is a link, not a directory or open to
// others. Every directory on its path is then synced, made now or found:
// an earlier attempt may have made it and been stopped. One the user may
// not open is skipped: this user's attempts made nothing in it.
func prepareSecretsFolder(dir string) error {
	var chain []string
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		chain = append([]string{d}, chain...)
		if filepath.Dir(d) == d {
			break
		}
	}
	for _, d := range chain {
		if err := os.Mkdir(d, 0o700); err != nil {
			if fi, serr := os.Stat(d); serr != nil || !fi.IsDir() {
				return fmt.Errorf("standalone: the folder for the API key: %w", err)
			}
		}
	}
	fi, err := os.Lstat(dir)
	switch {
	case err != nil:
		return fmt.Errorf("standalone: the folder for the API key: %w", err)
	case !fi.IsDir():
		return fmt.Errorf("standalone: %s is not a directory (a symbolic link is refused)", dir)
	case fi.Mode().Perm()&0o077 != 0:
		return fmt.Errorf("standalone: %s is accessible to others (mode %#o); make it owner-only (chmod 700)", dir, fi.Mode().Perm())
	}
	for _, d := range chain {
		if err := syncFolder(d); err != nil && !errors.Is(err, fs.ErrPermission) {
			return err
		}
	}
	return nil
}

// syncFolder syncs a directory by its path.
func syncFolder(dir string) error {
	f, err := os.Open(dir) //nolint:gosec // G304: the user's own configuration folder
	if err != nil {
		return fmt.Errorf("standalone: sync %s: %w", dir, err)
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("standalone: sync %s: %w", dir, err)
	}
	return nil
}

// writeSecret writes the key to a new secrets file, owner-only, durable
// with its name. It reports whether it created the file, which it may have
// beside an error.
func writeSecret(file, key string) (created bool, err error) {
	data, err := json.Marshal(map[string]string{setupCredential: key})
	if err != nil {
		return false, errors.New("standalone: the API key does not encode")
	}
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: the attempt's own file
	if err != nil {
		return false, fmt.Errorf("standalone: store the API key: %w", err)
	}
	if err := writeSynced(f, append(data, '\n')); err != nil {
		return true, fmt.Errorf("standalone: store the API key: %w", err)
	}
	return true, syncFolder(filepath.Dir(file))
}

// removeSecret removes a failed attempt's secrets file.
func removeSecret(file string) error {
	if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("standalone: the API key is left in %s: remove it: %w", file, err)
	}
	return syncFolder(filepath.Dir(file))
}
