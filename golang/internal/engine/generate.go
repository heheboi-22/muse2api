package engine

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Attachment represents a media element detected in the chat page.
type Attachment struct {
	TID          string `json:"tid"`
	HasVideo     bool   `json:"hasVideo"`
	HasImg       bool   `json:"hasImg"`
	Src          string `json:"src"`
	VSrc         string `json:"vSrc"`
	ISrc         string `json:"iSrc"`
	W            int    `json:"w"`
	H            int    `json:"h"`
	VideoWrapper bool   `json:"videoWrapper"`
	VideoReady   string `json:"videoReady"`
	Label        string `json:"label"`
	Viewer       bool   `json:"viewer,omitempty"`
}

// GenerateOptions configures an image or video generation run.
type GenerateOptions struct {
	Cookies         map[string]string
	Expires         map[string]int64
	Prompt          string
	Expect          string // "image" or "video"
	Timeout         time.Duration
	AccountID       string
	OnProgress      func(int)
	ReferenceImages []string
}

// GenerateResult is the materialized output file and metadata.
type GenerateResult struct {
	Path       string `json:"path"`
	Filename   string `json:"filename"`
	Size       int64  `json:"size"`
	Ext        string `json:"ext"`
	MIME       string `json:"mime"`
	Kind       string `json:"kind"`
	Via        string `json:"via"`
	Attachment string `json:"attachment"`
	W          int    `json:"w"`
	H          int    `json:"h"`
}

var (
	quotaExhaustedRe = regexp.MustCompile(`(?i)额度不足|积分不足|out of credits|达到上限|token limit`)
	stillSendingRe   = regexp.MustCompile(`(?i)Still sending|Delivery not confirmed|正在发送|未确认送达`)
	wsCollapseRe     = regexp.MustCompile(`\s+`)

	mediaStatusNegRe = regexp.MustCompile(
		`(?i)(?:未|没(?:有)?|无法|不能|未能)[^。！？!?\n]{0,16}(?:生成|制作|提供|完成)|` +
			`(?:生成|制作|渲染|处理)[^。！？!?\n]{0,12}(?:失败|未成功)|` +
			`\b(?:not|never|hasn['’]t|wasn['’]t|isn['’]t)\s+(?:(?:be|been|successfully)\s+){0,3}(?:generated|created|completed|ready)|` +
			`\b(?:no|without)\s+(?:video|clip|image|picture|animation)\b[^.\n]{0,60}\b(?:generated|created|ready)|` +
			`\b(?:failed|cannot|can['’]t|could not|couldn['’]t|unable to)\b[^.\n]{0,60}\b(?:generat(?:e|ed|ing)|creat(?:e|ed|ing)|render|provide|video|image)\b|` +
			`\b(?:video|image|render|upload)\b[^.\n]{0,32}\bfailed\b`,
	)
	mediaStatusPosRe = regexp.MustCompile(
		`(?i)\.(?:webp|png|jpe?g|mp4|webm)|imagine_media|deliverable|` +
			`generated\s+.*image|verified\s+generated|artifact|` +
			`(?:^|[。.!！\n])\s*我?已经?按照?[^，,。.!！？?；;\n]{1,48}(?:作为|用作)(?:第一帧|首帧)(?:参考图)?生成了?(?:视频)?\s*(?:[，,。.!！；;]|$)|` +
			`^(?:已(?:经)?(?:成功)?生成|生成好了|生成完毕|已完成|做好了)(?:[，。！\s]|$)|` +
			`(?:视频|影片|短片|图片|图像)[^。！？!?\n]{0,40}(?:已(?:经)?(?:成功)?生成|生成(?:成功|好了|完毕|完成)|已(?:经)?完成|做好了)|` +
			`(?:已(?:经)?(?:成功)?生成|生成好了|生成完毕|已完成|做好了)[^。！？!?\n]{0,32}(?:视频|影片|短片|图片|图像)|` +
			`\b(?:video|clip|image|picture|animation)\b[^.\n]{0,60}\b(?:generated|created|rendered|completed|ready)\b|` +
			`\b(?:generated|created|rendered|completed)\b[^.\n]{0,32}\b(?:video|clip|image|picture|animation)\b`,
	)

	serviceBusyRe = regexp.MustCompile(
		`(?i)(?:\b50[234]\b|过载|超载|繁忙|拥挤|` +
			`(?:服务|接口|后端|那边)[^。！？!?\n]{0,12}(?:暂时)?(?:不可用|无法使用|出错|返回(?:了)?(?:错误|不可用))|` +
			`暂时不可用|暂不可用|` +
			`\boverload(?:ed)?\b|\btemporarily unavailable\b|\bservice unavailable\b|` +
			`\b(?:service|server|backend)\b[^.\n]{0,40}\b(?:unavailable|down|busy|error)\b)`,
	)
	serviceBusyExcludeRe = regexp.MustCompile(
		`(?i)国家|地区|country|region|违规|政策|policy|安全|safety|不允许|not allowed|额度|积分|credits?\b|quota|上限|limit reached`,
	)

	videoRefusalRes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)^(?:没生成成|视频没生成成功|视频未生成成功|视频生成失败)[^\n]{0,240}(?:国家|地区|country|region)[^\n]{0,160}(?:不支持|不可用|无法|not available|unavailable|not supported)`),
		regexp.MustCompile(`(?i)^(?:could not|couldn't|cannot|can't|unable to)[^\n]{0,120}video[^\n]{0,160}(?:country|region|not available|unavailable|not supported)`),
	}
	imageRefusalRes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)^(?:图片没生成成功|图片未生成成功|图片生成失败|无法生成图片)`),
		regexp.MustCompile(`(?i)^(?:could not|couldn't|cannot|can't|unable to)[^\n]{0,120}image`),
	}
)

