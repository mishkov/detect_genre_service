package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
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

func TestStripLyrics3Trailer(t *testing.T) {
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
			if err := stripLyrics3Trailer(path); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			want := original
			if tc.strip {
				want = audio
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("got %d bytes, want %d", len(got), len(want))
			}
		})
	}
}
