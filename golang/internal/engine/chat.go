package engine

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
)

var threadIDPathRe = regexp.MustCompile(`/thread/([^/?#]+)`)

// ChatStreamOptions configures a ChatStream or Chat call.
type ChatStreamOptions struct {
	Cookies         map[string]string
	Expires         map[string]int64
	Prompt          string
	Timeout         time.Duration
	AccountID       string
	ReferenceImages []string
	ThreadID        string
	ThreadTitle     string
	ThreadSink      func(threadID string)
	ApprovalSink    func(pending []map[string]any)
}

func (s *WorkerSession) CurrentThreadID(ctx context.Context) string {
	if s.Page == nil {
		return ""
	}
	v, err := s.Page.JS(ctx, "window.location.pathname || ''", false, 5*time.Second)
	if err != nil {
		return ""
	}
	path, _ := v.(string)
	m := threadIDPathRe.FindStringSubmatch(path)
	if len(m) >= 2 {
		tid := strings.TrimSpace(m[1])
		if tid != "" && tid != "new" {
			return tid
		}
	}
	return ""
}

func (s *WorkerSession) ResetThread(ctx context.Context, forChat bool, threadID string) {
	if s.Page == nil {
		return
	}
	targetTID := strings.TrimSpace(threadID)
	if targetTID != "" && targetTID != "new" {
		targetPath := "/thread/" + targetTID
		curPathV, _ := s.Page.JS(ctx, "window.location.pathname || ''", false, 5*time.Second)
		curPath, _ := curPathV.(string)
		stuckV, _ := s.Page.JS(ctx, `(function(){
			var d = document.querySelector('[role="dialog"]');
			if (d) {
				var c = d.querySelector('button[aria-label*="close" i], button[aria-label*="关闭"], [data-testid*="close" i]');
				if (c) c.click();
			}
			var hasStop = !!(document.querySelector('[data-testid="hatch-composer-stop-button"]')
				|| document.querySelector('button[aria-label*="Stop" i]')
				|| document.querySelector('button[aria-label*="停止"]'));
			var bodyTxt = document.body ? (document.body.innerText || '') : '';
			return hasStop || bodyTxt.indexOf('Still sending') !== -1 || bodyTxt.indexOf('Connecting...') !== -1;
		})()`, false, 5*time.Second)
		hasStuck, _ := stuckV.(bool)

		if curPath != targetPath || hasStuck {
			_, _ = s.Page.Send(ctx, "Page.navigate", map[string]any{"url": s.engine.baseURL() + targetPath}, 15*time.Second)
			deadline := time.Now().Add(12 * time.Second)
			foundTA := false
			for time.Now().Before(deadline) {
				sleepCtx(ctx, 100*time.Millisecond)
				rv, _ := s.Page.JS(ctx, `(function(){return document.readyState === 'complete' && !!document.querySelector('textarea');})()`, false, 5*time.Second)
				if ok, _ := rv.(bool); ok {
					foundTA = true
					break
				}
			}
			if !foundTA {
				_, _ = s.Page.Send(ctx, "Page.navigate", map[string]any{"url": s.engine.baseURL() + "/thread/new"}, 15*time.Second)
				dl2 := time.Now().Add(10 * time.Second)
				for time.Now().Before(dl2) {
					sleepCtx(ctx, 80*time.Millisecond)
					rv, _ := s.Page.JS(ctx, `document.readyState === 'complete' && !!document.querySelector('textarea')`, false, 5*time.Second)
					if ok, _ := rv.(bool); ok {
						break
					}
				}
			} else {
				histDeadline := time.Now().Add(4 * time.Second)
				lastLen := -1
				stableHist := 0
				for time.Now().Before(histDeadline) {
					sleepCtx(ctx, 150*time.Millisecond)
					lv, _ := s.Page.JS(ctx, `document.querySelectorAll('div[class*="hatch-chat-groupable-bubble"]').length`, false, 5*time.Second)
					curLen := jsInt(lv)
					if curLen > 0 && curLen == lastLen {
						stableHist++
						if stableHist >= 3 {
							break
						}
					} else {
						lastLen = curLen
						stableHist = 0
					}
				}
			}
		}
		s.WaitWSReady(ctx, 12*time.Second)
		return
	}

	flag := "false"
	if forChat {
		flag = "true"
	}
	navExpr := fmt.Sprintf(`(function(forChat){
		var d = document.querySelector('[role="dialog"]');
		if (d) {
			var c = d.querySelector('button[aria-label*="close" i], button[aria-label*="关闭"], [data-testid*="close" i]');
			if (c) c.click();
			else if (d.querySelector('video')) {
				var t = document.activeElement || document.body;
				t.dispatchEvent(new KeyboardEvent('keydown', {key:'Escape', code:'Escape', keyCode:27, which:27, bubbles:true, cancelable:true}));
			} else {
				var b = d.querySelector('button');
				if (b) b.click();
			}
		}
		var scope = document.querySelector('main,[class*="chat-scroll"],[class*="hatch-chat-scroll"]') || document.body;
		var bubbleCount = scope ? scope.querySelectorAll('div[class*="hatch-chat-groupable-bubble"]').length : 0;
		var hasAtts = document.querySelectorAll('[data-testid^="hatch-chat-attachment-presentation-"]').length > 0;
		var hasStop = !!(document.querySelector('[data-testid="hatch-composer-stop-button"]')
			|| document.querySelector('button[aria-label*="Stop" i]')
			|| document.querySelector('button[aria-label*="停止"]'));
		var bodyTxt = document.body ? (document.body.innerText || '') : '';
		var hasStuck = bodyTxt.indexOf('Still sending') !== -1 || bodyTxt.indexOf('Connecting...') !== -1;
		if (hasStop || hasStuck || hasAtts) return true;
		if (forChat) return bubbleCount >= 24;
		return (window.location.pathname !== '/thread/new') || bubbleCount > 0;
	})(%s)`, flag)

	nv, _ := s.Page.JS(ctx, navExpr, false, 8*time.Second)
	if needsNav, _ := nv.(bool); needsNav {
		_, _ = s.Page.Send(ctx, "Page.navigate", map[string]any{"url": s.engine.baseURL() + "/thread/new"}, 15*time.Second)
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			sleepCtx(ctx, 80*time.Millisecond)
			rv, _ := s.Page.JS(ctx, `(function(){return document.readyState === 'complete' && !!document.querySelector('textarea') && document.querySelectorAll('div[class*="hatch-chat-groupable-bubble"]').length === 0;})()`, false, 5*time.Second)
			if ok, _ := rv.(bool); ok {
				break
			}
		}
		s.WaitWSReady(ctx, 12*time.Second)
	}
}

