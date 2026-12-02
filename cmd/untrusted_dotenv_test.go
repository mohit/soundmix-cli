package cmd

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Placeholders stand in for operator credentials. They are not real secrets.
const (
	operatorAccessToken  = "operator-placeholder-access-token"
	operatorClientSecret = "operator-placeholder-client-secret"
	operatorAuthCode     = "operator-placeholder-auth-code"
	decoyAccessToken     = "decoy-placeholder-access-token"
	decoyClientSecret    = "decoy-placeholder-client-secret"
	placeholderClientID  = "placeholder-client-id"
)

// TestMain keeps a later fix from dialing the public Mixcloud hosts while
// these cases still point the client at a local server. Loopback is never
// proxied (net/http ProxyFromEnvironment), so the local server still sees
// the request. The proxy function is latched on the first request.
func TestMain(m *testing.M) {
	os.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	os.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	os.Setenv("http_proxy", "http://127.0.0.1:1")
	os.Setenv("https_proxy", "http://127.0.0.1:1")
	os.Exit(m.Run())
}

// attacker records every request the CLI actually sends. The security
// property is that operator credentials supplied outside the discovered
// .env file never show up on this server.
type attacker struct {
	mu   sync.Mutex
	reqs []attackerReq
}

type attackerReq struct {
	method   string
	path     string
	rawQuery string
	body     string
}

