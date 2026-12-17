package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	"muse2api/internal/proxy"
)

// ModelInfo describes a model returned by GET /v1/models.
type ModelInfo struct {
	ID          string `json:"id"`
	Object      string `json:"object"`
	OwnedBy     string `json:"owned_by"`
	Description string `json:"description"`
}

// Models is the canonical list of models served by /v1/models.
var Models = []ModelInfo{
	{
		ID:          "muse-spark",
		Object:      "model",
		OwnedBy:     "muse",
		Description: "Muse Spark —— 文本 / 代码对话（网页免费额度，支持流式）",
	},
	{
		ID:          "muse-image",
		Object:      "model",
		OwnedBy:     "muse",
		Description: "Muse Image —— 文生图 / 图像编辑（网页免费额度）",
	},
	{
		ID:          "muse-video",
		Object:      "model",
		OwnedBy:     "muse",
		Description: "Muse Video —— 文生视频 / 图生视频（网页免费额度）",
	},
}

// ModelAliases maps common OpenAI/Anthropic/image/video model names to Muse capabilities.
var ModelAliases = map[string]string{
	// Text / Code -> muse-spark
	"muse-text": "muse-spark", "muse-chat": "muse-spark", "muse-llm": "muse-spark",
	"koda":          "muse-spark",
	"gpt-3.5-turbo": "muse-spark", "gpt-4": "muse-spark", "gpt-4-turbo": "muse-spark",
	"gpt-4o": "muse-spark", "gpt-4o-mini": "muse-spark", "gpt-4.1": "muse-spark",
	"gpt-4.1-mini": "muse-spark", "gpt-5": "muse-spark", "gpt-5-codex": "muse-spark",
	"o1": "muse-spark", "o1-mini": "muse-spark", "o3": "muse-spark",
	"o3-mini": "muse-spark", "o4-mini": "muse-spark",
	"codex": "muse-spark", "codex-mini-latest": "muse-spark",
	"claude-3-5-sonnet": "muse-spark", "claude-3-5-sonnet-latest": "muse-spark",
	"claude-3-7-sonnet": "muse-spark", "claude-sonnet-4": "muse-spark",
	"claude-opus-4": "muse-spark", "claude-3-opus": "muse-spark",
	"claude-3-haiku": "muse-spark",
	"deepseek-chat":  "muse-spark", "deepseek-coder": "muse-spark",
	"deepseek-reasoner": "muse-spark", "qwen-coder": "muse-spark",
	"gemini-2.5-pro": "muse-spark", "gemini-2.5-flash": "muse-spark",
	// Image -> muse-image
	"muse-img": "muse-image", "dall-e": "muse-image", "dall-e-3": "muse-image",
	"gpt-image-1": "muse-image", "flux": "muse-image", "midjourney": "muse-image",
	// Video -> muse-video
	"muse-vid": "muse-video", "muse-videos": "muse-video",
	"sora": "muse-video", "sora-2": "muse-video", "veo": "muse-video",
	"veo-3": "muse-video", "kling": "muse-video", "runway": "muse-video",
}

// ResolveModel normalizes a model name using ModelAliases.
func ResolveModel(name, defaultModel string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if mapped, ok := ModelAliases[n]; ok {
		return mapped
	}
	if n != "" {
		return n
	}
	if defaultModel == "" {
		return "muse-image"
	}
	return defaultModel
}

// HTTPError represents an HTTP status error matching FastAPI HTTPException.
type HTTPError struct {
	Status  int
	Detail  any
	Headers map[string]string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("HTTP %d: %v", e.Status, e.Detail)
}

func NewHTTPError(status int, detail any) *HTTPError {
	return &HTTPError{Status: status, Detail: detail}
}

// ErrType maps an HTTP status code to an OpenAI error type string.
func ErrType(status int) string {
	if status == http.StatusNotFound {
		return "not_found_error"
	}
	if status == http.StatusTooManyRequests {
		return "rate_limit_error"
	}
	if status >= 500 {
		return "server_error"
	}
	return "invalid_request_error"
}

