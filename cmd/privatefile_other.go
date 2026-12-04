//go:build !unix

package cmd

import (
	"fmt"
	"io/fs"
	"os"
)

// openPrivate opens path for reading, refusing symlinks and other reparse
// points. Without O_NOFOLLOW, the opened file is compared with the one that
// was checked.
func openPrivate(path string) (*os.File, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing to use %s: not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !os.SameFile(before, fi) {
		f.Close()
		return nil, fmt.Errorf("refusing to use %s: it changed while being opened", path)
	}
	return f, nil
}

// checkOwner is a no-op here: access is governed by ACLs, not a uid.
func checkOwner(string, fs.FileInfo) error { return nil }
