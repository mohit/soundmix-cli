package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"strconv"
	"strings"
)

// Environment variables read by the CLI. Values in the process environment
// take precedence over values in the .env file.
const (
	envClientID    = "MIXCLOUD_CLIENT_ID"
	envSecret      = "MIXCLOUD_CLIENT_SECRET"
	envRedirectURI = "MIXCLOUD_REDIRECT_URI"
	envToken       = "MIXCLOUD_ACCESS_TOKEN"
	envAPIURL      = "MIXCLOUD_API_URL"
	envOAuthURL    = "MIXCLOUD_OAUTH_URL"
	envEnvFile     = "MIXCLOUD_ENV_FILE"
)

// processEnvOnly are variables a .env file may not set: they name files the
// CLI writes, and a .env in the working directory may be someone else's.
var processEnvOnly = map[string]bool{envLedger: true}

// loadDotEnv reads KEY=VALUE pairs from path into the process environment,
// without overriding variables that are already set. A missing file is not
// an error. It returns the processEnvOnly keys it skipped.
func loadDotEnv(path string) (ignored []string, err error) {
	vals, err := readDotEnv(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	for k, v := range vals {
		// Upper-cased because Windows environment names ignore case.
		if processEnvOnly[strings.ToUpper(k)] {
			ignored = append(ignored, k)
			continue
		}
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
		}
	}
	sort.Strings(ignored)
	return ignored, nil
}

func readDotEnv(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]string{}
	sc := bufio.NewScanner(f)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("%s:%d: expected KEY=VALUE", path, n)
		}
		out[strings.TrimSpace(k)] = unquote(strings.TrimSpace(v))
	}
	return out, sc.Err()
}

func unquote(v string) string {
	if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"') {
		if s, err := strconv.Unquote(v); err == nil {
			return s
		}
	}
	if len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'' {
		return v[1 : len(v)-1]
	}
	// Strip trailing " # comment" on unquoted values.
	if i := strings.Index(v, " #"); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	return v
}

// setDotEnv sets (or with value "" removes) key in the .env file at path,
// preserving other lines, and makes the file readable only by its owner.
// Unless followSymlink is set (the operator named the file), a symlink at
// path is refused rather than written through.
func setDotEnv(path, key, value string, followSymlink bool) error {
	open := openNoFollow
	if followSymlink {
		open = os.OpenFile
	}
	f, err := open(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return err
	} else if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s: not a regular file", path)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	var lines []string
	if len(data) > 0 {
		lines = strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	}
	found := false
	out := lines[:0]
	for _, l := range lines {
		t := strings.TrimPrefix(strings.TrimSpace(l), "export ")
		if k, _, ok := strings.Cut(t, "="); ok && strings.TrimSpace(k) == key {
			if found || value == "" {
				continue
			}
			out = append(out, key+"="+value)
			found = true
			continue
		}
		out = append(out, l)
	}
	if !found && value != "" {
		out = append(out, key+"="+value)
	}
	content := strings.Join(out, "\n")
	if content != "" {
		content += "\n"
	}
	if _, err := f.WriteAt([]byte(content), 0); err != nil {
		return err
	}
	if err := f.Truncate(int64(len(content))); err != nil {
		return err
	}
	return f.Chmod(0o600)
}
