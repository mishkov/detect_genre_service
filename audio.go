package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
)

var errInvalidAudio = errors.New("invalid MP3 audio")

// Decode only a bounded amount of MP3 to lossless PCM at the original rate and
// channel count. The worker checks the WAV sample count and uses MonoLoader for
// the reference pipeline's downmix and resampling.
func decodeMP3(ctx context.Context, input, output string, maxSeconds int) error {
	if err := stripLyrics3Trailer(input); err != nil {
		return err
	}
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

// FFmpeg can pass a Lyrics3 v2 trailer to the MP3 decoder as a bad audio
// packet. Strip the trailer from the request's temporary copy when its
// footer, size, and start marker agree.
func stripLyrics3Trailer(path string) error {
	const (
		id3v1Size  = 128
		sizeDigits = 6
		startMagic = "LYRICSBEGIN"
		endMagic   = "LYRICS200"
		footerSize = sizeDigits + len(endMagic)
	)
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return err
	}
	if info.Size() < int64(len(startMagic)+footerSize) {
		return nil
	}

	var tail [id3v1Size + footerSize]byte
	offset := max(0, info.Size()-int64(len(tail)))
	suffix := tail[:info.Size()-offset]
	if _, err := file.ReadAt(suffix, offset); err != nil {
		return err
	}
	if len(suffix) >= id3v1Size && bytes.HasPrefix(suffix[len(suffix)-id3v1Size:], []byte("TAG")) {
		suffix = suffix[:len(suffix)-id3v1Size]
	}
	if len(suffix) < footerSize {
		return nil
	}

	footerOffset := len(suffix) - footerSize
	footer := suffix[footerOffset:]
	if string(footer[sizeDigits:]) != endMagic {
		return nil
	}
	size, err := strconv.ParseUint(string(footer[:sizeDigits]), 10, 32)
	start := offset + int64(footerOffset) - int64(size)
	if err != nil || size < uint64(len(startMagic)) || start <= 0 {
		return nil
	}
	var marker [len(startMagic)]byte
	if _, err := file.ReadAt(marker[:], start); err != nil {
		return err
	}
	if string(marker[:]) != startMagic {
		return nil
	}
	return file.Truncate(start)
}
