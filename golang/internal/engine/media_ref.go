package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	MaxReferenceImages       = 10
	MaxReferenceImageBytes   = 40 * 1024 * 1024
	MaxReferenceTotalBytes   = 100 * 1024 * 1024
	MaxReferenceVideoSeconds = 120
	mibBytes                 = 1024 * 1024
)

var ReferenceMIMEExt = map[string]string{
	"image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif",
	"image/webp": ".webp", "image/heic": ".heic", "image/heif": ".heif",
	"image/avif": ".avif",
	"video/mp4": ".mp4", "video/quicktime": ".mov", "video/webm": ".webm",
	"video/3gpp": ".3gp",
	"audio/mpeg": ".mp3", "audio/wav": ".wav", "audio/mp4": ".m4a",
	"audio/ogg": ".ogg", "audio/flac": ".flac", "audio/aac": ".aac",
	"audio/opus": ".opus",
	"application/pdf": ".pdf", "application/msword": ".doc",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document": ".docx",
}

var mimeAliases = map[string]string{
	"image/jpg": "image/jpeg", "image/pjpeg": "image/jpeg",
	"video/x-m4v": "video/mp4", "video/mov": "video/quicktime",
	"audio/mp3": "audio/mpeg", "audio/x-mp3": "audio/mpeg", "audio/mpeg3": "audio/mpeg",
	"audio/x-wav": "audio/wav", "audio/wave": "audio/wav", "audio/vnd.wave": "audio/wav",
	"audio/x-m4a": "audio/mp4", "audio/m4a": "audio/mp4", "audio/x-flac": "audio/flac",
	"audio/x-aac": "audio/aac", "audio/aacp": "audio/aac",
}

var genericMIMEs = map[string]bool{
	"":                         true,
	"application/octet-stream": true,
	"binary/octet-stream":      true,
	"application/binary":       true,
	"application/unknown":      true,
}

func init() {
	for mimeType, ext := range ReferenceMIMEExt {
		_ = mime.AddExtensionType(ext, mimeType)
	}
	_ = mime.AddExtensionType(".jpeg", "image/jpeg")
}

// ReferenceKind returns "image", "video", "audio", or "document".
func ReferenceKind(mimeType string) string {
	head := strings.SplitN(mimeType, "/", 2)[0]
	switch head {
	case "image", "video", "audio":
		return head
	default:
		return "document"
	}
}

// SniffMIME detects media MIME type from magic header bytes; returns "" if unknown.
func SniffMIME(data []byte) string {
	if bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
		return "image/png"
	}
	if bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}) {
		return "image/jpeg"
	}
	if bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")) {
		return "image/gif"
	}
	if len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
		return "image/webp"
	}
	if len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WAVE")) {
		return "audio/wav"
	}
	if len(data) >= 12 && bytes.Equal(data[4:8], []byte("ftyp")) {
		brand := string(data[8:12])
		switch brand {
		case "qt  ":
			return "video/quicktime"
		case "M4A ", "M4B ":
			return "audio/mp4"
		case "heic", "heix", "hevc", "heim", "heis":
			return "image/heic"
		case "mif1", "msf1", "heif":
			return "image/heif"
		case "avif", "avis":
			return "image/avif"
		default:
			if strings.HasPrefix(brand, "3g") {
				return "video/3gpp"
			}
			return "video/mp4"
		}
	}
	if bytes.HasPrefix(data, []byte{0x1a, 0x45, 0xdf, 0xa3}) {
		return "video/webm"
	}
	if bytes.HasPrefix(data, []byte("ID3")) || (len(data) >= 2 && data[0] == 0xff && (data[1] == 0xfb || data[1] == 0xf3 || data[1] == 0xf2)) {
		return "audio/mpeg"
	}
	if len(data) >= 2 && data[0] == 0xff && (data[1] == 0xf1 || data[1] == 0xf9) {
		return "audio/aac"
	}
	if bytes.HasPrefix(data, []byte("OggS")) {
		limit := len(data)
		if limit > 64 {
			limit = 64
		}
		if bytes.Contains(data[:limit], []byte("OpusHead")) {
			return "audio/opus"
		}
		return "audio/ogg"
	}
	if bytes.HasPrefix(data, []byte("fLaC")) {
		return "audio/flac"
	}
	if bytes.HasPrefix(data, []byte("%PDF")) {
		return "application/pdf"
	}
	return ""
}