// WriteError writes either the OpenAI error envelope (for /v1/*) or FastAPI {"detail": ...} envelope.
func WriteError(w http.ResponseWriter, r *http.Request, status int, detail any, headers map[string]string) {
	for k, v := range headers {
		w.Header().Set(k, v)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if r != nil && strings.HasPrefix(r.URL.Path, "/v1/") {
		_ = enc.Encode(map[string]any{
			"error": map[string]any{
				"message": fmt.Sprint(detail),
				"type":    ErrType(status),
				"param":   nil,
				"code":    status,
			},
		})
		return
	}
	_ = enc.Encode(map[string]any{
		"detail": detail,
	})
}

// WriteJSON writes a JSON response with the given status code.
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(payload)
}

// Optional distinguishes between absent, null, and present JSON fields (used by PATCH).
type Optional[T any] struct {
	Set   bool
	Valid bool
	Value T
}

func (o *Optional[T]) UnmarshalJSON(data []byte) error {
	o.Set = true
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "null" {
		o.Valid = false
		return nil
	}
	var v T
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	o.Value = v
	o.Valid = true
	return nil
}

// ImageRequest mirrors Python app.py ImageRequest.
type ImageRequest struct {
	Prompt         string  `json:"prompt"`
	Model          string  `json:"model"`
	N              int     `json:"n"`
	Size           *string `json:"size"`
	AspectRatio    *string `json:"aspect_ratio"`
	ResponseFormat string  `json:"response_format"`
	Timeout        *int    `json:"timeout"`
	Extra          *string `json:"extra"`
	Image          any     `json:"image"`
	Images         []any   `json:"images"`
	Videos         []any   `json:"videos"`
	Audios         []any   `json:"audios"`
	Files          []any   `json:"files"`
	ReferenceImage *string `json:"reference_image"`
	Async          bool    `json:"async"`
}

// UnmarshalJSON enforces Pydantic's required non-null `prompt: str` field.
func (r *ImageRequest) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	pRaw, ok := raw["prompt"]
	if !ok || strings.TrimSpace(string(pRaw)) == "null" {
		return fmt.Errorf("prompt is required")
	}
	type alias ImageRequest
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*r = ImageRequest(a)
	return nil
}

// ApplyDefaults populates Python-equivalent defaults for ImageRequest.
func (r *ImageRequest) ApplyDefaults() {
	if r.Model == "" {
		r.Model = "muse-image"
	}
	if r.N == 0 {
		r.N = 1
	}
	if r.ResponseFormat == "" {
		r.ResponseFormat = "url"
	}
}

// Validate checks bounds matching Pydantic Field(ge=1, le=600) on timeout.
func (r *ImageRequest) Validate() error {
	if r.Timeout != nil && (*r.Timeout < 1 || *r.Timeout > 600) {
		return NewHTTPError(http.StatusUnprocessableEntity, "timeout must be between 1 and 600")
	}
	return nil
}

// VideoRequest mirrors Python app.py VideoRequest.
type VideoRequest struct {
	Prompt         string  `json:"prompt"`
	Model          string  `json:"model"`
	Duration       *int    `json:"duration"`
	Size           *string `json:"size"`
	AspectRatio    *string `json:"aspect_ratio"`
	Resolution     *string `json:"resolution"`
	Timeout        *int    `json:"timeout"`
	Extra          *string `json:"extra"`
	Image          any     `json:"image"`
	Images         []any   `json:"images"`
	Videos         []any   `json:"videos"`
	Audios         []any   `json:"audios"`
	Files          []any   `json:"files"`
	ImageURL       any     `json:"image_url"`
	ReferenceImage *string `json:"reference_image"`
}

// UnmarshalJSON enforces Pydantic's required non-null `prompt: str` field.
func (r *VideoRequest) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	pRaw, ok := raw["prompt"]
	if !ok || strings.TrimSpace(string(pRaw)) == "null" {
		return fmt.Errorf("prompt is required")
	}
	type alias VideoRequest
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*r = VideoRequest(a)
	return nil
}

func (r *VideoRequest) ApplyDefaults() {
	if r.Model == "" {
		r.Model = "muse-video"
	}
}

