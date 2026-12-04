package cmd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// privateFile is a local file that holds data only its owner may read: the
// .env file and the upload ledger. Both live in directories other people may
// be able to write to, so a file already at the path is never written to in
// place. It must be a regular file owned by the current user (symlinks are
// not followed), and updates go to a new owner-only file that is renamed over
// it, but only if the path still names the file that was read.
type privateFile struct {
	path string
	info fs.FileInfo // of the file that was read; nil if there was none
}

// readPrivateFile reads path. A missing file is not an error: it returns no
// data, and a later write creates the file.
func readPrivateFile(path string) (*privateFile, []byte, error) {
	f, err := openPrivate(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &privateFile{path: path}, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("refusing to use %s: not a regular file", path)
	}
	if err := checkOwner(path, fi); err != nil {
		return nil, nil, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, nil, err
	}
	return &privateFile{path: path, info: fi}, data, nil
}

func (p *privateFile) exists() bool { return p.info != nil }

// write replaces the file with data, readable and writable only by the
// current user.
func (p *privateFile) write(data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(p.path), "."+filepath.Base(p.path)+".*.tmp")
	if err != nil {
		return err
	}
	renamed := false
	defer func() {
		if !renamed {
			tmp.Close()
			os.Remove(tmp.Name())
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
	if err := p.unchanged(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), p.path); err != nil {
		return err
	}
	renamed = true
	return nil
}

// unchanged checks that the path still names the file that was read. The
// type and owner are checked too because the file's inode number can be
// reused once it is deleted.
func (p *privateFile) unchanged() error {
	fi, err := os.Lstat(p.path)
	switch {
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return err
	case err != nil && p.info == nil:
		return nil
	case err == nil && p.info != nil && os.SameFile(p.info, fi) &&
		fi.Mode().IsRegular() && checkOwner(p.path, fi) == nil:
		return nil
	}
	return fmt.Errorf("refusing to replace %s: it changed after it was read", p.path)
}