type isoBox struct {
	kind string
	body int
	end  int
}

func iterISOBoxes(data []byte, start, end int) []isoBox {
	var out []isoBox
	pos := start
	for pos+8 <= end {
		size := int64(binary.BigEndian.Uint32(data[pos : pos+4]))
		kind := string(data[pos+4 : pos+8])
		header := int64(8)
		if size == 1 && pos+16 <= end {
			size = int64(binary.BigEndian.Uint64(data[pos+8 : pos+16]))
			header = 16
		} else if size == 0 {
			size = int64(end - pos)
		}
		if size < header || int64(pos)+size > int64(end) {
			return out
		}
		out = append(out, isoBox{kind: kind, body: pos + int(header), end: pos + int(size)})
		pos += int(size)
	}
	return out
}

// MP4Duration extracts duration in seconds from moov/mvhd box.
func MP4Duration(data []byte) (float64, bool) {
	for _, b := range iterISOBoxes(data, 0, len(data)) {
		if b.kind != "moov" {
			continue
		}
		for _, sub := range iterISOBoxes(data, b.body, b.end) {
			if sub.kind != "mvhd" || sub.end-sub.body < 20 {
				continue
			}
			if data[sub.body] == 1 {
				if sub.end-sub.body < 32 {
					return 0, false
				}
				scale := binary.BigEndian.Uint32(data[sub.body+20 : sub.body+24])
				dur := binary.BigEndian.Uint64(data[sub.body+24 : sub.body+32])
				if scale == 0 {
					return 0, false
				}
				return float64(dur) / float64(scale), true
			}
			scale := binary.BigEndian.Uint32(data[sub.body+12 : sub.body+16])
			dur := binary.BigEndian.Uint32(data[sub.body+16 : sub.body+20])
			if scale == 0 {
				return 0, false
			}
			return float64(dur) / float64(scale), true
		}
	}
	return 0, false
}

func ebmlVint(data []byte, pos, end int, keepMarker bool) (val uint64, unknown bool, next int, err error) {
	if pos >= end || data[pos] == 0 {
		return 0, false, pos, errors.New("invalid EBML integer")
	}
	width := 1
	for width <= 8 && (data[pos]&(0x80>>(width-1))) == 0 {
		width++
	}
	if width > 8 || pos+width > end {
		return 0, false, pos, errors.New("truncated EBML integer")
	}
	var v uint64
	for i := 0; i < width; i++ {
		v = (v << 8) | uint64(data[pos+i])
	}
	if !keepMarker {
		mask := (uint64(1) << (7 * width)) - 1
		v &= mask
		if v == mask {
			return 0, true, pos + width, nil
		}
	}
	return v, false, pos + width, nil
}

type ebmlElem struct {
	tag  uint64
	body int
	stop int
}

func iterEBMLElements(data []byte, start, end int) ([]ebmlElem, error) {
	var out []ebmlElem
	for start < end {
		tag, _, pos, err := ebmlVint(data, start, end, true)
		if err != nil {
			return nil, err
		}
		size, unknown, body, err := ebmlVint(data, pos, end, false)
		if err != nil {
			return nil, err
		}
		var stop int
		if unknown {
			stop = end
		} else {
			if size > uint64(end-body) {
				return nil, errors.New("invalid EBML element size")
			}
			stop = body + int(size)
		}
		if stop > end || stop <= start {
			return nil, errors.New("invalid EBML element size")
		}
		out = append(out, ebmlElem{tag: tag, body: body, stop: stop})
		start = stop
	}
	return out, nil
}

