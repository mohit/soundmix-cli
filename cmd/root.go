// Package cmd implements the soundmix-cli command line.
package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"time"

	"github.com/spf13/cobra"

	"github.com/mohit/soundmix-cli/mixcloud"
)

// Exit codes, documented in AGENTS.md.
const (
	exitError       = 1
	exitInvalid     = 2
	exitAuth        = 3
	exitNotFound    = 4
	exitRateLimited = 5
)

// Version is set at build time with -ldflags "-X github.com/mohit/soundmix-cli/cmd.Version=...".
var Version = "dev"

type globalOptions struct {
	jsonOut bool
	envFile string
	token   string
	stdout  io.Writer
	stderr  io.Writer
	stdin   io.Reader
	lines   *bufio.Reader
	// fromDotEnv holds the variables that came from the .env file rather
	// than the process environment. Anyone who can write into the working
	// directory can supply that file.
	fromDotEnv map[string]bool
}

// setting returns flag if set, else the environment variable key, and
// whether the value came from the .env file.
func (g *globalOptions) setting(flag, key string) (string, bool) {
	if flag != "" {
		return flag, false
	}
	v := os.Getenv(key)
	return v, v != "" && g.fromDotEnv[key]
}

// readLine reads one line from stdin. All prompts share one buffered reader
// so that input typed ahead for a later prompt is not lost.
func (g *globalOptions) readLine() (string, error) {
	if g.lines == nil {
		g.lines = bufio.NewReader(g.stdin)
	}
	return g.lines.ReadString('\n')
}

// usageError marks errors caused by bad input, so they exit with code 2.
type usageError struct{ error }

func usagef(format string, a ...any) error { return usageError{fmt.Errorf(format, a...)} }

// Execute runs the CLI and exits with an appropriate status.
func Execute() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	g := &globalOptions{stdout: stdout, stderr: stderr, stdin: stdin}
	root := newRootCmd(g)
	root.SetArgs(args)
	root.SetIn(stdin)
	root.SetOut(stdout)
	root.SetErr(stderr)
	err := root.ExecuteContext(ctx)
	if err == nil {
		return 0
	}
	return reportError(g, err)
}

func newRootCmd(g *globalOptions) *cobra.Command {
	root := &cobra.Command{
		Use:   "soundmix-cli",
		Short: "Manage Mixcloud uploads from the command line",
		Long: `soundmix-cli uploads, edits, publishes and deletes shows on Mixcloud,
and searches Mixcloud. It is designed to be driven by people and AI agents:
every command accepts --json for machine-readable output.

Credentials are read from the environment or a .env file (see .env.example).
Run "soundmix-cli auth login" once to get an access token.`,
		Version:       Version,
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			path := g.envFile
			if path == "" {
				path = os.Getenv(envEnvFile)
			}
			if path == "" {
				path = ".env"
			}
			g.envFile = path
			applied, err := loadDotEnv(path)
			g.fromDotEnv = applied
			return err
		},
	}
	pf := root.PersistentFlags()
	pf.BoolVar(&g.jsonOut, "json", false, "print machine-readable JSON")
	pf.StringVar(&g.envFile, "env-file", "", "path to the .env file (default .env, or $"+envEnvFile+")")
	pf.StringVar(&g.token, "token", "", "access token (default $"+envToken+")")

	root.AddCommand(newAuthCmd(g), newUploadsCmd(g), newSearchCmd(g))
	root.SetFlagErrorFunc(func(c *cobra.Command, err error) error { return usageError{err} })
	return root
}

// client builds an API client. If needToken is set and no token is
// available, it returns an error pointing at "auth login".
func (g *globalOptions) client(needToken bool) (*mixcloud.Client, error) {
	token := g.token
	if token == "" {
		token = os.Getenv(envToken)
	}
	if needToken && token == "" {
		return nil, authError{errors.New(`not logged in: run "soundmix-cli auth login" or set ` + envToken)}
	}
	opts := []mixcloud.Option{
		mixcloud.WithAccessToken(token),
		mixcloud.WithUserAgent("github.com/mohit/soundmix-cli/" + Version),
		mixcloud.WithRateLimitRetry(2 * time.Minute),
	}
	for _, e := range []struct {
		key string
		opt func(string) mixcloud.Option
	}{{envAPIURL, mixcloud.WithBaseURL}, {envOAuthURL, mixcloud.WithOAuthBaseURL}} {
		u, fromFile := g.setting("", e.key)
		if u == "" {
			continue
		}
		// The API URL receives the access token and the OAuth URL receives
		// the code and client secret, so a .env file may only point them at
		// Mixcloud or at this machine.
		if fromFile && !trustedEndpoint(u) {
			return nil, usagef("%s in %s must point at Mixcloud or a loopback IP address (127.0.0.1 or ::1); set it in the process environment to use another host", e.key, g.envFile)
		}
		opts = append(opts, e.opt(u))
	}
	return mixcloud.New(opts...)
}

func trustedEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	h := u.Hostname()
	switch u.Scheme {
	case "https":
		if h == "api.mixcloud.com" || h == "www.mixcloud.com" {
			return true
		}
	case "http":
	default:
		return false
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

type authError struct{ error }

func (g *globalOptions) printJSON(v any) error {
	enc := json.NewEncoder(g.stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func (g *globalOptions) printf(format string, a ...any) { fmt.Fprintf(g.stdout, format, a...) }

func (g *globalOptions) infof(format string, a ...any) { fmt.Fprintf(g.stderr, format, a...) }

func reportError(g *globalOptions, err error) int {
	code := exitError
	out := map[string]any{"error": err.Error()}

	var apiErr *mixcloud.Error
	var valErr *mixcloud.ValidationError
	var uErr usageError
	var aErr authError
	switch {
	case errors.As(err, &valErr):
		code = exitInvalid
		out["problems"] = valErr.Problems
	case errors.As(err, &uErr):
		code = exitInvalid
	case errors.As(err, &aErr), mixcloud.IsAuthError(err):
		code = exitAuth
	case mixcloud.IsNotFound(err):
		code = exitNotFound
	case mixcloud.IsRateLimited(err):
		code = exitRateLimited
	}
	if errors.As(err, &apiErr) {
		out["type"] = apiErr.Type
		out["status"] = apiErr.StatusCode
		if apiErr.RetryAfter > 0 {
			out["retry_after_seconds"] = int(apiErr.RetryAfter.Seconds())
		}
		if len(apiErr.Details) > 0 {
			out["details"] = apiErr.Details
		}
	}
	if errors.Is(err, context.Canceled) {
		out["error"] = "interrupted"
	}
	out["exit_code"] = code

	if g.jsonOut {
		enc := json.NewEncoder(g.stderr)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
	} else {
		fmt.Fprintln(g.stderr, "Error:", out["error"])
	}
	return code
}