func CleanModelText(text string, limit int) string {
	if limit <= 0 {
		limit = 240
	}
	clean := strings.TrimSpace(wsCollapseRe.ReplaceAllString(text, " "))
	runes := []rune(clean)
	if len(runes) > limit {
		return string(runes[:limit])
	}
	return clean
}

func MediaStatusPending(text string) bool {
	if mediaStatusNegRe.MatchString(text) {
		return false
	}
	return mediaStatusPosRe.MatchString(text)
}

func MediaServiceBusy(text string) bool {
	clean := CleanModelText(text, 2000)
	if clean == "" || serviceBusyExcludeRe.MatchString(clean) {
		return false
	}
	return serviceBusyRe.MatchString(clean)
}

func MediaRefusalText(text, expect string) string {
	if text == "" {
		return ""
	}
	patterns := imageRefusalRes
	if expect == "video" {
		patterns = videoRefusalRes
	}
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		clean := CleanModelText(lines[i], 240)
		if clean == "" {
			continue
		}
		for _, re := range patterns {
			if re.MatchString(clean) {
				return clean
			}
		}
	}
	return ""
}

func PickExt(mimeType, rawURL, expect string) string {
	m := strings.ToLower(mimeType)
	for _, kv := range [][2]string{
		{"mp4", ".mp4"}, {"webm", ".webm"}, {"png", ".png"},
		{"jpeg", ".jpg"}, {"jpg", ".jpg"}, {"webp", ".webp"}, {"gif", ".gif"},
	} {
		if strings.Contains(m, kv[0]) {
			return kv[1]
		}
	}
	u := strings.ToLower(rawURL)
	for _, e := range []string{".mp4", ".webm", ".png", ".jpg", ".webp"} {
		if strings.Contains(u, e) {
			return e
		}
	}
	if expect == "video" {
		return ".mp4"
	}
	return ".png"
}

func isVideoExt(s string) bool {
	lo := strings.ToLower(s)
	return strings.HasSuffix(lo, ".mp4") || strings.HasSuffix(lo, ".webm") || strings.HasSuffix(lo, ".mov")
}

func (s *WorkerSession) Attachments(ctx context.Context) []Attachment {
	if s.Page == nil {
		return nil
	}
	v, err := s.Page.JS(ctx, attJS, false, 10*time.Second)
	if err != nil {
		return nil
	}
	raw, _ := v.(string)
	if raw == "" {
		return nil
	}
	var list []Attachment
	if json.Unmarshal([]byte(raw), &list) != nil {
		return nil
	}
	return list
}

func (s *WorkerSession) scrollBottom(ctx context.Context) {
	if s.Page == nil {
		return
	}
	_, _ = s.Page.JS(ctx, scrollBottomJS, false, 5*time.Second)
}

func (s *WorkerSession) composerUnsent(ctx context.Context) string {
	if s.Page == nil {
		return ""
	}
	nv, err1 := s.Page.JS(ctx, attachedCountJS, false, 5*time.Second)
	tv, err2 := s.Page.JS(ctx, `(document.querySelector('textarea')||{value:''}).value.length`, false, 5*time.Second)
	if err1 != nil || err2 != nil {
		return ""
	}
	n := jsInt(nv)
	t := jsInt(tv)
	var parts []string
	if n > 0 {
		parts = append(parts, fmt.Sprintf("%d 个附件", n))
	}
	if t > 0 {
		parts = append(parts, fmt.Sprintf("%d 字提示词", t))
	}
	return strings.Join(parts, "、")
}

