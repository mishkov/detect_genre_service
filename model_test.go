package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRealModel(t *testing.T) {
	if os.Getenv("GENRE_REAL_MODEL_TEST") != "1" {
		t.Skip("set GENRE_REAL_MODEL_TEST=1 with the weights, FFmpeg and Essentia installed")
	}
	t.Setenv("GENRE_SERVICE_TOKEN", testToken)
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.concurrency = 1
	cfg.maxAudioSec = 5
	cfg.maxInputBytes = 1 << 20
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool := startPool(ctx, cfg)
	defer pool.close()
	server := httptest.NewServer(newHandler(cfg, pool, decodeMP3))
	defer server.Close()
	client := server.Client()
	client.Timeout = cfg.requestTimeout + 5*time.Second
	waitForModel(t, pool, cfg.startupTimeout)

	response, err := client.Get(server.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("health returned %s", response.Status)
	}

	var metadata struct{ Classes []string }
	data, err := os.ReadFile(filepath.Join(cfg.modelDir, "genre_discogs400-discogs-effnet-1.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &metadata); err != nil {
		t.Fatal(err)
	}
	valid := toneFixture(t, 4)
	for _, tc := range []struct {
		name   string
		audio  []byte
		status int
		code   string
	}{
		{"valid MP3", valid, 200, ""},
		{"MP3 with trailing Lyrics3 and ID3v1 tags", append(bytes.Clone(valid), lyrics3Trailer(true)...), 200, ""},
		{"invalid MP3", []byte("not an MP3"), 422, "invalid_audio"},
		{"too short", toneFixture(t, 1), 422, "audio_too_short"},
		{"too long", toneFixture(t, 8), 413, "audio_too_long"},
		{"valid MP3 again", valid, 200, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query, err := http.NewRequest(http.MethodPost, server.URL+"/v1/detect-genre", bytes.NewReader(tc.audio))
			if err != nil {
				t.Fatal(err)
			}
			query.Header.Set("Authorization", "Bearer "+testToken)
			query.Header.Set("Content-Type", "audio/mpeg")
			res, err := client.Do(query)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			payload, err := io.ReadAll(res.Body)
			if err != nil {
				t.Fatal(err)
			}
			if res.StatusCode != tc.status {
				t.Fatalf("got %s: %.200s", res.Status, payload)
			}
			if tc.code != "" {
				var body map[string]apiError
				if err := json.Unmarshal(payload, &body); err != nil || body["error"].Code != tc.code {
					t.Fatalf("unexpected error: %s", payload)
				}
				return
			}
			var body detection
			if err := json.Unmarshal(payload, &body); err != nil {
				t.Fatal(err)
			}
			assertRealRanking(t, body, metadata.Classes)
		})
	}
}

func waitForModel(t *testing.T, pool *modelPool, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !pool.ready() {
		if time.Now().After(deadline) {
			t.Fatal("model worker failed to become ready")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func toneFixture(t *testing.T, seconds int) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tone.mp3")
	tone := fmt.Sprintf("sine=frequency=440:sample_rate=44100:duration=%d", seconds)
	cmd := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", tone, "-ac", "2", "-c:a", "libmp3lame", path)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate tone fixture: %v: %s", err, output)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func assertRealRanking(t *testing.T, body detection, labels []string) {
	t.Helper()
	if body.ModelVersion != modelVersion || len(body.Genres) != 400 {
		t.Fatalf("got model %q and %d labels", body.ModelVersion, len(body.Genres))
	}
	unseen := make(map[string]bool, len(labels))
	for _, label := range labels {
		unseen[label] = true
	}
	previous := 1.0
	for _, item := range body.Genres {
		if !strings.Contains(item.Label, "---") || !unseen[item.Label] ||
			item.Score < 0 || item.Score > previous {
			t.Fatalf("unexpected ranking entry %+v after score %v", item, previous)
		}
		delete(unseen, item.Label)
		previous = item.Score
	}
	if len(unseen) != 0 {
		t.Fatalf("missing %d labels from the metadata", len(unseen))
	}
}
