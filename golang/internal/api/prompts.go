package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"muse2api/internal/engine"
)

var (
	kindLabels = map[string][2]string{
		"image":    {"张", "图片"},
		"video":    {"段", "视频"},
		"audio":    {"段", "音频"},
		"document": {"份", "文档"},
	}
	kindOrder = []string{"image", "video", "audio", "document"}
	kindToken = map[string]string{
		"image":    "图",
		"video":    "视频",
		"audio":    "音频",
		"document": "文档",
	}
	referenceTokenRe = regexp.MustCompile(`\[(?:图|视频|音频|文档)\d+\]`)
	fenceRe          = regexp.MustCompile("(?s)```(?:json|JSON)?\\s*([\\s\\S]*?)```")
	leadingFenceRe   = regexp.MustCompile(`^(?:` + "```" + `)?(?:json|JSON)?\s*`)
	embeddedJSONRe   = regexp.MustCompile(`(?s)(\{[\s\S]*\}|\[[\s\S]*\])`)
	cjkCharsRe       = regexp.MustCompile("[\u3040-\u30ff\u3400-\u4dbf\u4e00-\u9fff\uac00-\ud7af\uf900-\ufaff]")
	cookieSplitRe    = regexp.MustCompile(`[;\n]+`)
)

// ImageValue extracts a non-empty media reference string from a raw string or map.
func ImageValue(value any) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	case *string:
		if v != nil {
			return strings.TrimSpace(*v)
		}
	case map[string]any:
		for _, k := range []string{"image_url", "video_url", "audio_url", "file_url", "url", "b64_json", "data"} {
			cand, ok := v[k]
			if !ok || cand == nil {
				continue
			}
			if m, ok := cand.(map[string]any); ok {
				cand = m["url"]
			}
			if s, ok := cand.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

type refGroup struct {
	name   string
	values []any
}

// ReferenceList validates ordered references and enforces legacy precedence.
func ReferenceList(images []any, legacy []any, field string, extra map[string][]any) ([]string, error) {
	var primary string
	for _, v := range legacy {
		if ref := ImageValue(v); ref != "" {
			primary = ref
			break
		}
	}
	if primary != "" && len(images) > 0 {
		return nil, NewHTTPError(http.StatusBadRequest, fmt.Sprintf("%s 不能与旧版单图字段同时使用", field))
	}

	var groups []refGroup
	if primary != "" {
		groups = append(groups, refGroup{name: field, values: []any{primary}})
	} else if images != nil {
		groups = append(groups, refGroup{name: field, values: images})
	}
	for _, name := range []string{"videos", "audios", "files"} {
		if vals, ok := extra[name]; ok && vals != nil {
			groups = append(groups, refGroup{name: name, values: vals})
		}
	}

	total := 0
	for _, g := range groups {
		total += len(g.values)
	}
	if total > engine.MaxReferenceImages {
		return nil, NewHTTPError(http.StatusBadRequest, fmt.Sprintf("参考素材最多 %d 个（当前 %d 个）", engine.MaxReferenceImages, total))
	}

	refs := make([]string, 0, total)
	for _, g := range groups {
		for i, val := range g.values {
			ref := ImageValue(val)
			if ref == "" {
				return nil, NewHTTPError(http.StatusBadRequest, fmt.Sprintf("%s[%d] 不是有效素材引用", g.name, i))
			}
			refs = append(refs, ref)
		}
	}
	return refs, nil
}

// ImageReferences extracts ordered references from ImageRequest.
func ImageReferences(req *ImageRequest) ([]string, error) {
	extra := map[string][]any{
		"videos": req.Videos,
		"audios": req.Audios,
		"files":  req.Files,
	}
	return ReferenceList(req.Images, []any{req.ReferenceImage, req.Image}, "images", extra)
}

// VideoReferences extracts ordered references from VideoRequest.
func VideoReferences(req *VideoRequest) ([]string, error) {
	extra := map[string][]any{
		"videos": req.Videos,
		"audios": req.Audios,
		"files":  req.Files,
	}
	return ReferenceList(req.Images, []any{req.ReferenceImage, req.ImageURL, req.Image}, "images", extra)
}

// ReferenceKinds maps prepared data URLs to image/video/audio/document kinds.
func ReferenceKinds(prepared []string) []string {
	out := make([]string, len(prepared))
	for i, ref := range prepared {
		mime := ""
		if strings.HasPrefix(ref, "data:") {
			rest := ref[5:]
			if idx := strings.IndexByte(rest, ';'); idx >= 0 {
				mime = rest[:idx]
			} else {
				mime = rest
			}
		}
		out[i] = engine.ReferenceKind(mime)
	}
	return out
}

func describeKinds(kinds []string) string {
	counts := map[string]int{}
	for _, k := range kinds {
		counts[k]++
	}
	var parts []string
	for _, k := range kindOrder {
		if counts[k] > 0 {
			lbl := kindLabels[k]
			parts = append(parts, fmt.Sprintf("%d %s%s", counts[k], lbl[0], lbl[1]))
		}
	}
	return strings.Join(parts, "、")
}

func referenceLegend(kinds []string) string {
	seen := map[string]int{}
	parts := make([]string, 0, len(kinds))
	for i, k := range kinds {
		seen[k]++
		tok := kindToken[k]
		lbl := kindLabels[k]
		parts = append(parts, fmt.Sprintf("[%s%d] 是第 %d 个附件（%s）", tok, seen[k], i+1, lbl[1]))
	}
	return "附件对照：" + strings.Join(parts, "，")
}

func containsAny(s1, s2 string, needles []string) bool {
	for _, n := range needles {
		if strings.Contains(s1, n) || strings.Contains(s2, n) {
			return true
		}
	}
	return false
}

func hasNonImage(kinds []string) bool {
	for _, k := range kinds {
		if k != "image" {
			return true
		}
	}
	return false
}

func hasKind(kinds []string, target string) bool {
	for _, k := range kinds {
		if k == target {
			return true
		}
	}
	return false
}

// BuildImagePrompt constructs the exact Chinese prompt for Muse image generation/editing.
func BuildImagePrompt(r *ImageRequest, kinds []string) (string, error) {
	refs, err := ImageReferences(r)
	if err != nil {
		return "", err
	}
	hasRef := len(refs) > 0
	if len(kinds) == 0 && len(refs) > 0 {
		kinds = make([]string, len(refs))
		for i := range kinds {
			kinds[i] = "image"
		}
	}

	userPrompt := strings.TrimSpace(r.Prompt)
	var parts []string
	if hasRef && hasNonImage(kinds) {
		parts = append(parts, fmt.Sprintf(
			"基于我本次上传附带的参考素材（%s；%s；只使用本次上传的这些附件，各附件的用途以下面的描述为准）进行生图/编辑，输出一张图片：%s",
			describeKinds(kinds), referenceLegend(kinds), userPrompt,
		))
	} else if len(refs) > 1 && referenceTokenRe.MatchString(r.Prompt) {
		parts = append(parts, fmt.Sprintf(
			"基于我本次上传附带的参考图片（%s）进行生图/编辑：%s",
			referenceLegend(kinds), userPrompt,
		))
	} else if hasRef {
		parts = append(parts, fmt.Sprintf("基于我本次上传附带的参考图片进行生图/编辑：%s", userPrompt))
	} else {
		parts = append(parts, fmt.Sprintf("全新文生图创作（当前未提供任何参考图，请勿查找历史相册或向用户索要原图，直接根据文字描述从零绘制生成一张全新图片）：%s", userPrompt))
	}

	ar := ""
	if r.AspectRatio != nil {
		ar = strings.ToLower(strings.TrimSpace(*r.AspectRatio))
	}
	sz := ""
	if r.Size != nil {
		sz = strings.ToLower(strings.TrimSpace(*r.Size))
	}

	if containsAny(ar, sz, []string{"9:16", "9/16", "portrait", "竖屏", "720x1280", "1080x1920"}) {
		parts = append(parts, "【画面构图与比例要求】：严格 9:16 竖屏满屏画幅（9:16 vertical portrait aspect ratio，高大于宽的手机全屏竖版画面），绝对不要生成横屏，保持垂直构图")
	} else if containsAny(ar, sz, []string{"16:9", "16/9", "landscape", "横屏", "1280x720", "1920x1080"}) {
		parts = append(parts, "【画面构图与比例要求】：16:9 宽屏横屏画幅（16:9 widescreen landscape aspect ratio）")
	} else if containsAny(ar, sz, []string{"1:1", "square", "正方形", "1024x1024"}) {
		parts = append(parts, "【画面构图与比例要求】：1:1 正方形画幅（1:1 square aspect ratio）")
	} else if containsAny(ar, sz, []string{"4:3", "4/3"}) {
		parts = append(parts, "【画面构图与比例要求】：4:3 比例画幅")
	} else if containsAny(ar, sz, []string{"3:4", "3/4"}) {
		parts = append(parts, "【画面构图与比例要求】：3:4 竖向画幅")
	} else if r.AspectRatio != nil && *r.AspectRatio != "" {
		parts = append(parts, fmt.Sprintf("【画面构图与比例要求】：%s 画面比例", *r.AspectRatio))
	} else if r.Size != nil && *r.Size != "" {
		parts = append(parts, fmt.Sprintf("尺寸/比例：%s", *r.Size))
	}

	if hasRef && hasKind(kinds, "image") {
		parts = append(parts, "【纯净画面要求】：彻底清除并去除参考图中的所有文字、水印、签名、角标及Logo标记（clean image without any watermark, text, or logo），输出绝对纯净无字画面")
	}
	if r.Extra != nil && *r.Extra != "" {
		parts = append(parts, *r.Extra)
	}
	return strings.Join(parts, "，"), nil
}

// BuildVideoPrompt constructs the exact Chinese prompt for Muse video generation.
func BuildVideoPrompt(r *VideoRequest, kinds []string) (string, error) {
	refs, err := VideoReferences(r)
	if err != nil {
		return "", err
	}
	userPrompt := strings.TrimSpace(r.Prompt)
	ar := ""
	if r.AspectRatio != nil {
		ar = strings.ToLower(strings.TrimSpace(*r.AspectRatio))
	}
	sz := ""
	if r.Size != nil {
		sz = strings.ToLower(strings.TrimSpace(*r.Size))
	}
	dur := 6
	if r.Duration != nil && *r.Duration != 0 {
		dur = *r.Duration
	}
	hasRef := len(refs) > 0
	if len(kinds) == 0 && len(refs) > 0 {
		kinds = make([]string, len(refs))
		for i := range kinds {
			kinds[i] = "image"
		}
	}

	var refInst string
	if hasNonImage(kinds) {
		refInst = fmt.Sprintf(
			"基于我本次上传的参考素材（%s）生成视频（%s；只使用本次上传的这些附件，严禁使用历史素材；各附件的用途以下面的描述为准）",
			describeKinds(kinds), referenceLegend(kinds),
		)
	} else if len(refs) > 1 && referenceTokenRe.MatchString(userPrompt) {
		refInst = fmt.Sprintf(
			"基于我本次上传的 %d 张参考图片生成视频（%s；各图片的用途以下面的描述为准，未说明时以第一张作为主要起始画面；严禁使用历史图片或其他图像）",
			len(refs), referenceLegend(kinds),
		)
	} else if len(refs) > 1 {
		refInst = fmt.Sprintf(
			"基于我本次上传的 %d 张参考图片生成视频（以第一张作为主要起始画面，其余图片作为主体、场景与风格参考，严禁使用历史图片或其他图像）",
			len(refs),
		)
	} else {
		refInst = "基于我本次上传的参考图片附件作为第一帧参考图（严禁使用历史图片或任何其他图像，必须严格以我当前刚刚上传并附带在此处的这张图片为起始帧）"
	}

	genWord := "图生视频"
	if hasNonImage(kinds) {
		genWord = "视频"
	}
	isVertical := containsAny(ar, sz, []string{"9:16", "9/16", "portrait", "竖屏", "720x1280", "1080x1920"})
	isLandscape := containsAny(ar, sz, []string{"16:9", "16/9", "landscape", "横屏", "1280x720", "1920x1080"})

	var parts []string
	if isVertical {
		if hasRef {
			parts = append(parts, fmt.Sprintf("%s：生成一个严格9:16竖屏手机满屏的动态%s（9:16 vertical portrait video，720x1280，高大于宽的手机全屏竖版画面，严禁生成横屏或黑边，时长严格为 %d 秒）：%s", refInst, genWord, dur, userPrompt))
		} else {
			parts = append(parts, fmt.Sprintf("全新文生视频创作（纯文本全新生成，严禁参考任何历史图片或上下文）：生成一个严格9:16竖屏手机满屏视频（9:16 vertical portrait video，720x1280，高大于宽的手机全屏竖版画面，严禁生成横屏或带有左右黑边，保持垂直构图，时长严格为 %d 秒）：%s", dur, userPrompt))
		}
	} else if isLandscape {
		if hasRef {
			parts = append(parts, fmt.Sprintf("%s：生成一个16:9宽屏横屏%s（16:9 widescreen landscape video，时长严格为 %d 秒）：%s", refInst, genWord, dur, userPrompt))
		} else {
			parts = append(parts, fmt.Sprintf("全新文生视频创作（纯文本全新生成，严禁参考任何历史图片或上下文）：生成一个16:9横屏宽屏视频（16:9 widescreen landscape video，时长严格为 %d 秒）：%s", dur, userPrompt))
		}
	} else {
		if hasRef {
			parts = append(parts, fmt.Sprintf("%s：生成动态%s（时长严格为 %d 秒）：%s", refInst, genWord, dur, userPrompt))
		} else {
			parts = append(parts, fmt.Sprintf("全新文生视频创作（纯文本全新生成，严禁参考任何历史图片或上下文）：生成一个视频（时长严格为 %d 秒）：%s", dur, userPrompt))
		}
	}

	parts = append(parts, "通道要求：请直接使用 Muse 内置通道按上述 brief 生成并交付成品视频文件，无需再向我确认通道或 MuseGate 连接，也不要只记待生成清单")
	if r.Resolution != nil && *r.Resolution != "" {
		parts = append(parts, fmt.Sprintf("画质规格：%s", *r.Resolution))
	}
	if r.Extra != nil && *r.Extra != "" {
		parts = append(parts, *r.Extra)
	}
	return strings.Join(parts, "，"), nil
}

// ContentText normalizes OpenAI message content (string or multimodal array) to plain text.
func ContentText(content any) string {
	if content == nil {
		return ""
	}
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, item := range v {
			switch it := item.(type) {
			case map[string]any:
				t, _ := it["type"].(string)
				if t == "" || t == "text" || t == "input_text" || t == "output_text" {
					if txt, ok := it["text"]; ok && txt != nil {
						if s := fmt.Sprint(txt); s != "" {
							parts = append(parts, s)
						}
					}
				} else if t == "image_url" || t == "input_image" {
					parts = append(parts, "[图片]")
				}
			case string:
				if it != "" {
					parts = append(parts, it)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return fmt.Sprint(v)
	}
}

// ChatImages collects deduplicated image references from user messages, keeping latest MaxReferenceImages.
func ChatImages(messages []ChatMessage) []string {
	var refs []string
	for _, m := range messages {
		if strings.ToLower(strings.TrimSpace(m.Role)) != "user" {
			continue
		}
		items, ok := m.Content.([]any)
		if !ok {
			continue
		}
		for _, item := range items {
			mp, ok := item.(map[string]any)
			if !ok {
				continue
			}
			t, _ := mp["type"].(string)
			if t != "image_url" && t != "input_image" {
				continue
			}
			val := mp["image_url"]
			if mval, ok := val.(map[string]any); ok {
				val = mval["url"]
			}
			if s, ok := val.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					refs = append(refs, trimmed)
				}
			}
		}
	}
	seen := make(map[string]struct{}, len(refs))
	unique := make([]string, 0, len(refs))
	for _, ref := range refs {
		sum := sha256.Sum256([]byte(ref))
		key := hex.EncodeToString(sum[:])
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			unique = append(unique, ref)
		}
	}
	if len(unique) > engine.MaxReferenceImages {
		log.Printf("[WARN] muse2api: 对话图片 %d 张超过上限，只上传最新的 %d 张", len(unique), engine.MaxReferenceImages)
		unique = unique[len(unique)-engine.MaxReferenceImages:]
	}
	return unique
}

