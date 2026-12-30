//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package buffer

import "os"

// lockDir does nothing on systems without flock.
func lockDir(string) (*os.File, error) { return nil, nil }
