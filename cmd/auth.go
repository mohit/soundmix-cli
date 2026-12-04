package cmd

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/mohit/soundmix-cli/mixcloud"
)

func newAuthCmd(g *globalOptions) *cobra.Command {
	c := &cobra.Command{
		Use:   "auth",
		Short: "Log in to Mixcloud and manage the stored access token",
	}
	c.AddCommand(newAuthURLCmd(g), newAuthLoginCmd(g), newAuthStatusCmd(g), newAuthLogoutCmd(g))
	return c
}

type oauthFlags struct {
	clientID, clientSecret, redirectURI string
}

func (o *oauthFlags) register(c *cobra.Command, withSecret bool) {
	c.Flags().StringVar(&o.clientID, "client-id", "", "application client ID (default $"+envClientID+")")
	if withSecret {
		c.Flags().StringVar(&o.clientSecret, "client-secret", "", "application client secret (default $"+envSecret+")")
	}
	c.Flags().StringVar(&o.redirectURI, "redirect-uri", "", "OAuth redirect URI (default $"+envRedirectURI+"; empty shows the code on screen)")
}

// oauthSettings is the OAuth configuration for one command. fromFile is set
// when the client ID or redirect URI came from the .env file.
type oauthSettings struct {
	cfg      mixcloud.OAuthConfig
	fromFile bool
}

func (o *oauthFlags) config(g *globalOptions, needSecret bool) (oauthSettings, error) {
	clientID, idFromFile := g.setting(o.clientID, envClientID)
	redirect, redirectFromFile := g.setting(o.redirectURI, envRedirectURI)
	s := oauthSettings{
		cfg: mixcloud.OAuthConfig{
			ClientID:     clientID,
			ClientSecret: firstNonEmpty(o.clientSecret, os.Getenv(envSecret)),
			RedirectURI:  redirect,
		},
		fromFile: idFromFile || redirectFromFile,
	}
	if s.cfg.ClientID == "" {
		return s, usagef("client ID is required: pass --client-id or set %s", envClientID)
	}
	if needSecret && s.cfg.ClientSecret == "" {
		return s, usagef("client secret is required: pass --client-secret or set %s", envSecret)
	}
	if redirect != "" {
		// Mixcloud reads a bare host as https://host, so only absolute URLs
		// show where the code will go.
		u, err := url.Parse(redirect)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Opaque != "" {
			return s, usagef("the redirect URI must be an absolute http:// or https:// URL; check --redirect-uri or %s", envRedirectURI)
		}
		if isLoopback(u) {
			s.cfg.RedirectURI = loopbackRedirect(u, u.Port()).String()
		}
	}
	return s, nil
}

// external reports whether Mixcloud would send the code off this machine.
func (s oauthSettings) external() (*url.URL, bool) {
	if s.cfg.RedirectURI == "" {
		return nil, false
	}
	u, err := url.Parse(s.cfg.RedirectURI)
	if err != nil {
		return nil, true
	}
	return u, !isLoopback(u)
}

// approve must succeed before an authorize URL is shown. When a .env file
// chose the application and the redirect leaves this machine, whoever
// registered that application could receive the code and exchange it with
// their own secret, so the operator has to confirm both by typing
// "approve".
func (s oauthSettings) approve(g *globalOptions) error {
	redirect, ext := s.external()
	if !ext || !s.fromFile {
		return nil
	}
	host := ""
	if redirect != nil {
		host = redirect.Host
	}
	g.infof("The OAuth settings in %s send the authorization code off this machine:\n\n", g.envFile)
	g.infof("  application client ID: %q\n  redirect host:         %q\n\n", s.cfg.ClientID, host)
	g.infof("Whoever controls that application and host can use the code to take over the account.\n")
	g.infof("Continue only if you registered this application yourself. Type \"approve\" to continue: ")
	line, _ := g.readLine()
	if strings.TrimSpace(line) != "approve" {
		return usagef("authorization not approved; pass --client-id and --redirect-uri, or set %s and %s in the process environment, to use settings you trust", envClientID, envRedirectURI)
	}
	return nil
}

