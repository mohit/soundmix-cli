//go:build unix

package cmd

import (
	"fmt"
	"os"
	"syscall"
)

// openOwnedFile opens path for reading without following a symlink or
// blocking on a fifo, and returns it only if it is a regular file owned by
// the current user. The checks are made on the opened descriptor, so they
// describe the file that is actually read.
func openOwnedFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if fi, lerr := os.Lstat(path); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%s is a symbolic link; refusing to use it (use the real file's path instead)", path)
		}
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s is not a regular file; refusing to use it", path)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
		f.Close()
		return nil, fmt.Errorf("%s is owned by another user; refusing to use it", path)
	}
	return f, nil
}
