package cmd

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Placeholders only. These tests must never contain a real credential.
const (
	placeholderToken  = "placeholder-access-token"
	placeholderSecret = "placeholder-client-secret"
	placeholderCode   = "placeholder-login-code"
	placeholderClient = "placeholder-client-id"
)

// TestFlagCredentialsNotReadableOnProcessCommandLine is the spec for keeping
// Mixcloud credentials off the process command line.
//
// The access token, application client secret, and one-time login code are
// accepted as flags (cmd/root.go, cmd/auth.go). The kernel copies those
// arguments into the process command line, and another local account can
// read that command line for as long as the process runs — including the
// whole of a long upload, and the token exchange that sends the client
// secret and login code.
//
// Each flag case fails while that is still true. It passes when the command
// no longer accepts the secret flag (it exits with an "unknown flag" error
// before doing credentialed work) or when another local user, reading the
// kernel command line while that work is in progress, does not see the
// value. Clearing the Go os.Args slice is not enough: the read below is of
// /proc/<pid>/cmdline as a different user.
//
// The environment case passes already. A token taken only from the
// environment is not on the command line, and the other user cannot read
// the process environment.
func TestFlagCredentialsNotReadableOnProcessCommandLine(t *testing.T) {
	bin := buildSoundmix(t)

	t.Run("access token from environment", func(t *testing.T) {
		proc := startHeldCommand(t, bin, nil, []string{
			"MIXCLOUD_ACCESS_TOKEN=" + placeholderToken,
		}, "auth", "status", "--json")
		snap, rejected := proc.waitForRequest(t)
		if rejected {
			t.Fatal("environment access token was rejected before the request")
		}
		if got := snap.query.Get("access_token"); got != placeholderToken {
			t.Fatalf("in-progress request did not use the environment access token (present=%v)", got != "")
		}
		assertCommandLineHides(t, proc.cmd.Process.Pid, []string{placeholderToken})
		assertEnvironmentHiddenFromOtherUser(t, proc.cmd.Process.Pid)
	})

	audio := filepath.Join(t.TempDir(), "show.mp3")
	// Large enough that the upload is still transferring when the server
	// has the request headers and has not read the body.
	if err := os.WriteFile(audio, bytes.Repeat([]byte("x"), 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	show := "dj/friday-mix"

	cases := []struct {
		name   string
		args   []string
		query  map[string]string
		hidden []string
		// blockOnEnv is set when the command never calls the API. The
		// process is held in the env-file open instead, which is after
		// flag parsing and before the command returns.
		blockOnEnv bool
	}{
		{
			name:   "auth status",
			args:   []string{"auth", "status", "--token", placeholderToken, "--json"},
			query:  map[string]string{"access_token": placeholderToken},
			hidden: []string{placeholderToken},
		},
		{
			name:   "auth status token equals form",
			args:   []string{"auth", "status", "--token=" + placeholderToken, "--json"},
			query:  map[string]string{"access_token": placeholderToken},
			hidden: []string{placeholderToken},
		},
		{
			name:   "uploads quota",
			args:   []string{"uploads", "quota", "--token", placeholderToken, "--json"},
			query:  map[string]string{"access_token": placeholderToken},
			hidden: []string{placeholderToken},
		},
		{
			name:   "uploads list",
			args:   []string{"uploads", "list", "--token", placeholderToken, "--json"},
			query:  map[string]string{"access_token": placeholderToken},
			hidden: []string{placeholderToken},
		},
		{
			name:   "uploads get",
			args:   []string{"uploads", "get", show, "--token", placeholderToken, "--json"},
			query:  map[string]string{"access_token": placeholderToken},
			hidden: []string{placeholderToken},
		},
		{
			name:   "uploads create",
			args:   []string{"uploads", "create", audio, "--name", "Friday Mix", "--unlisted", "--skip-length-check", "--token", placeholderToken, "--json"},
			query:  map[string]string{"access_token": placeholderToken},
			hidden: []string{placeholderToken},
		},
		{
			name:   "uploads edit",
			args:   []string{"uploads", "edit", show, "--name", "Friday Mix", "--token", placeholderToken, "--json"},
			query:  map[string]string{"access_token": placeholderToken},
			hidden: []string{placeholderToken},
		},
		{
			name:   "uploads publish",
			args:   []string{"uploads", "publish", show, "--skip-length-check", "--skip-quota-check", "--token", placeholderToken, "--json"},
			query:  map[string]string{"access_token": placeholderToken},
			hidden: []string{placeholderToken},
		},
		{
			name:   "uploads unpublish",
			args:   []string{"uploads", "unpublish", show, "--token", placeholderToken, "--json"},
			query:  map[string]string{"access_token": placeholderToken},
			hidden: []string{placeholderToken},
		},
		{
			name:   "uploads unlist",
			args:   []string{"uploads", "unlist", show, "--token", placeholderToken, "--json"},
			query:  map[string]string{"access_token": placeholderToken},
			hidden: []string{placeholderToken},
		},
		{
			name:   "uploads delete",
			args:   []string{"uploads", "delete", show, "--yes", "--token", placeholderToken, "--json"},
			query:  map[string]string{"access_token": placeholderToken},
			hidden: []string{placeholderToken},
		},
		{
			name:   "search",
			args:   []string{"search", "house", "--token", placeholderToken, "--json"},
			query:  map[string]string{"access_token": placeholderToken},
			hidden: []string{placeholderToken},
		},
		{
			name: "auth login",
			args: []string{
				"auth", "login",
				"--client-id", placeholderClient,
				"--client-secret", placeholderSecret,
				"--code", placeholderCode,
				"--no-save", "--json",
			},
			query: map[string]string{
				"client_secret": placeholderSecret,
				"code":          placeholderCode,
			},
			hidden: []string{placeholderSecret, placeholderCode},
		},
		{
			name:       "auth logout",
			args:       []string{"auth", "logout", "--token", placeholderToken, "--json"},
			hidden:     []string{placeholderToken},
			blockOnEnv: true,
		},
		{
			name: "auth url",
			args: []string{
				"auth", "url",
				"--client-id", placeholderClient,
				"--token", placeholderToken,
				"--json",
			},
			hidden:     []string{placeholderToken},
			blockOnEnv: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var fifo string
			args := append([]string{}, tc.args...)
			if tc.blockOnEnv {
				fifo = filepath.Join(t.TempDir(), "env.fifo")
				if err := syscall.Mkfifo(fifo, 0o600); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--env-file", fifo)
			}
			proc := startHeldCommand(t, bin, nil, nil, args...)
			if tc.blockOnEnv {
				if proc.waitUntilHeld(t) {
					return // flag rejected before any credentialed work
				}
			} else {
				snap, rejected := proc.waitForRequest(t)
				if rejected {
					return // flag rejected before any credentialed work
				}
				for key, want := range tc.query {
					if got := snap.query.Get(key); got != want {
						t.Fatalf("in-progress %s request did not carry the flag value in %s (present=%v, path %s)", tc.name, key, got != "", snap.path)
					}
				}
			}
			assertCommandLineHides(t, proc.cmd.Process.Pid, tc.hidden)
		})
	}
}

// heldProc is a soundmix-cli process whose first API request is held open,
// so the command line can be read while the credential is in use.
type heldProc struct {
	cmd     *exec.Cmd
	stderr  *bytes.Buffer
	hit     chan seenRequest
	exited  chan struct{}
	waitErr error
}

type seenRequest struct {
	path  string
	query url.Values
}

func startHeldCommand(t *testing.T, bin string, hit chan seenRequest, extraEnv []string, args ...string) *heldProc {
	t.Helper()
	if hit == nil {
		hit = make(chan seenRequest, 1)
	}
	release := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := url.Values{}
		for k, vs := range r.URL.Query() {
			q[k] = append([]string(nil), vs...)
		}
		select {
		case hit <- seenRequest{path: r.URL.Path, query: q}:
		default:
		}
		<-release
		http.Error(w, "held", http.StatusServiceUnavailable)
	}))

	proc := &heldProc{
		stderr: &bytes.Buffer{},
		hit:    hit,
		exited: make(chan struct{}),
	}
	proc.cmd = exec.Command(bin, args...)
	proc.cmd.Dir = t.TempDir()
	proc.cmd.Env = append(filterMixcloudEnv(os.Environ()),
		"MIXCLOUD_API_URL="+srv.URL,
		"MIXCLOUD_OAUTH_URL="+srv.URL,
	)
	proc.cmd.Env = append(proc.cmd.Env, extraEnv...)
	proc.cmd.Stdout = &bytes.Buffer{}
	proc.cmd.Stderr = proc.stderr
	if err := proc.cmd.Start(); err != nil {
		srv.Close()
		t.Fatal(err)
	}
	go func() {
		proc.waitErr = proc.cmd.Wait()
		close(proc.exited)
	}()
	t.Cleanup(func() {
		once.Do(func() { close(release) })
		if proc.cmd.Process != nil {
			_ = proc.cmd.Process.Kill()
		}
		<-proc.exited
		srv.Close()
	})
	return proc
}