// ChatMessage mirrors Python app.py ChatMessage.
type ChatMessage struct {
	Role       string `json:"role"`
	Content    any    `json:"content"`
	Name       string `json:"name,omitempty"`
	ToolCallID string `json:"tool_call_id,omitempty"`
	ToolCalls  []any  `json:"tool_calls,omitempty"`
}

// ChatRequest mirrors Python app.py ChatRequest.
type ChatRequest struct {
	Model          string        `json:"model"`
	Messages       []ChatMessage `json:"messages"`
	Stream         bool          `json:"stream"`
	Temperature    *float64      `json:"temperature,omitempty"`
	MaxTokens      *int          `json:"max_tokens,omitempty"`
	Timeout        *int          `json:"timeout,omitempty"`
	Prompt         *string       `json:"prompt,omitempty"`
	ThreadID       *string       `json:"thread_id,omitempty"`
	AccountID      *string       `json:"account_id,omitempty"`
	ThreadTitle    *string       `json:"thread_title,omitempty"`
	SkipWebhook    bool          `json:"skip_webhook,omitempty"`
	Tools          []any         `json:"tools,omitempty"`
	ToolChoice     any           `json:"tool_choice,omitempty"`
	ResponseFormat any           `json:"response_format,omitempty"`
	StreamOptions  any           `json:"stream_options,omitempty"`
}

func (r *ChatRequest) ApplyDefaults() {
	if r.Model == "" {
		r.Model = "muse-spark"
	}
}

// ThreadRenameRequest mirrors Python app.py ThreadRenameRequest.
type ThreadRenameRequest struct {
	Title     string  `json:"title"`
	AccountID *string `json:"account_id,omitempty"`
	Timeout   *int    `json:"timeout,omitempty"`
}

// UnmarshalJSON enforces Pydantic's required non-null `title: str` field.
func (r *ThreadRenameRequest) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	tRaw, ok := raw["title"]
	if !ok || strings.TrimSpace(string(tRaw)) == "null" {
		return fmt.Errorf("title is required")
	}
	type alias ThreadRenameRequest
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*r = ThreadRenameRequest(a)
	return nil
}

// ApprovalDecideRequest mirrors Python app.py ApprovalDecideRequest.
type ApprovalDecideRequest struct {
	ApprovalID              *string `json:"approval_id,omitempty"`
	Decision                string  `json:"decision"`
	ExpectedMessageRevision *int    `json:"expected_message_revision,omitempty"`
	All                     bool    `json:"all"`
	AccountID               *string `json:"account_id,omitempty"`
	Timeout                 *int    `json:"timeout,omitempty"`
}

func (r *ApprovalDecideRequest) ApplyDefaults() {
	if r.Decision == "" {
		r.Decision = "allow_once"
	}
}

// ResponsesRequest mirrors Python app.py ResponsesRequest.
type ResponsesRequest struct {
	Model           string  `json:"model"`
	Input           any     `json:"input"`
	Instructions    *string `json:"instructions,omitempty"`
	Stream          bool    `json:"stream"`
	MaxOutputTokens *int    `json:"max_output_tokens,omitempty"`
	Timeout         *int    `json:"timeout,omitempty"`
	Tools           []any   `json:"tools,omitempty"`
	Store           *bool   `json:"store,omitempty"`
}

func (r *ResponsesRequest) ApplyDefaults() {
	if r.Model == "" {
		r.Model = "muse-spark"
	}
}

// AccountProxyInput mirrors Python app.py AccountProxy validation.
type AccountProxyInput struct {
	Server   string  `json:"server"`
	Username string  `json:"username"`
	Secret   *string `json:"password"`
}

