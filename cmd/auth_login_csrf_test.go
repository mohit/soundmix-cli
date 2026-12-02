package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests are the specification for the loopback login callback.
// They fail while auth login accepts an authorization code that was not
// bound to this attempt.
//
// The callback must ignore every request whose state is not the value this
// attempt put in the authorize URL, and it must not exchange a code from one
// request because a different request carried the matching state. Only one
// matching request may be exchanged. A code that arrives without that state
// must leave the saved token untouched.

const (
	placeholderClientID      = "placeholder-client-id"
	placeholderClientSecret  = "placeholder-client-secret"
	placeholderExistingToken = "placeholder-existing-token"
	placeholderAttackerCode  = "placeholder-attacker-code"
	placeholderAttackerToken = "placeholder-attacker-token"
	placeholderOperatorCode  = "placeholder-operator-code"
	placeholderOperatorToken = "placeholder-new-operator-token"
	placeholderAttackerUser  = "attacker-user"
	placeholderOperatorUser  = "operator-user"
)

func TestLoopbackLoginCallbackBindsCodeToState(t *testing.T) {
	for _, host := range []string{"localhost", "127.0.0.1", "::1"} {
		t.Run(host, func(t *testing.T) {
			assertLoopbackLoginBindsCodeToState(t, host)
		})
	}
}

func TestLoopbackLoginStateIsUniquePerAttempt(t *testing.T) {
	// Attempts run one after another. auth login loads the env file into the
	// process environment, which is shared by goroutines in this test.
	stateA := loginState(t)
	stateB := loginState(t)
	if !oauthStateOK(stateA) || !oauthStateOK(stateB) {
		t.Fatalf("authorize URL state must be a fresh unguessable value, got %q and %q", stateA, stateB)
	}
	if stateA == stateB {
		t.Fatal("two logins published the same OAuth state")
	}
}

func loginState(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	api := newLoginCSRFStub(t)
	host := "127.0.0.1"
	port := freePort(t, host)
	redirect := redirectURI(host, port)
	envPath := filepath.Join(dir, ".env")
	writeLoginEnv(t, envPath, api, redirect)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, stderr, done := startLoginOnEnv(t, ctx, envPath)
	var state string
	if !waitFor(3*time.Second, func() bool {
		state = stateFromAuthorizeURL(stderr.String(), redirect)
		return strings.Contains(stderr.String(), "Waiting for the redirect")
	}) {
		cancel()
		t.Fatalf("login did not reach the callback wait: %s", stderr.String())
	}
	cancel()
	if _, ok := done.wait(3 * time.Second); !ok {
		t.Fatal("login did not stop after cancel")
	}
	return state
}

