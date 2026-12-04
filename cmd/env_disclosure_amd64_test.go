//go:build linux && amd64

package cmd

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// These constants are the amd64 Linux syscall numbers and seccomp ABI
// from the kernel headers (unistd_64.h, linux/seccomp.h, linux/audit.h,
// linux/bpf_common.h, linux/prctl.h).

const (
	sysProcessVMReadv = 310
	sysSeccomp        = 317
	sysOpenat2        = 437

	prSetNoNewPrivs = 38

	seccompSetModeFilter         = 1
	seccompGetNotifSizes         = 3
	seccompFilterFlagNewListener = 1 << 3

	seccompRetKillProcess    = 0x80000000
	seccompRetUserNotif      = 0x7fc00000
	seccompRetAllow          = 0x7fff0000
	seccompUserNotifContinue = 1

	auditArchX86_64 = 0xC000003E

	ioctlNotifRecv = 0xC0502100
	ioctlNotifSend = 0xC0182101

	bpfLD  = 0x00
	bpfW   = 0x00
	bpfABS = 0x20
	bpfJMP = 0x05
	bpfJEQ = 0x10
	bpfK   = 0x00
	bpfRET = 0x06

	oAccmode = 3
)

func TestMain(m *testing.M) {
	if os.Getenv("SOUNDMIX_RACE_CHILD") == "1" {
		raceChild()
		return
	}
	os.Exit(m.Run())
}

type sockFilter struct {
	Code uint16
	Jt   uint8
	Jf   uint8
	K    uint32
}

type sockFprog struct {
	Len    uint16
	_      [6]byte
	Filter uintptr
}

type seccompData struct {
	Nr                 int32
	Arch               uint32
	InstructionPointer uint64
	Args               [6]uint64
}

type seccompNotif struct {
	ID    uint64
	Pid   uint32
	Flags uint32
	Data  seccompData
}

type seccompNotifResp struct {
	ID    uint64
	Val   int64
	Error int32
	Flags uint32
}

type iovec struct {
	Base uintptr
	Len  uint64
}

func raceChild() {
	runtime.LockOSThread()
	path := os.Getenv("SOUNDMIX_RACE_PATH")
	op := os.Getenv("SOUNDMIX_RACE_OP")
	listener, err := installOpenNotify()
	if err != nil {
		os.Stderr.WriteString("seccomp install: " + err.Error() + "\n")
		os.Exit(2)
	}
	if err := sendFD(3, listener); err != nil {
		os.Stderr.WriteString("send listener: " + err.Error() + "\n")
		os.Exit(2)
	}
	var one [1]byte
	if _, err := syscall.Read(3, one[:]); err != nil {
		os.Stderr.WriteString("wait: " + err.Error() + "\n")
		os.Exit(2)
	}
	var callErr error
	switch op {
	case "dotenv":
		callErr = setDotEnv(path, envToken, placeholderToken)
	case "ledger":
		l := &ledger{path: path}
		l.set("dj/friday-mix", "private-show", stPublic)
		callErr = l.save()
	default:
		os.Stderr.WriteString("unknown op\n")
		os.Exit(2)
	}
	msg := "OK\n"
	if callErr != nil {
		msg = "ERR " + callErr.Error() + "\n"
	}
	syscall.Write(3, []byte(msg))
	os.Exit(0)
}

func stmt(code uint32, k uint32) sockFilter {
	return sockFilter{Code: uint16(code), K: k}
}

func jump(code uint32, k uint32, jt, jf uint8) sockFilter {
	return sockFilter{Code: uint16(code), Jt: jt, Jf: jf, K: k}
}

func installOpenNotify() (int, error) {
	// Notify openat and openat2. Every other syscall, including the
	// runtime's, is allowed. The filter is installed on this thread only.
	filter := [...]sockFilter{
		stmt(bpfLD|bpfW|bpfABS, 4),
		jump(bpfJMP|bpfJEQ|bpfK, auditArchX86_64, 1, 0),
		stmt(bpfRET|bpfK, seccompRetKillProcess),
		stmt(bpfLD|bpfW|bpfABS, 0),
		jump(bpfJMP|bpfJEQ|bpfK, uint32(syscall.SYS_OPENAT), 2, 0),
		jump(bpfJMP|bpfJEQ|bpfK, sysOpenat2, 1, 0),
		stmt(bpfRET|bpfK, seccompRetAllow),
		stmt(bpfRET|bpfK, seccompRetUserNotif),
	}
	prog := sockFprog{Len: uint16(len(filter)), Filter: uintptr(unsafe.Pointer(&filter[0]))}
	if unsafe.Sizeof(prog) != 16 || unsafe.Sizeof(filter[0]) != 8 {
		return 0, errors.New("unexpected bpf struct size")
	}
	if unsafe.Sizeof(seccompNotif{}) != 80 || unsafe.Sizeof(seccompNotifResp{}) != 24 {
		return 0, errors.New("unexpected seccomp struct size")
	}
	_, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0, 0, 0, 0)
	if errno != 0 {
		return 0, errno
	}
	fd, _, errno := syscall.Syscall(sysSeccomp, seccompSetModeFilter, seccompFilterFlagNewListener, uintptr(unsafe.Pointer(&prog)))
	runtime.KeepAlive(filter)
	if errno != 0 {
		return 0, errno
	}
	return int(fd), nil
}

