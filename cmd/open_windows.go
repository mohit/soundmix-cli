//go:build windows

package cmd

import (
	"errors"
	"io/fs"
	"os"
)

// openNoFollow opens path without following a symbolic link in its last
// component. Windows has no O_NOFOLLOW, so the file seen by Lstat must be
// the file that was opened.
func openNoFollow(path string, flag int, perm os.FileMode) (*os.File, error) {
	before, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) && flag&os.O_CREATE != 0 {
		return os.OpenFile(path, flag|os.O_EXCL, perm)
	}
	if err != nil {
		return nil, err
	}
	if before.Mode()&fs.ModeSymlink != 0 {
		return nil, &fs.PathError{Op: "open", Path: path, Err: errSymlink}
	}
	if flag&os.O_EXCL != 0 {
		return os.OpenFile(path, flag, perm)
	}
	f, err := os.OpenFile(path, flag&^os.O_CREATE, perm)
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !os.SameFile(before, after) {
		f.Close()
		return nil, &fs.PathError{Op: "open", Path: path, Err: errors.New("file changed while opening it")}
	}
	return f, nil
}
