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
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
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
		Handler:           newHandler(cfg, pool, decodeMP3),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      cfg.requestTimeout + 5*time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	stopped := make(chan error, 1)
	go func() {
		log.Printf("listening on %s with %d inference worker(s)", listener.Addr(), cfg.concurrency)
		stopped <- server.Serve(listener)
	}()

	select {
	case err := <-stopped:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			_ = server.Close()
		}
		if err := <-stopped; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}