// WebMDuration extracts EBML Segment/Info duration in seconds; malformed data fails closed.
func WebMDuration(data []byte) (float64, bool) {
	top, err := iterEBMLElements(data, 0, len(data))
	if err != nil {
		return 0, false
	}
	for _, seg := range top {
		if seg.tag != 0x18538067 { // Segment
			continue
		}
		children, err := iterEBMLElements(data, seg.body, seg.stop)
		if err != nil {
			return 0, false
		}
		for _, info := range children {
			if info.tag != 0x1549A966 { // Info
				continue
			}
			fields, err := iterEBMLElements(data, info.body, info.stop)
			if err != nil {
				return 0, false
			}
			scale := uint64(1000000)
			hasDur := false
			var dur float64
			for _, f := range fields {
				n := f.stop - f.body
				if f.tag == 0x2AD7B1 && n > 0 && n <= 8 {
					var s uint64
					for i := f.body; i < f.stop; i++ {
						s = (s << 8) | uint64(data[i])
					}
					scale = s
				} else if f.tag == 0x4489 && (n == 4 || n == 8) {
					if n == 4 {
						dur = float64(math.Float32frombits(binary.BigEndian.Uint32(data[f.body:f.stop])))
					} else {
						dur = math.Float64frombits(binary.BigEndian.Uint64(data[f.body:f.stop]))
					}
					hasDur = true
				}
			}
			if hasDur && scale > 0 {
				return dur * float64(scale) / 1e9, true
			}
			return 0, false
		}
	}
	return 0, false
}

var nonGlobalPrefixes = mustParsePrefixes(
	"0.0.0.0/8",
	"10.0.0.0/8",
	"100.64.0.0/10",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"172.16.0.0/12",
	"192.0.0.0/24",
	"192.0.2.0/24",
	"192.168.0.0/16",
	"198.18.0.0/15",
	"198.51.100.0/24",
	"203.0.113.0/24",
	"224.0.0.0/4",
	"240.0.0.0/4",
	"255.255.255.255/32",
	"::/128",
	"::1/128",
	"64:ff9b::/96",
	"100::/64",
	"2001:db8::/32",
	"fc00::/7",
	"fe80::/10",
	"ff00::/8",
)

