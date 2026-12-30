package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	sentryhttp "github.com/getsentry/sentry-go/http"
)

const modelVersion = "discogs-effnet-bs64-1+genre_discogs400-discogs-effnet-1"

type genre struct {
	Label string  `json:"label"`
	Score float64 `json:"score"`
}

type detection struct {
	ModelVersion string  `json:"model_version"`
	Genres       []genre `json:"genres"`
}

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type reservation struct {
	predict func(context.Context, string) ([]genre, error)
	release func()
}

type inferencePool interface {
	ready() bool
	reserve() *reservation
}

type service struct {
	cfg    config
	token  [sha256.Size]byte
	pool   inferencePool
	decode func(context.Context, string, string, int) error
}

func newHandler(cfg config, pool inferencePool, decode func(context.Context, string, string, int) error) http.Handler {
	token := sha256.Sum256([]byte(cfg.token))
	cfg.token = ""
	s := service{cfg: cfg, token: token, pool: pool, decode: decode}
	monitor := sentryhttp.New(sentryhttp.Options{Repanic: true})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", monitor.HandleFunc(s.health))
	mux.HandleFunc("POST /v1/detect-genre", monitor.HandleFunc(s.detect))
	return mux
}

func (s service) health(w http.ResponseWriter, _ *http.Request) {
	if !s.pool.ready() {
		s.unavailable(w, "model_unavailable", "No model worker is ready")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready", "model_version": modelVersion})
}

func (s service) detect(w http.ResponseWriter, r *http.Request) {
	// Flush early rejections without waiting for net/http to drain the upload.
	reject := func(status int, code, message string) {
		w.Header().Set("Connection", "close")
		writeError(w, status, code, message)
	}
	if !s.authorized(r.Header.Values("Authorization")) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		reject(http.StatusUnauthorized, "unauthorized", "A valid bearer token is required")
		return
	}
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	encoding := r.Header.Values("Content-Encoding")
	if err != nil || !supportedContentType(contentType) ||
		(len(encoding) != 0 && (len(encoding) != 1 || !strings.EqualFold(encoding[0], "identity"))) {
		reject(http.StatusUnsupportedMediaType, "unsupported_media_type", "Send raw audio bytes with a supported audio Content-Type")
		return
	}
	if r.ContentLength > s.cfg.maxInputBytes {
		reject(http.StatusRequestEntityTooLarge, "input_too_large", "Audio exceeds the upload size limit")
		return
	}
	if r.ContentLength == 0 {
		reject(http.StatusBadRequest, "empty_body", "Audio request body is empty")
		return
	}

	slot := s.pool.reserve()
	if slot == nil {
		w.Header().Set("Connection", "close")
		if s.pool.ready() {
			s.unavailable(w, "busy", "All inference workers are busy")
		} else {
			s.unavailable(w, "model_unavailable", "No model worker is ready")
		}
		return
	}
	defer slot.release()

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.requestTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(deadline)
	defer controller.SetReadDeadline(time.Time{})

	dir, err := os.MkdirTemp("", "detect-genre-")
	if err != nil {
		reportError(ctx, "create_upload_directory", err)
		reject(http.StatusInternalServerError, "internal_error", "Temporary storage is unavailable")
		return
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			reportError(ctx, "remove_upload_directory", err)
		}
	}()
	input := filepath.Join(dir, "upload")
	audio, err := os.OpenFile(input, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		reportError(ctx, "create_upload", err)
		reject(http.StatusInternalServerError, "internal_error", "Temporary storage is unavailable")
		return
	}
	n, copyErr := io.Copy(audio, http.MaxBytesReader(w, r.Body, s.cfg.maxInputBytes))
	closeErr := audio.Close()
	if closeErr != nil {
		reportError(ctx, "close_upload", closeErr)
	}
	var tooLarge *http.MaxBytesError
	var netErr net.Error
	var fileErr *os.PathError
	fileWriteFailed := errors.As(copyErr, &fileErr)
	if fileWriteFailed {
		reportError(ctx, "write_upload", copyErr)
	}
	switch {
	case errors.As(copyErr, &tooLarge):
		reject(http.StatusRequestEntityTooLarge, "input_too_large", "Audio exceeds the upload size limit")
		return
	case (errors.As(copyErr, &netErr) && netErr.Timeout()) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		reject(http.StatusRequestTimeout, "upload_timeout", "Audio upload exceeded the request deadline")
		return
	case closeErr != nil || fileWriteFailed:
		reject(http.StatusInternalServerError, "internal_error", "Temporary storage is unavailable")
		return
	case copyErr != nil:
		reject(http.StatusBadRequest, "invalid_body", "Could not read the audio request body")
		return
	case n == 0:
		writeError(w, http.StatusBadRequest, "empty_body", "Audio request body is empty")
		return
	}

	wav := filepath.Join(dir, "decoded.wav")
	if err := s.decode(ctx, input, wav, s.cfg.maxAudioSec); err != nil {
		switch {
		case ctx.Err() != nil:
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				reportError(ctx, "decode_audio", ctx.Err())
			}
			writeError(w, http.StatusGatewayTimeout, "analysis_timeout", "Audio analysis exceeded the request deadline")
		case errors.Is(err, errInvalidAudio):
			writeError(w, http.StatusUnprocessableEntity, "invalid_audio", "Could not decode a valid supported audio stream")
		default:
			reportError(ctx, "decode_audio", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Audio decoder is unavailable")
		}
		return
	}
	genres, err := slot.predict(ctx, wav)
	switch {
	case ctx.Err() != nil:
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			reportError(ctx, "predict_genre", ctx.Err())
		}
		writeError(w, http.StatusGatewayTimeout, "analysis_timeout", "Audio analysis exceeded the request deadline")
	case errors.Is(err, errAudioTooLong):
		writeError(w, http.StatusRequestEntityTooLarge, "audio_too_long", "Decoded audio exceeds the duration limit")
	case errors.Is(err, errAudioTooShort):
		writeError(w, http.StatusUnprocessableEntity, "audio_too_short", "Audio must contain at least 2.1 seconds of decodable audio")
	case err != nil:
		reportError(ctx, "predict_genre", err)
		s.unavailable(w, "model_unavailable", "The model worker could not complete the analysis")
	default:
		writeJSON(w, http.StatusOK, detection{ModelVersion: modelVersion, Genres: genres})
	}
}

// Content-Type is an admission check, not a decoder selection. In particular,
// legacy callers can continue sending audio/mpeg for any supported audio.
func supportedContentType(contentType string) bool {
	switch contentType {
	case "audio/mpeg", "audio/mp3",
		"audio/mp4", "audio/m4a", "audio/x-m4a",
		"audio/aac", "audio/x-aac",
		"audio/flac", "audio/x-flac",
		"audio/wav", "audio/x-wav", "audio/wave", "audio/vnd.wave":
		return true
	default:
		return false
	}
}

func (s service) authorized(headers []string) bool {
	if len(headers) != 1 {
		return false
	}
	scheme, token, ok := strings.Cut(headers[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return false
	}
	candidate := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(candidate[:], s.token[:]) == 1
}

func (s service) unavailable(w http.ResponseWriter, code, message string) {
	w.Header().Set("Retry-After", strconv.Itoa(s.cfg.retryAfter))
	writeError(w, http.StatusServiceUnavailable, code, message)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]apiError{"error": {Code: code, Message: message}})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
