package cmd

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

// playlistFetchServer records every request. The length check must not make
// any: a playlist supplied as the audio file can name an internal URL, and
// ffprobe follows it while it is only trying to read a duration.
func playlistFetchServer(t *testing.T) (base string, reset func(), requests func() []string) {
	t.Helper()
	var mu sync.Mutex
	var hits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("not-audio"))
	}))
	t.Cleanup(srv.Close)
	reset = func() {
		mu.Lock()
		hits = nil
		mu.Unlock()
	}
	requests = func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, len(hits))
		copy(out, hits)
		return out
	}
	return srv.URL, reset, requests
}

func dashPlaylist(segmentURL string) string {
	return fmt.Sprintf(`<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" profiles="urn:mpeg:dash:profile:isoff-live:2011" type="static" mediaPresentationDuration="PT16M0S" minBufferTime="PT2S">
  <Period duration="PT16M0S">
    <AdaptationSet mimeType="audio/mp4" contentType="audio">
      <Representation id="audio" bandwidth="64000">
        <BaseURL>%s</BaseURL>
        <SegmentBase indexRange="0-10"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>
`, segmentURL)
}

func hlsPlaylist(segmentURL string) string {
	return fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXTINF:10.0,\n%s\n#EXT-X-ENDLIST\n", segmentURL)
}

func writePlaylist(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func requireFfprobe(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Fatal("ffprobe is required to show the length check does not request playlist URLs")
	}
}

// TestCreateLengthCheckDoesNotFetchPlaylistURLs runs the uploads create
// length check against playlists whose segment URLs point at a local server.
// The command may reject the file; the rejection must not come after a request.
func TestCreateLengthCheckDoesNotFetchPlaylistURLs(t *testing.T) {
	requireFfprobe(t)
	base, reset, requests := playlistFetchServer(t)
	api := newFakeAPI(t)
	dir := t.TempDir()

	cases := []struct {
		name string
		body string
	}{
		{"show.mp3", dashPlaylist(base + "/from-mp3-dash.m4s")},
		{"show.mpd", dashPlaylist(base + "/from-mpd-dash.m4s")},
		{"show.m3u8", hlsPlaylist(base + "/from-hls.ts")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reset()
			path := writePlaylist(t, dir, tc.name, tc.body)
			code, stdout, stderr := runCLI(t, dir, api, "", "--json", "uploads", "create", path, "--name", "Crafted Show")
			if got := requests(); len(got) != 0 {
				t.Fatalf("uploads create requested %v before it finished (exit %d)\nstdout: %s\nstderr: %s", got, code, stdout, stderr)
			}
		})
	}
}

// TestAudioDurationDoesNotFetchPlaylistURLs covers the helper create uses,
// including an .mp3 whose built-in parser rejects the bytes and a non-MP3
// extension that skips that parser.
func TestAudioDurationDoesNotFetchPlaylistURLs(t *testing.T) {
	requireFfprobe(t)
	base, reset, requests := playlistFetchServer(t)
	dir := t.TempDir()

	cases := []struct {
		name string
		body string
	}{
		{"show.mp3", dashPlaylist(base + "/direct-mp3-dash.m4s")},
		{"show.mpd", dashPlaylist(base + "/direct-mpd-dash.m4s")},
		{"show.m3u8", hlsPlaylist(base + "/direct-hls.ts")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reset()
			path := writePlaylist(t, dir, tc.name, tc.body)
			_, err := audioDuration(path)
			if got := requests(); len(got) != 0 {
				t.Fatalf("audioDuration requested %v (err %v)", got, err)
			}
		})
	}
}
