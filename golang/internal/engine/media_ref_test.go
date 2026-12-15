package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"muse2api/internal/config"
)

func buildTestMP4(timescale uint32, duration uint32) []byte {
	ftyp := append([]byte{0, 0, 0, 16}, []byte("ftypisom\x00\x00\x00\x00")...)
	mvhdBody := make([]byte, 20)
	binary.BigEndian.PutUint32(mvhdBody[12:16], timescale)
	binary.BigEndian.PutUint32(mvhdBody[16:20], duration)
	mvhd := make([]byte, 8+len(mvhdBody))
	binary.BigEndian.PutUint32(mvhd[0:4], uint32(len(mvhd)))
	copy(mvhd[4:8], "mvhd")
	copy(mvhd[8:], mvhdBody)
	moov := make([]byte, 8+len(mvhd))
	binary.BigEndian.PutUint32(moov[0:4], uint32(len(moov)))
	copy(moov[4:8], "moov")
	copy(moov[8:], mvhd)
	return append(ftyp, moov...)
}

func buildTestWebM(scale uint64, dur float64) []byte {
	var info bytes.Buffer
	// TimecodeScale 0x2AD7B1 (3 bytes), size 4 (0x84)
	info.Write([]byte{0x2A, 0xD7, 0xB1, 0x84})
	var sbuf [4]byte
	binary.BigEndian.PutUint32(sbuf[:], uint32(scale))
	info.Write(sbuf[:])
	// Duration 0x4489 (2 bytes), size 8 (0x88)
	info.Write([]byte{0x44, 0x89, 0x88})
	var dbuf [8]byte
	binary.BigEndian.PutUint64(dbuf[:], math.Float64bits(dur))
	info.Write(dbuf[:])

	var seg bytes.Buffer
	// Info 0x1549A966
	seg.Write([]byte{0x15, 0x49, 0xA9, 0x66})
	seg.WriteByte(byte(0x80 | info.Len()))
	seg.Write(info.Bytes())

	var out bytes.Buffer
	// EBML header 0x1A45DFA3, size 0 (0x80)
	out.Write([]byte{0x1A, 0x45, 0xDF, 0xA3, 0x80})
	// Segment 0x18538067
	out.Write([]byte{0x18, 0x53, 0x80, 0x67})
	seg.Len()
	out.WriteByte(byte(0x80 | seg.Len()))
	out.Write(seg.Bytes())
	return out.Bytes()
}

func TestSniffMIME(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		want string
	}{
		{"png", []byte("\x89PNG\r\n\x1a\nxxxx"), "image/png"},
		{"jpeg", []byte{0xff, 0xd8, 0xff, 0xe0}, "image/jpeg"},
		{"gif", []byte("GIF89a..."), "image/gif"},
		{"webp", []byte("RIFF\x00\x00\x00\x00WEBP"), "image/webp"},
		{"wav", []byte("RIFF\x00\x00\x00\x00WAVE"), "audio/wav"},
		{"mp4", []byte("\x00\x00\x00\x18ftypisom"), "video/mp4"},
		{"mov", []byte("\x00\x00\x00\x18ftypqt  "), "video/quicktime"},
		{"m4a", []byte("\x00\x00\x00\x18ftypM4A "), "audio/mp4"},
		{"heic", []byte("\x00\x00\x00\x18ftypheic"), "image/heic"},
		{"avif", []byte("\x00\x00\x00\x18ftypavif"), "image/avif"},
		{"3gp", []byte("\x00\x00\x00\x18ftyp3gp4"), "video/3gpp"},
		{"webm", []byte{0x1a, 0x45, 0xdf, 0xa3, 0x00}, "video/webm"},
		{"mp3", []byte("ID3\x03\x00"), "audio/mpeg"},
		{"opus", append([]byte("OggS\x00\x00\x00\x00"), []byte("OpusHead")...), "audio/opus"},
		{"ogg", []byte("OggS\x00\x00\x00\x00vorbis"), "audio/ogg"},
		{"flac", []byte("fLaC\x00"), "audio/flac"},
		{"pdf", []byte("%PDF-1.7"), "application/pdf"},
		{"unknown", []byte("hello world"), ""},
	}
	for _, tc := range cases {
		if got := SniffMIME(tc.data); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}