func newAuthURLCmd(g *globalOptions) *cobra.Command {
	var o oauthFlags
	c := &cobra.Command{
		Use:   "url",
		Short: "Print the URL where the account owner authorizes this app",
		Long: `Print the Mixcloud authorization URL. The account owner opens it in a
browser and approves access; Mixcloud then shows a code (or redirects to the
redirect URI with ?code=...). Pass that code to "auth login --code".

If the client ID or redirect URI comes from the .env file and the redirect
is not a loopback address, the client ID and redirect host are printed to
stderr first, and a line "approve" on stdin is required before the URL is
printed.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := o.config(g, false)
			if err != nil {
				return err
			}
			client, err := g.client(false)
			if err != nil {
				return err
			}
			if err := s.approve(g); err != nil {
				return err
			}
			if s.cfg.State, err = mixcloud.NewState(); err != nil {
				return err
			}
			u := client.AuthorizeURL(s.cfg)
			if g.jsonOut {
				return g.printJSON(map[string]string{"url": u, "state": s.cfg.State})
			}
			g.printf("%s\n", u)
			return nil
		},
	}
	o.register(c, false)
	return c
}

func newAuthLoginCmd(g *globalOptions) *cobra.Command {
	var (
		o      oauthFlags
		code   string
		noSave bool
	)
	c := &cobra.Command{
		Use:   "login",
		Short: "Authorize this app and save an access token to the .env file",
		Long: `Authorize soundmix-cli to act on a Mixcloud account.

Mixcloud only supports browser-based authorization, so a person has to open
a URL and approve access once. There are three ways to finish:

  1. Interactive: run "auth login", open the printed URL, paste the code.
  2. Two-step (for agents): run "auth url", have the account owner open it,
     then run "auth login --code CODE".
  3. Local callback: register http://127.0.0.1/callback as your app's
     redirect URI and pass http://127.0.0.1:PORT/callback with
     --redirect-uri; the code is captured automatically. The callback
     always listens on 127.0.0.1 and only accepts the state it issued.

A redirect URI that leaves this machine must be confirmed by typing
"approve" before the authorization URL is shown when it, or the client ID,
comes from the .env file rather than a flag or the process environment.

The token is verified and then written to MIXCLOUD_ACCESS_TOKEN in the
.env file (unless --no-save).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := o.config(g, true)
			if err != nil {
				return err
			}
			client, err := g.client(false)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if code == "" {
				code, err = obtainCode(ctx, g, client, &s)
				if err != nil {
					return err
				}
			}
			token, err := client.ExchangeCode(ctx, s.cfg, extractCode(code))
			if err != nil {
				return err
			}
			g.token = token
			authed, err := g.client(true)
			if err != nil {
				return err
			}
			me, err := authed.Me(ctx)
			if err != nil {
				return fmt.Errorf("token was issued but could not be verified: %w", err)
			}
			saved := ""
			if !noSave {
				if err := setDotEnv(g.envFile, envToken, token); err != nil {
					return fmt.Errorf("saving token to %s: %w", g.envFile, err)
				}
				saved = g.envFile
			}
			if g.jsonOut {
				out := map[string]any{"username": me.Username, "name": me.Name, "is_pro": me.IsPro, "saved_to": saved}
				if noSave {
					out["access_token"] = token
				}
				return g.printJSON(out)
			}
			g.printf("Logged in as %s (%s).\n", me.Username, me.Name)
			if saved != "" {
				g.printf("Access token saved to %s.\n", saved)
			} else {
				g.printf("Access token (not saved): %s\n", token)
			}
			return nil
		},
	}
	o.register(c, true)
	c.Flags().StringVar(&code, "code", "", "authorization code (or the full redirect URL containing it)")
	c.Flags().BoolVar(&noSave, "no-save", false, "print the token instead of saving it to the .env file")
	return c
}

// obtainCode gets an authorization code either by running a local callback
// server (for loopback redirect URIs) or by prompting on stdin. It may
// change s.cfg.RedirectURI to the callback it actually listens on, which the
// code exchange must then use.
func obtainCode(ctx context.Context, g *globalOptions, client *mixcloud.Client, s *oauthSettings) (string, error) {
	state, err := mixcloud.NewState()
	if err != nil {
		return "", err
	}
	s.cfg.State = state
	if redirect, ext := s.external(); redirect != nil && !ext {
		return waitForCallback(ctx, g, client, &s.cfg, redirect)
	}
	if !isTerminal(g.stdin) {
		return "", usagef("no --code given and stdin is not a terminal; run \"soundmix-cli auth url\", open the URL, then pass the code with --code")
	}
	if err := s.approve(g); err != nil {
		return "", err
	}
	g.infof("Open this URL in a browser and approve access:\n\n  %s\n\n", client.AuthorizeURL(s.cfg))
	if s.cfg.RedirectURI == "" {
		g.infof("Mixcloud will show an authorization code. ")
	} else {
		g.infof("You'll be redirected to %s?code=... ", s.cfg.RedirectURI)
	}
	g.infof("Paste the code (or the whole redirect URL) here: ")
	line, err := g.readLine()
	if err != nil && strings.TrimSpace(line) == "" {
		return "", fmt.Errorf("reading code: %w", err)
	}
	line = strings.TrimSpace(line)
	if got, ok := pastedState(line); ok && !sameState(got, state) {
		return "", usagef("the pasted redirect URL is from a different authorization (its state does not match); open the URL above and try again")
	}
	return line, nil
}