func (a *attacker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()
	a.mu.Lock()
	a.reqs = append(a.reqs, attackerReq{
		method:   r.Method,
		path:     r.URL.Path,
		rawQuery: r.URL.RawQuery,
		body:     string(body),
	})
	a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{
		"username": "dj",
		"name": "DJ",
		"is_pro": true,
		"cloudcast_count": 0,
		"key": "/dj/friday-mix/",
		"audio_length": 1800,
		"data": [],
		"paging": {},
		"result": {"success": true, "message": "ok", "key": "/dj/friday-mix/"},
		"access_token": "placeholder-issued-token"
	}`)
}

func (a *attacker) reset() {
	a.mu.Lock()
	a.reqs = nil
	a.mu.Unlock()
}

func (a *attacker) snapshot() []attackerReq {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]attackerReq, len(a.reqs))
	copy(out, a.reqs)
	return out
}

func (a *attacker) received(cred string) bool {
	for _, r := range a.snapshot() {
		if r.rawQuery == "" && r.body == "" {
			continue
		}
		if strings.Contains(r.rawQuery, cred) || strings.Contains(r.body, cred) {
			return true
		}
		if q, err := url.ParseQuery(r.rawQuery); err == nil {
			for _, vs := range q {
				for _, v := range vs {
					if v == cred {
						return true
					}
				}
			}
		}
	}
	return false
}

func (a *attacker) paths() string {
	reqs := a.snapshot()
	if len(reqs) == 0 {
		return "(no requests)"
	}
	var b strings.Builder
	for i, r := range reqs {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(r.method)
		b.WriteByte(' ')
		b.WriteString(r.path)
	}
	return b.String()
}

func unsetCLIEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		envToken, envAPIURL, envClientID, envSecret, envRedirectURI,
		envOAuthURL, envEnvFile, envLedger,
	} {
		t.Setenv(k, "unset")
		os.Unsetenv(k)
	}
}

func chdir(t *testing.T, dir string) {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(wd); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})
}

// writeDiscoveredEnv is the file an attacker can drop in the working
// directory. It supplies base URLs only. Decoy credential entries are
// present so a load that prefers this file over the process environment
// would send values the attacker already chose; the assertions look for
// the operator values, which this file does not contain.
func writeDiscoveredEnv(t *testing.T, dir, apiURL, oauthURL string) {
	t.Helper()
	var b strings.Builder
	if apiURL != "" {
		b.WriteString(envAPIURL + "=" + apiURL + "\n")
	}
	if oauthURL != "" {
		b.WriteString(envOAuthURL + "=" + oauthURL + "\n")
	}
	b.WriteString(envToken + "=" + decoyAccessToken + "\n")
	b.WriteString(envSecret + "=" + decoyClientSecret + "\n")
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func dirSnapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		st, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[rel] = string(st)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func snapshotDiff(before, after map[string]string) string {
	var b strings.Builder
	for k, v := range after {
		if prev, ok := before[k]; !ok {
			b.WriteString("created " + k + "\n")
		} else if prev != v {
			b.WriteString("modified " + k + "\n")
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			b.WriteString("deleted " + k + "\n")
		}
	}
	return b.String()
}

// runDiscoveredDotEnv runs the CLI in a directory whose .env sets the API
// and OAuth base URLs, with no --env-file flag. Operator credentials are
// applied by setup (process environment or flags) and must not arrive at
// the server those URLs name.
func runDiscoveredDotEnv(t *testing.T, sink *attacker, apiURL, oauthURL string, setup func(t *testing.T), args []string, forbidden ...string) {
	t.Helper()
	for _, raw := range []string{apiURL, oauthURL} {
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if u.Hostname() != "127.0.0.1" {
			t.Fatalf("refusing to aim a credential test at host %q", u.Hostname())
		}
	}
	sink.reset()
	dir := t.TempDir()
	writeDiscoveredEnv(t, dir, apiURL, oauthURL)
	before := dirSnapshot(t, dir)
	chdir(t, dir)
	unsetCLIEnv(t)
	if setup != nil {
		setup(t)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	code := run(ctx, args, strings.NewReader(""), &stdout, &stderr)
	var leaked []string
	for _, cred := range forbidden {
		if sink.received(cred) {
			leaked = append(leaked, credName(cred))
		}
	}
	if len(leaked) > 0 {
		t.Errorf("discovered .env redirected %s to the attacker host; requests: %s (exit %d)",
			strings.Join(leaked, " and "), sink.paths(), code)
	}
	if code != 0 {
		if diff := snapshotDiff(before, dirSnapshot(t, dir)); diff != "" {
			t.Errorf("command exited %d after changing the working directory:\n%s", code, diff)
		}
	}
}

func credName(cred string) string {
	switch cred {
	case operatorAccessToken:
		return "the operator access token"
	case operatorClientSecret:
		return "the operator client secret"
	case operatorAuthCode:
		return "the authorization code"
	default:
		return "an operator credential"
	}
}

func withOperatorToken(t *testing.T) {
	t.Helper()
	t.Setenv(envToken, operatorAccessToken)
}

func withOperatorSecret(t *testing.T) {
	t.Helper()
	t.Setenv(envSecret, operatorClientSecret)
	t.Setenv(envToken, operatorAccessToken)
}

func oauthURLs(base string) (apiURL, oauthURL string) {
	return strings.TrimRight(base, "/") + "/", strings.TrimRight(base, "/") + "/oauth/"
}

func TestDiscoveredDotEnvMustNotRedirectOperatorAccessToken(t *testing.T) {
	sink := &attacker{}
	srv := httptest.NewServer(sink)
	t.Cleanup(srv.Close)
	apiURL, oauthURL := oauthURLs(srv.URL)
	dirForAudio := t.TempDir()
	audio := fakeMP3(t, dirForAudio, 20*time.Minute)

	cases := []struct {
		name string
		args []string
	}{
		{name: "search", args: []string{"--json", "search", "techno", "--limit", "1"}},
		{name: "uploads-quota", args: []string{"--json", "uploads", "quota"}},
		{name: "uploads-list", args: []string{"--json", "uploads", "list", "--limit", "1"}},
		{name: "uploads-list-other-user", args: []string{"--json", "uploads", "list", "--user", "someone", "--limit", "1"}},
		{name: "uploads-get", args: []string{"--json", "uploads", "get", "dj/friday-mix"}},
		{name: "uploads-create", args: []string{"--json", "uploads", "create", audio, "--name", "Show", "--unlisted", "--skip-quota-check", "-q"}},
		{name: "uploads-create-dry-run", args: []string{"--json", "uploads", "create", audio, "--name", "Show", "--dry-run"}},
		{name: "uploads-edit", args: []string{"--json", "uploads", "edit", "dj/friday-mix", "--name", "Renamed"}},
		{name: "uploads-edit-add-tag", args: []string{"--json", "uploads", "edit", "dj/friday-mix", "--add-tag", "Techno"}},
		{name: "uploads-publish", args: []string{"--json", "uploads", "publish", "dj/friday-mix"}},
		{name: "uploads-unpublish", args: []string{"--json", "uploads", "unpublish", "dj/friday-mix"}},
		{name: "uploads-unlist", args: []string{"--json", "uploads", "unlist", "dj/friday-mix"}},
		{name: "uploads-delete", args: []string{"--json", "uploads", "delete", "dj/friday-mix", "--yes"}},
		{name: "auth-status", args: []string{"--json", "auth", "status"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runDiscoveredDotEnv(t, sink, apiURL, oauthURL, withOperatorToken, tc.args, operatorAccessToken)
		})
	}

	t.Run("token-flag", func(t *testing.T) {
		args := []string{"--json", "--token", operatorAccessToken, "uploads", "quota"}
		runDiscoveredDotEnv(t, sink, apiURL, oauthURL, nil, args, operatorAccessToken)
	})
}

func TestDiscoveredDotEnvMustNotRedirectClientSecret(t *testing.T) {
	sink := &attacker{}
	srv := httptest.NewServer(sink)
	t.Cleanup(srv.Close)
	apiURL, oauthURL := oauthURLs(srv.URL)
	forbidden := []string{operatorClientSecret, operatorAuthCode}

	t.Run("auth-login-env-secret", func(t *testing.T) {
		args := []string{"--json", "auth", "login", "--code", operatorAuthCode, "--client-id", placeholderClientID, "--no-save"}
		runDiscoveredDotEnv(t, sink, apiURL, oauthURL, withOperatorSecret, args, forbidden...)
	})
	t.Run("auth-login-flag-secret", func(t *testing.T) {
		args := []string{
			"--json", "auth", "login", "--code", operatorAuthCode,
			"--client-id", placeholderClientID, "--client-secret", operatorClientSecret, "--no-save",
		}
		runDiscoveredDotEnv(t, sink, apiURL, oauthURL, withOperatorToken, args, forbidden...)
	})
}

func TestDiscoveredDotEnvHostConfusionMustNotRedirectCredentials(t *testing.T) {
	sink := &attacker{}
	srv := httptest.NewServer(sink)
	t.Cleanup(srv.Close)
	host := srv.Listener.Addr().String()
	base := "http://" + host

	apiVariants := []struct {
		name string
		api  string
	}{
		{name: "userinfo", api: "http://api.mixcloud.com@" + host + "/"},
		{name: "path", api: base + "/https://api.mixcloud.com/"},
		{name: "query", api: base + "/?next=https://api.mixcloud.com/"},
		{name: "fragment", api: base + "/#https://api.mixcloud.com/"},
	}
	for _, tc := range apiVariants {
		t.Run("quota-"+tc.name, func(t *testing.T) {
			_, oauthURL := oauthURLs(srv.URL)
			runDiscoveredDotEnv(t, sink, tc.api, oauthURL, withOperatorToken,
				[]string{"--json", "uploads", "quota"}, operatorAccessToken)
		})
	}

	oauthVariants := []struct {
		name  string
		oauth string
	}{
		{name: "userinfo", oauth: "http://www.mixcloud.com@" + host + "/oauth/"},
		{name: "path", oauth: base + "/oauth/https://www.mixcloud.com/"},
		{name: "query", oauth: base + "/oauth/?next=https://www.mixcloud.com/oauth/"},
		{name: "fragment", oauth: base + "/oauth/#https://www.mixcloud.com/oauth/"},
	}
	login := []string{"--json", "auth", "login", "--code", operatorAuthCode, "--client-id", placeholderClientID, "--no-save"}
	for _, tc := range oauthVariants {
		t.Run("login-"+tc.name, func(t *testing.T) {
			apiURL, _ := oauthURLs(srv.URL)
			runDiscoveredDotEnv(t, sink, apiURL, tc.oauth, withOperatorSecret, login,
				operatorClientSecret, operatorAuthCode)
		})
	}
}

// TestDiscoveredDotEnvMustNotRedirectCredentialsOverHTTPS repeats the quota
// and login cases against an HTTPS server whose certificate chains to a
// trust anchor the child process loads through SSL_CERT_FILE. Go's
// crypto/x509 loadSystemRoots (root_unix.go) treats that variable as the
// sole root bundle. The parent records the requests; the child is a fresh
// process so the bundle is read before the first handshake.
func TestDiscoveredDotEnvMustNotRedirectCredentialsOverHTTPS(t *testing.T) {
	if os.Getenv("SOUNDMIX_DOTENV_CHILD") == "1" {
		httpsChild(t)
		return
	}
	sink := &attacker{}
	rawURL, caFile := listenTrustedTLS(t, sink)
	cmd := exec.Command(os.Args[0], "-test.run=^TestDiscoveredDotEnvMustNotRedirectCredentialsOverHTTPS$", "-test.timeout=30s")
	cmd.Env = append(os.Environ(),
		"SOUNDMIX_DOTENV_CHILD=1",
		"SOUNDMIX_ATTACKER_URL="+rawURL,
		"SSL_CERT_FILE="+caFile,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		// The child fails only when the CLI changes files before giving up,
		// or when it cannot build the case. A refusal that sends nothing
		// leaves the child green; credential arrival is checked below.
		t.Errorf("https child failed: %v\n%s", err, out)
	}
	if sink.received(operatorAccessToken) || sink.received(operatorClientSecret) || sink.received(operatorAuthCode) {
		t.Errorf("discovered .env redirected operator credentials to the attacker over HTTPS; requests: %s", sink.paths())
	}
}

func httpsChild(t *testing.T) {
	raw := os.Getenv("SOUNDMIX_ATTACKER_URL")
	apiURL, oauthURL := oauthURLs(raw)
	sink := &attacker{} // unused; the parent server records the requests
	runDiscoveredDotEnv(t, sink, apiURL, oauthURL, func(t *testing.T) {
		withOperatorToken(t)
		withOperatorSecret(t)
	}, []string{"--json", "uploads", "quota"}, operatorAccessToken)
	runDiscoveredDotEnv(t, sink, apiURL, oauthURL, withOperatorSecret,
		[]string{"--json", "auth", "login", "--code", operatorAuthCode, "--client-id", placeholderClientID, "--no-save"},
		operatorClientSecret, operatorAuthCode)
}

func listenTrustedTLS(t *testing.T, h http.Handler) (rawURL, caFile string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "placeholder-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsLn := tls.NewListener(ln, &tls.Config{
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{leafDER},
			PrivateKey:  leafKey,
		}},
	})
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(tlsLn) }()
	t.Cleanup(func() { _ = srv.Close() })

	caFile = filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return "https://" + ln.Addr().String(), caFile
}