func mustParsePrefixes(list ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(list))
	for _, s := range list {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

func isGlobalIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsValid() || !addr.IsGlobalUnicast() {
		return false
	}
	for _, p := range nonGlobalPrefixes {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

// OpenPublicRefImage fetches an HTTP(S) URL with DNS rebinding and redirect SSRF checks.
func OpenPublicRefImage(ctx context.Context, rawURL string) ([]byte, string, error) {
	curURL := rawURL
	for hop := 0; hop < 11; hop++ {
		u, err := url.Parse(curURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return nil, "", &RefImageSafetyError{Msg: "参考图重定向仅允许有效的 http(s) URL"}
		}
		host := u.Hostname()
		port := u.Port()
		if port == "" {
			if u.Scheme == "https" {
				port = "443"
			} else {
				port = "80"
			}
		}

		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil || len(ips) == 0 {
			return nil, "", fmt.Errorf("参考图域名未解析到地址: %w", err)
		}
		var checked []string
		for _, ipAddr := range ips {
			if !isGlobalIP(ipAddr.IP) {
				return nil, "", &RefImageSafetyError{
					Msg: "参考图地址被拒绝：仅允许公网地址；如确需私网抓取，请显式设置 MUSE2API_REF_IMAGE_PRIVATE_FETCH=1",
				}
			}
			checked = append(checked, ipAddr.IP.String())
		}
		pinnedAddr := net.JoinHostPort(checked[0], port)

		dialer := &net.Dialer{Timeout: 20 * time.Second}
		tr := &http.Transport{
			Proxy: nil,
			DialContext: func(dctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(dctx, network, pinnedAddr)
			},
			ForceAttemptHTTP2: false,
		}
		client := &http.Client{
			Transport: tr,
			Timeout:   20 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, curURL, nil)
		if err != nil {
			tr.CloseIdleConnections()
			return nil, "", err
		}
		req.Header.Set("User-Agent", "Mozilla/5.0")

		resp, err := client.Do(req)
		if err != nil {
			tr.CloseIdleConnections()
			return nil, "", err
		}
		if resp.StatusCode == 301 || resp.StatusCode == 302 || resp.StatusCode == 303 || resp.StatusCode == 307 || resp.StatusCode == 308 {
			loc := resp.Header.Get("Location")
			_ = resp.Body.Close()
			tr.CloseIdleConnections()
			if loc == "" {
				return nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
			}
			nextU, err := u.Parse(loc)
			if err != nil {
				return nil, "", &RefImageSafetyError{Msg: "参考图重定向仅允许有效的 http(s) URL"}
			}
			curURL = nextU.String()
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_ = resp.Body.Close()
			tr.CloseIdleConnections()
			return nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, MaxReferenceImageBytes+1))
		ctype := resp.Header.Get("Content-Type")
		_ = resp.Body.Close()
		tr.CloseIdleConnections()
		if readErr != nil {
			return nil, "", readErr
		}
		return data, ctype, nil
	}
	return nil, "", errors.New("参考图重定向次数过多")
}

func checkReferenceData(data []byte, declaredMIME, name string) ([]byte, string, error) {
	m := strings.ToLower(strings.TrimSpace(strings.SplitN(declaredMIME, ";", 2)[0]))
	if alias, ok := mimeAliases[m]; ok {
		m = alias
	}
	if genericMIMEs[m] {
		m = SniffMIME(data)
		if m == "" && name != "" {
			ext := strings.ToLower(filepath.Ext(name))
			if guessed := mime.TypeByExtension(ext); guessed != "" {
				guessed = strings.ToLower(strings.TrimSpace(strings.SplitN(guessed, ";", 2)[0]))
				if alias, ok := mimeAliases[guessed]; ok {
					guessed = alias
				}
				m = guessed
			}
		}
	}
	if _, ok := ReferenceMIMEExt[m]; !ok {
		disp := m
		if disp == "" {
			disp = "unknown"
		}
		return nil, "", &MuseGenerationError{
			Msg: fmt.Sprintf("参考文件类型不受支持（%s）；支持图片、视频(mp4/mov/webm/3gp)、音频(mp3/wav/m4a/ogg/flac/aac/opus)与 PDF/Word", disp),
		}
	}
	if len(data) > MaxReferenceImageBytes {
		return nil, "", &MuseGenerationError{
			Msg: fmt.Sprintf("单个参考素材超过 %d MiB 限制", MaxReferenceImageBytes/mibBytes),
		}
	}
	if strings.HasPrefix(m, "video/") {
		var sec float64
		var ok bool
		if m == "video/webm" {
			sec, ok = WebMDuration(data)
		} else {
			sec, ok = MP4Duration(data)
		}
		if !ok || math.IsNaN(sec) || math.IsInf(sec, 0) || sec <= 0 {
			return nil, "", &MuseGenerationError{Msg: "无法确认参考视频时长，请提供带有效时长信息的 MP4/MOV/WebM/3GP 文件"}
		}
		if sec > MaxReferenceVideoSeconds {
			return nil, "", &MuseGenerationError{
				Msg: fmt.Sprintf("参考视频时长 %.0f 秒，超过 %d 秒限制", sec, MaxReferenceVideoSeconds),
			}
		}
	}
	return data, m, nil
}

// NormalizeReference decodes and validates one reference media item (data URL, HTTP(S) URL, raw base64, or local file).
func (s *WorkerSession) NormalizeReference(ctx context.Context, img string) ([]byte, string, error) {
	img = strings.TrimSpace(img)
	if img == "" {
		return nil, "image/png", nil
	}

	if strings.HasPrefix(img, "data:") {
		idx := strings.IndexByte(img, ',')
		if idx < 0 {
			return nil, "", &MuseGenerationError{Msg: "参考图 Data URL 格式无效"}
		}
		head := img[5:idx]
		payload := img[idx+1:]
		declaredMIME := strings.SplitN(head, ";", 2)[0]
		var data []byte
		var err error
		if strings.Contains(strings.ToLower(head), ";base64") {
			data, err = decodeBase64Strict(strings.TrimSpace(payload))
		} else {
			unescaped, uerr := url.PathUnescape(payload)
			if uerr != nil {
				err = uerr
			} else {
				data = []byte(unescaped)
			}
		}
		if err != nil {
			return nil, "", &MuseGenerationError{Msg: "参考图 Data URL 编码无效"}
		}
		return checkReferenceData(data, declaredMIME, "")
	}

	if strings.HasPrefix(img, "http://") || strings.HasPrefix(img, "https://") {
		var data []byte
		var ctype string
		var err error
		if s.engine.cfg.RefImagePrivateFetch {
			req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, img, nil)
			if rerr != nil {
				return nil, "", &MuseGenerationError{Msg: fmt.Sprintf("下载远程参考图失败: %v", rerr)}
			}
			req.Header.Set("User-Agent", "Mozilla/5.0")
			client := &http.Client{Timeout: 20 * time.Second}
			resp, derr := client.Do(req)
			if derr != nil {
				return nil, "", &MuseGenerationError{Msg: fmt.Sprintf("下载远程参考图失败: %v", derr)}
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				_ = resp.Body.Close()
				return nil, "", &MuseGenerationError{Msg: fmt.Sprintf("下载远程参考图失败: HTTP %d", resp.StatusCode)}
			}
			ctype = resp.Header.Get("Content-Type")
			data, err = io.ReadAll(io.LimitReader(resp.Body, MaxReferenceImageBytes+1))
			_ = resp.Body.Close()
		} else {
			data, ctype, err = OpenPublicRefImage(ctx, img)
		}
		if err != nil {
			var safetyErr *RefImageSafetyError
			var genErr *MuseGenerationError
			if errors.As(err, &safetyErr) || errors.As(err, &genErr) {
				return nil, "", err
			}
			return nil, "", &MuseGenerationError{Msg: fmt.Sprintf("下载远程参考图失败: %v", err)}
		}
		u, _ := url.Parse(img)
		name := ""
		if u != nil {
			name = u.Path
		}
		return checkReferenceData(data, ctype, name)
	}

	// Raw base64
	if decoded, err := decodeBase64Strict(img); err == nil && len(decoded) > 0 {
		return checkReferenceData(decoded, "", "")
	}

	if !s.engine.cfg.RefImageLocalFiles {
		return nil, "", &RefImageSafetyError{
			Msg: "参考图本地路径被拒绝；如确需读取服务器文件，请显式设置 MUSE2API_REF_IMAGE_LOCAL_FILES=1",
		}
	}
	info, err := os.Stat(img)
	if err == nil && !info.IsDir() {
		if info.Size() > MaxReferenceImageBytes {
			return nil, "", &MuseGenerationError{
				Msg: fmt.Sprintf("单个参考素材超过 %d MiB 限制", MaxReferenceImageBytes/mibBytes),
			}
		}
		data, rerr := os.ReadFile(img)
		if rerr != nil {
			return nil, "", &MuseGenerationError{Msg: fmt.Sprintf("读取本地参考图失败: %v", rerr)}
		}
		guessed := mime.TypeByExtension(strings.ToLower(filepath.Ext(img)))
		return checkReferenceData(data, guessed, img)
	}
	return nil, "", &MuseGenerationError{Msg: "参考图必须是 URL、Data URL、本地图片或有效 Base64"}
}

