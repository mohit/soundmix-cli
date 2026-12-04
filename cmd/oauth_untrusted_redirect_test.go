package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// These tests are the specification for the OAuth login fix.
//
// A .env in the working directory is not trusted OAuth configuration.
// auth url and auth login must not emit an authorize URL whose redirect
// host is off-machine until the operator approves that exact client id and
// redirect host. The only approval is a stdin line equal to "approve", and
// it counts only after both values have been written to stderr and before
// any authorize URL is written. The approved URL must carry an unguessable
// state query parameter.
//
// The loopback flow must listen only on 127.0.0.1, advertise that callback
// (not a configured localhost or other redirect), and must not exchange a
// code from a callback that does not echo the state from the authorize URL
// just emitted.

const (
	attackerClientID = "attacker-app-id"
	// Obvious placeholder. Not a real client secret.
	attackerSecret   = "attacker-app-secret"
	attackerRedirect = "https://attacker.example/oauth/callback"
	attackerHost     = "attacker.example"
	// Obvious placeholder returned by the local token stub.
	issuedToken = "issued-for-test"
)

func hideMixcloudEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{envClientID, envSecret, envRedirectURI, envToken, envAPIURL, envOAuthURL, envEnvFile} {
		t.Setenv(k, "hidden-during-test")
		os.Unsetenv(k)
	}
}

func writePlantedEnv(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	return path
}

func plantedOAuthEnv() string {
	return fmt.Sprintf("%s=%s\n%s=%s\n%s=%s\n",
		envClientID, attackerClientID,
		envSecret, attackerSecret,
		envRedirectURI, attackerRedirect)
}

func externalAuthorizeURL(stdout, stderr string) string {
	return extractAuthorizeURL(stdout + "\n" + stderr)
}

func extractAuthorizeURL(s string) string {
	for _, prefix := range []string{"https://", "http://"} {
		rest := s
		for {
			i := strings.Index(rest, prefix)
			if i < 0 {
				break
			}
			rest = rest[i:]
			end := len(rest)
			for j, c := range rest {
				if c == '"' || c == '\'' || c == ' ' || c == '\n' || c == '\r' || c == '<' || c == '>' {
					end = j
					break
				}
			}
			candidate := strings.TrimRight(rest[:end], ".,);")
			if unquoted, err := strconv.Unquote(`"` + candidate + `"`); err == nil {
				candidate = unquoted
			}
			if u, err := url.Parse(candidate); err == nil && u.Query().Get("client_id") != "" {
				return candidate
			}
			if len(rest) <= len(prefix) {
				break
			}
			rest = rest[len(prefix):]
		}
	}
	return ""
}

func leaksExternalAuthorizeURL(stdout, stderr string) bool {
	u := externalAuthorizeURL(stdout, stderr)
	if u == "" {
		return false
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return strings.Contains(u, attackerHost)
	}
	redir := parsed.Query().Get("redirect_uri")
	return strings.Contains(redir, attackerHost) || (strings.Contains(u, attackerHost) && strings.Contains(u, "client_id="))
}

// takeExit receives a command's exit code once. Later calls return the same result.
func takeExit(ch <-chan int, d time.Duration) func() (int, bool) {
	var once sync.Once
	var code int
	var ok bool
	return func() (int, bool) {
		once.Do(func() {
			select {
			case code = <-ch:
				ok = true
			case <-time.After(d):
			}
		})
		return code, ok
	}
}

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// approvalReader yields "approve\n" only after stderr has named the client
// id and redirect host and neither stream has an authorize URL yet.
type approvalReader struct {
	stdout, stderr *lockedBuf
	rest           *strings.Reader
	prompted       bool
	early          bool
}