func assertLoopbackLoginBindsCodeToState(t *testing.T, host string) {
	t.Helper()
	dir := t.TempDir()
	api := newLoginCSRFStub(t)
	port := freePort(t, host)
	redirect := redirectURI(host, port)
	envPath := filepath.Join(dir, ".env")
	before := writeLoginEnv(t, envPath, api, redirect)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stdout, stderr, done := startLoginOnEnv(t, ctx, envPath)

	var state string
	if !waitFor(3*time.Second, func() bool {
		state = stateFromAuthorizeURL(stderr.String(), redirect)
		return strings.Contains(stderr.String(), "Waiting for the redirect")
	}) {
		t.Fatalf("login did not reach the callback wait: %s", stderr.String())
	}
	authURL := authorizeURL(stderr.String())
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("authorize URL %q: %v", authURL, err)
	}
	if parsed.Query().Get("client_id") != placeholderClientID || parsed.Query().Get("redirect_uri") != redirect {
		t.Fatalf("authorize URL %s", authURL)
	}

	// The request described by the attack: a code chosen by someone else,
	// with no matching state, delivered to the loopback callback.
	if err := getCallback(redirect, "code="+url.QueryEscape(placeholderAttackerCode)); err != nil {
		t.Fatalf("callback server did not accept the foreign code: %v", err)
	}
	accepted := waitFor(2*time.Second, func() bool {
		return api.exchanged() != nil || done.finished() || envBytes(t, envPath) != before
	})

	var problems []string
	if !oauthStateOK(state) {
		problems = append(problems, fmt.Sprintf("authorize URL has no unguessable state (got %q)", state))
	}
	if accepted || api.exchanged() != nil || envBytes(t, envPath) != before || done.finished() {
		vals, _ := readDotEnv(envPath)
		problems = append(problems, fmt.Sprintf(
			"foreign code was accepted: exchanged %q, login finished %v, saved token is for %s",
			api.exchanged(), done.finished(), tokenOwner(vals[envToken]),
		))
	}
	if len(problems) > 0 {
		t.Fatal(strings.Join(problems, "; "))
	}

	// A later request must not exchange a code that arrived on an earlier,
	// non-matching request. Each of these is a foreign code.
	foreign := []string{
		"code=" + url.QueryEscape(placeholderAttackerCode+"-omit"),
		"code=" + url.QueryEscape(placeholderAttackerCode+"-wrong") + "&state=not-this-login",
		"code=" + url.QueryEscape(placeholderAttackerCode+"-prefix") + "&state=" + url.QueryEscape(state+"extra"),
		"code=" + url.QueryEscape(placeholderAttackerCode+"-dup") + "&state=wrong-state&state=" + url.QueryEscape(state),
		"state=" + url.QueryEscape(state),
	}
	for _, q := range foreign {
		if err := getCallback(redirect, q); err != nil {
			t.Fatalf("callback server stopped listening after a non-matching request %q: %v", q, err)
		}
	}
	if waitFor(2*time.Second, func() bool {
		return api.exchanged() != nil || done.finished() || envBytes(t, envPath) != before
	}) {
		t.Fatalf("non-matching callback was exchanged: codes %q env changed %v done %v",
			api.exchanged(), envBytes(t, envPath) != before, done.finished())
	}

	if err := getCallback(redirect, "code="+url.QueryEscape(placeholderOperatorCode)+"&state="+url.QueryEscape(state)); err != nil {
		t.Fatalf("matching callback was not accepted: %v", err)
	}
	exitCode, ok := done.wait(5 * time.Second)
	if !ok {
		t.Fatal("matching callback did not finish login")
	}
	if exitCode != 0 {
		t.Fatalf("exit %d, stderr %s", exitCode, stderr.String())
	}
	got := api.exchanged()
	if len(got) != 1 || got[0] != placeholderOperatorCode {
		t.Fatalf("exchanged codes %q, want only the code from the matching request", got)
	}
	vals, err := readDotEnv(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if vals[envToken] != placeholderOperatorToken {
		t.Fatalf("saved token belongs to %q", tokenOwner(vals[envToken]))
	}
	if vals[envClientID] != placeholderClientID || vals[envSecret] != placeholderClientSecret {
		t.Fatal("login rewrote client credentials")
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(stdout.String()), &out); err != nil {
		t.Fatalf("stdout %s", stdout.String())
	}
	if out["username"] != placeholderOperatorUser {
		t.Fatalf("logged in as %v", out["username"])
	}

	// A second matching request must not be exchanged after the listener is done.
	_ = getCallback(redirect, "code="+url.QueryEscape(placeholderAttackerCode+"-late")+"&state="+url.QueryEscape(state))
	time.Sleep(200 * time.Millisecond)
	if codes := api.exchanged(); len(codes) != 1 {
		t.Fatalf("exchanged a second callback: %q", codes)
	}
}

func tokenOwner(token string) string {
	switch token {
	case placeholderExistingToken:
		return "the previously saved account"
	case placeholderOperatorToken:
		return "the operator"
	case placeholderAttackerToken:
		return "the attacker"
	default:
		return "an unexpected account"
	}
}

func oauthStateOK(state string) bool {
	if len(state) < 22 {
		return false
	}
	for _, r := range state {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-' || r == '_' || r == '.' || r == '~':
		default:
			return false
		}
	}
	return true
}

func stateFromAuthorizeURL(stderr, redirect string) string {
	raw := authorizeURL(stderr)
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if u.Query().Get("redirect_uri") != redirect && !strings.Contains(raw, "client_id=") {
		return ""
	}
	return u.Query().Get("state")
}

