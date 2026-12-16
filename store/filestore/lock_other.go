//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package filestore

import "os"

func lockFile(*os.File) error { return errUnsupported }

func unlockFile(*os.File) error { return nil }

// openNonblock is none here, where the store cannot open at all.
const openNonblock = 0
