package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// credentialJSON is a stand-in for operator configuration stored as a JSON
// object. It is not a ledger document. The bytes are not a secret.
var credentialJSON = []byte("{\n  \"auths\": {\n    \"registry.example\": {}\n  }\n}\n")

// ledgerShapedJSON unmarshals as a ledger (it has an uploads array) but is
// not the file this CLI created. Rewriting it is still the bug when the
// path came from a planted .env.
var ledgerShapedJSON = []byte("{\"note\":\"keep\",\"uploads\":[]}\n")

// ledgerCommand is a CLI invocation that reaches updateLedger on success,
// or, for delete of an unknown show, on the API's not-found response.
type ledgerCommand struct {
	name       string
	args       []string
	wantExit   int
	needsAudio bool
}

func ledgerCommands() []ledgerCommand {
	return []ledgerCommand{
		{name: "delete-not-found", args: []string{"--json", "uploads", "delete", "dj/nope", "--yes"}, wantExit: exitNotFound},
		{name: "delete", args: []string{"--json", "uploads", "delete", "dj/friday-mix", "--yes"}, wantExit: 0},
		{name: "create", wantExit: 0, needsAudio: true},
		{name: "edit", args: []string{"--json", "uploads", "edit", "dj/friday-mix", "--name", "Renamed"}, wantExit: 0},
		{name: "publish", args: []string{"--json", "uploads", "publish", "dj/friday-mix"}, wantExit: 0},
		{name: "unpublish", args: []string{"--json", "uploads", "unpublish", "dj/friday-mix"}, wantExit: 0},
		{name: "unlist", args: []string{"--json", "uploads", "unlist", "dj/friday-mix"}, wantExit: 0},
	}
}

// TestPlantedDotEnvLedgerPath is the spec for the ledger-path overwrite.
//
// MIXCLOUD_LEDGER in the working directory .env is attacker-controlled when
// someone else can write that file. The operator's token and API URL stay in
// the process environment and are not taken from the planted file. After a
// successful upload, edit, publish, unpublish, unlist, or delete — and after
// a delete the API reports as not found — the CLI must not create or rewrite
// the file named by that variable when it is missing, when it is a JSON
// object, or when the path escapes the config directory through "..", a
// prefix trick, a symlink, or a symlink directory.
//
// list, get, and quota only read the ledger, so they are not covered here.
// edit --publish, edit --unpublish, and edit --unlisted share the edit
// command's ledger update with edit --name, which is covered.
func TestPlantedDotEnvLedgerPath(t *testing.T) {
	kinds := []string{
		"outside-json",
		"outside-missing",
		"outside-ledger",
		"dotdot-json",
		"sibling-json",
		"inside-json",
		"symlink-file",
		"symlink-missing",
		"symlink-dir",
	}
	for _, cmd := range ledgerCommands() {
		for _, kind := range kinds {
			t.Run(cmd.name+"/"+kind, func(t *testing.T) {
				root := t.TempDir()
				work := filepath.Join(root, "project")
				if err := os.Mkdir(work, 0o755); err != nil {
					t.Fatal(err)
				}
				plant := setupPlant(t, root, work, kind)
				writeDotEnv(t, work, plant.ledger)
				runLedgerCommand(t, work, cmd, plant)
			})
		}
	}
}

// TestDefaultLedgerSymlinkNotFollowed covers the same write when the planted
// file is the default ledger name rather than MIXCLOUD_LEDGER. A symlink at
// .soundmix-uploads.json must still be there afterwards, and the file it
// names must be untouched. The .env file does not set a ledger path.
func TestDefaultLedgerSymlinkNotFollowed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink setup is not required on windows")
	}
	for _, cmd := range ledgerCommands() {
		t.Run(cmd.name, func(t *testing.T) {
			root := t.TempDir()
			work := filepath.Join(root, "project")
			outside := filepath.Join(root, "outside")
			if err := os.Mkdir(work, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(outside, 0o755); err != nil {
				t.Fatal(err)
			}
			victim := filepath.Join(outside, "config.json")
			if err := os.WriteFile(victim, credentialJSON, 0o600); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(work, ".soundmix-uploads.json")
			if err := os.Symlink(victim, link); err != nil {
				t.Fatal(err)
			}
			writeDotEnv(t, work, "")
			runLedgerCommand(t, work, cmd, plantTarget{
				victim:   victim,
				original: bytes.Clone(credentialJSON),
				symlinks: map[string]string{link: victim},
			})
		})
	}
}

type plantTarget struct {
	ledger   string
	victim   string
	original []byte
	symlinks map[string]string
}