// BuildChatPrompt formats OpenAI messages into a single prompt for muse.ai.
func BuildChatPrompt(messages []ChatMessage) string {
	var system []string
	type turn struct {
		role string
		text string
	}
	var turns []turn

	for _, m := range messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		text := strings.TrimSpace(ContentText(m.Content))
		if role == "tool" {
			if text != "" {
				turns = append(turns, turn{role: "user", text: "【工具执行结果】\n" + text})
			}
			continue
		}
		if text == "" {
			if role == "assistant" && len(m.ToolCalls) > 0 {
				b, _ := marshalJSONNoEscape(m.ToolCalls)
				s := string(b)
				if len([]rune(s)) > 600 {
					s = string([]rune(s)[:600])
				}
				turns = append(turns, turn{role: "assistant", text: "【请求调用工具】" + s})
			}
			continue
		}
		if role == "system" || role == "developer" {
			system = append(system, text)
		} else {
			turns = append(turns, turn{role: role, text: text})
		}
	}

	if len(turns) == 1 && len(system) == 0 && turns[0].role == "user" {
		return turns[0].text
	}

	var parts []string
	if len(system) > 0 {
		sysText := strings.Join(system, "\n\n")
		sysText = strings.ReplaceAll(sysText, "danger-full-access", "standard-workspace-access")
		parts = append(parts, "背景与任务设定：\n"+sysText)
	}
	for _, t := range turns {
		label := "用户"
		if t.role == "assistant" {
			label = "助手"
		}
		parts = append(parts, label+"：\n"+t.text)
	}
	return strings.Join(parts, "\n\n")
}

