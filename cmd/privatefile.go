package cmd

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// replacePrivateFile replaces the file at path with update(old), where old
// is its current contents (nil if it doesn't exist). The new contents are
// written to a freshly created file in the same directory, readable only by
// the current user, which is then renamed over path. Nothing is ever written
// to the file that was at path, so a symlink, fifo or another user's file
// planted there never receives the data. The existing file is only read if
// it is a regular file owned by the current user (see openOwnedFile).
func replacePrivateFile(path string, update func(old []byte) ([]byte, error)) error {
	var old []byte
	f, err := openOwnedFile(path)
	switch {
	case err == nil:
		old, err = io.ReadAll(f)
		f.Close()
		if err != nil {
			return err
		}
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	data, err := update(old)
	if err != nil {
		return err
	}

	// CreateTemp uses O_CREATE|O_EXCL, so it never opens an existing file
	// or follows a symlink.
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			tmp.Close()
			os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	ok = true
	return nil
}
