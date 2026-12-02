//go:build !linux

package cmd

import "testing"

// dirWatch is a no-op off Linux. The file bytes and symlink checks in the
// ledger path tests still run; only the "rewritten then restored" signal
// depends on the Linux watcher.
type dirWatch struct{}

func watchDir(t *testing.T, dir string) dirWatch {
	t.Helper()
	return dirWatch{}
}

func (dirWatch) names() []string { return nil }
