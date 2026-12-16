package standalone

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"

	"github.com/SnapdragonPartners/maestro-agents/regularfile"
)

// openInRoot opens a regular file in a folder the app host holds as an
// os.Root (ADR 0032, item 9): never outside the root, never through a
// final symbolic link, never blocking on a FIFO or device, and only the
// file looked up. os.Root follows a final link even with O_NOFOLLOW, so
// the name is looked up without following it first, and the descriptor
// opened must be that file (os.SameFile). A link is refused with
// syscall.ELOOP and any other non-regular file with
// regularfile.ErrNotRegular, as regularfile.Open refuses them; a file
// replaced between the lookup and the open is neither, so a run's read of
// its input is tried again.
func openInRoot(r *os.Root, name string) (*os.File, error) {
	fi, err := r.Lstat(name)
	if err != nil {
		return nil, err //nolint:wrapcheck // the PathError names the file
	}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return nil, &fs.PathError{Op: "open", Path: name, Err: syscall.ELOOP}
	case !fi.Mode().IsRegular():
		return nil, fmt.Errorf("%s is %w", name, regularfile.ErrNotRegular)
	}
	f, err := r.OpenFile(name, os.O_RDONLY|openFlagNonblock, 0)
	if err != nil {
		return nil, err //nolint:wrapcheck // the PathError names the file
	}
	if f, err = regularfile.Check(f, name); err != nil {
		return nil, err //nolint:wrapcheck // names the file
	}
	if err := isFile(f, fi, name); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// isFile refuses an open file that is not the one looked up.
func isFile(f *os.File, want fs.FileInfo, name string) error {
	got, err := f.Stat()
	if err != nil {
		return fmt.Errorf("check %s: %w", name, err)
	}
	if !os.SameFile(want, got) {
		return fmt.Errorf("%s was replaced while it was opened", name)
	}
	return nil
}