func (s *WorkerSession) clickSend(ctx context.Context) string {
	v, err := s.Page.JS(ctx, clickSendJS, false, 10*time.Second)
	if err != nil {
		return "error"
	}
	if str, ok := v.(string); ok {
		return str
	}
	return fmt.Sprintf("%v", v)
}

func (s *WorkerSession) Send(ctx context.Context, prompt string) (string, error) {
	if s.Page == nil {
		return "", &MuseGenerationError{Msg: "页面未就绪"}
	}
	_, _ = s.Page.JS(ctx, `(function(){var ta=document.querySelector('textarea');if(ta){ta.scrollIntoView({block:'center',inline:'nearest'});ta.focus();}})()`, false, 5*time.Second)
	sleepCtx(ctx, 100*time.Millisecond)

	rectV, err := s.Page.JS(ctx, `(function(){var t=document.querySelector('textarea');if(!t)return null;var r=t.getBoundingClientRect();return JSON.stringify({x:Math.round(r.left+r.width/2),y:Math.round(r.top+r.height/2)});})()`, false, 8*time.Second)
	rectStr, _ := rectV.(string)
	if err != nil || rectStr == "" {
		return "", &MuseGenerationError{Msg: "找不到聊天输入框"}
	}
	var pt struct {
		X float64 `json:"x"`
		Y float64 `json:"y"`
	}
	if err := json.Unmarshal([]byte(rectStr), &pt); err != nil {
		return "", &MuseGenerationError{Msg: "找不到聊天输入框"}
	}
	s.clickPoint(ctx, pt.X, pt.Y)
	sleepCtx(ctx, 100*time.Millisecond)

	promptJSON, _ := json.Marshal(prompt)
	setterExpr := fmt.Sprintf(setterJSFmt, string(promptJSON))
	valLenV, _ := s.Page.JS(ctx, setterExpr, false, 30*time.Second)
	if jsInt(valLenV) == 0 && len(prompt) < 500 {
		_, _ = s.Page.Send(ctx, "Input.insertText", map[string]any{"text": prompt}, 15*time.Second)
		_, _ = s.Page.JS(ctx, setterExpr, false, 15*time.Second)
	}

	clicked := "no-button"
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		res := s.clickSend(ctx)
		if res == "clicked" {
			clicked = "clicked"
			break
		}
		sleepCtx(ctx, 80*time.Millisecond)
	}

	if clicked != "clicked" {
		for _, mod := range []int{1, 0} {
			for _, typ := range []string{"keyDown", "char", "keyUp"} {
				params := map[string]any{
					"type":                  typ,
					"key":                   "Enter",
					"code":                  "Enter",
					"windowsVirtualKeyCode": 13,
					"nativeVirtualKeyCode":  13,
					"modifiers":             mod,
				}
				if typ == "char" {
					params["text"] = "\r"
					params["unmodifiedText"] = "\r"
				}
				_, _ = s.Page.Send(ctx, "Input.dispatchKeyEvent", params, 10*time.Second)
			}
			sleepCtx(ctx, 1*time.Second)
			ev, _ := s.Page.JS(ctx, `!(document.querySelector('textarea')||{value:''}).value`, false, 5*time.Second)
			if empty, _ := ev.(bool); empty {
				clicked = "enter-sent"
				break
			}
		}
	}
	sleepCtx(ctx, 300*time.Millisecond)
	return clicked, nil
}

