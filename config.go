package main

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"time"
)

var bearerToken = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

type config struct {
	token          string
	listenAddr     string
	modelDir       string
	python         string
	workerScript   string
	concurrency    int
	maxInputBytes  int64
	maxAudioSec    int
	requestTimeout time.Duration
	startupTimeout time.Duration
	retryAfter     int
}

func loadConfig() (config, error) {
	cfg := config{
		token:        os.Getenv("GENRE_SERVICE_TOKEN"),
		listenAddr:   envDefault("GENRE_LISTEN_ADDR", "127.0.0.1:8080"),
		modelDir:     envDefault("GENRE_MODEL_DIR", "models"),
		python:       envDefault("GENRE_PYTHON", "python3.12"),
		workerScript: envDefault("GENRE_WORKER_SCRIPT", "model/worker.py"),
	}
	if !bearerToken.MatchString(cfg.token) {
		return config{}, fmt.Errorf("GENRE_SERVICE_TOKEN must be set to a valid bearer token")
	}

	var concurrency, maxBytes, maxAudio, request, startup, retry int
	for _, setting := range []struct {
		name        string
		destination *int
		fallback    int
		minimum     int
		maximum     int
	}{
		{"GENRE_CONCURRENCY", &concurrency, 1, 1, 16},
		{"GENRE_MAX_INPUT_BYTES", &maxBytes, 32 << 20, 1, 256 << 20},
		{"GENRE_MAX_AUDIO_SECONDS", &maxAudio, 600, 3, 3600},
		{"GENRE_REQUEST_TIMEOUT_SECONDS", &request, 120, 1, 1800},
		{"GENRE_MODEL_STARTUP_TIMEOUT_SECONDS", &startup, 90, 1, 600},
		{"GENRE_RETRY_AFTER_SECONDS", &retry, 5, 1, 300},
	} {
		value, err := strconv.Atoi(envDefault(setting.name, strconv.Itoa(setting.fallback)))
		if err != nil || value < setting.minimum || value > setting.maximum {
			return config{}, fmt.Errorf("%s must be an integer from %d to %d", setting.name, setting.minimum, setting.maximum)
		}
		*setting.destination = value
	}
	cfg.concurrency = concurrency
	cfg.maxInputBytes = int64(maxBytes)
	cfg.maxAudioSec = maxAudio
	cfg.requestTimeout = time.Duration(request) * time.Second
	cfg.startupTimeout = time.Duration(startup) * time.Second
	cfg.retryAfter = retry
	return cfg, nil
}

func envDefault(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
