//go:build unix

package cmd

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// openPrivate opens path for reading without following a symlink. O_NONBLOCK
// keeps a FIFO at the path from blocking the open; it is rejected afterwards
// as not a regular file.
func openPrivate(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, fmt.Errorf("refusing to use %s: it is a symbolic link", path)
	}
	return f, err
}

func checkOwner(path string, fi fs.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("refusing to use %s: it is owned by another user", path)
	}
	return nil
}
