package standalone

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
)

// The workspace's file I/O (ADR 0032, items 7, 9 and 11): every operation
// goes through the workspace's os.Root, so nothing the host reads or
// writes is outside the workspace; a folder the host uses is a directory,
// never a link; and every entry it creates is synced with its parent
// before anything relies on it. Within the workspace these are sanity
// checks, not guarantees against its own user (the ADR's threat model).

// tempPrefix starts every temporary file the host makes in the workspace:
// a name reserved for the host (ADR 0032, item 11), followed by 32
// lowercase hex digits and, for the link probe's second name, "-link".
// Only names of exactly that form are reclaimed, so an operator's own
// dotfile is never taken for one.
const tempPrefix = ".maestro-agents-tmp-"

// tempRandomBytes is a temporary name's randomness.
const tempRandomBytes = 16

// workspaceDirPerm is the mode of every directory the host creates.
const workspaceDirPerm = 0o700

// ensureDir makes rel a directory under w, creating it owner-only if
// absent, and refuses one that exists as anything else, a symbolic link
// included. It syncs the directory and its parent whether it created it
// or found it, so one an interrupted open created and never synced is
// durable before anything relies on it (as filestore's createRoot does).
func ensureDir(w *os.Root, rel string) error {
	fi, err := w.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		if err = w.Mkdir(rel, workspaceDirPerm); err != nil && !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("create %s: %w", rel, err)
		}
		fi, err = w.Lstat(rel)
	}
	if err != nil {
		return fmt.Errorf("check %s: %w", rel, err)
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("%s is not a directory (a symbolic link is refused)", rel)
	}
	if err = syncDir(w, rel); err != nil {
		return err
	}
	return syncDir(w, path.Dir(rel))
}

// syncDir syncs a directory under w, so the entries made in it survive a
// crash.
func syncDir(w *os.Root, rel string) error {
	d, err := w.Open(rel)
	if err != nil {
		return fmt.Errorf("open %s to sync: %w", rel, err)
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("sync %s: %w", rel, err)
	}
	return nil
}

// tempName is a fresh temporary dotfile's name in dir.
func tempName(dir string) string {
	var b [tempRandomBytes]byte
	_, _ = rand.Read(b[:])
	return path.Join(dir, tempPrefix+hex.EncodeToString(b[:]))
}

// isTempName reports whether a name is one tempName makes, or the link
// probe's second name.
func isTempName(name string) bool {
	rest, ok := strings.CutPrefix(name, tempPrefix)
	if !ok {
		return false
	}
	rest = strings.TrimSuffix(rest, "-link")
	if len(rest) != 2*tempRandomBytes {
		return false
	}
	for i := range len(rest) {
		if c := rest[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// atomicWrite writes data to dir/name under w so no reader ever sees it
// half-written: a temporary file in the same directory, written, synced
// and renamed into place, then the directory synced.
func atomicWrite(w *os.Root, dir, name string, data []byte) error {
	tmp := tempName(dir)
	f, err := w.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", tmp, err)
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = w.Rename(tmp, path.Join(dir, name))
	}
	if err != nil {
		_ = w.Remove(tmp)
		return fmt.Errorf("write %s: %w", path.Join(dir, name), err)
	}
	return syncDir(w, dir)
}

// removeSynced removes dir/name under w, if present, and syncs dir.
func removeSynced(w *os.Root, dir, name string) error {
	if err := w.Remove(path.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path.Join(dir, name), err)
	}
	return syncDir(w, dir)
}

// probeLinks refuses a folder that cannot take a hard link from the
// staging folder, as the Outputs copy makes them (ADR 0032, item 11): a
// volume without them (exFAT, say), or another volume.
func probeLinks(w *os.Root, staging, dir string, link func(r *os.Root, oldname, newname string) error) error {
	tmp := tempName(staging)
	f, err := w.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("probe %s: %w", dir, err)
	}
	_ = f.Close()
	defer func() { _ = w.Remove(tmp) }()
	linked := path.Join(dir, path.Base(tmp)+"-link")
	if err := link(w, tmp, linked); err != nil {
		return fmt.Errorf("the folder %s cannot take hard links from the workspace's control folder, which copying outputs needs (its volume has none, or is another one): %w", dir, err)
	}
	_ = w.Remove(linked)
	return nil
}

// rootLink is os.Root.Link, the probe's and the copy's default.
func rootLink(r *os.Root, oldname, newname string) error { return r.Link(oldname, newname) } //nolint:wrapcheck // the caller names the files

// reclaimTemps removes the temporary dotfiles a process stopped mid-copy
// or mid-write left in dir (ADR 0032, item 11). The caller holds the
// store's lock, so no other host is writing there.
func reclaimTemps(w *os.Root, dir string) error {
	d, err := w.Open(dir)
	if err != nil {
		return fmt.Errorf("open %s: %w", dir, err)
	}
	names, err := d.Readdirnames(-1)
	_ = d.Close()
	if err != nil {
		return fmt.Errorf("list %s: %w", dir, err)
	}
	for _, n := range names {
		if !isTempName(n) {
			continue
		}
		p := path.Join(dir, n)
		if fi, err := w.Lstat(p); err != nil || !fi.Mode().IsRegular() {
			continue // not one of ours
		}
		if err := w.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", p, err)
		}
	}
	return nil
}
