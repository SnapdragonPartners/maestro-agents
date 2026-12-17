//go:build !unix

package standalone

import "io/fs"

// soleLink reports whether a file has no other hard link; here it cannot
// tell, and the app host does not run.
func soleLink(fs.FileInfo) bool { return false }