func TestMP4AndWebMDuration(t *testing.T) {
	mp4 := buildTestMP4(1000, 15500)
	sec, ok := MP4Duration(mp4)
	if !ok || math.Abs(sec-15.5) > 0.01 {
		t.Fatalf("MP4Duration got (%v, %v), want 15.5", sec, ok)
	}

	webm := buildTestWebM(1000000, 12500.0)
	sec, ok = WebMDuration(webm)
	if !ok || math.Abs(sec-12.5) > 0.01 {
		t.Fatalf("WebMDuration got (%v, %v), want 12.5", sec, ok)
	}

	if _, ok := WebMDuration([]byte{0x1A, 0x45, 0xDF, 0xA3, 0xFF}); ok {
		t.Fatal("expected malformed webm to fail closed")
	}
}

func TestNormalizeReferencePolicy(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("MUSE2API_DATA_DIR", tmp)
	cfg := config.Load()
	eng := New(cfg)
	sess := eng.NewSession(nil, false)

	// 1. Valid PNG data URL
	pngBytes := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{1}, 16)...)
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)
	got, mimeType, err := sess.NormalizeReference(context.Background(), dataURL)
	if err != nil || mimeType != "image/png" || !bytes.Equal(got, pngBytes) {
		t.Fatalf("data URL failed: mime=%q err=%v", mimeType, err)
	}

	// 2. Local path rejected by default
	localFile := filepath.Join(tmp, "test.png")
	_ = os.WriteFile(localFile, pngBytes, 0o644)
	_, _, err = sess.NormalizeReference(context.Background(), localFile)
	var safetyErr *RefImageSafetyError
	if !errors.As(err, &safetyErr) {
		t.Fatalf("expected RefImageSafetyError for local path, got %v", err)
	}

	// 3. Loopback HTTP URL rejected by default (SSRF)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBytes)
	}))
	defer srv.Close()
	_, _, err = sess.NormalizeReference(context.Background(), srv.URL+"/img.png")
	if !errors.As(err, &safetyErr) {
		t.Fatalf("expected RefImageSafetyError for loopback URL, got %v", err)
	}

	// 4. Allowed when RefImagePrivateFetch=true
	cfg.RefImagePrivateFetch = true
	got, mimeType, err = sess.NormalizeReference(context.Background(), srv.URL+"/img.png")
	if err != nil || mimeType != "image/png" || !bytes.Equal(got, pngBytes) {
		t.Fatalf("private fetch failed: mime=%q err=%v", mimeType, err)
	}

	// 5. Video > 120s rejected
	longMP4 := buildTestMP4(1000, 125000)
	longURL := "data:video/mp4;base64," + base64.StdEncoding.EncodeToString(longMP4)
	_, _, err = sess.NormalizeReference(context.Background(), longURL)
	if err == nil {
		t.Fatal("expected error for video > 120s")
	}

	// 6. Strict base64 rejects embedded whitespace and newlines (matches Python b64decode validate=True)
	b64 := base64.StdEncoding.EncodeToString(pngBytes)
	for _, sep := range []string{" ", "\n", "\r\n"} {
		badB64URL := "data:image/png;base64," + b64[:4] + sep + b64[4:]
		if _, _, err := sess.NormalizeReference(context.Background(), badB64URL); err == nil {
			t.Fatalf("expected error for base64 with embedded %q", sep)
		}
	}
}

func TestInitRegistersAllReferenceMIMEExtensions(t *testing.T) {
	for wantMIME, ext := range ReferenceMIMEExt {
		got := mime.TypeByExtension(ext)
		if got == "" {
			t.Errorf("mime.TypeByExtension(%q) returned empty string, want %q", ext, wantMIME)
		}
	}
	if got := mime.TypeByExtension(".jpeg"); got == "" {
		t.Errorf("mime.TypeByExtension(.jpeg) returned empty string, want image/jpeg")
	}
}