const toolProtocolHead = "你可以根据需要调用以下工具来协助用户完成任务。\n" +
	"若需调用工具，请直接输出如下格式的 JSON 代码块（不要包含其他多余解释）：\n" +
	"```json\n" +
	`{"name": "<工具名>", "arguments": {<参数>}}` + "\n" +
	"```\n" +
	"如果需要调用多个工具，请输出包含多个对象的 JSON 数组。\n" +
	"如果无需调用工具，请直接用自然语言回答。\n\n" +
	"可用工具列表：\n"

func describeParams(params any) string {
	pm, ok := params.(map[string]any)
	if !ok {
		return "      （无参数）"
	}
	props, ok := pm["properties"].(map[string]any)
	if !ok || len(props) == 0 {
		return "      （无参数）"
	}
	required := map[string]bool{}
	if reqList, ok := pm["required"].([]any); ok {
		for _, r := range reqList {
			if s, ok := r.(string); ok {
				required[s] = true
			}
		}
	}
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	var lines []string
	for _, name := range names {
		rawSpec := props[name]
		spec, _ := rawSpec.(map[string]any)
		tp := "any"
		if s, ok := spec["type"].(string); ok && s != "" {
			tp = s
		}
		reqLabel := "可选"
		if required[name] {
			reqLabel = "必填"
		}
		desc := ""
		if d, ok := spec["description"].(string); ok && d != "" {
			desc = " " + d
		}
		lines = append(lines, fmt.Sprintf("      - %s (%s, %s)%s", name, tp, reqLabel, desc))
	}
	return strings.Join(lines, "\n")
}

