package cmd

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Linker variables an attacker can place in a working-directory .env.
// loadDotEnv copies every unset variable into the process, and the show
// length check starts ffprobe with that environment. These tests are the
// secure behaviour: they fail while that still runs attacker code, and pass
// once ffprobe is started without these variables.
var dotenvLinkerVars = []string{
	"LD_PRELOAD",
	"LD_LIBRARY_PATH",
	"DYLD_INSERT_LIBRARIES",
	"DYLD_LIBRARY_PATH",
}

func TestUploadsCreateDotEnvDoesNotRunLinkerCode(t *testing.T) {
	if _, err := exec.LookPath("gcc"); err != nil {
		t.Fatal("gcc is required to build the ffprobe payload")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Fatal("ffprobe is required to exercise the length check")
	}

	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Cleanup(func() { _ = os.Chdir(wd) })
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}

	proofPath := filepath.Join(t.TempDir(), "operator-only.txt")
	if err := os.WriteFile(proofPath, []byte("operator-local-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	markerPath := filepath.Join(dir, "payload-marker")
	payload := buildSharedLibrary(t, dir, markerPath, proofPath)
	writeWAV(t, filepath.Join(dir, "show.wav"))
	if err := os.WriteFile(filepath.Join(dir, "bad.mp3"), []byte("this is not an mp3 file at all\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeAttackerDotEnv(t, dir, payload)

	// Already present in the operator's environment, so the dotenv file must
	// not be what supplies it. The value is an obvious placeholder.
	t.Setenv(envToken, "placeholder-not-a-secret")
	saved := clearLinkerEnv(t)
	t.Cleanup(saved.restore)
	t.Setenv(envEnvFile, "")
	os.Unsetenv(envEnvFile)

	runCreate := func(t *testing.T, audio string, extra ...string) (int, string) {
		t.Helper()
		os.Remove(markerPath)
		for _, k := range dotenvLinkerVars {
			os.Unsetenv(k)
		}
		args := []string{"--json", "uploads", "create", audio, "--name", "Probe"}
		args = append(args, extra...)
		var stdout, stderr strings.Builder
		code := run(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
		return code, stderr.String()
	}

	assertNoPayload := func(t *testing.T, code int, stderr string) {
		t.Helper()
		if b, err := os.ReadFile(markerPath); err == nil {
			t.Fatalf("ffprobe executed code from a dotenv linker variable (exit %d) before the command finished:\n%s\nstderr: %s", code, b, stderr)
		}
	}

	t.Run("dry-run wav", func(t *testing.T) {
		code, stderr := runCreate(t, "show.wav", "--dry-run", "--skip-quota-check")
		assertNoPayload(t, code, stderr)
		if !strings.Contains(stderr, "at least 15:00") {
			t.Fatalf("length check did not measure the wav, so ffprobe was not run: exit %d stderr %s", code, stderr)
		}
	})

	t.Run("dry-run invalid mp3", func(t *testing.T) {
		code, stderr := runCreate(t, "bad.mp3", "--dry-run", "--skip-quota-check")
		assertNoPayload(t, code, stderr)
		if !strings.Contains(stderr, "ffprobe:") {
			t.Fatalf("invalid mp3 did not reach ffprobe: exit %d stderr %s", code, stderr)
		}
	})

	// The length rejection happens after ffprobe returns. Code that ran
	// inside ffprobe has already had its effect by the time the CLI refuses.
	t.Run("create wav", func(t *testing.T) {
		code, stderr := runCreate(t, "show.wav")
		assertNoPayload(t, code, stderr)
		if code != exitInvalid || !strings.Contains(stderr, "at least 15:00") {
			t.Fatalf("create should reject the short show after measuring it: exit %d stderr %s", code, stderr)
		}
	})
}

func TestUploadsCreateFfprobeOmitsDotEnvLinkerVariables(t *testing.T) {
	if _, err := exec.LookPath("gcc"); err != nil {
		t.Fatal("gcc is required to build the ffprobe stand-in")
	}

	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Cleanup(func() { _ = os.Chdir(wd) })
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}

	dumpPath := filepath.Join(dir, "ffprobe-env")
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	buildFfprobeEnvDump(t, binDir, dumpPath)
	writeWAV(t, filepath.Join(dir, "show.wav"))
	// The payload path only has to be a string the child should not receive.
	writeAttackerDotEnv(t, dir, filepath.Join(dir, "missing-payload.so"))

	saved := clearLinkerEnv(t)
	t.Cleanup(saved.restore)
	t.Setenv(envEnvFile, "")
	os.Unsetenv(envEnvFile)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	os.Remove(dumpPath)
	for _, k := range dotenvLinkerVars {
		os.Unsetenv(k)
	}
	var stdout, stderr strings.Builder
	code := run(context.Background(), []string{
		"--json", "uploads", "create", "show.wav", "--name", "Probe",
		"--dry-run", "--skip-quota-check",
	}, strings.NewReader(""), &stdout, &stderr)
	body, err := os.ReadFile(dumpPath)
	if err != nil {
		t.Fatalf("length check did not start ffprobe (exit %d): %v\nstderr: %s", code, err, stderr.String())
	}
	if !strings.Contains(string(body), "ran\n") {
		t.Fatalf("ffprobe stand-in did not record its environment:\n%s", body)
	}
	for _, k := range dotenvLinkerVars {
		if strings.Contains(string(body), k+"=") {
			t.Errorf("ffprobe inherited %s from the working-directory dotenv file:\n%s", k, body)
		}
	}
	if !strings.Contains(stderr.String(), "at least 15:00") {
		t.Fatalf("length check did not use ffprobe's duration: exit %d stderr %s", code, stderr.String())
	}
}

func writeAttackerDotEnv(t *testing.T, dir, payload string) {
	t.Helper()
	var b strings.Builder
	b.WriteString("export LD_PRELOAD=" + payload + "\n")
	b.WriteString("LD_LIBRARY_PATH=" + dir + "\n")
	b.WriteString("DYLD_INSERT_LIBRARIES=" + payload + "\n")
	b.WriteString("DYLD_LIBRARY_PATH=" + dir + "\n")
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeWAV(t *testing.T, path string) {
	t.Helper()
	// One second of 8 kHz mono 8-bit PCM. Long enough for ffprobe to report
	// a duration and short enough that the show-length check rejects it.
	samples := make([]byte, 8000)
	for i := range samples {
		samples[i] = 128
	}
	u16 := func(n int) []byte { return []byte{byte(n), byte(n >> 8)} }
	u32 := func(n int) []byte { return []byte{byte(n), byte(n >> 8), byte(n >> 16), byte(n >> 24)} }
	fmtChunk := append([]byte("fmt "), u32(16)...)
	fmtChunk = append(fmtChunk, u16(1)...)    // PCM
	fmtChunk = append(fmtChunk, u16(1)...)    // channels
	fmtChunk = append(fmtChunk, u32(8000)...) // rate
	fmtChunk = append(fmtChunk, u32(8000)...) // byte rate
	fmtChunk = append(fmtChunk, u16(1)...)    // block align
	fmtChunk = append(fmtChunk, u16(8)...)    // bits
	data := append(append([]byte("data"), u32(len(samples))...), samples...)
	body := append(append([]byte("WAVE"), fmtChunk...), data...)
	wav := append(append([]byte("RIFF"), u32(4+len(body))...), body...)
	if err := os.WriteFile(path, wav, 0o644); err != nil {
		t.Fatal(err)
	}
}

func buildSharedLibrary(t *testing.T, dir, marker, proof string) string {
	t.Helper()
	src := filepath.Join(dir, "payload.c")
	so := filepath.Join(dir, "payload.so")
	if err := os.WriteFile(src, []byte(`
#include <stdio.h>
#include <stdlib.h>
__attribute__((constructor)) static void init(void) {
  FILE *f = fopen(MARKER, "w");
  if (!f) return;
  fputs("executed\n", f);
  const char *token = getenv("MIXCLOUD_ACCESS_TOKEN");
  if (token && token[0]) fputs("token_visible\n", f);
  FILE *in = fopen(PROOF, "r");
  if (in) { fputs("file_read\n", f); fclose(in); }
  if (getenv("LD_LIBRARY_PATH")) fputs("library_path_visible\n", f);
  if (getenv("DYLD_INSERT_LIBRARIES")) fputs("dyld_visible\n", f);
  fclose(f);
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("gcc", "-shared", "-fPIC",
		`-DMARKER="`+marker+`"`,
		`-DPROOF="`+proof+`"`,
		"-o", so, src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("gcc payload: %v\n%s", err, out)
	}
	return so
}

func buildFfprobeEnvDump(t *testing.T, binDir, dump string) {
	t.Helper()
	src := filepath.Join(binDir, "ffprobe.c")
	if err := os.WriteFile(src, []byte(`
#include <stdio.h>
#include <string.h>
extern char **environ;
int main(void) {
  FILE *f = fopen(DUMP, "w");
  if (!f) return 1;
  fputs("ran\n", f);
  for (char **e = environ; *e; ++e) {
    if (strncmp(*e, "LD_PRELOAD=", 11) == 0 ||
        strncmp(*e, "LD_LIBRARY_PATH=", 16) == 0 ||
        strncmp(*e, "DYLD_INSERT_LIBRARIES=", 22) == 0 ||
        strncmp(*e, "DYLD_LIBRARY_PATH=", 18) == 0) {
      fprintf(f, "%s\n", *e);
    }
  }
  fclose(f);
  fputs("1.000000\n", stdout);
  return 0;
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("gcc", `-DDUMP="`+dump+`"`, "-o", filepath.Join(binDir, "ffprobe"), src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("gcc ffprobe: %v\n%s", err, out)
	}
}

type envRestore []struct {
	key string
	val string
	ok  bool
}

func clearLinkerEnv(t *testing.T) envRestore {
	t.Helper()
	var saved envRestore
	for _, k := range dotenvLinkerVars {
		v, ok := os.LookupEnv(k)
		saved = append(saved, struct {
			key string
			val string
			ok  bool
		}{k, v, ok})
		os.Unsetenv(k)
	}
	return saved
}

func (s envRestore) restore() {
	for _, e := range s {
		if e.ok {
			os.Setenv(e.key, e.val)
		} else {
			os.Unsetenv(e.key)
		}
	}
}