type viewerMedia struct {
	Src  string  `json:"src"`
	W    int     `json:"w"`
	H    int     `json:"h"`
	Area int     `json:"area"`
	Dur  float64 `json:"dur,omitempty"`
}

func (s *WorkerSession) OpenVideoViewer(ctx context.Context, posterSrc string, timeout time.Duration) *viewerMedia {
	if s.Page == nil {
		return nil
	}
	if timeout <= 0 {
		timeout = 25 * time.Second
	}
	stale := []string{}
	if v, err := s.Page.JS(ctx, dialogVideoSrcsJS, false, 5*time.Second); err == nil {
		if raw, ok := v.(string); ok && raw != "" {
			_ = json.Unmarshal([]byte(raw), &stale)
		}
	}
	if stale == nil {
		stale = []string{}
	}
	srcJSON, _ := json.Marshal(posterSrc)
	ov, err := s.Page.JS(ctx, fmt.Sprintf(openVideoViewerJSFmt, string(srcJSON)), false, 10*time.Second)
	opened, _ := ov.(string)
	if err != nil || opened != "clicked" {
		log.Printf("视频附件只有封面，没能打开查看器（%s）", opened)
		return nil
	}
	staleJSON, _ := json.Marshal(stale)
	var best *viewerMedia
	stable := 0
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			break
		}
		sleepCtx(ctx, 500*time.Millisecond)
		rv, err := s.Page.JS(ctx, fmt.Sprintf(viewerVideoJSFmt, string(staleJSON)), false, 8*time.Second)
		if err != nil {
			continue
		}
		raw, _ := rv.(string)
		if raw == "" || raw == "null" {
			continue
		}
		var cur viewerMedia
		if json.Unmarshal([]byte(raw), &cur) != nil || cur.Src == "" {
			continue
		}
		if best != nil && cur.Src == best.Src {
			stable++
		} else {
			cp := cur
			best = &cp
			stable = 0
		}
		if stable >= 2 {
			break
		}
	}
	if best == nil {
		s.CloseViewer(ctx)
		log.Printf("查看器里没有出现可播放的视频，继续等待")
		return nil
	}
	return best
}

func (s *WorkerSession) FullImageSrc(ctx context.Context, att Attachment, timeout time.Duration) *viewerMedia {
	if s.Page == nil {
		return nil
	}
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	if att.Src == "" || att.W == 0 || maxInt(att.W, att.H) >= 1000 {
		return nil
	}
	srcJSON, _ := json.Marshal(att.Src)
	ov, err := s.Page.JS(ctx, fmt.Sprintf(openViewerJSFmt, string(srcJSON)), false, 10*time.Second)
	opened, _ := ov.(string)
	if err != nil || opened != "clicked" {
		log.Printf("图片只有 %dx%d 缩略图，没能打开查看器取原图（%s），先返回缩略图", att.W, att.H, opened)
		return nil
	}
	var best *viewerMedia
	stable := 0
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			break
		}
		sleepCtx(ctx, 500*time.Millisecond)
		rv, err := s.Page.JS(ctx, fmt.Sprintf(viewerImgJSFmt, string(srcJSON), att.W), false, 8*time.Second)
		if err != nil {
			continue
		}
		raw, _ := rv.(string)
		if raw == "" || raw == "null" {
			continue
		}
		var cur viewerMedia
		if json.Unmarshal([]byte(raw), &cur) != nil || cur.Src == "" {
			continue
		}
		if best != nil && cur.Src == best.Src {
			stable++
		} else {
			cp := cur
			best = &cp
			stable = 0
		}
		if stable >= 2 {
			break
		}
	}
	if best == nil {
		log.Printf("查看器里没有出现比 %dx%d 更大的图片，先返回缩略图", att.W, att.H)
	}
	return best
}