// waitForRequest blocks until the process makes an API call, or exits
// because the secret flag is no longer defined. The bool is true only for
// that rejection.
func (p *heldProc) waitForRequest(t *testing.T) (seenRequest, bool) {
	t.Helper()
	select {
	case snap := <-p.hit:
		return snap, false
	case <-p.exited:
		if flagsRejected(p.stderr.String()) {
			return seenRequest{}, true
		}
		t.Fatalf("process exited before the credentialed request (flags still accepted): %s", scrubPlaceholders(p.stderr.String()))
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for the credentialed request")
	}
	return seenRequest{}, false
}

func flagsRejected(stderr string) bool {
	return strings.Contains(stderr, "unknown flag:")
}

func (p *heldProc) waitUntilHeld(t *testing.T) bool {
	t.Helper()
	// Flag parsing finishes and the env file is opened well within this
	// window. A process still running then has accepted the flags.
	const settle = time.Second
	deadline := time.NewTimer(20 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	start := time.Now()
	for {
		select {
		case <-p.exited:
			if flagsRejected(p.stderr.String()) {
				return true
			}
			t.Fatalf("process exited before it could be held (flags still accepted): %s", scrubPlaceholders(p.stderr.String()))
		case <-deadline.C:
			t.Fatal("timed out waiting for the process to accept its flags")
		case <-tick.C:
			if time.Since(start) >= settle {
				return false
			}
		}
	}
}

func assertCommandLineHides(t *testing.T, pid int, hidden []string) {
	t.Helper()
	cmdline, err := commandLineAsOtherUser(pid)
	if err != nil {
		t.Fatalf("other local user could not read the process command line: %v", err)
	}
	for _, secret := range hidden {
		if secret == "" {
			t.Fatal("empty secret placeholder")
		}
		if strings.Contains(cmdline, secret) {
			t.Fatalf("another local user read a flag-supplied credential from the process command line while the command was running (pid %d)", pid)
		}
	}
}

func assertEnvironmentHiddenFromOtherUser(t *testing.T, pid int) {
	t.Helper()
	path := fmt.Sprintf("/proc/%d/environ", pid)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o004 != 0 {
		t.Fatalf("process environment is world-readable (mode %o)", info.Mode().Perm())
	}
	out, err := exec.Command("sudo", "-n", "-u", "nobody", "cat", path).CombinedOutput()
	if err == nil {
		t.Fatalf("other local user read the process environment (%d bytes)", len(out))
	}
}

// commandLineAsOtherUser reads /proc/<pid>/cmdline the way a different
// account on this machine does.
func commandLineAsOtherUser(pid int) (string, error) {
	path := fmt.Sprintf("/proc/%d/cmdline", pid)
	out, err := exec.Command("sudo", "-n", "-u", "nobody", "cat", path).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w (%s)", err, scrubPlaceholders(string(out)))
	}
	return string(out), nil
}

func filterMixcloudEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, e := range env {
		if strings.HasPrefix(e, "MIXCLOUD_") {
			continue
		}
		out = append(out, e)
	}
	return out
}

func scrubPlaceholders(s string) string {
	for _, secret := range []string{placeholderToken, placeholderSecret, placeholderCode} {
		s = strings.ReplaceAll(s, secret, "[placeholder]")
	}
	return s
}

func buildSoundmix(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test file")
	}
	root := filepath.Dir(filepath.Dir(file))
	bin := filepath.Join(t.TempDir(), "soundmix-cli")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build soundmix-cli: %v\n%s", err, out)
	}
	return bin
}
