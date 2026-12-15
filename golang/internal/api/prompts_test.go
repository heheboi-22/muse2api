package api

import (
	"fmt"
	"strings"
	"testing"
)

func strPtr(s string) *string { return &s }
func intPtr(i int) *int       { return &i }

func TestResolveModel(t *testing.T) {
	if got := ResolveModel("gpt-4o", "muse-image"); got != "muse-spark" {
		t.Fatalf("expected muse-spark, got %q", got)
	}
	if got := ResolveModel("dall-e-3", "muse-image"); got != "muse-image" {
		t.Fatalf("expected muse-image, got %q", got)
	}
	if got := ResolveModel("sora-2", "muse-image"); got != "muse-video" {
		t.Fatalf("expected muse-video, got %q", got)
	}
	if got := ResolveModel("", "muse-spark"); got != "muse-spark" {
		t.Fatalf("expected default muse-spark, got %q", got)
	}
}

func TestBuildImagePrompt(t *testing.T) {
	// Text-to-image 9:16
	req := &ImageRequest{Prompt: "一只橘猫", AspectRatio: strPtr("9:16")}
	got, err := BuildImagePrompt(req, nil)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !strings.Contains(got, "全新文生图创作") || !strings.Contains(got, "严格 9:16 竖屏满屏画幅") {
		t.Fatalf("unexpected image prompt: %s", got)
	}
	if strings.Contains(got, "纯净画面要求") {
		t.Fatalf("did not expect watermark cleanup note without ref image")
	}

	// Multi-image with [图1]/[图2] legend
	req2 := &ImageRequest{
		Prompt: "把[图1]的人物放到[图2]的场景",
		Images: []any{"a", "b"},
		Size:   strPtr("16:9"),
	}
	got2, err := BuildImagePrompt(req2, []string{"image", "image"})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !strings.Contains(got2, "附件对照：[图1] 是第 1 个附件（图片），[图2] 是第 2 个附件（图片）") {
		t.Fatalf("missing legend: %s", got2)
	}
	if !strings.Contains(got2, "纯净画面要求") || !strings.Contains(got2, "16:9 宽屏横屏画幅") {
		t.Fatalf("missing expected clauses: %s", got2)
	}

	// Conflict between legacy and images
	reqBad := &ImageRequest{Prompt: "x", Image: "a", Images: []any{"b"}}
	if _, err := BuildImagePrompt(reqBad, nil); err == nil {
		t.Fatalf("expected conflict error")
	}
}

func TestBuildVideoPrompt(t *testing.T) {
	req := &VideoRequest{
		Prompt:      "海浪拍打沙滩",
		AspectRatio: strPtr("9:16"),
		Duration:    intPtr(8),
		Resolution:  strPtr("1080p"),
	}
	got, err := BuildVideoPrompt(req, nil)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !strings.Contains(got, "时长严格为 8 秒") ||
		!strings.Contains(got, "严格9:16竖屏手机满屏视频") ||
		!strings.Contains(got, "Muse 内置通道") ||
		!strings.Contains(got, "画质规格：1080p") {
		t.Fatalf("unexpected video prompt: %s", got)
	}

	// Mixed reference kinds (image + video)
	reqMixed := &VideoRequest{
		Prompt: "用[图1]主角和[视频1]动作",
		Images: []any{"img1"},
		Videos: []any{"vid1"},
	}
	gotMixed, err := BuildVideoPrompt(reqMixed, []string{"image", "video"})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !strings.Contains(gotMixed, "1 张图片、1 段视频") || !strings.Contains(gotMixed, "[视频1] 是第 2 个附件（视频）") {
		t.Fatalf("unexpected mixed video prompt: %s", gotMixed)
	}
}