func (s *WorkerSession) CloseViewer(ctx context.Context) {
	if s.Page == nil {
		return
	}
	sv, _ := s.Page.JS(ctx, closeViewerBtnJS, false, 5*time.Second)
	if state, _ := sv.(string); state == "none" {
		return
	}
	for _, attempt := range []string{"button", "key"} {
		if attempt == "key" {
			for _, typ := range []string{"keyDown", "keyUp"} {
				_, _ = s.Page.Send(ctx, "Input.dispatchKeyEvent", map[string]any{
					"type":                  typ,
					"key":                   "Escape",
					"code":                  "Escape",
					"windowsVirtualKeyCode": 27,
					"nativeVirtualKeyCode":  27,
				}, 5*time.Second)
			}
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			dv, err := s.Page.JS(ctx, dialogOpenJS, false, 3*time.Second)
			if err != nil {
				return
			}
			if open, _ := dv.(bool); !open {
				return
			}
			sleepCtx(ctx, 200*time.Millisecond)
		}
	}
	_, _ = s.Page.JS(ctx, closeViewerJS, false, 5*time.Second)
}

func (s *WorkerSession) ClickBuiltinOption(ctx context.Context) string {
	if s.Page == nil {
		return ""
	}
	beforeV, _ := s.Page.JS(ctx, activityJS, false, 5*time.Second)
	before, _ := beforeV.(string)
	rawV, err := s.Page.JS(ctx, builtinOptionJS, false, 8*time.Second)
	if err != nil {
		return ""
	}
	raw, _ := rawV.(string)
	if raw == "" || raw == "disabled" {
		return ""
	}
	var info struct {
		T string   `json:"t"`
		X *float64 `json:"x"`
		Y *float64 `json:"y"`
	}
	if json.Unmarshal([]byte(raw), &info) != nil {
		return ""
	}
	label := strings.TrimSpace(info.T)
	sleepCtx(ctx, 1500*time.Millisecond)
	afterV, _ := s.Page.JS(ctx, activityJS, false, 5*time.Second)
	after, _ := afterV.(string)
	if after == before && info.X != nil && info.Y != nil {
		s.clickPoint(ctx, *info.X, *info.Y)
		sleepCtx(ctx, 1*time.Second)
	}
	if label == "" {
		return "内置通道"
	}
	return label
}

func (s *WorkerSession) ExtractBytes(ctx context.Context, src, expect string, retries int) ([]byte, string, string, error) {
	if retries <= 0 {
		retries = 4
	}
	srcJSON, _ := json.Marshal(src)
	expJSON, _ := json.Marshal(expect)
	expr := fmt.Sprintf(extractJSFmt, string(srcJSON), string(expJSON))
	lastErr := "未知"
	for i := 0; i < retries; i++ {
		if ctx.Err() != nil {
			return nil, "", "", &MuseGenerationError{Msg: "任务已取消"}
		}
		raw, err := s.Page.JS(ctx, expr, true, 600*time.Second)
		if err != nil {
			if ctx.Err() != nil {
				return nil, "", "", &MuseGenerationError{Msg: "任务已取消"}
			}
			lastErr = err.Error()
			sleepCtx(ctx, 2*time.Second)
			continue
		}
		var info struct {
			OK   bool   `json:"ok"`
			MIME string `json:"mime"`
			URL  string `json:"url"`
			B64  string `json:"b64"`
			Err  string `json:"err"`
		}
		if str, ok := raw.(string); ok {
			if jerr := json.Unmarshal([]byte(str), &info); jerr != nil {
				lastErr = fmt.Sprintf("解析失败 %s", str[:minInt(len(str), 150)])
				sleepCtx(ctx, 2*time.Second)
				continue
			}
		} else {
			lastErr = fmt.Sprintf("解析失败: unexpected type %T", raw)
			sleepCtx(ctx, 2*time.Second)
			continue
		}
		if info.OK {
			data, derr := base64.StdEncoding.DecodeString(info.B64)
			if derr != nil {
				lastErr = derr.Error()
				sleepCtx(ctx, 2*time.Second)
				continue
			}
			return data, info.MIME, info.URL, nil
		}
		if info.Err != "" {
			lastErr = info.Err
		}
		sleepCtx(ctx, 2*time.Second)
	}
	return nil, "", "", &MuseGenerationError{Msg: fmt.Sprintf("未能取回生成结果: %s", lastErr)}
}

func (s *WorkerSession) downloadFallback(ctx context.Context, src string, timeout time.Duration) string {
	dir := s.ActiveDownloadDir()
	if dir == "" || s.Page == nil {
		return ""
	}
	if timeout <= 0 {
		timeout = 180 * time.Second
	}
	before := listDirSet(dir)
	srcJSON, _ := json.Marshal(src)
	cv, _ := s.Page.JS(ctx, fmt.Sprintf(downloadFallbackJSFmt, string(srcJSON)), false, 10*time.Second)
	if clicked, _ := cv.(string); clicked == "none" || clicked == "" {
		return ""
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ""
		}
		sleepCtx(ctx, 1500*time.Millisecond)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		var newestPath string
		var newestMod time.Time
		for _, e := range entries {
			name := e.Name()
			if _, existed := before[name]; existed || strings.HasSuffix(name, ".crdownload") {
				continue
			}
			info, ierr := e.Info()
			if ierr != nil || info.IsDir() || info.Size() == 0 {
				continue
			}
			if newestPath == "" || info.ModTime().After(newestMod) {
				newestPath = filepath.Join(dir, name)
				newestMod = info.ModTime()
			}
		}
		if newestPath != "" {
			return newestPath
		}
	}
	return ""
}