func authorizeURL(stderr string) string {
	for _, f := range strings.Fields(stderr) {
		if strings.Contains(f, "client_id=") {
			return strings.TrimRight(f, "\"'")
		}
	}
	return ""
}

type loginCSRFStub struct {
	*httptest.Server
	mu    sync.Mutex
	codes []string
}

func newLoginCSRFStub(t *testing.T) *loginCSRFStub {
	t.Helper()
	s := &loginCSRFStub{}
	mux := http.NewServeMux()
	// Token request shape from ExchangeCode: GET query client_id, client_secret,
	// code, and redirect_uri. Response shape from parseTokenResponse.
	mux.HandleFunc("GET /oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("client_id") != placeholderClientID || q.Get("client_secret") != placeholderClientSecret || q.Get("redirect_uri") == "" {
			http.Error(w, "bad client", http.StatusBadRequest)
			return
		}
		code := q.Get("code")
		s.mu.Lock()
		s.codes = append(s.codes, code)
		s.mu.Unlock()
		token := placeholderAttackerToken
		if code == placeholderOperatorCode {
			token = placeholderOperatorToken
		}
		fmt.Fprintf(w, `{"access_token": %q}`, token)
	})
	// Me() GETs /me/ and reads username from the JSON user.
	mux.HandleFunc("GET /me/", func(w http.ResponseWriter, r *http.Request) {
		user := placeholderAttackerUser
		name := "Attacker"
		if r.URL.Query().Get("access_token") == placeholderOperatorToken {
			user = placeholderOperatorUser
			name = "Operator"
		} else if r.URL.Query().Get("access_token") != placeholderAttackerToken {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error": {"type": "OAuthException", "message": "An invalid access token was provided."}}`)
			return
		}
		fmt.Fprintf(w, `{"username": %q, "name": %q, "is_pro": false}`, user, name)
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func (s *loginCSRFStub) exchanged() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.codes) == 0 {
		return nil
	}
	out := make([]string, len(s.codes))
	copy(out, s.codes)
	return out
}

func writeLoginEnv(t *testing.T, path string, api *loginCSRFStub, redirect string) string {
	t.Helper()
	content := fmt.Sprintf("%s=%s\n%s=%s\n%s=%s\n%s=%s\n%s=%s/oauth/\n%s=%s\n",
		envClientID, placeholderClientID,
		envSecret, placeholderClientSecret,
		envRedirectURI, redirect,
		envAPIURL, api.URL,
		envOAuthURL, api.URL,
		envToken, placeholderExistingToken,
	)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return content
}

type safeBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *safeBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type exitBox struct {
	ch   chan int
	mu   sync.Mutex
	code int
	set  bool
}

func newExitBox() *exitBox { return &exitBox{ch: make(chan int, 1)} }

func (b *exitBox) finish(code int) {
	b.mu.Lock()
	b.set = true
	b.code = code
	b.mu.Unlock()
	b.ch <- code
}

func (b *exitBox) finished() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.set
}

func (b *exitBox) wait(d time.Duration) (int, bool) {
	select {
	case code := <-b.ch:
		return code, true
	case <-time.After(d):
		return 0, false
	}
}

func startLoginOnEnv(t *testing.T, ctx context.Context, envPath string) (*safeBuf, *safeBuf, *exitBox) {
	t.Helper()
	clearMixcloudEnv(t)
	var stdout, stderr safeBuf
	done := newExitBox()
	go func() {
		done.finish(run(ctx, []string{"--env-file", envPath, "--json", "auth", "login"}, strings.NewReader(""), &stdout, &stderr))
	}()
	return &stdout, &stderr, done
}

func clearMixcloudEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{envToken, envAPIURL, envClientID, envSecret, envRedirectURI, envOAuthURL, envEnvFile} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
}

func freePort(t *testing.T, host string) int {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

func redirectURI(host string, port int) string {
	return "http://" + net.JoinHostPort(host, fmt.Sprintf("%d", port)) + "/callback"
}

func getCallback(redirect, rawQuery string) error {
	req, err := http.NewRequest(http.MethodGet, redirect+"?"+rawQuery, nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func waitFor(d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func envBytes(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
