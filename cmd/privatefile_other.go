//go:build !unix

package cmd

import (
	"fmt"
	"os"
)

// openOwnedFile opens path for reading and returns it only if it is a
// regular file. File ownership isn't checked on this platform.
func openOwnedFile(path string) (*os.File, error) {
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s is a symbolic link; refusing to use it (use the real file's path instead)", path)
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
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s is not a regular file; refusing to use it", path)
	}
	return f, nil
}