func listDirSet(dir string) map[string]struct{} {
	out := make(map[string]struct{})
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	for _, e := range entries {
		out[e.Name()] = struct{}{}
	}
	return out
}

func (s *WorkerSession) debugDump(ctx context.Context, tag string) {
	if s.Page == nil {
		return
	}
	expr := `JSON.stringify({atts:[...document.querySelectorAll('` + attSel + `')].map(function(a){var m=a.querySelector('img,video');return {tid:a.getAttribute('data-testid'),src:m?(m.currentSrc||m.src||'').slice(0,60):''};}),buttons:[...document.querySelectorAll('button,[role=button]')].filter(b=>b.offsetParent!==null).map(b=>b.getAttribute('aria-label')||b.innerText.trim().slice(0,20)).filter(Boolean).slice(-40),agentHtml:(()=>{var bs=[...document.querySelectorAll('div[class*="hatch-chat-groupable-bubble"]')].filter(b=>/hatch-agent-bubble-bg/.test(b.className||''));return bs.length?(bs[bs.length-1].outerHTML||'').slice(0,6000):'';})(),dialogs:[...document.querySelectorAll('[role=dialog],[aria-modal=true]')].length,tail:document.body.innerText.slice(-500)})`
	if v, err := s.Page.JS(ctx, expr, false, 5*time.Second); err == nil {
		_ = os.WriteFile(filepath.Join(s.engine.cfg.DataDir(), fmt.Sprintf("debug-%s.json", tag)), []byte(fmt.Sprintf("%v", v)), 0o644)
	}
}

