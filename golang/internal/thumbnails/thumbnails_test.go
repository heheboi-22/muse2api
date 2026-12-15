package thumbnails

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestThumbnailValidationAndCacheKey(t *testing.T) {
	mediaDir := t.TempDir()
	cacheDir := t.TempDir()

	if _, err := VideoThumbnail(mediaDir, cacheDir, "../evil.mp4"); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("expected ErrInvalidName, got %v", err)
	}
	if _, err := VideoThumbnail(mediaDir, cacheDir, "missing.mp4"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	imgPath := filepath.Join(mediaDir, "pic.png")
	_ = os.WriteFile(imgPath, []byte("png"), 0o644)
	if _, err := VideoThumbnail(mediaDir, cacheDir, "pic.png"); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("expected ErrUnsupportedFormat, got %v", err)
	}

	// Symlink must be rejected
	realVid := filepath.Join(mediaDir, "real.mp4")
	_ = os.WriteFile(realVid, []byte("not-a-real-mp4"), 0o644)
	symVid := filepath.Join(mediaDir, "link.mp4")
	if err := os.Symlink(realVid, symVid); err == nil {
		if _, err := VideoThumbnail(mediaDir, cacheDir, "link.mp4"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected symlink rejected with ErrNotFound, got %v", err)
		}
	}

	// If ffmpeg is installed, generate a tiny 1-second test mp4 and extract thumbnail
	if _, err := exec.LookPath("ffmpeg"); err == nil {
		sample := filepath.Join(mediaDir, "sample.mp4")
		cmd := exec.Command("ffmpeg", "-y", "-f", "lavfi", "-i", "color=c=blue:s=320x240:d=0.2", "-pix_fmt", "yuv420p", sample)
		if err := cmd.Run(); err == nil {
			thumbPath, err := VideoThumbnail(mediaDir, cacheDir, "sample.mp4")
			if err != nil {
				t.Fatalf("VideoThumbnail failed: %v", err)
			}
			base := filepath.Base(thumbPath)
			if !strings.HasPrefix(base, prefix("sample.mp4")+"-") || !strings.HasSuffix(base, ".jpg") {
				t.Fatalf("unexpected cache filename: %s", base)
			}
			ClearThumbnail(cacheDir, "sample.mp4")
			if _, err := os.Stat(thumbPath); !os.IsNotExist(err) {
				t.Fatalf("expected ClearThumbnail to remove %s", thumbPath)
			}
		}
	}
}
