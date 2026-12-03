package standalone

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/regularfile"
)

// The standalone host's input sources (ADR 0031, item 6).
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
// link.
type folderSource struct{ dir string }

func (s folderSource) Open(_ context.Context, req *agent.InputOpen) (io.ReadCloser, error) {
	key := req.Input.Key
	if s.dir == "" {
		return nil, fmt.Errorf("%w: this host watches no folder", agent.ErrInputNotFound)
	}
	if key == "." || key == ".." || strings.HasPrefix(key, ".") || strings.ContainsRune(key, 0) ||
		strings.ContainsRune(key, '/') || strings.ContainsRune(key, filepath.Separator) || filepath.Base(key) != key {
		return nil, fmt.Errorf("%w: key %q is not a file name the folder watch takes", agent.ErrInputNotFound, key)
	}
	return openInputFile(filepath.Join(s.dir, key), true)
}

// oneShotSource opens a file an operator named, exactly as
// FileTrigger.Read does (ADR 0031, item 6): following a symbolic link,
// taking a dotfile, and opening only a regular file, never hanging on a
// FIFO. A key is an absolute path the host wrote into the run's trigger;
// an agent opens nothing else (agent.Env.OpenInput).
type oneShotSource struct{}

func (oneShotSource) Open(_ context.Context, req *agent.InputOpen) (io.ReadCloser, error) {
	if !filepath.IsAbs(req.Input.Key) {
		return nil, fmt.Errorf("%w: key %q is not an absolute path", agent.ErrInputNotFound, req.Input.Key)
	}
	return openInputFile(req.Input.Key, false)
}

// openInputFile opens an input file, classifying a missing file, or one
// that is no longer a regular file (a symbolic link the folder source
// refuses included), as not found: the run's, since the
// host's inputs stay in place and a file removed or replaced is gone for
// the run. Any other failure (permissions, I/O) is transient.
func openInputFile(path string, noFollow bool) (io.ReadCloser, error) {
	f, err := openRegular(path, noFollow)
	switch {
	case err == nil:
		return f, nil
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, regularfile.ErrNotRegular), errors.Is(err, syscall.ELOOP):
		return nil, fmt.Errorf("%w: %w", agent.ErrInputNotFound, err)
	}
	return nil, err
}

// inputSources are the host's input sources, passed on every activation
// whatever the trigger (ADR 0031, item 7), so a one-shot run a watch
// later resumes still opens its input.
func (h *host) inputSources() map[string]agent.InputSource {
	dir := ""
	if h.cfg.Trigger.Kind == agent.TriggerFolder {
		dir = h.cfg.Trigger.Dir
	}
	return map[string]agent.InputSource{sourceFolder: folderSource{dir: dir}, sourceOneShot: oneShotSource{}}
}

// validInputName reports whether a file's base name may stand as an
// input's display name (ADR 0031, item 1).
func validInputName(name string) bool {
	in := agent.Input{Source: sourceFolder, Key: "k", SHA256: strings.Repeat("0", 64), Name: name}
	return in.Check() == nil
}