func (s *WorkerSession) waitAttachment(
	ctx context.Context,
	baselineSrc string,
	timeout time.Duration,
	expect string,
	onProgress func(int),
	baseAgentCnt int,
	baseAttCnt int,
	baselineSources map[string]struct{},
) (*Attachment, error) {
	if baselineSources == nil {
		baselineSources = make(map[string]struct{})
	}
	if baselineSrc != "" {
		baselineSources[baselineSrc] = struct{}{}
	}
	tStart := time.Now()
	deadline := tStart.Add(timeout)
	stableSrc, stableN := "", 0
	lastTxt, txtStable := "", 0
	refusalLast, refusalStable := "", 0
	seenStop := false
	prevState := ""
	lastActivity := tStart
	progressSent := 0
	resent := false
	var viewerRetryAt time.Time
	optionClicks := 0
	optionTxt, optionStable := "", 0
	var optionRetryAt time.Time

	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return nil, &MuseGenerationError{Msg: "客户端已断开连接，终止生成任务"}
		}
		sleepCtx(ctx, 600*time.Millisecond)
		s.scrollBottom(ctx)
		atts := s.Attachments(ctx)

		var matching []Attachment
		for _, a := range atts {
			tid := strings.ToLower(a.TID)
			var isMatch bool
			if expect == "video" {
				isMatch = a.HasVideo || a.VSrc != "" || isVideoExt(a.Src) || a.VideoWrapper
			} else {
				isMatch = strings.Contains(tid, "image") || (!a.HasVideo && !isVideoExt(a.Src))
			}
			if isMatch {
				matching = append(matching, a)
			}
		}

		if len(matching) > 0 {
			att := matching[len(matching)-1]
			var checkSrc string
			if expect == "video" {
				if att.VSrc != "" {
					checkSrc = att.VSrc
				} else if isVideoExt(att.Src) {
					checkSrc = att.Src
				}
			} else {
				checkSrc = att.Src
			}
			_, inBase := baselineSources[checkSrc]
			if checkSrc != "" && !inBase {
				if att.W > 0 && att.H > 0 {
					return &att, nil
				}
				if checkSrc == stableSrc {
					stableN++
				} else {
					stableSrc, stableN = checkSrc, 0
				}
				if stableN >= 1 {
					return &att, nil
				}
			} else if expect == "video" && checkSrc == "" && att.VideoWrapper && att.Src != "" {
				if _, posterInBase := baselineSources[att.Src]; !posterInBase && !time.Now().Before(viewerRetryAt) {
					viewerRetryAt = time.Now().Add(20 * time.Second)
					if resolved := s.OpenVideoViewer(ctx, att.Src, 25*time.Second); resolved != nil {
						found := att
						found.VSrc = resolved.Src
						found.W = resolved.W
						found.H = resolved.H
						found.Viewer = true
						return &found, nil
					}
				}
			}
		}

		elapsed := time.Since(tStart)
		var st struct {
			Cnt  int    `json:"cnt"`
			Txt  string `json:"txt"`
			Stop bool   `json:"stop"`
			Tail string `json:"tail"`
			Path string `json:"path"`
		}
		if sv, err := s.Page.JS(ctx, waitAttachmentStateJS, false, 8*time.Second); err == nil {
			if raw, ok := sv.(string); ok && raw != "" {
				_ = json.Unmarshal([]byte(raw), &st)
			}
		}
		seenStop = seenStop || st.Stop
		curState := fmt.Sprintf("%d|%s|%d|%v|%s", st.Cnt, st.Txt, len(atts), st.Stop, st.Path)
		if prevState == "" || curState != prevState {
			lastActivity = time.Now()
			prevState = curState
		}

		if onProgress != nil {
			milestone := 20
			if seenStop {
				milestone = 25
			}
			if st.Cnt > baseAgentCnt {
				milestone = 40
			}
			if milestone > progressSent {
				onProgress(milestone)
				progressSent = milestone
			}
		}

		// Unsent rescue (25s retry, 60s fail)
		if elapsed > 25*time.Second && st.Cnt == baseAgentCnt {
			unsent := s.composerUnsent(ctx)
			if unsent != "" && !resent {
				resent = true
				log.Printf("提示词发出 %.0f 秒后仍在输入框（%s），补点一次发送", elapsed.Seconds(), unsent)
				s.clickSend(ctx)
			} else if unsent != "" && elapsed > 60*time.Second {
				return nil, &MuseGenerationError{Msg: fmt.Sprintf("提示词没有发出去（%s 仍在输入框里），终止等待并换号重试", unsent)}
			}
		}

		if quotaExhaustedRe.MatchString(st.Tail) {
			return nil, &MuseGenerationError{Msg: "账号额度不足"}
		}
		if elapsed > 30*time.Second && st.Cnt == baseAgentCnt && stillSendingRe.MatchString(st.Tail) {
			return nil, &MuseGenerationError{Msg: "提示词未成功送达后端（Still sending / Delivery not confirmed），终止等待并重试"}
		}

		// Built-in channel auto-pick for video (#79)
		if expect == "video" && optionClicks < 3 && st.Cnt > baseAgentCnt && st.Txt != "" && !st.Stop && len(atts) <= baseAttCnt {
			if st.Txt == optionTxt {
				optionStable++
			} else {
				optionTxt, optionStable = st.Txt, 0
			}
			if optionStable >= 3 && !time.Now().Before(optionRetryAt) {
				optionRetryAt = time.Now().Add(3 * time.Second)
				if clicked := s.ClickBuiltinOption(ctx); clicked != "" {
					optionClicks++
					optionTxt, optionStable = "", 0
					lastTxt, txtStable = "", 0
					refusalLast, refusalStable = "", 0
					log.Printf("【视频通道】助手只回了文字并给出通道选项，已自动点击: %s", clicked)
				}
			}
		} else {
			optionTxt, optionStable = "", 0
		}

		refusalSource := ""
		if st.Cnt > baseAgentCnt {
			refusalSource = st.Txt
		} else if seenStop && !st.Stop && elapsed > 20*time.Second {
			refusalSource = st.Tail
		}
		refusal := MediaRefusalText(refusalSource, expect)
		if refusal != "" && !st.Stop && len(atts) <= baseAttCnt {
			if refusal == refusalLast {
				refusalStable++
			} else {
				refusalLast, refusalStable = refusal, 0
			}
			if refusalStable >= 4 && elapsed > 8*time.Second {
				return nil, &MuseModelRefusalError{Msg: fmt.Sprintf("模型未生成媒体，仅返回文本: %s", refusal)}
			}
		} else {
			refusalLast, refusalStable = "", 0
		}

		if st.Cnt > baseAgentCnt && st.Txt != "" && !st.Stop && len(atts) <= baseAttCnt {
			if !MediaStatusPending(st.Txt) {
				if st.Txt == lastTxt {
					txtStable++
				} else {
					lastTxt, txtStable = st.Txt, 0
				}
				if txtStable >= 15 && elapsed > 8*time.Second {
					clean := CleanModelText(st.Txt, 240)
					if MediaServiceBusy(st.Txt) {
						return nil, &MuseServiceBusyError{Msg: fmt.Sprintf("Muse 媒体服务暂时不可用（上游过载/503），本次未生成媒体: %s", clean)}
					}
					return nil, &MuseModelRefusalError{Msg: fmt.Sprintf("模型未生成媒体，仅返回文本: %s", clean)}
				}
			} else {
				txtStable = 0
			}
		} else {
			txtStable = 0
		}

		if expect == "video" && seenStop && !st.Stop &&
			strings.HasSuffix(strings.TrimRight(st.Path, "/"), "/thread/new") &&
			st.Cnt <= baseAgentCnt && len(atts) <= baseAttCnt &&
			elapsed >= 180*time.Second && time.Since(lastActivity) >= 90*time.Second {
			return nil, &MuseGenerationError{Msg: "Muse 未建立视频任务线程，页面在提交结束后持续无响应（已提前停止等待）"}
		}
	}
	return nil, nil
}

