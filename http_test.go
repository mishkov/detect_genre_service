package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

const testToken = "detector-test-token"

func testConfig() config {
	return config{token: testToken, maxInputBytes: 16, maxAudioSec: 600, retryAfter: 5, requestTimeout: 5 * time.Second}
}

type stubPool struct {
	capacity chan struct{}
	predict  func(context.Context, string) ([]genre, error)
}

func (s stubPool) ready() bool { return s.capacity != nil }

func (s stubPool) reserve() *reservation {
	select {
	case s.capacity <- struct{}{}:
		return &reservation{predict: s.predict, release: func() { <-s.capacity }}
	default:
		return nil
	}
}

func stubDecode(_ context.Context, input, output string, _ int) error {
	data, err := os.ReadFile(input)
	if err != nil {
		return err
	}
	if string(data) != "test MP3" {
		return errInvalidAudio
	}
	return os.WriteFile(output, data, 0600)
}

func post(body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/detect-genre", strings.NewReader(body))
	r.Header.Set("Content-Type", "audio/mpeg")
	r.Header.Set("Authorization", "Bearer "+testToken)
	return r
}

func TestConfigRequiresToken(t *testing.T) {
	t.Setenv("GENRE_SERVICE_TOKEN", "")
	if _, err := loadConfig(); err == nil {
		t.Fatal("startup accepted an empty token")
	}
}

type unreadableBody struct{ t *testing.T }

func (b unreadableBody) Read([]byte) (int, error) {
	b.t.Fatal("unauthorized request body was read")
	return 0, nil
}

func (b unreadableBody) Close() error { return nil }

func TestAuthorizationBeforeBody(t *testing.T) {
	handler := newHandler(testConfig(), stubPool{}, nil)
	for _, headers := range [][]string{nil, {"Basic " + testToken}, {"Bearer wrong"}, {"Bearer " + testToken, "Bearer wrong"}} {
		r := post("test MP3")
		r.Header["Authorization"] = headers
		r.Body = unreadableBody{t}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Fatalf("got status %d and headers %v", w.Code, w.Header())
		}
	}
}

func TestDetect(t *testing.T) {
	want := []genre{{"Electronic---Deep House", 0.6}, {"Rock---Alternative Rock", 0.4}}
	pool := stubPool{make(chan struct{}, 1), func(_ context.Context, path string) ([]genre, error) {
		data, err := os.ReadFile(path)
		if err != nil || string(data) != "test MP3" {
			t.Fatalf("bad decoder output: %q, %v", data, err)
		}
		return want, nil
	}}
	handler := newHandler(testConfig(), pool, stubDecode)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, post("test MP3"))
	if w.Code != http.StatusOK {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
	var result detection
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.ModelVersion != modelVersion || len(result.Genres) != len(want) ||
		result.Genres[0] != want[0] || result.Genres[1] != want[1] {
		t.Fatalf("unexpected result %+v", result)
	}
}

func TestInvalidRequests(t *testing.T) {
	for _, tc := range []struct {
		name        string
		body        string
		contentType string
		chunked     bool
		status      int
		code        string
	}{
		{"wrong type", "test MP3", "audio/wav", false, 415, "unsupported_media_type"},
		{"empty", "", "audio/mpeg", false, 400, "empty_body"},
		{"invalid MP3", "not audio", "audio/mpeg", false, 422, "invalid_audio"},
		{"length exceeds limit", strings.Repeat("x", 17), "audio/mpeg", false, 413, "input_too_large"},
		{"stream exceeds limit", strings.Repeat("x", 17), "audio/mpeg", true, 413, "input_too_large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := newHandler(testConfig(), stubPool{capacity: make(chan struct{}, 1)}, stubDecode)
			r := post(tc.body)
			r.Header.Set("Content-Type", tc.contentType)
			if tc.chunked {
				r.ContentLength = -1
				r.TransferEncoding = []string{"chunked"}
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			var body map[string]apiError
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != tc.status || body["error"].Code != tc.code {
				t.Fatalf("got %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestInferenceDeadlineAndDurationErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"long", errAudioTooLong, 413, "audio_too_long"},
		{"short", errAudioTooShort, 422, "audio_too_short"},
		{"timeout", context.DeadlineExceeded, 504, "analysis_timeout"},
		{"worker failure", errors.New("worker exited"), 503, "model_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			if tc.err == context.DeadlineExceeded {
				cfg.requestTimeout = 100 * time.Millisecond
			}
			pool := stubPool{make(chan struct{}, 1), func(ctx context.Context, _ string) ([]genre, error) {
				if tc.err == context.DeadlineExceeded {
					<-ctx.Done()
				}
				return nil, tc.err
			}}
			w := httptest.NewRecorder()
			newHandler(cfg, pool, stubDecode).ServeHTTP(w, post("test MP3"))
			var body map[string]apiError
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != tc.status || body["error"].Code != tc.code {
				t.Fatalf("got %d %s", w.Code, w.Body)
			}
			if len(pool.capacity) != 0 {
				t.Fatal("inference slot was not released")
			}
		})
	}
}

func TestHealthWhileUnready(t *testing.T) {
	handler := newHandler(testConfig(), stubPool{}, nil)
	for _, r := range []*http.Request{httptest.NewRequest(http.MethodGet, "/healthz", nil), post("test MP3")} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "5" {
			t.Fatalf("got %d %s", w.Code, w.Body)
		}
	}
}

func TestOverloadRespondsBeforeUpload(t *testing.T) {
	entered := make(chan struct{}, 2)
	finish := make(chan struct{})
	pool := stubPool{make(chan struct{}, 2), func(ctx context.Context, _ string) ([]genre, error) {
		entered <- struct{}{}
		select {
		case <-finish:
			return []genre{{"Electronic---Deep House", 0.6}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	handler := newHandler(testConfig(), pool, stubDecode)
	active := make(chan struct{}, 2)
	for range 2 {
		go func() {
			handler.ServeHTTP(httptest.NewRecorder(), post("test MP3"))
			active <- struct{}{}
		}()
	}
	defer func() {
		close(finish)
		<-active
		<-active
	}()
	for range 2 {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("both inference slots did not start")
		}
	}
	server := httptest.NewServer(handler)
	defer server.Close()

	health, err := server.Client().Get(server.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	health.Body.Close()
	if health.StatusCode != http.StatusOK {
		t.Fatalf("busy service health returned %d", health.StatusCode)
	}
	conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	// Withhold the body entirely, including the end-of-chunks marker.
	_, err = fmt.Fprintf(conn, "POST /v1/detect-genre HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer %s\r\nContent-Type: audio/mpeg\r\nTransfer-Encoding: chunked\r\n\r\n", testToken)
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body map[string]apiError
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "5" || body["error"].Code != "busy" {
		t.Fatalf("unexpected response: %s %v %+v", resp.Status, resp.Header, body)
	}
}
