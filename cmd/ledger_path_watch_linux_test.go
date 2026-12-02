//go:build linux

package cmd

import (
	"bytes"
	"encoding/binary"
	"syscall"
	"testing"
)

// dirWatch records names created, removed, or written directly in one
// directory while a command runs. Events stay queued in the kernel until
// names is called, so a rewrite that is undone before the command returns
// is still visible.
type dirWatch struct {
	t  *testing.T
	fd int
}

func watchDir(t *testing.T, dir string) dirWatch {
	t.Helper()
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		t.Fatalf("inotify init: %v", err)
	}
	const mask = syscall.IN_CREATE | syscall.IN_MODIFY | syscall.IN_CLOSE_WRITE |
		syscall.IN_MOVED_TO | syscall.IN_MOVED_FROM | syscall.IN_DELETE | syscall.IN_ATTRIB
	if _, err := syscall.InotifyAddWatch(fd, dir, mask); err != nil {
		syscall.Close(fd)
		t.Fatalf("inotify watch %s: %v", dir, err)
	}
	w := dirWatch{t: t, fd: fd}
	t.Cleanup(func() { syscall.Close(fd) })
	return w
}

func (w dirWatch) names() []string {
	w.t.Helper()
	buf := make([]byte, 8192)
	var names []string
	for {
		n, err := syscall.Read(w.fd, buf)
		if err == syscall.EAGAIN {
			return names
		}
		if err != nil {
			w.t.Fatalf("inotify read: %v", err)
		}
		offset := 0
		for offset+syscall.SizeofInotifyEvent <= n {
			mask := binary.NativeEndian.Uint32(buf[offset+4 : offset+8])
			length := int(binary.NativeEndian.Uint32(buf[offset+12 : offset+16]))
			start := offset + syscall.SizeofInotifyEvent
			end := start + length
			if end > n {
				w.t.Fatalf("truncated inotify event")
			}
			name := string(bytes.TrimRight(buf[start:end], "\x00"))
			offset = end
			if mask&syscall.IN_Q_OVERFLOW != 0 {
				w.t.Fatal("inotify queue overflow")
			}
			if name != "" {
				names = append(names, name)
			}
		}
	}
}
