package main

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strconv"
)

var errInvalidAudio = errors.New("invalid MP3 audio")

// Decode only a bounded amount of MP3 to lossless PCM at the original rate and
// channel count. The worker checks the WAV sample count and uses MonoLoader for
// the reference pipeline's downmix and resampling.
func decodeMP3(ctx context.Context, input, output string, maxSeconds int) error {
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-nostdin", "-hide_banner", "-loglevel", "error", "-xerror",
		"-protocol_whitelist", "file", "-f", "mp3",
		"-codec_whitelist", "mp3,mp3float", "-threads", "1", "-i", input,
		"-map", "0:a:0", "-map_metadata", "-1", "-c:a", "pcm_s32le",
		"-t", strconv.Itoa(maxSeconds+1), "-f", "wav", output,
	)
	// Output records a bounded prefix and suffix of stderr for an unsuccessful
	// exit. Media goes to the WAV file, and decoder diagnostics stay private.
	if _, err := cmd.Output(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || !exitErr.Exited() {
			return err
		}
		for _, message := range []string{
			"No space left on device", "Disk quota exceeded", "Input/output error",
			"Cannot allocate memory", "Permission denied", "Too many open files",
		} {
			if bytes.Contains(exitErr.Stderr, []byte(message)) {
				return err
			}
		}
		return errInvalidAudio
	}
	return nil
}