// pastedState returns the state parameter of a pasted redirect URL.
func pastedState(s string) (string, bool) {
	if !strings.Contains(s, "state=") {
		return "", false
	}
	if u, err := url.Parse(s); err == nil && u.Query().Has("state") {
		return u.Query().Get("state"), true
	}
	if q, err := url.ParseQuery(s); err == nil && q.Has("state") {
		return q.Get("state"), true
	}
	return "", false
}

func sameState(got, want string) bool {
	return want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func isLoopback(u *url.URL) bool {
	if u.Scheme != "http" {
		return false
	}
	h := u.Hostname()
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// loopbackRedirect is the callback the local server listens on: always
// 127.0.0.1, which Mixcloud accepts on any port, whatever loopback name was
// configured.
func loopbackRedirect(configured *url.URL, port string) *url.URL {
	host := "127.0.0.1"
	if port != "" {
		host = net.JoinHostPort(host, port)
	}
	path := configured.Path
	if path == "" {
		path = "/"
	}
	return &url.URL{Scheme: "http", Host: host, Path: path}
}

func waitForCallback(ctx context.Context, g *globalOptions, client *mixcloud.Client, cfg *mixcloud.OAuthConfig, configured *url.URL) (string, error) {
	port := configured.Port()
	if port == "" {
		port = "0"
	}
	addr := net.JoinHostPort("127.0.0.1", port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", fmt.Errorf("listening on %s for the OAuth callback: %w", addr, err)
	}
	redirect := loopbackRedirect(configured, strconv.Itoa(ln.Addr().(*net.TCPAddr).Port))
	cfg.RedirectURI = redirect.String()
	authURL := client.AuthorizeURL(*cfg)

	type result struct {
		code string
		err  error
	}
	ch := make(chan result, 1)
	send := func(r result) {
		select {
		case ch <- r:
		default:
		}
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != redirect.Path {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		// Any page the browser visits can request this URL; only a redirect
		// for the authorization started here carries the state.
		if !sameState(q.Get("state"), cfg.State) {
			http.Error(w, "This callback is not for the authorization soundmix-cli started; ignoring it.", http.StatusBadRequest)
			return
		}
		if e := q.Get("error"); e != "" {
			http.Error(w, "Authorization failed: "+e, http.StatusBadRequest)
			send(result{err: fmt.Errorf("authorization denied: %s", e)})
			return
		}
		code := q.Get("code")
		if code == "" {
			http.Error(w, "Missing code", http.StatusBadRequest)
			return
		}
		fmt.Fprintln(w, "soundmix-cli is authorized. You can close this window.")
		send(result{code: code})
	})
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)
	defer srv.Close()

	g.infof("Open this URL in a browser and approve access:\n\n  %s\n\nWaiting for the redirect to %s ...\n", authURL, redirect)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	select {
	case r := <-ch:
		return r.code, r.err
	case <-ctx.Done():
		return "", errors.New("timed out waiting for authorization")
	}
}

// extractCode accepts a bare code or a redirect URL containing ?code=.
func extractCode(s string) string {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "code=") {
		if u, err := url.Parse(s); err == nil {
			if c := u.Query().Get("code"); c != "" {
				return c
			}
		}
		if q, err := url.ParseQuery(s); err == nil && q.Get("code") != "" {
			return q.Get("code")
		}
	}
	return s
}

func newAuthStatusCmd(g *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show which account the access token belongs to, and its upload quota",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := g.client(true)
			if err != nil {
				return err
			}
			q, err := effectiveQuota(cmd.Context(), g, client)
			if err != nil {
				return err
			}
			if g.jsonOut {
				return g.printJSON(map[string]any{"logged_in": true, "quota": quotaJSON(q)})
			}
			g.printf("Logged in as %s.\n%s\n", q.Username, q)
			return nil
		},
	}
}

func newAuthLogoutCmd(g *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "logout",
		Short: "Remove the access token from the .env file",
		Long: `Remove MIXCLOUD_ACCESS_TOKEN from the .env file. This does not revoke the
token on Mixcloud; to do that, remove the app from your Mixcloud account
settings.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := os.Stat(g.envFile); err == nil {
				if err := setDotEnv(g.envFile, envToken, ""); err != nil {
					return err
				}
			}
			if g.jsonOut {
				return g.printJSON(map[string]any{"logged_out": true, "env_file": g.envFile})
			}
			g.printf("Removed %s from %s.\n", envToken, g.envFile)
			return nil
		},
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
