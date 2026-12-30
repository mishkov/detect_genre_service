package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func lyrics3Trailer(id3v1 bool) []byte {
	const tag = "LYRICSBEGININD0000210LYR00007fixture"
	trailer := fmt.Appendf(nil, "%s%06dLYRICS200", tag, len(tag))
	if id3v1 {
		var id3 [128]byte
		copy(id3[:], "TAG")
		trailer = append(trailer, id3[:]...)
	}
	return trailer
}

func TestLyrics3TrailerStart(t *testing.T) {
	audio := []byte{0xff, 0xfb, 0x90, 0x64}
	withID3 := lyrics3Trailer(true)
	id3Only := withID3[len(withID3)-128:]
	for _, tc := range []struct {
		name    string
		trailer []byte
		strip   bool
	}{
		{"no tags", nil, false},
		{"ID3v1 only", id3Only, false},
		{"Lyrics3 v2 only", lyrics3Trailer(false), true},
		{"Lyrics3 v2 followed by ID3v1", withID3, true},
		{"footer without an opening marker", []byte("other text!000011LYRICS200"), false},
		{"length exceeds file size", []byte("LYRICSBEGIN999999LYRICS200"), false},
		{"malformed length", []byte("LYRICSBEGINabc011LYRICS200"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "upload.mp3")
			original := append(bytes.Clone(audio), tc.trailer...)
			if err := os.WriteFile(path, original, 0600); err != nil {
				t.Fatal(err)
			}
			file, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			got, err := lyrics3TrailerStart(file)
			if err != nil {
				t.Fatal(err)
			}
			var want int64
			if tc.strip {
				want = int64(len(audio))
			}
			if got != want {
				t.Fatalf("got offset %d, want %d", got, want)
			}
		})
	}
}

func requireFFmpeg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("FFmpeg is required for audio integration tests")
	}
}

func encodedToneFixture(t *testing.T, seconds int, format, codec string) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tone")
	tone := fmt.Sprintf("sine=frequency=440:sample_rate=44100:duration=%d", seconds)
	runFixtureFFmpeg(t, "-f", "lavfi", "-i", tone, "-ac", "2", "-c:a", codec, "-f", format, path)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func runFixtureFFmpeg(t *testing.T, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", append([]string{"-nostdin", "-v", "error"}, args...)...)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate fixture: %v: %s", err, output)
	}
}

func writeAudioFixture(t *testing.T, name string, audio []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, audio, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func decodeFixture(t *testing.T, input string, maxSeconds int) (string, error) {
	t.Helper()
	output := filepath.Join(t.TempDir(), "decoded.wav")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return output, decodeAudio(ctx, input, output, maxSeconds)
}

// Inspect the actual PCM passed to the model, including WAVE_FORMAT_EXTENSIBLE.
// The fixtures are all 44.1 kHz stereo; return the number of sample frames.
func assertDecodedPCM(t *testing.T, path string) int {
	t.Helper()
	wav, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(wav) < 12 || string(wav[:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		t.Fatal("decoder did not produce a RIFF WAV")
	}
	formatFound := false
	for offset := 12; offset+8 <= len(wav); {
		size := int(binary.LittleEndian.Uint32(wav[offset+4 : offset+8]))
		start := offset + 8
		if size > len(wav)-start {
			t.Fatal("invalid WAV chunk size")
		}
		chunk := wav[start : start+size]
		switch string(wav[offset : offset+4]) {
		case "fmt ":
			if len(chunk) < 16 {
				t.Fatal("invalid WAV format chunk")
			}
			format := binary.LittleEndian.Uint16(chunk)
			if format == 0xfffe && len(chunk) >= 40 {
				format = binary.LittleEndian.Uint16(chunk[24:])
			}
			if format != 1 || binary.LittleEndian.Uint16(chunk[2:]) != 2 ||
				binary.LittleEndian.Uint32(chunk[4:]) != 44100 ||
				binary.LittleEndian.Uint16(chunk[12:]) != 8 ||
				binary.LittleEndian.Uint16(chunk[14:]) != 32 {
				t.Fatalf("expected 32-bit stereo PCM at 44.1 kHz, got fmt chunk %x", chunk)
			}
			formatFound = true
		case "data":
			if !formatFound || size == 0 || size%8 != 0 {
				t.Fatal("missing or invalid PCM data")
			}
			return size / 8
		}
		offset = start + size + size%2
	}
	t.Fatal("missing PCM data chunk")
	return 0
}

func TestDecodeAudio(t *testing.T) {
	requireFFmpeg(t)
	for _, tc := range []struct {
		name, format, codec, filename string
	}{
		{"MP3", "mp3", "libmp3lame", "upload.mp3"},
		{"FLAC", "flac", "flac", "upload"},
		{"AAC in M4A", "ipod", "aac", "upload.mp3"},
		{"raw AAC (ADTS)", "adts", "aac", "upload.mp3"},
		{"24-bit PCM WAV", "wav", "pcm_s24le", "upload.flac"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			audio := encodedToneFixture(t, 3, tc.format, tc.codec)
			input := writeAudioFixture(t, tc.filename, audio)
			output, err := decodeFixture(t, input, 5)
			if err != nil {
				t.Fatal(err)
			}
			frames := assertDecodedPCM(t, output)
			// AAC encoder delay and padding can vary across FFmpeg versions.
			if frames < 44100*3-4096 || frames > 44100*3+4096 {
				t.Fatalf("unexpected decoded sample count %d", frames)
			}
			got, err := os.ReadFile(input)
			if err != nil || !bytes.Equal(got, audio) {
				t.Fatalf("decoder changed the input: %v", err)
			}
		})
	}
}

func TestDecodeAudioLyrics3(t *testing.T) {
	requireFFmpeg(t)
	mp3 := encodedToneFixture(t, 3, "mp3", "libmp3lame")
	wav := encodedToneFixture(t, 3, "wav", "pcm_s24le")
	for _, tc := range []struct {
		name    string
		audio   []byte
		trailer []byte
		strip   bool
	}{
		{"MP3 with Lyrics3", mp3, lyrics3Trailer(false), true},
		{"MP3 with Lyrics3 and ID3v1", mp3, lyrics3Trailer(true), true},
		{"non-MP3 with matching trailer", wav, lyrics3Trailer(true), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := append(bytes.Clone(tc.audio), tc.trailer...)
			input := writeAudioFixture(t, "upload", original)
			output, err := decodeFixture(t, input, 5)
			if err != nil {
				t.Fatal(err)
			}
			assertDecodedPCM(t, output)
			want := original
			if tc.strip {
				want = tc.audio
			}
			got, err := os.ReadFile(input)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("unexpected input after Lyrics3 handling: %v", err)
			}
		})
	}
}

