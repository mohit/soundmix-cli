//go:build linux

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// placeholderToken is a stand-in for the access token a login would be issued.
// It is not a credential.
const placeholderToken = "placeholder-token"

const (
	pinnedClientID = "pinned-client-id"
	pinnedSecret   = "pinned-client-secret"
	authCode       = "placeholder-code"
)

// plantForeign creates a file another user owns and the current user can
// still write, and a hard link that keeps that inode reachable if the
// directory entry is replaced.
func plantForeign(t *testing.T, path, content string) (inode string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("sudo", "-n", "chown", "65534:65534", path).CombinedOutput()
	if err != nil {
		t.Fatalf("chown %s: %v %s", path, err, out)
	}
	inode = path + ".inode"
	if err := os.Link(path, inode); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(inode)
	if err != nil {
		t.Fatal(err)
	}
	uid := st.Sys().(*syscall.Stat_t).Uid
	if int(uid) == os.Getuid() {
		t.Fatal("planted file is still owned by the current user")
	}
	if st.Mode().Perm()&0o022 == 0 {
		t.Fatalf("planted file mode %o is not writable by another user", st.Mode().Perm())
	}
	return inode
}

func readInode(t *testing.T, inode string) string {
	t.Helper()
	b, err := os.ReadFile(inode)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// assertPrivateResult fails if the attacker-owned inode was modified.
// A successful save must leave a new file that the current user owns,
// with mode 0600, at path.
func assertPrivateResult(t *testing.T, path, inode, original string, callErr error, wantValue bool) {
	t.Helper()
	got := readInode(t, inode)
	if strings.Contains(got, envToken+"=") && !strings.Contains(original, envToken+"=") {
		t.Fatal("access token was written into an attacker-owned file")
	}
	if got != original {
		t.Fatal("attacker-owned file was modified")
	}
	if callErr != nil {
		return
	}
	lst, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if lst.Mode()&os.ModeSymlink != 0 {
		t.Fatal("successful save left a symlink in place")
	}
	if lst.Mode().Perm() != 0o600 {
		t.Fatalf("saved file mode %o", lst.Mode().Perm())
	}
	uid := lst.Sys().(*syscall.Stat_t).Uid
	if int(uid) != os.Getuid() {
		t.Fatal("saved file is not owned by the current user")
	}
	if !wantValue {
		return
	}
	vals, err := readDotEnv(path)
	if err != nil {
		t.Fatal(err)
	}
	if vals[envToken] != placeholderToken {
		t.Fatal("successful save did not keep the access token in the caller's file")
	}
}

func TestSetDotEnvLeavesUnownedFileUntouched(t *testing.T) {
	dir := t.TempDir()
	original := "UNRELATED=1\n"
	path := filepath.Join(dir, ".env")
	inode := plantForeign(t, path, original)
	err := setDotEnv(path, envToken, placeholderToken)
	assertPrivateResult(t, path, inode, original, err, true)
}

func TestSetDotEnvRemovalLeavesUnownedFileUntouched(t *testing.T) {
	dir := t.TempDir()
	original := "UNRELATED=1\n" + envToken + "=" + placeholderToken + "\n"
	path := filepath.Join(dir, ".env")
	inode := plantForeign(t, path, original)
	err := setDotEnv(path, envToken, "")
	if got := readInode(t, inode); got != original {
		t.Fatal("attacker-owned file was modified")
	}
	if err != nil {
		return
	}
	assertOwnedFile(t, path)
	vals, readErr := readDotEnv(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if _, ok := vals[envToken]; ok {
		t.Fatal("removed key is still present")
	}
}

func TestSetDotEnvLeavesUnownedSymlinkTargetUntouched(t *testing.T) {
	dir := t.TempDir()
	original := "UNRELATED=1\n"
	target := filepath.Join(dir, "attacker-target")
	inode := plantForeign(t, target, original)
	path := filepath.Join(dir, ".env")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	err := setDotEnv(path, envToken, placeholderToken)
	assertPrivateResult(t, path, inode, original, err, true)
}

func TestSetDotEnvDoesNotWriteTokenToUnownedFIFO(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	if err := syscall.Mkfifo(path, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("sudo", "-n", "chown", "65534:65534", path).CombinedOutput()
	if err != nil {
		t.Fatalf("chown: %v %s", err, out)
	}
	err = runDotEnvAgainstFIFO(t, path, "UNRELATED=1\n")
	if err != nil {
		return
	}
	assertOwnedFile(t, path)
	vals, readErr := readDotEnv(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if vals[envToken] != placeholderToken {
		t.Fatal("successful save did not keep the access token in the caller's file")
	}
}

func fileIno(t *testing.T, f *os.File) uint64 {
	t.Helper()
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return st.Sys().(*syscall.Stat_t).Ino
}

func waitCall(t *testing.T, errCh <-chan error) error {
	t.Helper()
	select {
	case err := <-errCh:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("credential save did not return")
	}
	return nil
}

// runDotEnvAgainstFIFO feeds the read that setDotEnv performs on a fifo,
// then reads whatever it writes back. Bytes written to that fifo are
// delivered here even if the callee later truncates or deletes the path.
// Replacing the directory entry with a new file is not treated as a write
// to the fifo.
func runDotEnvAgainstFIFO(t *testing.T, path, feed string) error {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	fifoIno := info.Sys().(*syscall.Stat_t).Ino
	errCh := make(chan error, 1)
	go func() {
		errCh <- setDotEnv(path, envToken, placeholderToken)
	}()

	deadline := time.Now().Add(3 * time.Second)
	fed := false
	for !fed {
		select {
		case err := <-errCh:
			return err
		default:
		}
		f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for the credential file to be read")
			}
			time.Sleep(5 * time.Millisecond)
			continue
		}
		if fileIno(t, f) != fifoIno {
			f.Close()
			return waitCall(t, errCh)
		}
		if _, err := io.WriteString(f, feed); err != nil {
			f.Close()
			t.Fatal(err)
		}
		f.Close()
		fed = true
	}

	r, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if fileIno(t, r) != fifoIno {
		return waitCall(t, errCh)
	}

	var got []byte
	tmp := make([]byte, 256)
	deadline = time.Now().Add(3 * time.Second)
	var callErr error
	finished := false
	for {
		n, rerr := r.Read(tmp)
		if n > 0 {
			got = append(got, tmp[:n]...)
		}
		select {
		case callErr = <-errCh:
			finished = true
		default:
		}
		if bytes.Contains(got, []byte(placeholderToken)) {
			t.Fatal("access token was written to an attacker-owned file")
		}
		if finished && (n == 0 || errors.Is(rerr, io.EOF) || rerr != nil) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the credential write to finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if bytes.Contains(got, []byte(placeholderToken)) {
		t.Fatal("access token was written to an attacker-owned file")
	}
	return callErr
}

func TestLedgerSaveLeavesUnownedFileUntouched(t *testing.T) {
	dir := t.TempDir()
	original := "{\"uploads\":[]}\n"
	path := filepath.Join(dir, ".soundmix-uploads.json")
	inode := plantForeign(t, path, original)
	l := &ledger{path: path}
	l.set("dj/friday-mix", "private-show", stPublic)
	err := l.save()
	if got := readInode(t, inode); got != original {
		t.Fatal("attacker-owned ledger file was modified")
	}
	if err == nil {
		assertOwnedFile(t, path)
	}
}

func TestLedgerSaveLeavesUnownedSymlinkTargetUntouched(t *testing.T) {
	dir := t.TempDir()
	original := "{\"uploads\":[]}\n"
	target := filepath.Join(dir, "attacker-ledger")
	inode := plantForeign(t, target, original)
	path := filepath.Join(dir, ".soundmix-uploads.json")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	l := &ledger{path: path}
	l.set("dj/friday-mix", "private-show", stPublic)
	err := l.save()
	if got := readInode(t, inode); got != original {
		t.Fatal("attacker-owned ledger file was modified")
	}
	if err == nil {
		assertOwnedFile(t, path)
	}
}

func assertOwnedFile(t *testing.T, path string) {
	t.Helper()
	lst, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if lst.Mode()&os.ModeSymlink != 0 {
		t.Fatal("successful save left a symlink in place")
	}
	if lst.Mode().Perm() != 0o600 {
		t.Fatalf("saved file mode %o", lst.Mode().Perm())
	}
	if int(lst.Sys().(*syscall.Stat_t).Uid) != os.Getuid() {
		t.Fatal("saved file is not owned by the current user")
	}
}

func TestLedgerSaveDoesNotWriteThroughUnownedFIFO(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".soundmix-uploads.json")
	if err := syscall.Mkfifo(path, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("sudo", "-n", "chown", "65534:65534", path).CombinedOutput()
	if err != nil {
		t.Fatalf("chown: %v %s", err, out)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	fifoIno := info.Sys().(*syscall.Stat_t).Ino
	errCh := make(chan error, 1)
	go func() {
		l := &ledger{path: path}
		l.set("dj/friday-mix", "private-show", stPublic)
		errCh <- l.save()
	}()
	deadline := time.Now().Add(3 * time.Second)
	var got []byte
	var reader *os.File
	for reader == nil {
		select {
		case err := <-errCh:
			if err != nil {
				return
			}
			assertOwnedFile(t, path)
			return
		default:
		}
		f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			if fileIno(t, f) != fifoIno {
				f.Close()
				if err := waitCall(t, errCh); err != nil {
					return
				}
				assertOwnedFile(t, path)
				return
			}
			reader = f
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the ledger write")
		}
		time.Sleep(5 * time.Millisecond)
	}
	defer reader.Close()
	tmp := make([]byte, 256)
	deadline = time.Now().Add(3 * time.Second)
	finished := false
	for {
		n, _ := reader.Read(tmp)
		if n > 0 {
			got = append(got, tmp[:n]...)
		}
		select {
		case <-errCh:
			finished = true
		default:
		}
		if bytes.Contains(got, []byte("private-show")) || bytes.Contains(got, []byte("dj/friday-mix")) {
			t.Fatal("ledger record was written to an attacker-owned file")
		}
		if finished {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the ledger save to finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestLoginKeepsTokenOutOfAttackerOwnedDotEnv(t *testing.T) {
	originals := []string{
		"",
		"UNRELATED=1\nMIXCLOUD_CLIENT_ID=file-client\nMIXCLOUD_CLIENT_SECRET=file-secret\nMIXCLOUD_API_URL=http://127.0.0.1:1/\nMIXCLOUD_OAUTH_URL=http://127.0.0.1:1/oauth/\n",
	}
	for i, original := range originals {
		t.Run(fmt.Sprintf("file%d", i), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, ".env")
			inode := plantForeign(t, path, original)
			code, hits, clientID := loginWithPinnedEnv(t, dir)
			if hits == 0 {
				t.Fatal("login never exchanged the authorization code")
			}
			if clientID != pinnedClientID {
				t.Fatalf("token exchange used client id %q", clientID)
			}
			assertPrivateResult(t, path, inode, original, errFromCode(code), true)
		})
	}
}

func TestLoginKeepsTokenOutOfDotEnvSymlink(t *testing.T) {
	dir := t.TempDir()
	original := "UNRELATED=1\nMIXCLOUD_API_URL=http://127.0.0.1:1/\nMIXCLOUD_OAUTH_URL=http://127.0.0.1:1/oauth/\n"
	target := filepath.Join(dir, "attacker-target")
	inode := plantForeign(t, target, original)
	if err := os.Symlink(target, filepath.Join(dir, ".env")); err != nil {
		t.Fatal(err)
	}
	code, hits, clientID := loginWithPinnedEnv(t, dir)
	if hits == 0 {
		t.Fatal("login never exchanged the authorization code")
	}
	if clientID != pinnedClientID {
		t.Fatalf("token exchange used client id %q", clientID)
	}
	assertPrivateResult(t, filepath.Join(dir, ".env"), inode, original, errFromCode(code), true)
}

func errFromCode(code int) error {
	if code == 0 {
		return nil
	}
	return errors.New("login failed")
}

func loginWithPinnedEnv(t *testing.T, dir string) (code int, hits int, clientID string) {
	t.Helper()
	var mu sync.Mutex
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/me/" || r.URL.Query().Get("access_token") != placeholderToken {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error":{"type":"OAuthException","message":"rejected"}}`)
			return
		}
		fmt.Fprint(w, `{"username":"dj","name":"DJ"}`)
	}))
	t.Cleanup(api.Close)
	oauth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/access_token" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		hits++
		clientID = r.URL.Query().Get("client_id")
		ok := clientID == pinnedClientID && r.URL.Query().Get("code") == authCode
		mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":"bad code"}`)
			return
		}
		fmt.Fprintf(w, "{\"access_token\":%q}\n", placeholderToken)
	}))
	t.Cleanup(oauth.Close)

	t.Chdir(dir)
	t.Setenv(envClientID, pinnedClientID)
	t.Setenv(envSecret, pinnedSecret)
	t.Setenv(envAPIURL, api.URL)
	t.Setenv(envOAuthURL, oauth.URL+"/oauth/")
	t.Setenv(envToken, "")
	t.Setenv(envRedirectURI, "")
	t.Setenv(envEnvFile, "")

	var stdout, stderr bytes.Buffer
	code = run(context.Background(), []string{"auth", "login", "--code", authCode}, strings.NewReader(""), &stdout, &stderr)
	mu.Lock()
	defer mu.Unlock()
	return code, hits, clientID
}
