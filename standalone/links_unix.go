//go:build unix

package standalone

import (
	"io/fs"
	"syscall"
)

// soleLink reports whether a file has no other hard link.
func soleLink(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1
}