func decodeBase64Strict(s string) ([]byte, error) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil, errors.New("empty")
	}
	if strings.ContainsAny(trimmed, "\r\n") {
		return nil, errors.New("invalid base64 newline")
	}
	return base64.StdEncoding.DecodeString(trimmed)
}

// UploadedRefs holds staged reference files on disk and their SHA-256 digests.
type UploadedRefs struct {
	Dir    string
	Hashes map[string]struct{}
}

func (u *UploadedRefs) Cleanup() {
	if u != nil && u.Dir != "" {
		_ = os.RemoveAll(u.Dir)
	}
}

func (s *WorkerSession) ClearAttachments(ctx context.Context) {
	if s.Page == nil {
		return
	}
	_, _ = s.Page.JS(ctx, clearAttachmentsJS, false, 10*time.Second)
	sleepCtx(ctx, 300*time.Millisecond)
}

func (s *WorkerSession) setInputFiles(ctx context.Context, paths []string) error {
	objID, err := s.Page.EvalObjectID(ctx, fileInputJS, 15*time.Second)
	if err != nil || objID == "" {
		return &MuseGenerationError{Msg: "找不到上传控件，已停止生成"}
	}
	_, err = s.Page.Send(ctx, "DOM.setFileInputFiles", map[string]any{
		"files":    paths,
		"objectId": objID,
	}, 60*time.Second)
	if err != nil {
		return &MuseGenerationError{Msg: fmt.Sprintf("附加参考素材失败，已停止生成: %v", err)}
	}
	return nil
}

