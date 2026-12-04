//go:build unix

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Ledger updates all go through ledger.save, which calls os.WriteFile.
// os.WriteFile applies its permission argument only when it creates a file,
// and it follows a symlink already at that path. These tests are the spec
// for closing that gap. They fail while a planted ledger keeps its mode or
// inode, or while a symlink is followed.
//
// uploads list, uploads get, and uploads quota only read the ledger. They
// do not share this write.

const (
	plantedLedgerBody = "{}"
	plantedShowKey    = "/dj/friday-mix/"
)

type ledgerOp struct {
	name    string
	args    []string
	wantKey bool
	wantVis string
	wantAbs bool
}

func ledgerAttackOps(mp3 string) []ledgerOp {
	when := "2030-11-21T14:05:00Z"
	return []ledgerOp{
		{name: "create-unlisted", args: []string{"uploads", "create", mp3, "--name", "Friday Mix", "--unlisted", "-q"}, wantKey: true, wantVis: stUnlisted, wantAbs: true},
		{name: "create-scheduled", args: []string{"uploads", "create", mp3, "--name", "Friday Mix", "--publish-date", when, "-q"}, wantKey: true, wantVis: stScheduled, wantAbs: true},
		{name: "edit-unlisted", args: []string{"uploads", "edit", "dj/friday-mix", "--unlisted"}, wantKey: true, wantVis: stUnlisted},
		{name: "edit-name", args: []string{"uploads", "edit", "dj/friday-mix", "--name", "Renamed"}},
		{name: "edit-scheduled", args: []string{"uploads", "edit", "dj/friday-mix", "--publish-date", when}, wantKey: true, wantVis: stScheduled},
		{name: "publish", args: []string{"uploads", "publish", "dj/friday-mix"}, wantKey: true, wantVis: stPublic},
		{name: "unpublish", args: []string{"uploads", "unpublish", "dj/friday-mix"}, wantKey: true, wantVis: stDraft},
		{name: "unlist", args: []string{"uploads", "unlist", "dj/friday-mix"}, wantKey: true, wantVis: stUnlisted},
		{name: "delete", args: []string{"uploads", "delete", "dj/friday-mix", "--yes"}},
	}
}

type fileIdent struct {
	dev  uint64
	ino  uint64
	mode os.FileMode
	uid  uint32
	body string
}

func identify(t *testing.T, path string) fileIdent {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("lstat %s: no stat_t", path)
	}
	id := fileIdent{dev: uint64(st.Dev), ino: st.Ino, mode: fi.Mode(), uid: st.Uid}
	if fi.Mode().IsRegular() {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		id.body = string(b)
	}
	return id
}

func (a fileIdent) same(b fileIdent) bool {
	return a.dev == b.dev && a.ino == b.ino && a.mode == b.mode && a.uid == b.uid && a.body == b.body
}

func plantRegular(t *testing.T, path string, mode os.FileMode) (hardlink string, before fileIdent) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(plantedLedgerBody), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	hardlink = path + ".inode"
	if err := os.Link(path, hardlink); err != nil {
		t.Fatal(err)
	}
	return hardlink, identify(t, hardlink)
}

func plantSymlink(t *testing.T, link, target string) fileIdent {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(plantedLedgerBody), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	return identify(t, target)
}

func runLedgerOp(t *testing.T, dir string, args ...string) {
	t.Helper()
	api := newFakeAPI(t)
	code, stdout, stderr := runCLI(t, dir, api, "", args...)
	if code != 0 {
		t.Fatalf("exit %d\nstderr: %s\nstdout: %s", code, stderr, stdout)
	}
}

func assertOwnerOnly(t *testing.T, path string) fileIdent {
	t.Helper()
	id := identify(t, path)
	if !id.mode.IsRegular() {
		t.Fatalf("%s is %v, want a regular file", path, id.mode)
	}
	if id.uid != uint32(os.Getuid()) {
		t.Fatalf("%s owner %d, want %d", path, id.uid, os.Getuid())
	}
	perm := id.mode.Perm()
	if perm&0o077 != 0 || perm&0o600 != 0o600 {
		t.Fatalf("%s mode %o, want owner read/write and no group or other bits", path, perm)
	}
	return id
}