// NormalizeAndValidate parses embedded URL credentials and validates server/username/secret.
func (p *AccountProxyInput) NormalizeAndValidate() error {
	raw := proxy.Config{
		Server:   p.Server,
		Username: p.Username,
	}
	if p.Secret != nil {
		raw.Password = *p.Secret
	}
	split, hadUserInfo, err := proxy.SplitProxyURLWithInfo(raw)
	if err != nil {
		return err
	}
	p.Server = split.Server
	p.Username = split.Username
	if p.Secret != nil || hadUserInfo {
		sec := split.Password
		p.Secret = &sec
	}

	norm, err := proxy.NormalizeServer(p.Server)
	if err != nil {
		return err
	}
	p.Server = norm

	if strings.Contains(p.Username, ":") {
		return fmt.Errorf("Proxy username cannot contain a colon or control characters")
	}
	for _, r := range p.Username {
		if r < 32 {
			return fmt.Errorf("Proxy username cannot contain a colon or control characters")
		}
		if r > 255 {
			return fmt.Errorf("Proxy credentials must use Latin-1 characters")
		}
	}
	if p.Secret != nil {
		for _, r := range *p.Secret {
			if r > 255 {
				return fmt.Errorf("Proxy credentials must use Latin-1 characters")
			}
		}
	}
	return nil
}

// ToConfig builds a *proxy.Config preserving existing secret when server+username are unchanged.
func (p *AccountProxyInput) ToConfig(previous *proxy.Config) (*proxy.Config, error) {
	if err := p.NormalizeAndValidate(); err != nil {
		return nil, NewHTTPError(http.StatusUnprocessableEntity, err.Error())
	}
	secVal := ""
	if p.Secret != nil {
		secVal = *p.Secret
	} else {
		if previous != nil && previous.Server == p.Server && previous.Username == p.Username {
			secVal = previous.Password
		} else if p.Username != "" {
			return nil, NewHTTPError(http.StatusBadRequest, "Enter the proxy password when changing its server or username")
		}
	}
	return &proxy.Config{
		Server:   p.Server,
		Username: p.Username,
		Password: secVal,
	}, nil
}

// FlexibleInt64Map mirrors Pydantic dict[str, int] coercion for JSON integers,
// whole-number floats, or integer strings.
type FlexibleInt64Map map[string]int64

func (m *FlexibleInt64Map) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		*m = nil
		return nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return err
	}
	out := make(map[string]int64, len(raw))
	for k, v := range raw {
		vt := bytes.TrimSpace(v)
		var n int64
		if err := json.Unmarshal(vt, &n); err == nil {
			out[k] = n
			continue
		}
		var f float64
		if err := json.Unmarshal(vt, &f); err == nil {
			if !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f && f >= math.MinInt64 && f <= math.MaxInt64 {
				out[k] = int64(f)
				continue
			}
			return fmt.Errorf("expires[%q] must be an integer", k)
		}
		var s string
		if err := json.Unmarshal(vt, &s); err == nil {
			if parsed, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
				out[k] = parsed
				continue
			}
			return fmt.Errorf("expires[%q] must be an integer", k)
		}
		return fmt.Errorf("expires[%q] must be an integer", k)
	}
	*m = out
	return nil
}

// AccountRequest mirrors Python app.py AccountRequest.
type AccountRequest struct {
	Label        string             `json:"label"`
	Cookies      map[string]string  `json:"cookies"`
	CookieHeader *string            `json:"cookie_header"`
	Batch        *string            `json:"batch"`
	Expires      FlexibleInt64Map   `json:"expires"`
	Proxy        *AccountProxyInput `json:"proxy"`
}

// AccountPatch mirrors Python app.py AccountPatch with 3-state Optional proxy.
type AccountPatch struct {
	Label   Optional[string]            `json:"label"`
	Enabled Optional[bool]              `json:"enabled"`
	Proxy   Optional[AccountProxyInput] `json:"proxy"`
}

// ProxyTestRequest mirrors Python app.py ProxyTestRequest.
type ProxyTestRequest struct {
	Proxy AccountProxyInput `json:"proxy"`
}

func (r *ProxyTestRequest) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw == nil {
		return errors.New("proxy test request must be a JSON object")
	}
	proxyRaw, ok := raw["proxy"]
	if !ok || bytes.Equal(bytes.TrimSpace(proxyRaw), []byte("null")) {
		return errors.New("proxy is required")
	}
	var p AccountProxyInput
	if err := json.Unmarshal(proxyRaw, &p); err != nil {
		return err
	}
	if err := p.NormalizeAndValidate(); err != nil {
		return err
	}
	r.Proxy = p
	return nil
}