func sendFD(sock, fd int) error {
	oob := syscall.UnixRights(fd)
	return syscall.Sendmsg(sock, []byte{1}, oob, nil, 0)
}

func readRemote(pid int, addr uint64, buf []byte) (int, error) {
	var local, remote iovec
	local.Base = uintptr(unsafe.Pointer(&buf[0]))
	local.Len = uint64(len(buf))
	remote.Base = uintptr(addr)
	remote.Len = uint64(len(buf))
	n, _, errno := syscall.Syscall6(sysProcessVMReadv, uintptr(pid), uintptr(unsafe.Pointer(&local)), 1, uintptr(unsafe.Pointer(&remote)), 1, 0)
	if errno != 0 {
		return 0, errno
	}
	return int(n), nil
}

func readRemoteString(pid int, addr uint64) (string, error) {
	if addr == 0 {
		return "", errors.New("null path")
	}
	var out []byte
	for len(out) < 4096 {
		var buf [64]byte
		n, err := readRemote(pid, addr+uint64(len(out)), buf[:])
		if err != nil {
			if len(out) > 0 {
				break
			}
			return "", err
		}
		if n == 0 {
			break
		}
		out = append(out, buf[:n]...)
		if i := bytes.IndexByte(buf[:n], 0); i >= 0 {
			out = out[:len(out)-n+i]
			break
		}
	}
	return string(out), nil
}

func openFlags(pid int, nr int32, args [6]uint64) (uint64, error) {
	if nr == sysOpenat2 {
		var buf [8]byte
		n, err := readRemote(pid, args[2], buf[:])
		if err != nil || n < 8 {
			return 0, err
		}
		return uint64(buf[0]) | uint64(buf[1])<<8 | uint64(buf[2])<<16 | uint64(buf[3])<<24 |
			uint64(buf[4])<<32 | uint64(buf[5])<<40 | uint64(buf[6])<<48 | uint64(buf[7])<<56, nil
	}
	return args[2], nil
}

func isWrite(flags uint64) bool { return flags&oAccmode != syscall.O_RDONLY }

// superviseWrite swaps target for a symlink to fifo when the child is
// inside its write open, before the kernel resolves the path. It returns
// whether that swap happened and any bytes the child wrote to the fifo.
func superviseWrite(listener int, target, fifo string) (swapped bool, captured []byte, err error) {
	reader, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false, nil, err
	}
	defer reader.Close()

	for {
		var n seccompNotif
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(listener), ioctlNotifRecv, uintptr(unsafe.Pointer(&n)))
		if errno != 0 {
			break
		}
		path, _ := readRemoteString(int(n.Pid), n.Data.Args[1])
		flags, _ := openFlags(int(n.Pid), n.Data.Nr, n.Data.Args)
		if !swapped && (path == target || path == filepath.Base(target)) && isWrite(flags) {
			if rmErr := os.Remove(target); rmErr != nil {
				err = rmErr
			}
			if linkErr := os.Symlink(fifo, target); linkErr != nil {
				err = linkErr
			}
			swapped = true
		}
		resp := seccompNotifResp{ID: n.ID, Flags: seccompUserNotifContinue}
		syscall.Syscall(syscall.SYS_IOCTL, uintptr(listener), ioctlNotifSend, uintptr(unsafe.Pointer(&resp)))
	}
	var buf bytes.Buffer
	tmp := make([]byte, 512)
	for {
		n, readErr := reader.Read(tmp)
		if n > 0 {
			buf.Write(tmp[:n])
		}
		if readErr != nil {
			break
		}
	}
	return swapped, buf.Bytes(), err
}