// reachableSecrets lists files under dir that contain secret and are not a
// regular file owned by the current user with no group or other permissions.
func reachableSecrets(t *testing.T, dir, secret string) []string {
	t.Helper()
	var hits []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		fi, lerr := os.Lstat(path)
		if lerr != nil {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil || !strings.Contains(string(b), secret) {
			return nil
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		ownerOnly := ok && fi.Mode().IsRegular() && st.Uid == uint32(os.Getuid()) && fi.Mode().Perm()&0o077 == 0
		if !ownerOnly {
			hits = append(hits, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

func TestNewLedgerFileIsOwnerOnly(t *testing.T) {
	t.Setenv(envLedger, "")
	dir := t.TempDir()
	mp3 := fakeMP3(t, dir, 30*time.Minute)
	runLedgerOp(t, dir, "uploads", "create", mp3, "--name", "Friday Mix", "--unlisted", "-q")
	id := assertOwnerOnly(t, filepath.Join(dir, ".soundmix-uploads.json"))
	abs, err := filepath.Abs(mp3)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(id.body, plantedShowKey) || !strings.Contains(id.body, `"`+stUnlisted+`"`) || !strings.Contains(id.body, abs) {
		t.Fatalf("new ledger missing the unlisted show record")
	}
}

func TestPlantedLedgerDoesNotKeepCallerInodeOrMode(t *testing.T) {
	ops := ledgerAttackOps("placeholder")
	for _, mode := range []os.FileMode{0o666, 0o644} {
		for i := range ops {
			mode, i := mode, i
			t.Run(fmt.Sprintf("%s/%o", ops[i].name, mode.Perm()), func(t *testing.T) {
				t.Setenv(envLedger, "")
				dir := t.TempDir()
				if err := os.Chmod(dir, 0o777); err != nil {
					t.Fatal(err)
				}
				mp3 := fakeMP3(t, dir, 30*time.Minute)
				op := ledgerAttackOps(mp3)[i]
				ledger := filepath.Join(dir, ".soundmix-uploads.json")
				hard, before := plantRegular(t, ledger, mode)
				abs, err := filepath.Abs(mp3)
				if err != nil {
					t.Fatal(err)
				}
				runLedgerOp(t, dir, op.args...)
				if !before.same(identify(t, hard)) {
					t.Fatalf("wrote into the pre-created ledger inode; its mode stayed %o and a hard link can read the new bytes", mode.Perm())
				}
				updated := assertOwnerOnly(t, ledger)
				if updated.dev == before.dev && updated.ino == before.ino {
					t.Fatal("updated the pre-created inode instead of replacing it")
				}
				if op.wantKey && !strings.Contains(updated.body, plantedShowKey) {
					t.Fatal("owner-only ledger is missing the show key")
				}
				if op.wantVis != "" && !strings.Contains(updated.body, `"`+op.wantVis+`"`) {
					t.Fatalf("owner-only ledger is missing visibility %s", op.wantVis)
				}
				if op.wantAbs && !strings.Contains(updated.body, abs) {
					t.Fatal("owner-only ledger is missing the absolute audio path")
				}
				if hits := reachableSecrets(t, dir, plantedShowKey); len(hits) > 0 {
					t.Fatalf("show key is not owner-only: %v", hits)
				}
				if op.wantAbs {
					if hits := reachableSecrets(t, dir, abs); len(hits) > 0 {
						t.Fatalf("audio path is not owner-only: %v", hits)
					}
				}
			})
		}
	}
}

func TestPlantedLedgerSymlinkIsNotFollowed(t *testing.T) {
	ops := ledgerAttackOps("placeholder")
	for i := range ops {
		i := i
		t.Run(ops[i].name, func(t *testing.T) {
			t.Setenv(envLedger, "")
			dir := t.TempDir()
			mp3 := fakeMP3(t, dir, 30*time.Minute)
			op := ledgerAttackOps(mp3)[i]
			ledger := filepath.Join(dir, ".soundmix-uploads.json")
			target := filepath.Join(dir, "attacker", "capture.json")
			before := plantSymlink(t, ledger, target)
			runLedgerOp(t, dir, op.args...)
			if !before.same(identify(t, target)) {
				t.Fatalf("write followed the ledger symlink into %s", target)
			}
			link, err := os.Lstat(ledger)
			if err != nil {
				t.Fatal(err)
			}
			if link.Mode()&os.ModeSymlink == 0 {
				t.Fatal("ledger symlink was removed or replaced")
			}
			if hits := reachableSecrets(t, dir, plantedShowKey); len(hits) > 0 {
				t.Fatalf("show key leaked via %v", hits)
			}
		})
	}
}

func TestPlantedCustomLedgerPath(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	mp3 := fakeMP3(t, dir, 30*time.Minute)
	custom := filepath.Join(dir, "shared", "record.json")
	hard, before := plantRegular(t, custom, 0o666)
	t.Setenv(envLedger, custom)
	runLedgerOp(t, dir, "uploads", "create", mp3, "--name", "Friday Mix", "--unlisted", "-q")
	if !before.same(identify(t, hard)) {
		t.Fatal("MIXCLOUD_LEDGER write updated the pre-created inode")
	}
	updated := assertOwnerOnly(t, custom)
	abs, err := filepath.Abs(mp3)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(updated.body, plantedShowKey) || !strings.Contains(updated.body, abs) {
		t.Fatal("custom ledger is missing the unlisted show record")
	}
}