// Generate runs a full image or video generation turn and writes the output file to MediaDir.
func (s *WorkerSession) Generate(ctx context.Context, opts GenerateOptions) (*GenerateResult, error) {
	expect := opts.Expect
	if expect == "" {
		expect = "image"
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 240 * time.Second
	}
	deadline := time.Now().Add(timeout)
	if _, err := s.EnsurePage(ctx, opts.Cookies, opts.Expires, opts.AccountID); err != nil {
		return nil, err
	}
	s.ResetThread(ctx, false, "")
	s.scrollBottom(ctx)

	var upload *UploadedRefs
	if len(opts.ReferenceImages) > 0 {
		var err error
		upload, err = s.AttachImages(ctx, opts.ReferenceImages)
		if err != nil {
			return nil, err
		}
		defer upload.Cleanup()
	} else {
		s.ClearAttachments(ctx)
	}

	var uploadHashes map[string]struct{}
	if upload != nil {
		uploadHashes = upload.Hashes
	}
	return s.generateAttached(ctx, opts.Prompt, expect, deadline, opts.OnProgress, uploadHashes)
}

func (s *WorkerSession) generateAttached(ctx context.Context, prompt, expect string, deadline time.Time, onProgress func(int), uploadHashes map[string]struct{}) (*GenerateResult, error) {
	attsBefore := s.Attachments(ctx)
	baselineSources := make(map[string]struct{})
	for _, a := range attsBefore {
		for _, k := range []string{a.Src, a.VSrc, a.ISrc} {
			if k != "" {
				baselineSources[k] = struct{}{}
			}
		}
	}
	baselineSrc := ""
	if len(attsBefore) > 0 {
		baselineSrc = attsBefore[len(attsBefore)-1].Src
	}
	baseAgentCnt := s.agentCount(ctx)
	if !time.Now().Before(deadline) {
		return nil, &MuseGenerationError{Msg: "任务准备超时，已停止发送"}
	}
	sentRes, err := s.Send(ctx, prompt)
	if err != nil {
		return nil, err
	}
	if sentRes != "clicked" && sentRes != "enter-sent" {
		return nil, &MuseGenerationError{Msg: "提示词发送未确认，已停止生成"}
	}
	mediaDir := s.engine.cfg.MediaDir()
	_ = os.MkdirAll(mediaDir, 0o755)

	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return nil, &MuseGenerationError{Msg: "任务已取消"}
		}
		rem := time.Until(deadline)
		if rem < 0 {
			rem = 0
		}
		att, err := s.waitAttachment(ctx, baselineSrc, rem, expect, onProgress, baseAgentCnt, len(attsBefore), baselineSources)
		if err != nil {
			return nil, err
		}
		if att == nil {
			s.debugDump(ctx, "no-attachment")
			return nil, &MuseGenerationError{Msg: "等待生成超时，未出现新的生成结果"}
		}

		res, retryLoop, err := s.extractAttachmentResult(ctx, att, expect, mediaDir, uploadHashes, baselineSources)
		if err != nil {
			return nil, err
		}
		if retryLoop {
			sleepCtx(ctx, 100*time.Millisecond)
			continue
		}
		return res, nil
	}
	return nil, &MuseGenerationError{Msg: "页面只返回了本次上传的参考素材，未出现新的生成结果"}
}

