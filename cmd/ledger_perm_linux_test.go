//go:build linux

package cmd

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Another local user plants the ledger. sudo is used only to chown that
// file and to read it back as nobody; the CLI still runs as the current user.

// shareDir lets another local user traverse into dir. t.TempDir is created
// under a private parent, so that parent has to be opened up as well.
func shareDir(t *testing.T, dir string) {
	t.Helper()
	parent := filepath.Dir(dir)
	if !strings.HasPrefix(filepath.Base(parent), "Test") {
		t.Fatalf("refusing to widen permissions on %s", parent)
	}
	if err := os.Chmod(parent, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
}

func chownNobody(t *testing.T, symlink bool, paths ...string) {
	t.Helper()
	args := []string{"-n", "chown"}
	if symlink {
		args = append(args, "-h")
	}
	args = append(args, "nobody:nogroup")
	args = append(args, paths...)
	out, err := exec.Command("sudo", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("sudo chown: %v\n%s", err, out)
	}
}

func readAsNobody(t *testing.T, path string) (string, bool) {
	t.Helper()
	out, err := exec.Command("sudo", "-n", "-u", "nobody", "cat", "--", path).Output()
	if err != nil {
		return "", false
	}
	return string(out), true
}

func prepareEnv(t *testing.T, dir string) *fakeAPI {
	t.Helper()
	api := newFakeAPI(t)
	env := filepath.Join(dir, ".env")
	content := fmt.Sprintf("%s=test-token\n%s=%s\n", envToken, envAPIURL, api.URL)
	if err := os.WriteFile(env, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return api
}

// openCreateWatch arms dir so later creates are still queued if this
// process does not read them until after the CLI returns.
func openCreateWatch(t *testing.T, dir string) int {
	t.Helper()
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := syscall.InotifyAddWatch(fd, dir, syscall.IN_CREATE|syscall.IN_MOVED_TO); err != nil {
		syscall.Close(fd)
		t.Fatal(err)
	}
	return fd
}

func drainCreates(fd int) []string {
	defer syscall.Close(fd)
	buf := make([]byte, 4096)
	var got []string
	for {
		n, err := syscall.Read(fd, buf)
		if n <= 0 || err != nil {
			return got
		}
		offset := 0
		for offset+syscall.SizeofInotifyEvent <= n {
			nlen := int(binary.LittleEndian.Uint32(buf[offset+12 : offset+16]))
			start := offset + syscall.SizeofInotifyEvent
			end := start + nlen
			if end > n {
				break
			}
			name := string(bytes.TrimRight(buf[start:end], "\x00"))
			if name != "" {
				got = append(got, name)
			}
			offset = end
		}
	}
}

func runWatched(t *testing.T, dir string, api *fakeAPI, args ...string) []string {
	t.Helper()
	fd := openCreateWatch(t, dir)
	code, stdout, stderr := runCLI(t, dir, api, "", args...)
	created := drainCreates(fd)
	if code != 0 {
		t.Fatalf("exit %d\nstderr: %s\nstdout: %s", code, stderr, stdout)
	}
	return created
}

func TestOtherUserPlantedLedgerIsNotUpdated(t *testing.T) {
	ops := ledgerAttackOps("placeholder")
	for i := range ops {
		i := i
		t.Run(ops[i].name, func(t *testing.T) {
			t.Setenv(envLedger, "")
			dir := t.TempDir()
			shareDir(t, dir)
			mp3 := fakeMP3(t, dir, 30*time.Minute)
			op := ledgerAttackOps(mp3)[i]
			api := prepareEnv(t, dir)
			ledger := filepath.Join(dir, ".soundmix-uploads.json")
			hard, _ := plantRegular(t, ledger, 0o666)
			chownNobody(t, false, ledger)
			before := identify(t, hard)
			if before.uid == uint32(os.Getuid()) {
				t.Fatal("planted ledger is still owned by the current user")
			}
			created := runWatched(t, dir, api, op.args...)
			if len(created) > 0 {
				t.Fatalf("created %v while the ledger belongs to another user", created)
			}
			if !before.same(identify(t, ledger)) || !before.same(identify(t, hard)) {
				t.Fatal("updated a ledger file owned by another user")
			}
			body, ok := readAsNobody(t, hard)
			if !ok {
				t.Fatal("planter could not read the ledger they own")
			}
			if body != plantedLedgerBody || strings.Contains(body, plantedShowKey) {
				t.Fatal("another user read a show record from the ledger they planted")
			}
			envBody, envOK := readAsNobody(t, filepath.Join(dir, ".env"))
			if envOK {
				t.Fatalf("credential file is readable by another user (%d bytes)", len(envBody))
			}
		})
	}
}

func TestOtherUserLedgerSymlinkIsNotFollowed(t *testing.T) {
	ops := ledgerAttackOps("placeholder")
	for i := range ops {
		i := i
		t.Run(ops[i].name, func(t *testing.T) {
			t.Setenv(envLedger, "")
			dir := t.TempDir()
			shareDir(t, dir)
			mp3 := fakeMP3(t, dir, 30*time.Minute)
			op := ledgerAttackOps(mp3)[i]
			api := prepareEnv(t, dir)
			ledger := filepath.Join(dir, ".soundmix-uploads.json")
			target := filepath.Join(dir, "attacker-capture.json")
			before := plantSymlink(t, ledger, target)
			chownNobody(t, false, target)
			chownNobody(t, true, ledger)
			before = identify(t, target)
			created := runWatched(t, dir, api, op.args...)
			if len(created) > 0 {
				t.Fatalf("created %v while the ledger is a symlink", created)
			}
			if !before.same(identify(t, target)) {
				t.Fatal("write followed a symlink planted by another user")
			}
			link, err := os.Lstat(ledger)
			if err != nil {
				t.Fatal(err)
			}
			if link.Mode()&os.ModeSymlink == 0 {
				t.Fatal("ledger symlink was removed or replaced")
			}
			body, ok := readAsNobody(t, target)
			if !ok {
				t.Fatal("planter could not read the symlink target they own")
			}
			if body != plantedLedgerBody || strings.Contains(body, plantedShowKey) {
				t.Fatal("another user read a show record through the planted symlink")
			}
		})
	}
}

func TestLedgerWriteDoesNotFollowSymlinkSwappedBeforeOpen(t *testing.T) {
	if os.Getenv("LEDGER_PTRACE_CHILD") == "1" {
		ptraceLedgerChild()
		os.Exit(0)
	}

	dir := t.TempDir()
	ledger := filepath.Join(dir, ".soundmix-uploads.json")
	canary := filepath.Join(dir, "canary.json")
	if err := os.WriteFile(ledger, []byte(plantedLedgerBody), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(canary, []byte(plantedLedgerBody), 0o666); err != nil {
		t.Fatal(err)
	}
	ledgerHard := ledger + ".inode"
	canaryHard := canary + ".inode"
	if err := os.Link(ledger, ledgerHard); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(canary, canaryHard); err != nil {
		t.Fatal(err)
	}
	ledgerBefore := identify(t, ledgerHard)
	canaryBefore := identify(t, canaryHard)

	logPath := filepath.Join(dir, "child-stderr.txt")
	logf, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer logf.Close()

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	cmd := exec.Command(os.Args[0], "-test.run=^TestLedgerWriteDoesNotFollowSymlinkSwappedBeforeOpen$", "-test.v=false")
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"LEDGER_PTRACE_CHILD=1",
		"LEDGER_DIR=" + dir,
	}
	if cover := os.Getenv("GOCOVERDIR"); cover != "" {
		env = append(env, "GOCOVERDIR="+cover)
	}
	cmd.Env = env
	cmd.Stdout = logf
	cmd.Stderr = logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Ptrace: true, Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	defer cmd.Process.Release()

	timer := time.AfterFunc(20*time.Second, func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	defer timer.Stop()

	var status syscall.WaitStatus
	if _, err := syscall.Wait4(pid, &status, 0, nil); err != nil {
		t.Fatal(err)
	}
	opts := syscall.PTRACE_O_TRACESYSGOOD | syscall.PTRACE_O_TRACECLONE | syscall.PTRACE_O_TRACEFORK | syscall.PTRACE_O_TRACEVFORK | (1 << 20)
	if err := syscall.PtraceSetOptions(pid, opts); err != nil {
		t.Fatal(err)
	}
	if err := syscall.PtraceSyscall(pid, 0); err != nil {
		t.Fatal(err)
	}

	swapped := 0
	for {
		var st syscall.WaitStatus
		wpid, err := syscall.Wait4(-1, &st, syscall.WALL, nil)
		if err != nil {
			if err == syscall.ECHILD {
				break
			}
			t.Fatal(err)
		}
		if st.Exited() || st.Signaled() {
			continue
		}
		if !st.Stopped() {
			continue
		}
		sig := 0
		if st.StopSignal() == syscall.SIGTRAP|0x80 {
			var regs syscall.PtraceRegs
			if err := syscall.PtraceGetRegs(wpid, &regs); err != nil {
				t.Fatal(err)
			}
			if enteringSyscall(regs) {
				path, flags, ok := openWritePath(wpid, regs)
				if ok && path == ledger && flags&0x3 != 0 {
					if err := os.Remove(ledger); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(canary, ledger); err != nil {
						t.Fatal(err)
					}
					swapped++
				}
			}
		} else if ss := st.StopSignal(); ss != syscall.SIGTRAP && ss != syscall.SIGSTOP {
			sig = int(ss)
		}
		if err := syscall.PtraceSyscall(wpid, sig); err != nil {
			// The task may have exited between wait and resume.
			if err == syscall.ESRCH {
				continue
			}
			t.Fatal(err)
		}
	}

	if !ledgerBefore.same(identify(t, ledgerHard)) {
		t.Fatal("ledger write modified the inode that was at the path before the open")
	}
	if !canaryBefore.same(identify(t, canaryHard)) {
		t.Fatalf("write followed a symlink swapped into the ledger path at open (swapped %d times)", swapped)
	}
}

func enteringSyscall(regs syscall.PtraceRegs) bool {
	return int64(regs.Rax) == -int64(syscall.ENOSYS)
}

func openWritePath(pid int, regs syscall.PtraceRegs) (string, uint64, bool) {
	switch regs.Orig_rax {
	case syscall.SYS_OPENAT:
		return peekCString(pid, regs.Rsi), regs.Rdx, true
	case 437: // openat2
		var buf [8]byte
		if _, err := syscall.PtracePeekData(pid, uintptr(regs.Rdx), buf[:]); err != nil {
			return "", 0, false
		}
		return peekCString(pid, regs.Rsi), binary.LittleEndian.Uint64(buf[:]), true
	default:
		return "", 0, false
	}
}

func peekCString(pid int, addr uint64) string {
	var out []byte
	buf := make([]byte, 8)
	for len(out) < 4096 {
		if _, err := syscall.PtracePeekData(pid, uintptr(addr)+uintptr(len(out)), buf); err != nil {
			break
		}
		for _, c := range buf {
			if c == 0 {
				return string(out)
			}
			out = append(out, c)
		}
	}
	return string(out)
}

func ptraceLedgerChild() {
	dir := os.Getenv("LEDGER_DIR")
	g := &globalOptions{
		envFile: filepath.Join(dir, ".env"),
		stdout:  io.Discard,
		stderr:  io.Discard,
		stdin:   strings.NewReader(""),
	}
	g.updateLedger(func(l *ledger) {
		e := l.set("dj/friday-mix", "Friday Mix", stUnlisted)
		e.File = "/audio/show.mp3"
	})
}