// trimTrailingStreamDelimiters strips potentially premature closing Markdown
// delimiters (`**`, `*`, `` ` ``, fenced ```` ``` ````) from the tail of a
// still-streaming DOM snapshot so ComputeStreamDelta won't emit closing markers
// before an inline or fenced element finishes growing.
func trimTrailingStreamDelimiters(s string) string {
	cur := s
	for {
		trimmed := strings.TrimRight(cur, " \t\r\n")
		switch {
		case strings.HasSuffix(trimmed, "```"):
			cur = strings.TrimRight(strings.TrimSuffix(trimmed, "```"), " \t\r\n")
		case strings.HasSuffix(trimmed, "**"):
			cur = strings.TrimSuffix(trimmed, "**")
		case strings.HasSuffix(trimmed, "*"):
			cur = strings.TrimSuffix(trimmed, "*")
		case strings.HasSuffix(trimmed, "`"):
			cur = strings.TrimSuffix(trimmed, "`")
		default:
			return cur
		}
	}
}

// ComputeStreamDelta computes incremental text delta using rune-safe anchoring (32/20/12).
func ComputeStreamDelta(sent, cur string, newBubble bool) (string, string) {
	if cur == "" {
		return "", sent
	}
	if newBubble {
		if sent != "" {
			return "\n\n" + cur, cur
		}
		return cur, cur
	}
	if sent == "" {
		return cur, cur
	}
	if strings.HasPrefix(cur, sent) {
		return cur[len(sent):], cur
	}

	tailSrc := strings.TrimRightFunc(sent, unicode.IsSpace)
	tailRunes := []rune(tailSrc)
	curRunes := []rune(cur)
	searchFrom := len(tailRunes) - 160
	if searchFrom < 0 {
		searchFrom = 0
	}
	for _, anchorLen := range []int{32, 20, 12} {
		if len(tailRunes) >= anchorLen {
			anchor := tailRunes[len(tailRunes)-anchorLen:]
			if pos := indexRunesFrom(curRunes, anchor, searchFrom); pos != -1 {
				return string(curRunes[pos+len(anchor):]), cur
			}
		}
	}
	if stripped := trimTrailingStreamDelimiters(tailSrc); stripped != "" && stripped != tailSrc {
		if strings.HasPrefix(cur, stripped) {
			return cur[len(stripped):], cur
		}
		strippedRunes := []rune(stripped)
		strippedSearchFrom := len(strippedRunes) - 160
		if strippedSearchFrom < 0 {
			strippedSearchFrom = 0
		}
		for _, anchorLen := range []int{32, 20, 12} {
			if len(strippedRunes) >= anchorLen {
				anchor := strippedRunes[len(strippedRunes)-anchorLen:]
				if pos := indexRunesFrom(curRunes, anchor, strippedSearchFrom); pos != -1 {
					return string(curRunes[pos+len(anchor):]), cur
				}
			}
		}
	}
	sentRunes := []rune(sent)
	if len(curRunes) > len(sentRunes) {
		return string(curRunes[len(sentRunes):]), cur
	}
	return "", sent
}

