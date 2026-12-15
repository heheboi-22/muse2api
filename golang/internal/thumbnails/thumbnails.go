package thumbnails

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	ErrInvalidName        = errors.New("Invalid media name")
	ErrUnsupportedFormat  = errors.New("Unsupported video format")
	ErrNotFound           = errors.New("Media not found")
	ErrThumbnailUnavail   = errors.New("Video preview unavailable")
	VideoFormats          = map[string]string{".mp4": "mov", ".mov": "mov", ".webm": "matroska"}
	workers               = make(chan struct{}, 2)
	stripedLocks [32]sync.Mutex
)

func prefix(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:])
}

func lockFor(name string) *sync.Mutex {
	sum := sha256.Sum256([]byte(name))
	idx := binary.BigEndian.Uint32(sum[:4]) % uint32(len(stripedLocks))
	return &stripedLocks[idx]
}

// SourceVersion formats "<mtime_ns_hex>-<ctime_ns_hex>-<size_hex>" matching thumbnails.py 1:1.
func SourceVersion(info os.FileInfo) string {
	mtimeNs := info.ModTime().UnixNano()
	ctimeNs := mtimeNs
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		mtimeNs = st.Mtim.Nano()
		ctimeNs = st.Ctim.Nano()
	}
	return fmt.Sprintf("%x-%x-%x", mtimeNs, ctimeNs, info.Size())
}

// ClearThumbnail removes all cached thumbnails for name.
func ClearThumbnail(cacheDir, name string) {
	mu := lockFor(name)
	mu.Lock()
	defer mu.Unlock()
	matches, _ := filepath.Glob(filepath.Join(cacheDir, prefix(name)+"-*.jpg"))
	for _, m := range matches {
		_ = os.Remove(m)
	}
}

// VideoThumbnail generates or returns a cached JPEG thumbnail for a local video file.
func VideoThumbnail(mediaDir, cacheDir, name string) (string, error) {
	if name == "" || strings.Contains(name, "/") || strings.Contains(name, `\`) || strings.Contains(name, "..") {
		return "", ErrInvalidName
	}
	absMedia, err := filepath.Abs(mediaDir)
	if err != nil {
		return "", ErrNotFound
	}
	if resolvedMedia, rerr := filepath.EvalSymlinks(absMedia); rerr == nil {
		absMedia = resolvedMedia
	}
	source := filepath.Join(absMedia, name)
	linfo, err := os.Lstat(source)
	if err != nil {
		return "", ErrNotFound
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return "", ErrNotFound
	}
	ext := strings.ToLower(filepath.Ext(source))
	fmtName, ok := VideoFormats[ext]
	if !ok {
		return "", ErrUnsupportedFormat
	}

	mu := lockFor(name)
	mu.Lock()
	defer mu.Unlock()

	st, err := os.Stat(source)
	if err != nil {
		return "", ErrNotFound
	}
	version := SourceVersion(st)
	pfx := prefix(name)
	target := filepath.Join(cacheDir, fmt.Sprintf("%s-%s.jpg", pfx, version))
	if fi, err := os.Stat(target); err == nil && fi.Mode().IsRegular() {
		return target, nil
	}

	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", fmt.Errorf("%w: %v", ErrThumbnailUnavail, err)
	}

	tmpFile, err := os.CreateTemp(cacheDir, "thumb-*.jpg")
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrThumbnailUnavail, err)
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer func() {
		_ = os.Remove(tmpPath)
	}()

	workers <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	cmd := exec.CommandContext(ctx,
		"ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-protocol_whitelist", "file", "-f", fmtName, "-threads", "1",
		"-i", source, "-map", "0:v:0", "-frames:v", "1",
		"-an", "-sn", "-vf",
		"scale=w='min(480,iw)':h='min(300,ih)':force_original_aspect_ratio=decrease",
		"-threads", "1", "-q:v", "5", tmpPath,
	)
	runErr := cmd.Run()
	cancel()
	<-workers

	if runErr != nil {
		return "", fmt.Errorf("%w: %v", ErrThumbnailUnavail, runErr)
	}
	tmpInfo, err := os.Stat(tmpPath)
	if err != nil || tmpInfo.Size() == 0 {
		return "", ErrThumbnailUnavail
	}
	stAfter, err := os.Stat(source)
	if err != nil || SourceVersion(stAfter) != version {
		return "", ErrThumbnailUnavail
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return "", fmt.Errorf("%w: %v", ErrThumbnailUnavail, err)
	}
	matches, _ := filepath.Glob(filepath.Join(cacheDir, pfx+"-*.jpg"))
	for _, old := range matches {
		if old != target {
			_ = os.Remove(old)
		}
	}
	return target, nil
}
