package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
)

var errInvalidAudio = errors.New("invalid audio")

const (
	// FFmpeg identifies the demuxer from the upload's contents. MOV and M4A
	// share a demuxer with the other listed ISO base media format aliases.
	audioFormats = "mp3,aac,flac,wav,mov,mp4,m4a,3gp,3g2,mj2"
	mp3Codecs    = "mp3,mp3float"
	audioCodecs  = mp3Codecs + ",aac,aac_fixed,flac,pcm_u8,pcm_s8," +
		"pcm_s16le,pcm_s24le,pcm_s32le,pcm_s64le,pcm_f32le,pcm_f64le," +
		"pcm_s16be,pcm_s24be,pcm_s32be,pcm_s64be,pcm_f32be,pcm_f64be"
)

// Decode only a bounded amount of audio to PCM at the original rate and
// channel count. The worker checks the WAV sample count and uses MonoLoader for
// the reference pipeline's downmix and resampling.
func decodeAudio(ctx context.Context, input, output string, maxSeconds int) error {
	if err := stripMP3Lyrics3Trailer(ctx, input); err != nil {
		return err
	}
	// The MOV demuxer's external track references and absolute paths are
	// disabled by default. Keep them disabled; do not allow network protocols
	// or playlist demuxers.
	return runFFmpeg(ctx, "-xerror",
		"-protocol_whitelist", "file", "-format_whitelist", audioFormats,
		"-codec_whitelist", audioCodecs, "-threads", "1", "-i", input,
		"-map", "0:a:0", "-map_metadata", "-1", "-c:a", "pcm_s32le",
		"-t", strconv.Itoa(maxSeconds+1), "-f", "wav", output,
	)
}

func runFFmpeg(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "ffmpeg", append([]string{
		"-nostdin", "-hide_banner", "-loglevel", "error",
	}, args...)...)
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
func stripMP3Lyrics3Trailer(ctx context.Context, path string) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer file.Close()

	start, err := lyrics3TrailerStart(file)
	if err != nil || start == 0 {
		return err
	}
	// A matching trailer alone does not establish that the file is MP3.
	// Let FFmpeg probe the contents without forcing the demuxer, allowing
	// only MP3. Copy zero seconds to a null muxer rather than decoding the
	// trailer or opening any artwork decoder. Full decoding remains strict.
	err = runFFmpeg(ctx,
		"-protocol_whitelist", "file", "-format_whitelist", "mp3",
		"-codec_whitelist", mp3Codecs, "-threads", "1", "-i", path,
		"-map", "0:a:0", "-c:a", "copy", "-t", "0", "-f", "null", "-",
	)
	if errors.Is(err, errInvalidAudio) {
		return nil
	}
	if err != nil {
		return err
	}
	return file.Truncate(start)
}

// Return the truncation offset of a structurally valid Lyrics3 v2 trailer,
// or zero when no such trailer exists.
func lyrics3TrailerStart(file *os.File) (int64, error) {
	const (
		id3v1Size  = 128
		sizeDigits = 6
		startMagic = "LYRICSBEGIN"
		endMagic   = "LYRICS200"
		footerSize = sizeDigits + len(endMagic)
	)
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	if info.Size() < int64(len(startMagic)+footerSize) {
		return 0, nil
	}

	var tail [id3v1Size + footerSize]byte
	offset := max(0, info.Size()-int64(len(tail)))
	suffix := tail[:info.Size()-offset]
	if _, err := file.ReadAt(suffix, offset); err != nil {
		return 0, err
	}
	if len(suffix) >= id3v1Size && bytes.HasPrefix(suffix[len(suffix)-id3v1Size:], []byte("TAG")) {
		suffix = suffix[:len(suffix)-id3v1Size]
	}
	if len(suffix) < footerSize {
		return 0, nil
	}

	footerOffset := len(suffix) - footerSize
	footer := suffix[footerOffset:]
	if string(footer[sizeDigits:]) != endMagic {
		return 0, nil
	}
	size, err := strconv.ParseUint(string(footer[:sizeDigits]), 10, 32)
	start := offset + int64(footerOffset) - int64(size)
	if err != nil || size < uint64(len(startMagic)) || start <= 0 {
		return 0, nil
	}
	var marker [len(startMagic)]byte
	if _, err := file.ReadAt(marker[:], start); err != nil {
		return 0, err
	}
	if string(marker[:]) != startMagic {
		return 0, nil
	}
	return start, nil
}
