package standalone

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/SnapdragonPartners/maestro-llms/llms"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/bundle"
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
	// Agents are the agent types to configure, of SetupOptions.Agents.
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
	// Name and DisplayName are what setup calls it: its name in the
	// configuration and its folder.
	Name, DisplayName string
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
			o.Agents = append(o.Agents, SetupAgent{Type: t, Bundle: b.Name, Name: name, DisplayName: setupFolder(a.Title, name, o.Agents)})
		}
	}
	return o, nil
}

// foldingAccent is the one combining mark that case folding makes a
// letter: what the marks beside it then belong to depends on the order a
// volume normalizes and folds in.
const foldingAccent = '\u0345'

// folderSkeleton is the same for any two names a volume may take for one,
// whatever it ignores of case, of how an accented letter is spelled, and
// of characters that do not show: a name's ASCII characters, lowercase,
// without the letters accents follow. Names that only look alike share it
// too, which costs a longer folder name and no more. It does not hold for
// a name with foldingAccent, which setup does not use.
func folderSkeleton(name string) string {
	out := make([]byte, 0, len(name))
	marked := true // whether the last letter is gone already, or there is none
	for _, r := range name {
		ascii := asciiFold(r)
		switch {
		case unicode.In(r, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector):
			// Not there, to a volume that ignores it.
		case unicode.Is(unicode.M, r):
			if !marked {
				out, marked = out[:len(out)-1], true
			}
		case ascii != "":
			// U+1E9A folds to a letter and a mark of its own, which any
			// accent after it belongs to.
			out, marked = append(out, ascii...), r == '\u1e9a'
		default:
			marked = true
		}
	}
	return string(out)
}

// asciiFold is the ASCII a character becomes, if it does, when case is
// folded or its spelling normalized: every such character is here.
func asciiFold(r rune) string {
	switch r {
	case '\u212a': // the Kelvin sign
		return "k"
	case '\u017f': // the long s
		return "s"
	case '\u00df', '\u1e9e': // sharp s
		return "ss"
	case '\u0149': // n after an apostrophe
		return "n"
	case '\ufb00':
		return "ff"
	case '\ufb01':
		return "fi"
	case '\ufb02':
		return "fl"
	case '\ufb03':
		return "ffi"
	case '\ufb04':
		return "ffl"
	case '\ufb05', '\ufb06':
		return "st"
	case '\u1e9a': // a with a half ring after it
		return "a"
	case '\u037e': // the Greek question mark
		return ";"
	case '\u1fef': // the Greek varia
		return "`"
	}
	if r < utf8.RuneSelf {
		return strings.ToLower(string(r))
	}
	return ""
}

// setupFolder names an agent's folder: its title, or, when that is taken
// (as the configuration or a volume compares folders) or it has none, the first free
// and valid of the title with its name, its name, and its name numbered.
func setupFolder(title, name string, taken []SetupAgent) string {
	free := func(folder string) bool {
		return bundle.ValidFolderName(folder) == nil && !strings.ContainsRune(folder, foldingAccent) &&
			folderSkeleton(folder) != workspaceHidden && // the host's own folder
			!slices.ContainsFunc(taken, func(a SetupAgent) bool {
				return strings.EqualFold(a.DisplayName, folder) || folderSkeleton(a.DisplayName) == folderSkeleton(folder)
			})
	}
	if title != "" {
		for _, folder := range []string{title, title + " (" + name + ")"} {
			if free(folder) {
				return folder
			}
		}
	}
	folder := name
	for n := 2; !free(folder); n++ {
		folder = fmt.Sprintf("%s (%d)", name, n)
	}
	return folder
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
	a, err := newSetupAttempt(&p, w, abs, &in, agents)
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
func newSetupAttempt(p *AppProgram, w *os.Root, abs string, in *SetupInput, agents []SetupAgent) (*setupAttempt, error) {
	if err := notConfigured(w); err != nil {
		return nil, err
	}
	a := &setupAttempt{p: p, w: w, abs: abs, key: in.Key}
	var err error
	if a.secrets, err = p.secretsPath(abs, in.Key); err != nil {
		return nil, err
	}
	if a.cfg, a.data, err = in.config(agents, a.secrets); err != nil {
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
	for _, t := range in.Agents {
		if chosen[t] {
			return nil, errors.New("an agent is chosen twice")
		}
		chosen[t] = true
	}
	var agents []SetupAgent
	for _, a := range all {
		if chosen[a.Type] {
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
func (in *SetupInput) config(agents []SetupAgent, secrets string) (*WorkspaceConfig, []byte, error) {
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
		c.Agents[a.Name] = AgentConfig{AgentType: a.Type, DisplayName: a.DisplayName, Trigger: AgentTrigger{Kind: agent.TriggerFolder}}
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