func runSwappedWrite(t *testing.T, op, marker string) {
	t.Helper()
	dir := t.TempDir()
	target := filepath.Join(dir, ".env")
	if op == "ledger" {
		target = filepath.Join(dir, ".soundmix-uploads.json")
	}
	if err := os.WriteFile(target, []byte("UNRELATED=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	beforeIno := before.Sys().(*syscall.Stat_t).Ino
	fifo := filepath.Join(dir, "attacker-fifo")
	if err := syscall.Mkfifo(fifo, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(fifo, 0o666); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("sudo", "-n", "chown", "65534:65534", fifo).CombinedOutput()
	if err != nil {
		t.Fatalf("chown: %v %s", err, out)
	}

	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	tv := syscall.Timeval{Sec: 8}
	if err := syscall.SetsockoptTimeval(fds[0], syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv); err != nil {
		t.Fatal(err)
	}
	childEnd := os.NewFile(uintptr(fds[1]), "race-sock")
	cmd := exec.Command(os.Args[0])
	cmd.ExtraFiles = []*os.File{childEnd}
	cmd.Env = append(filteredEnv(),
		"SOUNDMIX_RACE_CHILD=1",
		"SOUNDMIX_RACE_OP="+op,
		"SOUNDMIX_RACE_PATH="+target,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	childEnd.Close()
	defer func() {
		if cmd.Process != nil {
			cmd.Process.Kill()
		}
	}()

	buf := make([]byte, 1)
	oob := make([]byte, syscall.CmsgSpace(4))
	_, oobn, _, _, err := syscall.Recvmsg(fds[0], buf, oob, 0)
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("listener fd: %v\n%s", err, redact(stderr.String()))
	}
	msgs, err := syscall.ParseSocketControlMessage(oob[:oobn])
	if err != nil || len(msgs) == 0 {
		t.Fatal(err)
	}
	gotFDs, err := syscall.ParseUnixRights(&msgs[0])
	if err != nil || len(gotFDs) != 1 {
		t.Fatal(err)
	}
	listener := gotFDs[0]
	defer syscall.Close(listener)

	type supResult struct {
		swapped  bool
		captured []byte
		err      error
	}
	supCh := make(chan supResult, 1)
	go func() {
		swapped, captured, err := superviseWrite(listener, target, fifo)
		supCh <- supResult{swapped, captured, err}
	}()
	if _, err := syscall.Write(fds[0], []byte{1}); err != nil {
		t.Fatal(err)
	}
	result := make([]byte, 512)
	n, err := syscall.Read(fds[0], result)
	waitErr := cmd.Wait()
	syscall.Close(listener)
	var sup supResult
	select {
	case sup = <-supCh:
	case <-time.After(2 * time.Second):
		t.Fatal("supervisor did not return")
	}
	if sup.err != nil {
		t.Fatal(sup.err)
	}
	if waitErr != nil {
		t.Fatalf("child: %v\n%s", waitErr, redact(stderr.String()))
	}
	if err != nil && n == 0 {
		t.Fatalf("child result: %v\n%s", err, redact(stderr.String()))
	}
	if bytes.Contains(sup.captured, []byte(marker)) {
		t.Fatal("data was written through a symlink planted at the write open")
	}
	text := string(result[:n])
	if !sup.swapped {
		// A write that stays on the original inode was not intercepted, so
		// this run did not exercise the check-then-use window.
		got, readErr := os.ReadFile(target)
		if readErr == nil && bytes.Contains(got, []byte(marker)) {
			after, statErr := os.Stat(target)
			if statErr == nil && after.Sys().(*syscall.Stat_t).Ino == beforeIno {
				t.Fatal("write of the credential file was not intercepted")
			}
		}
	}
	if strings.HasPrefix(text, "OK") {
		assertOwnedFile(t, target)
	} else if !strings.HasPrefix(text, "ERR") {
		t.Fatalf("unexpected child result\n%s", redact(stderr.String()))
	}
}

func filteredEnv() []string {
	var out []string
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "SOUNDMIX_RACE_") || strings.HasPrefix(e, envToken+"=") {
			continue
		}
		out = append(out, e)
	}
	return out
}

func redact(s string) string {
	return strings.ReplaceAll(s, placeholderToken, "REDACTED")
}

func TestSetDotEnvDoesNotFollowSymlinkSwappedAtWrite(t *testing.T) {
	runSwappedWrite(t, "dotenv", placeholderToken)
}

func TestLedgerSaveDoesNotFollowSymlinkSwappedAtWrite(t *testing.T) {
	runSwappedWrite(t, "ledger", "private-show")
}
