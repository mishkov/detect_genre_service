package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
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
	// Exercise the real HTTP handler, decoder and worker without binding a
	// socket. TestOverloadRespondsBeforeUpload covers actual HTTP transport.
	handler := newHandler(cfg, pool, decodeAudio)
	waitForModel(t, pool, cfg.startupTimeout)

	health := httptest.NewRecorder()
	handler.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if health.Code != http.StatusOK {
		t.Fatalf("health returned %d: %s", health.Code, health.Body)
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
		{"FLAC", encodedToneFixture(t, 4, "flac", "flac"), 200, ""},
		{"AAC in M4A", encodedToneFixture(t, 4, "ipod", "aac"), 200, ""},
		{"raw AAC", encodedToneFixture(t, 4, "adts", "aac"), 200, ""},
		{"24-bit PCM WAV", encodedToneFixture(t, 3, "wav", "pcm_s24le"), 200, ""},
		{"invalid MP3", []byte("not an MP3"), 422, "invalid_audio"},
		{"too short", toneFixture(t, 1), 422, "audio_too_short"},
		{"too long", toneFixture(t, 8), 413, "audio_too_long"},
		{"FLAC too short", encodedToneFixture(t, 1, "flac", "flac"), 422, "audio_too_short"},
		{"FLAC too long", encodedToneFixture(t, 8, "flac", "flac"), 413, "audio_too_long"},
		{"valid MP3 again", valid, 200, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := httptest.NewRequest(http.MethodPost, "/v1/detect-genre", bytes.NewReader(tc.audio))
			query.Header.Set("Authorization", "Bearer "+testToken)
			query.Header.Set("Content-Type", "audio/mpeg")
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, query)
			payload := res.Body.Bytes()
			if res.Code != tc.status {
				t.Fatalf("got %d: %.200s", res.Code, payload)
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
	return encodedToneFixture(t, seconds, "mp3", "libmp3lame")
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
