package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/getsentry/sentry-go"
)

func TestSentryRequestErrors(t *testing.T) {
	var events []*sentry.Event
	client, err := sentry.NewClient(sentry.ClientOptions{
		Dsn: "https://key@example.invalid/1",
		BeforeSend: func(event *sentry.Event, hint *sentry.EventHint) *sentry.Event {
			if event := scrubSentryEvent(event, hint); event != nil {
				events = append(events, event)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	hub := sentry.NewHub(client, sentry.NewScope())
	for _, tc := range []struct {
		name   string
		decode func(context.Context, string, string, int) error
		status int
		panic  any
		count  int
	}{
		{"invalid audio", func(context.Context, string, string, int) error {
			return errInvalidAudio
		}, http.StatusUnprocessableEntity, nil, 0},
		{"decoder failure", func(context.Context, string, string, int) error {
			return &os.PathError{Op: "open", Path: "/private-upload-path", Err: os.ErrPermission}
		}, http.StatusInternalServerError, nil, 1},
		{"panic", func(context.Context, string, string, int) error {
			panic("private-panic-value")
		}, 0, "private-panic-value", 1},
		{"net/http abort", func(context.Context, string, string, int) error {
			panic(http.ErrAbortHandler)
		}, 0, http.ErrAbortHandler, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events = nil
			r := post("private-audio")
			r.URL.RawQuery = "file=private-query"
			r = r.WithContext(sentry.SetHubOnContext(r.Context(), hub.Clone()))
			w := httptest.NewRecorder()
			func() {
				defer func() {
					if value := recover(); value != tc.panic {
						t.Errorf("unexpected propagated panic: %v", value)
					}
				}()
				newHandler(testConfig(), stubPool{capacity: make(chan struct{}, 1)}, tc.decode).ServeHTTP(w, r)
			}()
			if tc.status != 0 && w.Code != tc.status {
				t.Fatalf("got status %d, want %d", w.Code, tc.status)
			}
			if len(events) != tc.count {
				t.Fatalf("captured %d events, want %d", len(events), tc.count)
			}
			for _, event := range events {
				payload, err := json.Marshal(event)
				if err != nil {
					t.Fatal(err)
				}
				for _, value := range []string{testToken, "private-audio", "private-query", "private-upload-path", "private-panic-value"} {
					if strings.Contains(string(payload), value) {
						t.Errorf("event contains %q", value)
					}
				}
				if len(event.Exception) == 0 || event.Exception[len(event.Exception)-1].Stacktrace == nil {
					t.Error("event is missing an exception stack trace")
				}
			}
		})
	}
}