// AttachImages stages reference files under ProfileDir and uploads them sequentially via CDP.
func (s *WorkerSession) AttachImages(ctx context.Context, imageData []string) (*UploadedRefs, error) {
	if len(imageData) > MaxReferenceImages {
		return nil, &MuseGenerationError{Msg: fmt.Sprintf("参考素材最多 %d 个", MaxReferenceImages)}
	}
	type item struct {
		idx  int
		data []byte
		mime string
	}
	var files []item
	totalBytes := 0
	for i, raw := range imageData {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		data, m, err := s.NormalizeReference(ctx, raw)
		if err != nil {
			return nil, err
		}
		if len(data) == 0 {
			return nil, &MuseGenerationError{Msg: fmt.Sprintf("第 %d 个参考素材读取失败，已停止生成", i+1)}
		}
		totalBytes += len(data)
		if totalBytes > MaxReferenceTotalBytes {
			return nil, &MuseGenerationError{
				Msg: fmt.Sprintf("参考素材总大小超过 %d MiB 限制", MaxReferenceTotalBytes/mibBytes),
			}
		}
		files = append(files, item{idx: i + 1, data: data, mime: m})
	}
	if len(files) == 0 {
		return nil, nil
	}

	s.ClearAttachments(ctx)
	profileDir := s.engine.cfg.ProfileDir()
	_ = os.MkdirAll(profileDir, 0o755)
	uploadDir, err := os.MkdirTemp(profileDir, "muse2api-refs-")
	if err != nil {
		return nil, &MuseGenerationError{Msg: "附加参考素材失败，已停止生成"}
	}
	refs := &UploadedRefs{
		Dir:    uploadDir,
		Hashes: make(map[string]struct{}, len(files)),
	}
	filePaths := make([]string, 0, len(files))
	for _, f := range files {
		ext := ReferenceMIMEExt[f.mime]
		if ext == "" {
			ext = ".bin"
		}
		p := filepath.Join(uploadDir, fmt.Sprintf("reference_%d%s", f.idx, ext))
		if err := os.WriteFile(p, f.data, 0o644); err != nil {
			refs.Cleanup()
			return nil, &MuseGenerationError{Msg: "附加参考素材失败，已停止生成"}
		}
		sum := sha256.Sum256(f.data)
		refs.Hashes[hex.EncodeToString(sum[:])] = struct{}{}
		filePaths = append(filePaths, p)
	}

	budget := time.Duration(len(filePaths)) * 15 * time.Second
	if budget < 30*time.Second {
		budget = 30 * time.Second
	}
	deadline := time.Now().Add(budget)
	attachedCount := 0
	for idx, p := range filePaths {
		expected := idx + 1
		if err := s.setInputFiles(ctx, []string{p}); err != nil {
			refs.Cleanup()
			return nil, err
		}
		retryAt := time.Now().Add(8 * time.Second)
		retried := false
		confirmed := false
		for time.Now().Before(deadline) {
			if ctx.Err() != nil {
				refs.Cleanup()
				return nil, ctx.Err()
			}
			v, _ := s.Page.JS(ctx, attachedCountJS, false, 10*time.Second)
			attachedCount = jsInt(v)
			if attachedCount >= expected {
				confirmed = true
				break
			}
			if !retried && time.Now().After(retryAt) {
				retried = true
				if err := s.setInputFiles(ctx, []string{p}); err != nil {
					refs.Cleanup()
					return nil, err
				}
			}
			sleepCtx(ctx, 300*time.Millisecond)
		}
		if !confirmed {
			refs.Cleanup()
			return nil, &MuseGenerationError{
				Msg: fmt.Sprintf("参考素材上传未确认（%d/%d），已停止生成", attachedCount, len(filePaths)),
			}
		}
		if expected < len(filePaths) {
			sleepCtx(ctx, 250*time.Millisecond)
		}
	}
	sleepCtx(ctx, 500*time.Millisecond)
	return refs, nil
}

func sleepCtx(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func jsInt(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	case string:
		var n int
		_, _ = fmt.Sscanf(strings.TrimSpace(x), "%d", &n)
		return n
	default:
		return 0
	}
}
