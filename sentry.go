package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/getsentry/sentry-go"
)

const sentryFlushTimeout = 2 * time.Second

func initializeSentry() error {
	dsn := strings.TrimSpace(os.Getenv("SENTRY_DSN"))
	if dsn == "" {
		return nil
	}
	environment := envDefault("SENTRY_ENVIRONMENT", "development")
	defaultRate := "1"
	if environment == "production" {
		defaultRate = "0.1"
	}
	rate, err := strconv.ParseFloat(envDefault("SENTRY_TRACES_SAMPLE_RATE", defaultRate), 64)
	if err != nil || math.IsNaN(rate) || rate < 0 || rate > 1 {
		return errors.New("SENTRY_TRACES_SAMPLE_RATE must be a number from 0 to 1")
	}
	collectionOff := &sentry.KeyValueCollectionBehavior{Mode: sentry.CollectionOff}
	return sentry.Init(sentry.ClientOptions{
		Dsn:           dsn,
		Environment:   environment,
		Release:       os.Getenv("SENTRY_RELEASE"),
		ServerName:    "detect-genre-service",
		EnableTracing: rate > 0,
		TracesSampler: func(sample sentry.SamplingContext) float64 {
			if sample.Span.Name == "POST /v1/detect-genre" {
				return rate
			}
			return 0
		},
		DataCollection: &sentry.DataCollection{
			UserInfo:   sentry.Set(false),
			Cookies:    collectionOff,
			HTTPBodies: []sentry.BodyType{},
			HTTPHeaders: &sentry.HeaderCollectionConfig{
				Request:  collectionOff,
				Response: collectionOff,
			},
			QueryParams: collectionOff,
		},
		BeforeSend:            scrubSentryEvent,
		BeforeSendTransaction: scrubSentryEvent,
	})
}

func scrubSentryEvent(event *sentry.Event, hint *sentry.EventHint) *sentry.Event {
	event.Request = nil
	if hint != nil && hint.RecoveredException != nil {
		if hint.RecoveredException == http.ErrAbortHandler {
			return nil
		}
		// Panic values can contain user input. Keep the exception types and frames.
		event.Message = ""
		if len(event.Exception) == 0 {
			event.Exception = []sentry.Exception{{Type: "panic", Stacktrace: sentry.NewStacktrace()}}
		}
		for i := range event.Exception {
			event.Exception[i].Value = "Unexpected panic"
		}
	}
	for i := range event.Exception {
		if stack := event.Exception[i].Stacktrace; stack != nil {
			// Trimpath builds lack the SDK's absolute path cues for application frames.
			for j := range stack.Frames {
				frame := &stack.Frames[j]
				if frame.Module == "main" {
					frame.InApp = true
				}
			}
			if last := len(stack.Frames) - 1; last > 0 && stack.Frames[last].Module == "main" && stack.Frames[last].Function == "reportError" {
				stack.Frames = stack.Frames[:last]
			}
		}
	}
	return event
}

func reportError(ctx context.Context, operation string, err error) {
	hub := sentry.GetHubFromContext(ctx)
	if hub == nil {
		hub = sentry.CurrentHub()
	}
	if !hub.Client().IsEnabled() {
		return
	}

	event := sentry.NewEvent()
	event.Level = sentry.LevelError
	event.Tags = map[string]string{"operation": operation}
	var failure *modelFailure
	if errors.As(err, &failure) {
		frames := make([]sentry.Frame, 0, len(failure.Frames))
		for _, frame := range failure.Frames {
			frames = append(frames, sentry.Frame{
				Filename: filepath.Base(frame.File),
				Function: frame.Function,
				Lineno:   frame.Line,
				InApp:    frame.File == "worker.py",
			})
		}
		event.Platform = "python"
		event.Exception = []sentry.Exception{{
			Type:       failure.Type,
			Value:      "Model worker raised " + failure.Type,
			Stacktrace: &sentry.Stacktrace{Frames: frames},
		}}
	} else {
		event.SetException(sentryError(err), -1)
	}
	hub.CaptureEvent(event)
}

// Drop file paths, listen addresses, and subprocess names from OS errors.
func sentryError(err error) error {
	switch err := err.(type) {
	case *os.PathError:
		return fmt.Errorf("%s: %w", err.Op, sentryError(err.Err))
	case *net.OpError:
		return fmt.Errorf("%s: %w", err.Op, sentryError(err.Err))
	case *exec.Error:
		return sentryError(err.Err)
	default:
		return err
	}
}

func reportSentryPanic() {
	if value := recover(); value != nil {
		sentry.CurrentHub().Recover(value)
		sentry.Flush(sentryFlushTimeout)
		panic(value)
	}
}