func TestDecodeAudioWithCoverArt(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	cover := filepath.Join(dir, "cover.jpg")
	runFixtureFFmpeg(t, "-f", "lavfi", "-i", "color=red:s=64x64",
		"-frames:v", "1", "-c:v", "mjpeg", "-threads", "1", cover)
	for _, tc := range []struct {
		format, codec string
	}{
		{"ipod", "aac"},
		{"flac", "flac"},
		{"mp3", "libmp3lame"},
	} {
		t.Run(tc.format, func(t *testing.T) {
			tone := writeAudioFixture(t, "tone", encodedToneFixture(t, 3, tc.format, tc.codec))
			input := filepath.Join(t.TempDir(), "upload")
			runFixtureFFmpeg(t, "-i", tone, "-i", cover, "-map", "0:a:0",
				"-map", "1:v:0", "-c", "copy", "-disposition:v:0", "attached_pic",
				"-f", tc.format, input)
			if tc.format == "mp3" {
				data, err := os.ReadFile(input)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(input, append(data, lyrics3Trailer(true)...), 0600); err != nil {
					t.Fatal(err)
				}
			}
			output, err := decodeFixture(t, input, 5)
			if err != nil {
				t.Fatal(err)
			}
			assertDecodedPCM(t, output)
		})
	}
}

func TestDecodeAudioRejectsUnsupported(t *testing.T) {
	requireFFmpeg(t)
	mp3 := encodedToneFixture(t, 3, "mp3", "libmp3lame")
	for _, tc := range []struct {
		name  string
		audio []byte
	}{
		{"invalid bytes", []byte("not audio")},
		{"corrupt MP3 trailer", append(bytes.Clone(mp3), bytes.Repeat([]byte("not an audio frame"), 100)...)},
		{"supported codec in unsupported container", encodedToneFixture(t, 3, "ogg", "flac")},
		{"unsupported codec in M4A", encodedToneFixture(t, 3, "ipod", "alac")},
		{"unsupported codec in WAV", encodedToneFixture(t, 3, "wav", "adpcm_ima_wav")},
		{"playlist", []byte("#EXTM3U\n#EXTINF:3,fixture\nhttps://example.invalid/audio.mp3\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeFixture(t, writeAudioFixture(t, "upload.mp3", tc.audio), 5)
			if !errors.Is(err, errInvalidAudio) {
				t.Fatalf("expected invalid audio, got %v", err)
			}
		})
	}
}

func TestDecodeAudioCanceled(t *testing.T) {
	requireFFmpeg(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	input := writeAudioFixture(t, "upload", encodedToneFixture(t, 3, "flac", "flac"))
	output := filepath.Join(t.TempDir(), "decoded.wav")
	if err := decodeAudio(ctx, input, output, 5); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled decode, got %v", err)
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatalf("unexpected output after canceled decode: %v", err)
	}
}

func TestDecodeAudioDurationCap(t *testing.T) {
	requireFFmpeg(t)
	input := writeAudioFixture(t, "upload", encodedToneFixture(t, 5, "flac", "flac"))
	output, err := decodeFixture(t, input, 2)
	if err != nil {
		t.Fatal(err)
	}
	if got := assertDecodedPCM(t, output); got != 44100*3 {
		t.Fatalf("expected exactly 3 seconds of PCM (limit plus one), got %d frames", got)
	}
}