func indexRunesFrom(haystack, needle []rune, start int) int {
	if len(needle) == 0 {
		return start
	}
	if start < 0 {
		start = 0
	}
	limit := len(haystack) - len(needle)
	for i := start; i <= limit; i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func (s *WorkerSession) pollChatFull(ctx context.Context) (int, int, string, bool, bool) {
	if s.Page == nil {
		return 0, 0, "", false, true
	}
	v, err := s.Page.JS(ctx, pollChatJS, false, 10*time.Second)
	if err != nil {
		return 0, 0, "", false, true
	}
	raw, _ := v.(string)
	if raw == "" {
		return 0, 0, "", false, true
	}
	var d struct {
		Cnt       int    `json:"cnt"`
		Total     int    `json:"total"`
		Txt       string `json:"txt"`
		Stop      bool   `json:"stop"`
		AfterUser *bool  `json:"after_user"`
	}
	if json.Unmarshal([]byte(raw), &d) != nil {
		return 0, 0, "", false, true
	}
	afterUser := true
	if d.AfterUser != nil {
		afterUser = *d.AfterUser
	}
	return d.Cnt, d.Total, strings.TrimSpace(d.Txt), d.Stop, afterUser
}

func (s *WorkerSession) pollChat(ctx context.Context) (int, string, bool) {
	cnt, _, txt, stop, _ := s.pollChatFull(ctx)
	return cnt, txt, stop
}

func (s *WorkerSession) agentCount(ctx context.Context) int {
	if s.Page == nil {
		return 0
	}
	v, _ := s.Page.JS(ctx, agentCountJS, false, 5*time.Second)
	return jsInt(v)
}

type chatImageItem struct {
	Src    string `json:"src"`
	Alt    string `json:"alt"`
	W      int    `json:"w"`
	H      int    `json:"h"`
	AttTID string `json:"att_tid"`
}

func (s *WorkerSession) collectChatImagesState(ctx context.Context, baseBubbleCount int, exclude map[string]struct{}) ([]chatImageItem, bool) {
	if s.Page == nil {
		return nil, false
	}
	v, err := s.Page.JS(ctx, fmt.Sprintf(chatImagesJSFmt, baseBubbleCount), false, 10*time.Second)
	if err != nil {
		return nil, false
	}
	raw, _ := v.(string)
	if raw == "" {
		return nil, false
	}
	var parsed struct {
		Items   []chatImageItem `json:"items"`
		Pending bool            `json:"pending"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, false
	}
	seen := make(map[string]struct{}, len(parsed.Items))
	out := make([]chatImageItem, 0, len(parsed.Items))
	for _, it := range parsed.Items {
		src := strings.TrimSpace(it.Src)
		if src == "" {
			continue
		}
		if _, skip := exclude[src]; skip {
			continue
		}
		if tid := strings.TrimSpace(it.AttTID); tid != "" {
			if _, skip := exclude["tid:"+tid]; skip {
				continue
			}
		}
		if _, dup := seen[src]; dup {
			continue
		}
		seen[src] = struct{}{}
		it.Src = src
		out = append(out, it)
	}
	return out, parsed.Pending
}

func (s *WorkerSession) mediaURL(name string) string {
	base := strings.TrimRight(strings.TrimSpace(s.engine.cfg.PublicBase), "/")
	if base != "" {
		return base + "/v1/media/" + name
	}
	return "/v1/media/" + name
}

func (s *WorkerSession) saveChatImageBytes(data []byte, mimeType, src string) string {
	if len(data) < 256 {
		return ""
	}
	mediaDir := s.engine.cfg.MediaDir()
	if mediaDir == "" {
		return ""
	}
	cleanMIME := strings.ToLower(strings.TrimSpace(strings.SplitN(mimeType, ";", 2)[0]))
	if alias, ok := mimeAliases[cleanMIME]; ok {
		cleanMIME = alias
	}
	if cleanMIME == "" || genericMIMEs[cleanMIME] || !strings.HasPrefix(cleanMIME, "image/") {
		cleanMIME = SniffMIME(data)
	}
	if !strings.HasPrefix(cleanMIME, "image/") || cleanMIME == "image/svg+xml" {
		return ""
	}
	ext := PickExt(cleanMIME, src, "image")
	_ = os.MkdirAll(mediaDir, 0o755)
	name := newHexID(32) + ext
	dst := filepath.Join(mediaDir, name)
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		return ""
	}
	return s.mediaURL(name)
}

func isDirectPublicImage(ctx context.Context, rawURL string) bool {
	lo := strings.ToLower(rawURL)
	if !strings.HasPrefix(lo, "http://") && !strings.HasPrefix(lo, "https://") {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, d := range []string{"muse.ai", "meta.ai", "fbcdn.net"} {
		if host == d || strings.HasSuffix(host, "."+d) {
			return false
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Range", "bytes=0-1023")
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 206 {
		return false
	}
	ctype := strings.ToLower(strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]))
	if strings.HasPrefix(ctype, "image/") && ctype != "image/svg+xml" {
		return true
	}
	sample, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	sniffed := SniffMIME(sample)
	return strings.HasPrefix(sniffed, "image/") && sniffed != "image/svg+xml"
}

func (s *WorkerSession) materializeChatImage(ctx context.Context, item chatImageItem) string {
	src := strings.TrimSpace(item.Src)
	if src == "" {
		return ""
	}
	if strings.HasPrefix(src, "data:") {
		idx := strings.IndexByte(src, ',')
		if idx < 0 {
			return ""
		}
		head := src[5:idx]
		payload := src[idx+1:]
		m := strings.SplitN(head, ";", 2)[0]
		var data []byte
		var err error
		if strings.Contains(strings.ToLower(head), ";base64") {
			cleaned := strings.Map(func(r rune) rune {
				if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
					return -1
				}
				return r
			}, payload)
			data, err = base64.StdEncoding.DecodeString(cleaned)
		} else {
			unesc, uerr := url.PathUnescape(payload)
			err = uerr
			data = []byte(unesc)
		}
		if err != nil {
			return ""
		}
		return s.saveChatImageBytes(data, m, src)
	}

	lo := strings.ToLower(src)
	if (strings.HasPrefix(lo, "http://") || strings.HasPrefix(lo, "https://")) && isDirectPublicImage(ctx, src) {
		return src
	}

	targetSrc := src
	openedViewer := false
	defer func() {
		if openedViewer {
			s.CloseViewer(ctx)
		}
	}()
	if item.AttTID != "" && maxInt(item.W, item.H) < 1000 {
		if full := s.FullImageSrc(ctx, Attachment{Src: src, W: item.W, H: item.H}, 10*time.Second); full != nil && full.Src != "" {
			targetSrc = full.Src
			openedViewer = true
		}
	}
	if data, m, u, err := s.ExtractBytes(ctx, targetSrc, "image", 2); err == nil {
		if saved := s.saveChatImageBytes(data, m, firstNonEmpty(u, targetSrc)); saved != "" {
			return saved
		}
	} else if targetSrc != src {
		if data, m, u, err2 := s.ExtractBytes(ctx, src, "image", 1); err2 == nil {
			if saved := s.saveChatImageBytes(data, m, firstNonEmpty(u, src)); saved != "" {
				return saved
			}
		}
	}

	if strings.HasPrefix(lo, "http://") || strings.HasPrefix(lo, "https://") {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
		if err == nil {
			req.Header.Set("User-Agent", "Mozilla/5.0")
			req.Header.Set("Referer", "https://muse.ai/")
			client := &http.Client{Timeout: 12 * time.Second}
			if resp, err := client.Do(req); err == nil {
				data, _ := io.ReadAll(io.LimitReader(resp.Body, 20*1024*1024))
				ctype := resp.Header.Get("Content-Type")
				_ = resp.Body.Close()
				if saved := s.saveChatImageBytes(data, ctype, src); saved != "" {
					return saved
				}
			}
		}
	}
	return ""
}

func (s *WorkerSession) emitChatImages(ctx context.Context, baseBubbleCount int, baseImgSrcs map[string]struct{}, emittedText string, onChunk func(string) error) error {
	items, pending := s.collectChatImagesState(ctx, baseBubbleCount, baseImgSrcs)
	if len(items) == 0 && s.Page != nil {
		waitDur := 1200 * time.Millisecond
		if pending {
			waitDur = 6 * time.Second
		}
		waitUntil := time.Now().Add(waitDur)
		for time.Now().Before(waitUntil) {
			if ctx.Err() != nil {
				return nil
			}
			sleepCtx(ctx, 300*time.Millisecond)
			items, pending = s.collectChatImagesState(ctx, baseBubbleCount, baseImgSrcs)
			if len(items) > 0 && !pending {
				break
			}
			if pending {
				ext := time.Now().Add(4 * time.Second)
				cand := waitUntil.Add(500 * time.Millisecond)
				if ext.Before(cand) {
					cand = ext
				}
				if cand.After(waitUntil) {
					waitUntil = cand
				}
			}
		}
	} else if pending && s.Page != nil {
		waitUntil := time.Now().Add(5 * time.Second)
		for pending && time.Now().Before(waitUntil) {
			if ctx.Err() != nil {
				return nil
			}
			sleepCtx(ctx, 300*time.Millisecond)
			items, pending = s.collectChatImagesState(ctx, baseBubbleCount, baseImgSrcs)
		}
	}
	if len(items) == 0 {
		return nil
	}
	limit := len(items)
	if limit > 8 {
		limit = 8
	}
	emittedURLs := make(map[string]struct{})
	hasOutput := strings.TrimSpace(emittedText) != ""
	for _, it := range items[:limit] {
		src := strings.TrimSpace(it.Src)
		if src == "" || strings.Contains(emittedText, src) {
			continue
		}
		finalURL := s.materializeChatImage(ctx, it)
		if finalURL == "" || strings.Contains(emittedText, finalURL) {
			continue
		}
		if _, dup := emittedURLs[finalURL]; dup {
			continue
		}
		emittedURLs[finalURL] = struct{}{}
		alt := strings.TrimSpace(strings.NewReplacer("[", " ", "]", " ").Replace(it.Alt))
		if alt == "" {
			alt = "image"
		}
		prefix := ""
		if hasOutput {
			prefix = "\n\n"
		}
		hasOutput = true
		if err := onChunk(fmt.Sprintf("%s![%s](%s)", prefix, alt, finalURL)); err != nil {
			return err
		}
	}
	return nil
}

// ChatStream sends a message and invokes onChunk for every incremental text delta (and materialized chat images).
func (s *WorkerSession) ChatStream(ctx context.Context, opts ChatStreamOptions, onChunk func(string) error) error {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = time.Duration(s.engine.cfg.ChatTimeout) * time.Second
	}
	if _, err := s.EnsurePage(ctx, opts.Cookies, opts.Expires, opts.AccountID); err != nil {
		return err
	}
	s.ResetThread(ctx, true, opts.ThreadID)

	var upload *UploadedRefs
	if len(opts.ReferenceImages) > 0 {
		var err error
		upload, err = s.AttachImages(ctx, opts.ReferenceImages)
		if err != nil {
			return err
		}
	}
	defer func() {
		tidCtx, tidCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer tidCancel()
		tid := s.CurrentThreadID(tidCtx)
		if opts.ThreadSink != nil && tid != "" {
			opts.ThreadSink(tid)
		}
		desiredTitle := strings.TrimSpace(opts.ThreadTitle)
		if desiredTitle != "" && tid != "" && ctx.Err() == nil {
			if _, err := s.RenameThreadOnCurrentPage(ctx, tid, desiredTitle, 15*time.Second); err != nil {
				log.Printf("对话结束后自动重命名会话 %s 失败: %v", tid, err)
			}
		}
		if upload != nil {
			upload.Cleanup()
		}
	}()

	return s.chatStreamTurn(ctx, opts.Prompt, timeout, opts.ApprovalSink, onChunk)
}

func normalizeBubbleText(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

func isSameOrReflowedBubble(base, cur string) bool {
	nb := normalizeBubbleText(base)
	nc := normalizeBubbleText(cur)
	if nb == "" || nc == "" {
		return false
	}
	if nb == nc {
		return true
	}
	if len(nb) >= 24 && len(nc) >= 24 {
		pLen := 40
		if len(nb) < pLen {
			pLen = len(nb)
		}
		if len(nc) < pLen {
			pLen = len(nc)
		}
		if strings.HasPrefix(nc, nb[:pLen]) || strings.HasPrefix(nb, nc[:pLen]) {
			return true
		}
	}
	return false
}

func (s *WorkerSession) chatStreamTurn(ctx context.Context, prompt string, timeout time.Duration, approvalSink func([]map[string]any), onChunk func(string) error) error {
	baseAgent, baseTotal, baseText, _, _ := s.pollChatFull(ctx)
	baseImgs, _ := s.collectChatImagesState(ctx, -1, nil)
	baseImgSrcs := make(map[string]struct{}, len(baseImgs)*2)
	for _, it := range baseImgs {
		if it.Src != "" {
			baseImgSrcs[it.Src] = struct{}{}
		}
		if tid := strings.TrimSpace(it.AttTID); tid != "" {
			baseImgSrcs["tid:"+tid] = struct{}{}
		}
	}
	baseApprovalIDs := make(map[string]struct{})
	if approvalSink != nil {
		if list, err := s.ListPendingApprovalsOnCurrentPage(ctx, 5*time.Second); err == nil {
			for _, a := range list {
				if id := strVal(a["approval_id"]); id != "" {
					baseApprovalIDs[id] = struct{}{}
				}
			}
		}
	}

	if _, err := s.Send(ctx, prompt); err != nil {
		return err
	}

	tSent := time.Now()
	tSentMs := tSent.UnixMilli()
	deadline := tSent.Add(timeout)
	firstTokenDeadline := tSent.Add(40 * time.Second)
	if deadline.Before(firstTokenDeadline) {
		firstTokenDeadline = deadline
	}
	sent, last, rawLast := "", "", ""
	lastCnt := baseAgent
	stable := 0
	gotFirst := false
	hasAnyEmitted := false
	pendingNewBubble := false
	lastApprovalPoll := tSent
	lastSeenCnt, lastSeenTotal := baseAgent, baseTotal
	lastSeenCur := ""
	lastSeenStop := false

	flushTail := func() error {
		if rawLast == "" || rawLast == sent {
			return nil
		}
		var delta string
		if pendingNewBubble {
			delta = "\n\n" + rawLast
			sent = rawLast
			pendingNewBubble = false
		} else {
			delta, sent = ComputeStreamDelta(sent, rawLast, false)
		}
		if delta != "" {
			hasAnyEmitted = true
			return onChunk(delta)
		}
		return nil
	}

	checkNewApprovals := func() []map[string]any {
		if approvalSink == nil {
			return nil
		}
		pending, err := s.ListPendingApprovalsOnCurrentPage(ctx, 5*time.Second)
		if err != nil || len(pending) == 0 {
			return nil
		}
		curTID := s.CurrentThreadID(ctx)
		triggered := false
		for _, item := range pending {
			aid := strVal(item["approval_id"])
			if aid != "" {
				if _, existed := baseApprovalIDs[aid]; !existed {
					triggered = true
					break
				}
			}
			if curTID != "" && strVal(item["thread_id"]) == curTID {
				triggered = true
				break
			}
			if reqMs, ok := anyToInt64(item["requested_at_ms"]); ok && reqMs >= tSentMs-5000 {
				triggered = true
				break
			}
		}
		if triggered {
			return pending
		}
		return nil
	}

	// Phase 1: wait for first token (60ms polling)
	for time.Now().Before(firstTokenDeadline) {
		if ctx.Err() != nil {
			return nil
		}
		sleepCtx(ctx, 60*time.Millisecond)
		cnt, total, cur, hasStop, afterUser := s.pollChatFull(ctx)
		lastSeenCnt, lastSeenTotal, lastSeenCur, lastSeenStop = cnt, total, cur, hasStop
		if hasStop {
			ext := time.Now().Add(15 * time.Second)
			if ext.After(firstTokenDeadline) {
				firstTokenDeadline = ext
				if deadline.Before(firstTokenDeadline) {
					firstTokenDeadline = deadline
				}
			}
		}
		elapsed := time.Since(tSent)
		isOldBubble := cur == "" || !afterUser
		if !isOldBubble && ((baseAgent > 0 && cnt <= baseAgent) || (baseTotal > 0 && total <= baseTotal)) {
			if isSameOrReflowedBubble(baseText, cur) {
				isOldBubble = true
			} else if hasStop && elapsed >= 1500*time.Millisecond {
				// Virtualized/reused DOM bubble while Muse is actively generating a new reply.
				isOldBubble = false
			} else if !hasStop && elapsed >= 5*time.Second {
				// Virtualized/reused DOM bubble after a fast reply completed.
				isOldBubble = false
			} else {
				isOldBubble = true
			}
		}
		if isOldBubble {
			now := time.Now()
			if approvalSink != nil && now.Sub(tSent) >= 2*time.Second && now.Sub(lastApprovalPoll) >= 2500*time.Millisecond {
				lastApprovalPoll = now
				if pending := checkNewApprovals(); len(pending) > 0 {
					approvalSink(pending)
					return nil
				}
			}
			if !hasStop && now.Sub(tSent) > 2*time.Second {
				if imgs, _ := s.collectChatImagesState(ctx, baseAgent, baseImgSrcs); len(imgs) > 0 {
					gotFirst = true
					break
				}
			}
			if now.Sub(tSent) > 14*time.Second {
				tv, _ := s.Page.JS(ctx, "document.body.innerText.slice(-500)", false, 5*time.Second)
				tail, _ := tv.(string)
				if strings.Contains(tail, "Still sending") || strings.Contains(tail, "Connecting...") {
					return &MuseGenerationError{Msg: "云端 VM 连接超时 (Still sending)"}
				}
			}
			continue
		}

		candidate := cur
		if hasStop {
			candidate = trimTrailingStreamDelimiters(cur)
		}
		rawLast = cur
		if candidate == "" {
			last = cur
			lastCnt = cnt
			gotFirst = true
			break
		}
		var delta string
		delta, sent = ComputeStreamDelta(sent, candidate, false)
		if delta != "" {
			hasAnyEmitted = true
			if err := onChunk(delta); err != nil {
				return err
			}
			last = cur
			lastCnt = cnt
			gotFirst = true
			break
		}
	}

	if !gotFirst {
		if pending := checkNewApprovals(); len(pending) > 0 {
			approvalSink(pending)
			return nil
		}
		if imgs, _ := s.collectChatImagesState(ctx, baseAgent, baseImgSrcs); len(imgs) > 0 {
			return s.emitChatImages(ctx, baseAgent, baseImgSrcs, sent, onChunk)
		}
		log.Printf("[chat] first-token timeout base=%d/%d last=%d/%d baseLen=%d curLen=%d hasStop=%v", baseAgent, baseTotal, lastSeenCnt, lastSeenTotal, len(baseText), len(lastSeenCur), lastSeenStop)
		return &MuseGenerationError{Msg: "等待助手首字响应超时"}
	}

	// Phase 2: stream incremental deltas
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return nil
		}
		sleepCtx(ctx, 60*time.Millisecond)
		cnt, cur, hasStop := s.pollChat(ctx)
		if cur == "" {
			if !hasStop {
				if err := flushTail(); err != nil {
					return err
				}
				stable++
				if stable >= 10 {
					return s.emitChatImages(ctx, baseAgent, baseImgSrcs, sent, onChunk)
				}
			}
			continue
		}

		if cur != last || cnt > lastCnt {
			newBubble := cnt > lastCnt
			if newBubble {
				if err := flushTail(); err != nil {
					return err
				}
				if hasAnyEmitted {
					pendingNewBubble = true
				}
				sent = ""
			}
			rawLast = cur
			candidate := cur
			if hasStop {
				candidate = trimTrailingStreamDelimiters(cur)
			}
			if candidate != "" {
				var delta string
				if pendingNewBubble {
					delta = "\n\n" + candidate
					sent = candidate
					pendingNewBubble = false
				} else {
					delta, sent = ComputeStreamDelta(sent, candidate, false)
				}
				if delta != "" {
					hasAnyEmitted = true
					if err := onChunk(delta); err != nil {
						return err
					}
				}
			}
			last = cur
			lastCnt = cnt
			stable = 0
		} else {
			if !hasStop {
				if err := flushTail(); err != nil {
					return err
				}
			}
			stable++
			if !hasStop && stable >= 10 {
				if pending := checkNewApprovals(); len(pending) > 0 {
					approvalSink(pending)
				}
				return s.emitChatImages(ctx, baseAgent, baseImgSrcs, sent, onChunk)
			}
			if hasStop && approvalSink != nil && stable >= 65 {
				now := time.Now()
				if now.Sub(lastApprovalPoll) >= 2500*time.Millisecond {
					lastApprovalPoll = now
					if pending := checkNewApprovals(); len(pending) > 0 {
						if err := flushTail(); err != nil {
							return err
						}
						approvalSink(pending)
						return s.emitChatImages(ctx, baseAgent, baseImgSrcs, sent, onChunk)
					}
				}
			}
			if hasStop && stable >= 1500 {
				if err := flushTail(); err != nil {
					return err
				}
				return s.emitChatImages(ctx, baseAgent, baseImgSrcs, sent, onChunk)
			}
		}
	}
	return &MuseGenerationError{Msg: "等待助手回复超时"}
}

// Chat sends a message and returns the full response text.
func (s *WorkerSession) Chat(ctx context.Context, opts ChatStreamOptions) (string, error) {
	var b strings.Builder
	err := s.ChatStream(ctx, opts, func(chunk string) error {
		b.WriteString(chunk)
		return nil
	})
	return b.String(), err
}

func anyToInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case float64:
		return int64(x), true
	default:
		return 0, false
	}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func newHexID(n int) string {
	b := make([]byte, (n+1)/2)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)[:n]
}
