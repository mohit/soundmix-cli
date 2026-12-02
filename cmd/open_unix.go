//go:build !windows

package cmd

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// openNoFollow opens path without following a symbolic link in its last
// component. O_NONBLOCK keeps a FIFO planted at path from blocking the open;
// callers reject anything that isn't a regular file.
func openNoFollow(path string, flag int, perm os.FileMode) (*os.File, error) {
	f, err := os.OpenFile(path, flag|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, perm)
	if errors.Is(err, syscall.ELOOP) {
		return nil, &fs.PathError{Op: "open", Path: path, Err: errSymlink}
	}
	return f, err
}