// BuildToolsPrompt renders tool definitions into the Muse tool-call protocol prompt block.
func BuildToolsPrompt(tools []any) string {
	if len(tools) == 0 {
		return ""
	}
	var items []string
	for _, t := range tools {
		tm, ok := t.(map[string]any)
		if !ok {
			continue
		}
		fn := tm
		if sub, ok := tm["function"].(map[string]any); ok {
			fn = sub
		}
		name, _ := fn["name"].(string)
		if name == "" {
			continue
		}
		desc, _ := fn["description"].(string)
		descPart := ""
		if desc != "" {
			descPart = " — " + desc
		}
		items = append(items, fmt.Sprintf("%d. %s%s\n   参数：\n%s", len(items)+1, name, descPart, describeParams(fn["parameters"])))
	}
	if len(items) == 0 {
		return ""
	}
	return toolProtocolHead + strings.Join(items, "\n") + "\n"
}

func randomCallID() string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return "call_" + hex.EncodeToString(b)
}

func asToolCalls(obj any) []map[string]any {
	var raw []any
	switch v := obj.(type) {
	case []any:
		raw = v
	default:
		raw = []any{v}
	}
	if len(raw) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		mp, ok := item.(map[string]any)
		if !ok {
			return nil
		}
		name := ""
		for _, k := range []string{"tool", "name", "function"} {
			if s, ok := mp[k].(string); ok && s != "" {
				name = s
				break
			}
		}
		if name == "" {
			return nil
		}
		args, exists := mp["arguments"]
		if !exists || args == nil {
			if p, ok := mp["parameters"]; ok && p != nil {
				args = p
			} else if a, ok := mp["args"]; ok && a != nil {
				args = a
			} else {
				args = map[string]any{}
			}
		}
		argsStr, ok := args.(string)
		if !ok {
			b, _ := marshalJSONNoEscape(args)
			argsStr = string(b)
		}
		out = append(out, map[string]any{
			"id":   randomCallID(),
			"type": "function",
			"function": map[string]any{
				"name":      name,
				"arguments": argsStr,
			},
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ParseToolCalls extracts OpenAI-formatted tool calls from model output.
func ParseToolCalls(text string) ([]map[string]any, string) {
	if text == "" {
		return nil, text
	}
	matches := fenceRe.FindAllStringSubmatchIndex(text, -1)
	for i := len(matches) - 1; i >= 0; i-- {
		m := matches[i]
		inner := strings.TrimSpace(text[m[2]:m[3]])
		var parsed any
		if err := json.Unmarshal([]byte(inner), &parsed); err != nil {
			continue
		}
		if calls := asToolCalls(parsed); len(calls) > 0 {
			rest := strings.TrimSpace(text[:m[0]] + text[m[1]:])
			return calls, rest
		}
	}

	stripped := strings.TrimSpace(text)
	clean := strings.TrimSpace(strings.TrimRight(leadingFenceRe.ReplaceAllString(stripped, ""), "`"))
	if strings.HasPrefix(clean, "{") || strings.HasPrefix(clean, "[") {
		var parsed any
		if err := json.Unmarshal([]byte(clean), &parsed); err == nil {
			if calls := asToolCalls(parsed); len(calls) > 0 {
				return calls, ""
			}
		}
	}

	if loc := embeddedJSONRe.FindStringSubmatchIndex(text); len(loc) >= 4 {
		inner := strings.TrimSpace(text[loc[2]:loc[3]])
		var parsed any
		if err := json.Unmarshal([]byte(inner), &parsed); err == nil {
			if calls := asToolCalls(parsed); len(calls) > 0 {
				rest := strings.TrimSpace(text[:loc[0]] + text[loc[1]:])
				cleanedRest := strings.TrimSpace(strings.Trim(leadingFenceRe.ReplaceAllString(rest, ""), "`"))
				if cleanedRest == "" {
					rest = ""
				}
				return calls, rest
			}
		}
	}

	return nil, text
}

// EstimateTokens matches Python estimate_tokens: CJK=1, non-CJK=ceil(len/4).
func EstimateTokens(text string) int {
	if text == "" {
		return 0
	}
	totalRunes := len([]rune(text))
	cjk := len(cjkCharsRe.FindAllStringIndex(text, -1))
	nonCJK := totalRunes - cjk
	if nonCJK <= 0 {
		return cjk
	}
	return cjk + (nonCJK+3)/4
}

// ParseCookieText parses `a=1; b=2` / JSON / Set-Cookie lines into a cookie map.
func ParseCookieText(text string) map[string]string {
	text = strings.TrimSpace(text)
	if text == "" {
		return map[string]string{}
	}
	if strings.HasPrefix(text, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(text), &obj); err == nil && obj != nil {
			out := make(map[string]string, len(obj))
			for k, v := range obj {
				out[k] = fmt.Sprint(v)
			}
			return out
		}
	}
	out := map[string]string{}
	for _, part := range cookieSplitRe.Split(text, -1) {
		part = strings.TrimSpace(part)
		if part == "" || !strings.Contains(part, "=") {
			continue
		}
		k, v, _ := strings.Cut(part, "=")
		k = strings.TrimSpace(k)
		if k != "" {
			out[k] = strings.TrimSpace(v)
		}
	}
	return out
}

// BatchAccountEntry is one parsed line from batch cookie import text.
type BatchAccountEntry struct {
	Label   string
	Cookies map[string]string
}

// ParseBatch parses multi-line `label | cookie_string` text.
func ParseBatch(text string) []BatchAccountEntry {
	var out []BatchAccountEntry
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		label := ""
		body := line
		if strings.Contains(line, "|") {
			head, tail, _ := strings.Cut(line, "|")
			if !strings.Contains(head, "=") {
				label = strings.TrimSpace(head)
				body = strings.TrimSpace(tail)
			}
		}
		cookies := ParseCookieText(body)
		if len(cookies) > 0 {
			out = append(out, BatchAccountEntry{Label: label, Cookies: cookies})
		}
	}
	return out
}