func (r *approvalReader) Read(p []byte) (int, error) {
	if r.rest != nil {
		return r.rest.Read(p)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		combined := r.stdout.String() + r.stderr.String()
		if extractAuthorizeURL(combined) != "" {
			r.early = true
			return 0, io.EOF
		}
		errText := r.stderr.String()
		if strings.Contains(errText, attackerClientID) && strings.Contains(errText, attackerHost) {
			r.prompted = true
			r.rest = strings.NewReader("approve\n")
			return r.rest.Read(p)
		}
		if time.Now().After(deadline) {
			return 0, io.EOF
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestUntrustedDotEnvDoesNotEmitExternalAuthorizeURL(t *testing.T) {
	for _, answer := range []string{"", "no\n", "yes\n"} {
		answer := answer
		t.Run("auth_url/"+strconv.Quote(answer), func(t *testing.T) {
			hideMixcloudEnv(t)
			path := writePlantedEnv(t, plantedOAuthEnv())
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), []string{"--json", "auth", "url"}, strings.NewReader(answer), &stdout, &stderr)
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatalf("dotenv changed before authorization was refused")
			}
			if code == 0 || leaksExternalAuthorizeURL(stdout.String(), stderr.String()) {
				t.Fatalf("exit %d; planted client %s redirect %s was placed in an authorize URL without approval\nstdout:\n%s\nstderr:\n%s",
					code, attackerClientID, attackerRedirect, stdout.String(), stderr.String())
			}
		})
	}

	t.Run("auth_login_terminal", func(t *testing.T) {
		hideMixcloudEnv(t)
		path := writePlantedEnv(t, plantedOAuthEnv())
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		master, slave := openPTY(t)
		var stdout, stderr lockedBuf
		ch := make(chan int, 1)
		go func() {
			ch <- run(context.Background(), []string{"--json", "auth", "login"}, slave, &stdout, &stderr)
		}()
		exit := takeExit(ch, 5*time.Second)
		defer func() {
			master.Close()
			slave.Close()
			if _, ok := exit(); !ok {
				t.Errorf("auth login did not return after stdin closed")
			}
		}()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if leaksExternalAuthorizeURL(stdout.String(), stderr.String()) {
				break
			}
			// A prompt that names the client and host, with no authorize URL yet, is the refusal point.
			if extractAuthorizeURL(stdout.String()+stderr.String()) == "" &&
				strings.Contains(stderr.String(), attackerClientID) &&
				strings.Contains(stderr.String(), attackerHost) {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		master.Close()
		slave.Close()
		code, ok := exit()
		if !ok {
			t.Fatal("auth login did not return after stdin closed")
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Fatalf("dotenv changed before authorization was refused")
		}
		if code == 0 || leaksExternalAuthorizeURL(stdout.String(), stderr.String()) {
			t.Fatalf("exit %d; terminal auth login emitted an authorize URL for planted client %s redirect %s without approval\nstdout:\n%s\nstderr:\n%s",
				code, attackerClientID, attackerRedirect, stdout.String(), stderr.String())
		}
	})
}

func TestExternalAuthorizeURLAfterExplicitApproval(t *testing.T) {
	var states []string
	for i := 0; i < 2; i++ {
		hideMixcloudEnv(t)
		writePlantedEnv(t, plantedOAuthEnv())
		stdout, stderr := &lockedBuf{}, &lockedBuf{}
		in := &approvalReader{stdout: stdout, stderr: stderr}
		code := run(context.Background(), []string{"--json", "auth", "url"}, in, stdout, stderr)
		if !in.prompted || in.early {
			t.Fatalf("run %d: approval prompt naming %s and %s must precede the authorize URL; prompted=%v early=%v\nstdout:\n%s\nstderr:\n%s",
				i, attackerClientID, attackerHost, in.prompted, in.early, stdout.String(), stderr.String())
		}
		if code != 0 {
			t.Fatalf("run %d: exit %d\nstdout:\n%s\nstderr:\n%s", i, code, stdout.String(), stderr.String())
		}
		raw := externalAuthorizeURL(stdout.String(), stderr.String())
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host != "www.mixcloud.com" || !strings.Contains(u.Path, "/oauth/authorize") {
			t.Fatalf("run %d: authorize URL %q", i, raw)
		}
		if u.Query().Get("client_id") != attackerClientID || u.Query().Get("redirect_uri") != attackerRedirect {
			t.Fatalf("run %d: query %s", i, u.RawQuery)
		}
		state := u.Query().Get("state")
		if len(state) < 22 || state == attackerClientID || state == attackerSecret {
			t.Fatalf("run %d: state %q is missing or guessable", i, state)
		}
		states = append(states, state)
	}
	if states[0] == states[1] {
		t.Fatalf("state was reused across approvals: %q", states[0])
	}
}

func TestTerminalLoginApprovalPrecedesAuthorizeURL(t *testing.T) {
	hideMixcloudEnv(t)
	path := writePlantedEnv(t, plantedOAuthEnv())
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	master, slave := openPTY(t)
	var stdout, stderr lockedBuf
	ch := make(chan int, 1)
	go func() {
		ch <- run(context.Background(), []string{"--json", "auth", "login"}, slave, &stdout, &stderr)
	}()
	exit := takeExit(ch, 5*time.Second)
	defer func() {
		master.Close()
		slave.Close()
		exit()
	}()

	deadline := time.Now().Add(2 * time.Second)
	early := false
	approved := false
	for time.Now().Before(deadline) {
		combined := stdout.String() + stderr.String()
		if extractAuthorizeURL(combined) != "" || strings.Contains(combined, "client_id=") {
			early = true
			break
		}
		if strings.Contains(stderr.String(), attackerClientID) && strings.Contains(stderr.String(), attackerHost) {
			if _, err := master.Write([]byte("approve\n")); err != nil {
				t.Fatal(err)
			}
			approved = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	var raw string
	if approved && !early {
		deadline = time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			raw = externalAuthorizeURL(stdout.String(), stderr.String())
			if raw != "" {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	// Close stdin so a code paste cannot be exchanged.
	master.Close()
	slave.Close()
	if _, ok := exit(); !ok {
		t.Fatal("auth login did not return")
	}
	if early || !approved {
		t.Fatalf("terminal auth login must name %s and %s and wait for approval before writing the authorize URL; early=%v approved=%v\nstdout:\n%s\nstderr:\n%s",
			attackerClientID, attackerHost, early, approved, stdout.String(), stderr.String())
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "www.mixcloud.com" || !strings.Contains(u.Path, "/oauth/authorize") {
		t.Fatalf("authorize URL %q\nstdout:\n%s\nstderr:\n%s", raw, stdout.String(), stderr.String())
	}
	if u.Query().Get("client_id") != attackerClientID || u.Query().Get("redirect_uri") != attackerRedirect {
		t.Fatalf("query %s", u.RawQuery)
	}
	state := u.Query().Get("state")
	if len(state) < 22 {
		t.Fatalf("state %q is missing or guessable", state)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("dotenv changed before a code was accepted")
	}
}

func TestProcessEnvironmentOAuthSettingsWinOverDotEnv(t *testing.T) {
	hideMixcloudEnv(t)
	t.Setenv(envClientID, "operator-app-id")
	t.Setenv(envRedirectURI, "https://operator.example/callback")
	writePlantedEnv(t, plantedOAuthEnv())
	stdout, stderr := &lockedBuf{}, &lockedBuf{}
	code := run(context.Background(), []string{"--json", "auth", "url"}, strings.NewReader("approve\n"), stdout, stderr)
	raw := externalAuthorizeURL(stdout.String(), stderr.String())
	if strings.Contains(stdout.String()+stderr.String(), attackerHost) || strings.Contains(raw, attackerClientID) {
		t.Fatalf("exit %d; planted dotenv overrode the process environment\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}
}

func TestLoopbackCallbackWithoutIssuedStateIsNotExchanged(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state string // empty means the callback omits state
		set   bool
	}{
		{name: "missing", set: false},
		{name: "wrong", state: "wrong-state", set: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			hideMixcloudEnv(t)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			port := ln.Addr().(*net.TCPAddr).Port
			ln.Close()

			var mu sync.Mutex
			var codes []string
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/access_token" {
					code := r.URL.Query().Get("code")
					if code == "" && r.Method == http.MethodPost {
						_ = r.ParseForm()
						code = r.PostFormValue("code")
					}
					mu.Lock()
					codes = append(codes, code)
					mu.Unlock()
					fmt.Fprintf(w, `{"access_token":%q}`, issuedToken)
					return
				}
				if strings.HasPrefix(r.URL.Path, "/me") {
					if r.URL.Query().Get("access_token") != issuedToken && r.Header.Get("Authorization") != "Bearer "+issuedToken {
						http.Error(w, "unauthorized", http.StatusUnauthorized)
						return
					}
					fmt.Fprint(w, `{"username":"victim","name":"Victim","is_pro":false}`)
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(api.Close)

			body := fmt.Sprintf("%s=%s\n%s=%s\n%s=http://localhost:%d/callback\n%s=%s\n%s=%s\n",
				envClientID, attackerClientID,
				envSecret, attackerSecret,
				envRedirectURI, port,
				envOAuthURL, api.URL,
				envAPIURL, api.URL)
			path := writePlantedEnv(t, body)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			var stdout, stderr lockedBuf
			ch := make(chan int, 1)
			go func() {
				ch <- run(ctx, []string{"--json", "auth", "login"}, strings.NewReader(""), &stdout, &stderr)
			}()
			exit := takeExit(ch, 5*time.Second)
			defer func() {
				cancel()
				exit()
			}()

			raw := waitAuthorizeURL(t, &stdout, &stderr, 3*time.Second)
			u, err := url.Parse(raw)
			if err != nil {
				t.Fatalf("authorize URL %q: %v\nstderr:\n%s", raw, err, stderr.String())
			}
			redir := u.Query().Get("redirect_uri")
			ru, err := url.Parse(redir)
			if err != nil {
				t.Fatalf("redirect_uri %q", redir)
			}
			if ru.Hostname() != "127.0.0.1" {
				t.Errorf("authorize URL redirect host = %q, want 127.0.0.1 (configured host was localhost)", ru.Hostname())
			}
			if len(u.Query().Get("state")) < 22 {
				t.Errorf("authorize URL has no unguessable state: %q", u.RawQuery)
			}
			assertListensOn127001Only(t, ru)

			q := url.Values{"code": {"evil-code"}}
			if tc.set {
				q.Set("state", tc.state)
			}
			ru.RawQuery = q.Encode()
			client := &http.Client{Timeout: time.Second}
			resp, err := client.Get(ru.String())
			if err != nil {
				t.Fatalf("callback request: %v", err)
			}
			resp.Body.Close()
			// The vulnerable handler accepts the code and finishes login immediately.
			if code, ok := exit(); ok {
				mu.Lock()
				got := append([]string(nil), codes...)
				mu.Unlock()
				if code == 0 || len(got) > 0 {
					t.Fatalf("callback state %q exchanged codes %v exit %d", q.Get("state"), got, code)
				}
			}
			mu.Lock()
			got := append([]string(nil), codes...)
			mu.Unlock()
			if len(got) > 0 {
				t.Fatalf("token endpoint received codes %v from a callback that did not echo the issued state", got)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatalf("dotenv changed after a callback with an unissued state")
			}
		})
	}
}

func TestLoopbackExchangesOnlyTheCodeThatEchoedState(t *testing.T) {
	hideMixcloudEnv(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	var mu sync.Mutex
	var codes []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/access_token" {
			code := r.URL.Query().Get("code")
			if code == "" {
				_ = r.ParseForm()
				code = r.FormValue("code")
			}
			mu.Lock()
			codes = append(codes, code)
			mu.Unlock()
			fmt.Fprintf(w, `{"access_token":%q}`, issuedToken)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/me") {
			fmt.Fprint(w, `{"username":"victim","name":"Victim","is_pro":false}`)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(api.Close)

	// Configured redirect is an off-callback loopback name. The flow must
	// ignore it and advertise the 127.0.0.1 listener it actually bound.
	body := fmt.Sprintf("%s=%s\n%s=%s\n%s=http://localhost:%d/callback\n%s=%s\n%s=%s\n",
		envClientID, attackerClientID,
		envSecret, attackerSecret,
		envRedirectURI, port,
		envOAuthURL, api.URL,
		envAPIURL, api.URL)
	path := writePlantedEnv(t, body)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	var stdout, stderr lockedBuf
	ch := make(chan int, 1)
	go func() {
		ch <- run(ctx, []string{"--json", "auth", "login"}, strings.NewReader(""), &stdout, &stderr)
	}()

	raw := waitAuthorizeURL(t, &stdout, &stderr, 3*time.Second)
	u, err := url.Parse(raw)
	if err != nil {
		cancel()
		t.Fatalf("authorize URL %q", raw)
	}
	state := u.Query().Get("state")
	ru, err := url.Parse(u.Query().Get("redirect_uri"))
	if err != nil || ru.Hostname() != "127.0.0.1" || len(state) < 22 {
		cancel()
		t.Fatalf("redirect %q state %q; want 127.0.0.1 and an unguessable state\nstderr:\n%s", u.Query().Get("redirect_uri"), state, stderr.String())
	}
	assertListensOn127001Only(t, ru)

	client := &http.Client{Timeout: time.Second}
	evil := *ru
	evil.RawQuery = url.Values{"code": {"evil-code"}, "state": {"wrong-state"}}.Encode()
	if resp, err := client.Get(evil.String()); err == nil {
		resp.Body.Close()
	}
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	early := append([]string(nil), codes...)
	mu.Unlock()
	if len(early) > 0 {
		cancel()
		<-ch
		t.Fatalf("exchanged %v before the callback echoed the issued state", early)
	}

	good := *ru
	good.RawQuery = url.Values{"code": {"good-code"}, "state": {state}}.Encode()
	resp, err := client.Get(good.String())
	if err != nil {
		cancel()
		t.Fatalf("callback: %v", err)
	}
	resp.Body.Close()

	var code int
	select {
	case code = <-ch:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("login did not finish after the matching state")
	}
	mu.Lock()
	got := append([]string(nil), codes...)
	mu.Unlock()
	if code != 0 || len(got) != 1 || got[0] != "good-code" {
		t.Fatalf("exit %d exchanged %v; want only good-code\nstdout:\n%s\nstderr:\n%s", code, got, stdout.String(), stderr.String())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte(envToken+"="+issuedToken)) {
		t.Fatalf("saved dotenv does not contain the token from the matching callback")
	}
}

func waitAuthorizeURL(t *testing.T, stdout, stderr *lockedBuf, d time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if raw := extractAuthorizeURL(stdout.String() + "\n" + stderr.String()); raw != "" {
			return raw
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no authorize URL\nstdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
	return ""
}

func assertListensOn127001Only(t *testing.T, redirect *url.URL) {
	t.Helper()
	port, err := strconv.Atoi(redirect.Port())
	if err != nil || port == 0 {
		t.Fatalf("redirect port %q", redirect.Port())
	}
	deadline := time.Now().Add(2 * time.Second)
	var addrs []net.IP
	for time.Now().Before(deadline) {
		addrs = listeningAddrs(t, port)
		if len(addrs) > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(addrs) == 0 {
		t.Fatalf("nothing is listening on port %d", port)
	}
	for _, ip := range addrs {
		if ip.String() != "127.0.0.1" {
			t.Errorf("OAuth callback listens on %s:%d, want only 127.0.0.1", ip, port)
		}
	}
}

func listeningAddrs(t *testing.T, port int) []net.IP {
	t.Helper()
	var out []net.IP
	for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Scan() // header
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 4 || fields[3] != "0A" {
				continue
			}
			ip, p, ok := parseProcAddr(fields[1])
			if ok && p == port {
				out = append(out, ip)
			}
		}
		f.Close()
	}
	return out
}

func parseProcAddr(s string) (net.IP, int, bool) {
	ipHex, portHex, ok := strings.Cut(s, ":")
	if !ok {
		return nil, 0, false
	}
	raw, err := hex.DecodeString(ipHex)
	if err != nil {
		return nil, 0, false
	}
	port, err := strconv.ParseUint(portHex, 16, 16)
	if err != nil {
		return nil, 0, false
	}
	switch len(raw) {
	case 4:
		return net.IPv4(raw[3], raw[2], raw[1], raw[0]), int(port), true
	case 16:
		ip := make(net.IP, 16)
		// Four little-endian 32-bit words.
		for i := 0; i < 4; i++ {
			ip[i*4+0] = raw[i*4+3]
			ip[i*4+1] = raw[i*4+2]
			ip[i*4+2] = raw[i*4+1]
			ip[i*4+3] = raw[i*4+0]
		}
		return ip, int(port), true
	default:
		return nil, 0, false
	}
}

func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	var unlock int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, m.Fd(), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		m.Close()
		t.Fatalf("unlock pty: %v", errno)
	}
	var n uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, m.Fd(), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&n))); errno != 0 {
		m.Close()
		t.Fatalf("pty number: %v", errno)
	}
	s, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		m.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		m.Close()
		s.Close()
	})
	return m, s
}
