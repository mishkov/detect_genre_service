package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/getsentry/sentry-go"
)

func main() {
	if err := initializeSentry(); err != nil {
		log.Printf("Sentry initialization failed: %v", err)
	}
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() (runErr error) {
	defer sentry.Flush(sentryFlushTimeout)
	defer reportSentryPanic()
	defer func() {
		if runErr != nil {
			reportError(context.Background(), "service", runErr)
		}
	}()

	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	// The HTTP server is the only process that needs the secret.
	if err := os.Unsetenv("GENRE_SERVICE_TOKEN"); err != nil {
		return err
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", cfg.listenAddr)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	pool := startPool(ctx, cfg)
	defer pool.close()

	server := &http.Server{
		Handler:           newHandler(cfg, pool, decodeAudio),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      cfg.requestTimeout + 5*time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	stopped := make(chan error, 1)
	go func() {
		defer reportSentryPanic()
		log.Printf("listening on %s with %d inference worker(s)", listener.Addr(), cfg.concurrency)
		sentry.NewLogger(ctx).Info().Emit("Genre detection service listening")
		stopped <- server.Serve(listener)
	}()

	select {
	case err := <-stopped:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			reportError(shutdown, "http_shutdown", err)
			_ = server.Close()
		}
		if err := <-stopped; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}