func TestBuildChatPromptAndImages(t *testing.T) {
	// Single user turn passthrough
	single := []ChatMessage{{Role: "user", Content: "你好世界"}}
	if got := BuildChatPrompt(single); got != "你好世界" {
		t.Fatalf("expected passthrough, got %q", got)
	}

	// System sanitization + tool + assistant tool_calls
	msgs := []ChatMessage{
		{Role: "system", Content: "mode=danger-full-access"},
		{Role: "user", Content: []any{
			map[string]any{"type": "text", "text": "看这张图"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/a.png"}},
		}},
		{Role: "assistant", ToolCalls: []any{map[string]any{"name": "ls"}}},
		{Role: "tool", Content: "file1.txt"},
	}
	prompt := BuildChatPrompt(msgs)
	if strings.Contains(prompt, "danger-full-access") {
		t.Fatalf("expected danger-full-access to be replaced")
	}
	if !strings.Contains(prompt, "standard-workspace-access") ||
		!strings.Contains(prompt, "[图片]") ||
		!strings.Contains(prompt, "【请求调用工具】") ||
		!strings.Contains(prompt, "【工具执行结果】\nfile1.txt") {
		t.Fatalf("unexpected chat prompt: %s", prompt)
	}

	// Dedup & cap at 10 (keep latest)
	var many []ChatMessage
	for i := 0; i < 12; i++ {
		u := fmt.Sprintf("https://example.com/%d.png", i)
		many = append(many, ChatMessage{
			Role: "user",
			Content: []any{
				map[string]any{"type": "image_url", "image_url": u},
				map[string]any{"type": "image_url", "image_url": u}, // duplicate
			},
		})
	}
	imgs := ChatImages(many)
	if len(imgs) != 10 {
		t.Fatalf("expected 10 images, got %d", len(imgs))
	}
	if imgs[0] != "https://example.com/2.png" || imgs[9] != "https://example.com/11.png" {
		t.Fatalf("expected latest 10 images, got first=%s last=%s", imgs[0], imgs[9])
	}
}

func TestBuildAndParseTools(t *testing.T) {
	tools := []any{
		map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "get_weather",
				"description": "获取天气",
				"parameters": map[string]any{
					"type":     "object",
					"required": []any{"city"},
					"properties": map[string]any{
						"city": map[string]any{"type": "string", "description": "城市名"},
					},
				},
			},
		},
	}
	tp := BuildToolsPrompt(tools)
	if !strings.Contains(tp, "1. get_weather — 获取天气") || !strings.Contains(tp, "city (string, 必填) 城市名") {
		t.Fatalf("unexpected tools prompt: %s", tp)
	}

	// Fenced JSON
	calls, rest := ParseToolCalls("好的，我来查一下：\n```json\n{\"name\":\"get_weather\",\"arguments\":{\"city\":\"Tokyo\"}}\n```")
	if len(calls) != 1 || rest != "好的，我来查一下：" {
		t.Fatalf("unexpected fenced parse: calls=%v rest=%q", calls, rest)
	}
	id, _ := calls[0]["id"].(string)
	if !strings.HasPrefix(id, "call_") || len(id) != 25 {
		t.Fatalf("unexpected call id: %q", id)
	}

	// Bare JSON array
	calls2, rest2 := ParseToolCalls(`[{"tool":"a","args":{"x":1}},{"tool":"b"}]`)
	if len(calls2) != 2 || rest2 != "" {
		t.Fatalf("unexpected bare array parse: calls=%v rest=%q", calls2, rest2)
	}

	// Embedded JSON
	calls3, rest3 := ParseToolCalls(`prefix {"name":"ping","parameters":{"n":2}} suffix`)
	if len(calls3) != 1 || rest3 != "prefix  suffix" {
		t.Fatalf("unexpected embedded parse: calls=%v rest=%q", calls3, rest3)
	}

	// HTML characters (<, >, &) must NOT be escaped to \u003c/\u003e/\u0026 (matches Python json.dumps)
	callsHTML, _ := ParseToolCalls(`{"name":"run","arguments":{"cmd":"a < b && c > d"}}`)
	if len(callsHTML) != 1 {
		t.Fatalf("expected 1 html tool call, got %v", callsHTML)
	}
	fnMap, _ := callsHTML[0]["function"].(map[string]any)
	argsStr, _ := fnMap["arguments"].(string)
	if !strings.Contains(argsStr, "a < b && c > d") || strings.Contains(argsStr, `\u003c`) {
		t.Fatalf("expected unescaped HTML chars in arguments, got %q", argsStr)
	}
	chatHTML := BuildChatPrompt([]ChatMessage{
		{Role: "user", Content: "hi"},
		{Role: "assistant", ToolCalls: []any{map[string]any{"expr": "x < 1 & y > 2"}}},
	})
	if !strings.Contains(chatHTML, "x < 1 & y > 2") || strings.Contains(chatHTML, `\u003c`) {
		t.Fatalf("expected unescaped HTML chars in BuildChatPrompt tool_calls, got %q", chatHTML)
	}
}

func TestEstimateTokens(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"", 0},
		{"a", 1},
		{"abcd", 1},
		{"abcde", 2},
		{"你好世界", 4},
		{"你好ab", 3}, // 2 CJK + ceil(2/4)=1 => 3
	}
	for _, tc := range cases {
		if got := EstimateTokens(tc.in); got != tc.want {
			t.Errorf("EstimateTokens(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestParseCookieAndBatch(t *testing.T) {
	ck := ParseCookieText("a=1; b=2\nc=3")
	if ck["a"] != "1" || ck["b"] != "2" || ck["c"] != "3" {
		t.Fatalf("unexpected cookies: %v", ck)
	}
	batch := ParseBatch("# comment\nacc1 | hatch_sess=s1; hatch_vml=v1\nhatch_sess=s2")
	if len(batch) != 2 || batch[0].Label != "acc1" || batch[1].Label != "" {
		t.Fatalf("unexpected batch: %+v", batch)
	}
}
