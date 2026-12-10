package standalone

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/regularfile"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// The standalone host's input sources (ADR 0031, item 7).
const (
	// sourceFolder serves a watched folder's files: a key is a file's
	// base name under the folder.
	sourceFolder = "folder"
	// sourceOneShot serves the files an operator names (`run -input`,
	// Host.RunInput): a key is the absolute path the host hashed.
	sourceOneShot = "one_shot"
)

// folderSource opens a watched folder's files, as the watch hashes them
// (ADR 0017 item 16): a key is a base name, never a dotfile or a path,
// opened under the folder only if it is a regular file and not a symbolic
// link. ADR 0017's host names the folder by path (dir); the app host
// holds its agent's inbox as a root and names the agent's instance
// prefix (ADR 0032, item 9).
type folderSource struct {
	dir    string
	root   *os.Root
	prefix string
}

func (s folderSource) Open(_ context.Context, req *agent.InputOpen) (io.ReadCloser, error) {
	key := req.Input.Key
	if s.dir == "" && s.root == nil {
		return nil, fmt.Errorf("%w: this host watches no folder", agent.ErrInputNotFound)
	}
	if err := fileIdentity(req, s.prefix); err != nil {
		return nil, err
	}
	if key == "." || key == ".." || strings.HasPrefix(key, ".") || strings.ContainsRune(key, 0) ||
		strings.ContainsRune(key, '/') || strings.ContainsRune(key, filepath.Separator) || filepath.Base(key) != key {
		return nil, fmt.Errorf("%w: key %q is not a file name the folder watch takes", agent.ErrInputNotFound, key)
	}
	if s.root != nil {
		f, err := openInRoot(s.root, key)
		return classifyInputOpen(f, err)
	}
	return openInputFile(filepath.Join(s.dir, key), true)
}

// oneShotSource opens a file an operator named, exactly as
// FileTrigger.Read does (ADR 0031, item 7): following a symbolic link,
// taking a dotfile, and opening only a regular file, never hanging on a
// FIFO. A key is an absolute path the host wrote into the run's trigger;
// an agent opens nothing else (agent.Env.OpenInput).
type oneShotSource struct{}

func (oneShotSource) Open(_ context.Context, req *agent.InputOpen) (io.ReadCloser, error) {
	if !filepath.IsAbs(req.Input.Key) {
		return nil, fmt.Errorf("%w: key %q is not an absolute path", agent.ErrInputNotFound, req.Input.Key)
	}
	if err := fileIdentity(req, ""); err != nil {
		return nil, err
	}
	return openInputFile(req.Input.Key, false)
}

// fileIdentity refuses a reference that is not a file run's own: the host
// names a file run's instance for its input's bytes, sha256-<hex> (after
// the agent's prefix on the app host, ADR 0032 item 8), so a reference
// whose digest is not its run's instance was not written by the host. The
// sources are passed only to the host's file runs (inputSources); this is
// the second check.
func fileIdentity(req *agent.InputOpen, prefix string) error {
	if req.Run.Instance != prefix+instanceIDPrefix+req.Input.SHA256 {
		return fmt.Errorf("%w: the reference is not its run's input", agent.ErrInputNotFound)
	}
	return nil
}

// openInputFile opens an input file, classifying a missing file (or a
// parent that is no longer a directory), or one that is no longer a
// regular file (a symbolic link the folder source refuses included), as
// not found: the run's, since the
// host's inputs stay in place and a file removed or replaced is gone for
// the run. Any other failure (permissions, I/O) is transient.
func openInputFile(path string, noFollow bool) (io.ReadCloser, error) {
	return classifyInputOpen(openRegular(path, noFollow))
}

// classifyInputOpen classifies an input file's open as openInputFile says.
func classifyInputOpen(f *os.File, err error) (io.ReadCloser, error) {
	switch {
	case err == nil:
		return f, nil
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR),
		errors.Is(err, regularfile.ErrNotRegular), errors.Is(err, syscall.ELOOP):
		return nil, fmt.Errorf("%w: %w", agent.ErrInputNotFound, err)
	}
	return nil, err
}

// inputSources are the host's input sources for a run of a trigger kind
// (ADR 0031, item 7): both for a folder or one-shot run, whatever this
// host's own trigger, so a one-shot run a watch later resumes still opens
// its input; none for any other run, whose payload a caller wrote (a
// submitted run's), so its "input" can name no host file and fails the
// start's check.
//
// The app host passes only the folder source, only to a run of kind
// folder, which only its watch makes, rooted at the run's agent's inbox
// (ADR 0032, item 9): it takes no operator-named input.
func (h *host) inputSources(run *store.Run, a *agentConf) map[string]agent.InputSource {
	kind := run.TriggerKind
	if h.agents != nil {
		if kind != agent.TriggerFolder || a.inbox == nil {
			return nil
		}
		return map[string]agent.InputSource{sourceFolder: folderSource{root: a.inbox, prefix: a.prefix()}}
	}
	if kind != agent.TriggerFolder && kind != agent.TriggerOneShot {
		return nil
	}
	dir := ""
	if a.trigger.Kind == agent.TriggerFolder {
		dir = a.trigger.Dir
	}
	return map[string]agent.InputSource{sourceFolder: folderSource{dir: dir}, sourceOneShot: oneShotSource{}}
}

// validInputName reports whether a file's base name may stand as an
// input's display name (ADR 0031, item 1).
func validInputName(name string) bool {
	in := agent.Input{Source: sourceFolder, Key: "k", SHA256: strings.Repeat("0", 64), Name: name}
	return in.Check() == nil
}