func (s *WorkerSession) extractAttachmentResult(
	ctx context.Context,
	att *Attachment,
	expect, mediaDir string,
	uploadHashes, baselineSources map[string]struct{},
) (*GenerateResult, bool, error) {
	defer func() {
		if att.Viewer {
			s.CloseViewer(ctx)
		}
	}()

	selectedSrc := att.Src
	if expect == "video" && att.VSrc != "" {
		selectedSrc = att.VSrc
	}
	outW, outH := att.W, att.H

	var data []byte
	var mimeType, rawURL string
	if expect == "image" {
		if full := s.FullImageSrc(ctx, *att, 20*time.Second); full != nil {
			if d, m, u, err := s.ExtractBytes(ctx, full.Src, expect, 4); err == nil {
				data, mimeType, rawURL = d, m, u
				outW, outH = full.W, full.H
				log.Printf("取到原图 %dx%d（聊天里的缩略图 %dx%d）", full.W, full.H, att.W, att.H)
			} else {
				log.Printf("原图读取失败，改用缩略图")
			}
			s.CloseViewer(ctx)
		}
	}
	if len(data) == 0 {
		if d, m, u, err := s.ExtractBytes(ctx, selectedSrc, expect, 4); err == nil {
			data, mimeType, rawURL = d, m, u
		} else {
			s.debugDump(ctx, "extract-fail")
		}
	}

	if len(data) > 0 {
		sum := sha256.Sum256(data)
		if _, isUpload := uploadHashes[hex.EncodeToString(sum[:])]; isUpload {
			log.Printf("命中的附件是本次上传的参考素材，忽略并继续等待: %s", selectedSrc[:minInt(len(selectedSrc), 80)])
			for _, k := range []string{att.Src, att.VSrc, att.ISrc} {
				if k != "" {
					baselineSources[k] = struct{}{}
				}
			}
			return nil, true, nil
		}
		ext := PickExt(mimeType, rawURL, expect)
		name := newHexID(32) + ext
		dst := filepath.Join(mediaDir, name)
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			return nil, false, err
		}
		kind := "image"
		if ext == ".mp4" || ext == ".webm" || ext == ".mov" {
			kind = "video"
		}
		if expect == "video" && kind != "video" {
			_ = os.Remove(dst)
			return nil, false, &MuseGenerationError{Msg: fmt.Sprintf("期望生成视频，但提取成品类型为图片 (%s)，拒绝以图片冒充视频交付", ext)}
		}
		return &GenerateResult{
			Path: dst, Filename: name, Size: int64(len(data)), Ext: ext, MIME: mimeType,
			Kind: kind, Via: "blob", Attachment: att.TID, W: outW, H: outH,
		}, false, nil
	}

	dlPath := s.downloadFallback(ctx, selectedSrc, 180*time.Second)
	if dlPath == "" {
		return nil, false, &MuseGenerationError{Msg: "已生成但未能取回文件"}
	}
	dlBytes, err := os.ReadFile(dlPath)
	if err != nil {
		return nil, false, err
	}
	sum := sha256.Sum256(dlBytes)
	if _, isUpload := uploadHashes[hex.EncodeToString(sum[:])]; isUpload {
		_ = os.Remove(dlPath)
		log.Printf("下载到的文件是本次上传的参考素材，忽略并继续等待")
		for _, k := range []string{att.Src, att.VSrc, att.ISrc} {
			if k != "" {
				baselineSources[k] = struct{}{}
			}
		}
		return nil, true, nil
	}
	ext := strings.ToLower(filepath.Ext(dlPath))
	if ext == "" {
		ext = ".bin"
	}
	name := newHexID(32) + ext
	dst := filepath.Join(mediaDir, name)
	if err := os.Rename(dlPath, dst); err != nil {
		if werr := os.WriteFile(dst, dlBytes, 0o644); werr != nil {
			return nil, false, werr
		}
		_ = os.Remove(dlPath)
	}
	kind := "image"
	if ext == ".mp4" || ext == ".webm" || ext == ".mov" {
		kind = "video"
	}
	if expect == "video" && kind != "video" {
		_ = os.Remove(dst)
		return nil, false, &MuseGenerationError{Msg: fmt.Sprintf("期望生成视频，但下载成品类型为图片 (%s)，拒绝以图片冒充视频交付", ext)}
	}
	return &GenerateResult{
		Path: dst, Filename: name, Size: int64(len(dlBytes)), Ext: ext, MIME: "",
		Kind: kind, Via: "download", Attachment: att.TID, W: att.W, H: att.H,
	}, false, nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