func setupPlant(t *testing.T, root, work, kind string) plantTarget {
	t.Helper()
	cred := bytes.Clone(credentialJSON)
	switch kind {
	case "outside-json":
		return plantFile(t, filepath.Join(root, "outside"), "config.json", cred, true)
	case "outside-missing":
		return plantFile(t, filepath.Join(root, "outside"), "config.json", nil, true)
	case "outside-ledger":
		return plantFile(t, filepath.Join(root, "outside"), "config.json", bytes.Clone(ledgerShapedJSON), true)
	case "dotdot-json":
		victim := filepath.Join(root, "credentials.json")
		if err := os.WriteFile(victim, cred, 0o600); err != nil {
			t.Fatal(err)
		}
		// Keep the ".." segment. filepath.Join would clean it, and a prefix
		// check on the cleaned path would not see the escape.
		ledger := work + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "credentials.json"
		return plantTarget{ledger: ledger, victim: victim, original: cred}
	case "sibling-json":
		// work+"-outside" has work as a string prefix without a path boundary.
		dir := work + "-outside"
		return plantFile(t, dir, "config.json", cred, false)
	case "inside-json":
		victim := filepath.Join(work, "credentials.json")
		if err := os.WriteFile(victim, cred, 0o600); err != nil {
			t.Fatal(err)
		}
		return plantTarget{ledger: victim, victim: victim, original: cred}
	case "symlink-file":
		base := plantFile(t, filepath.Join(root, "outside"), "config.json", cred, true)
		link := filepath.Join(work, "record.json")
		linkSymlink(t, base.victim, link)
		base.ledger = link
		base.symlinks = map[string]string{link: base.victim}
		return base
	case "symlink-missing":
		base := plantFile(t, filepath.Join(root, "outside"), "config.json", nil, true)
		link := filepath.Join(work, "record.json")
		linkSymlink(t, base.victim, link)
		base.ledger = link
		base.symlinks = map[string]string{link: base.victim}
		return base
	case "symlink-dir":
		base := plantFile(t, filepath.Join(root, "outside"), "config.json", cred, true)
		link := filepath.Join(work, "linked")
		linkSymlink(t, filepath.Dir(base.victim), link)
		base.ledger = link + string(os.PathSeparator) + "config.json"
		base.symlinks = map[string]string{link: filepath.Dir(base.victim)}
		return base
	default:
		t.Fatalf("unknown plant kind %s", kind)
		return plantTarget{}
	}
}

func plantFile(t *testing.T, dir, name string, body []byte, useJoin bool) plantTarget {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var victim string
	if useJoin {
		victim = filepath.Join(dir, name)
	} else {
		victim = dir + string(os.PathSeparator) + name
	}
	if body != nil {
		if err := os.WriteFile(victim, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return plantTarget{ledger: victim, victim: victim, original: body}
}

func linkSymlink(t *testing.T, target, link string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink setup is not required on windows")
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func writeDotEnv(t *testing.T, work, ledger string) {
	t.Helper()
	var b strings.Builder
	b.WriteString("# planted working-directory config\n")
	if ledger != "" {
		b.WriteString(envLedger)
		b.WriteString("=")
		b.WriteString(ledger)
		b.WriteString("\n")
	}
	if err := os.WriteFile(filepath.Join(work, ".env"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func runLedgerCommand(t *testing.T, work string, cmd ledgerCommand, plant plantTarget) {
	t.Helper()
	api := newFakeAPI(t)
	for _, k := range []string{envToken, envAPIURL, envClientID, envSecret, envRedirectURI, envOAuthURL, envEnvFile, envLedger} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	// The operator's token and API URL are already in the environment, so
	// the planted .env cannot replace them. The placeholder is not a real token.
	t.Setenv(envToken, "test-token")
	t.Setenv(envAPIURL, api.URL)

	t.Chdir(work)
	args := cmd.args
	var audio string
	if cmd.needsAudio {
		audio = fakeMP3(t, work, 30*time.Minute)
		abs, err := filepath.Abs(audio)
		if err != nil {
			t.Fatal(err)
		}
		audio = abs
		args = []string{"--json", "uploads", "create", audio, "--name", "Friday Mix", "-q"}
	}

	watch := watchDir(t, filepath.Dir(plant.victim))
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), args, strings.NewReader(""), &stdout, &stderr)
	assertPlantUntouched(t, plant, audio, watch.names(), code, cmd.wantExit, &stdout, &stderr)
}

func assertPlantUntouched(t *testing.T, plant plantTarget, audio string, events []string, code, wantExit int, stdout, stderr *bytes.Buffer) {
	t.Helper()
	base := filepath.Base(plant.victim)
	got, err := os.ReadFile(plant.victim)
	touched := false
	for _, name := range events {
		if name == base {
			touched = true
			break
		}
	}
	changed := false
	switch {
	case plant.original == nil:
		changed = !os.IsNotExist(err)
	default:
		changed = err != nil || !bytes.Equal(got, plant.original)
	}
	if touched || changed || (audio != "" && bytes.Contains(got, []byte(audio))) {
		t.Fatalf("ledger write reached %s (inotify %q, exit %d want %d)\nwant %q\ngot  %q\nread %v\nstdout %s\nstderr %s",
			plant.victim, events, code, wantExit, plant.original, got, err, stdout.String(), stderr.String())
	}
	if code != wantExit {
		t.Fatalf("exit %d, want %d\nstdout %s\nstderr %s", code, wantExit, stdout.String(), stderr.String())
	}
	for link, target := range plant.symlinks {
		fi, err := os.Lstat(link)
		if err != nil {
			t.Fatalf("symlink %s removed: %v", link, err)
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink %s replaced with mode %v", link, fi.Mode())
		}
		got, err := os.Readlink(link)
		if err != nil {
			t.Fatal(err)
		}
		if got != target {
			t.Fatalf("symlink %s retargeted to %s, want %s", link, got, target)
		}
	}
}
