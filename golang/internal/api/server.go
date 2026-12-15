package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"muse2api/internal/config"
	"muse2api/internal/engine"
	"muse2api/internal/store"
	"muse2api/internal/timing"
	"muse2api/internal/webhook"
)

// Server wraps the HTTP router, Runner, and admin/daemon state.
type Server struct {
	Cfg      *config.Config
	Store    *store.Store
	Engine   *engine.MuseEngine
	Runner   *Runner
	Webhooks *webhook.Manager
	BaseDir  string

	Router chi.Router

	imageTaskMu sync.Mutex

	proxyReceiptMu sync.Mutex
	proxyReceipts  map[string]proxyTestReceipt

	keepaliveRunMu sync.Mutex
	keepaliveMu    sync.Mutex
	keepaliveState KeepaliveState

	updateMu    sync.Mutex
	updateCache updateCacheEntry

	repoSlug          string
	repoRef           string
	repoURL           string
	managedDeployment bool

	// Optional test hooks for chat/RPC handlers (nil in production).
	TestChatStreamFn      func(ctx context.Context, params ChatStreamParams, onChunk func(string) error) error
	TestRenameThreadFn    func(ctx context.Context, cookies map[string]string, threadID, title string, expires map[string]int64, timeout time.Duration, accountID string) (map[string]any, error)
	TestListApprovalsFn   func(ctx context.Context, cookies map[string]string, expires map[string]int64, timeout time.Duration, accountID string) ([]map[string]any, error)
	TestDecideApprovalsFn func(ctx context.Context, cookies map[string]string, approvalID, decision string, expectedRev *int, decideAll bool, expires map[string]int64, timeout time.Duration, accountID string) (map[string]any, error)
}

type proxyTestReceipt struct {
	Identity string
	At       time.Time
	Result   map[string]any
}

type KeepaliveState struct {
	Running    bool           `json:"running"`
	LastRun    *int64         `json:"last_run"`
	LastResult map[string]any `json:"last_result"`
	NextRun    *int64         `json:"next_run"`
}

type updateCacheEntry struct {
	TS   time.Time
	Data map[string]any
}

var repoSlugRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// NewServer builds a Server with all routes mounted.
func NewServer(cfg *config.Config, st *store.Store, eng *engine.MuseEngine, qp *timing.QueuePolicy, baseDir string) *Server {
	if baseDir == "" {
		baseDir = cfg.BaseDir
	}
	repoSlug := ""
	if cfg != nil {
		repoSlug = strings.TrimSpace(cfg.Repository)
	}
	if repoSlug == "" {
		repoSlug = strings.TrimSpace(os.Getenv("MUSE2API_REPOSITORY"))
	}
	if repoSlug == "" || !repoSlugRe.MatchString(repoSlug) {
		repoSlug = "czg86389-hub/muse2api"
	}
	repoRef := ""
	if cfg != nil {
		repoRef = strings.TrimSpace(cfg.RepoRef)
	}
	if repoRef == "" {
		repoRef = strings.TrimSpace(os.Getenv("MUSE2API_REPO_REF"))
	}
	if repoRef == "" {
		repoRef = "main"
	}
	managedDeployment := os.Getenv("MUSE2API_MANAGED_DEPLOYMENT") == "1"
	if cfg != nil && cfg.ManagedDeployment {
		managedDeployment = true
	}
	s := &Server{
		Cfg:               cfg,
		Store:             st,
		Engine:            eng,
		Runner:            NewRunner(cfg, st, eng, qp),
		Webhooks:          webhook.NewManager(st, eng, webhook.NewDispatcher()),
		BaseDir:           baseDir,
		proxyReceipts:     make(map[string]proxyTestReceipt),
		repoSlug:          repoSlug,
		repoRef:           repoRef,
		repoURL:           "https://github.com/" + repoSlug,
		managedDeployment: managedDeployment,
	}
	s.Router = s.buildRouter()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.Router.ServeHTTP(w, r)
}

func (s *Server) buildRouter() chi.Router {
	r := chi.NewRouter()
	r.Use(corsMiddleware)
	r.NotFound(s.handleSPANotFound)
	r.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		WriteError(w, r, http.StatusMethodNotAllowed, "Method Not Allowed", nil)
	})

	// Static SPA & Health (no auth)
	r.Get("/", s.handleSPAIndex)
	r.Get("/admin", s.handleAdminRedirect)
	r.Get("/healthz", s.handleHealthz)
	r.Get("/readyz", s.handleReadyz)

	// Public media & helper downloads (no auth, matching Python app.py)
	r.Get("/v1/media/{name}", s.handleGetMedia)
	r.Get("/v1/media/{name}/thumbnail", s.handleGetMediaThumbnail)
	r.Get("/admin/cookie-helper", s.handleCookieHelper)
	r.Get("/admin/extension", s.handleExtensionZip)
	r.Get("/admin/extension/files", s.handleExtensionFiles)
	r.Get("/admin/update/check", s.handleCheckUpdate)
	r.Get("/admin/repo/status", s.handleCheckUpdate)

	// Authenticated /v1/* & /admin/* routes
	r.Group(func(pr chi.Router) {
		pr.Use(s.authMiddleware)

		// Models
		pr.Get("/v1/models", s.handleModels)

		// Chat / Responses / Anthropic Messages
		pr.Post("/v1/chat/completions", s.handleChatCompletions)
		pr.Post("/v1/responses", s.handleResponses)
		pr.Post("/v1/messages", s.handleAnthropicMessages)

		// HatchRpc Threads & Approvals
		pr.Post("/v1/threads/{thread_id}/rename", s.handleRenameThread)
		pr.Get("/v1/approvals", s.handleListApprovals)
		pr.Post("/v1/approvals/decide", s.handleDecideApprovals)

		// Images
		pr.Post("/v1/images/generations", s.handleImagesGenerations)
		pr.Post("/v1/images/edits", s.handleImagesEdits)
		pr.Post("/v1/images/tasks", s.handleCreateImageTask)
		pr.Get("/v1/images/tasks/{task_id}", s.handleGetImageTask)

		// Videos
		pr.Post("/v1/videos", s.handleCreateVideo)
		pr.Post("/v1/videos/generations", s.handleCreateVideo)
		pr.Get("/v1/videos/{task_id}", s.handleGetVideo)
		pr.Get("/v1/videos/generations/{task_id}", s.handleGetVideo)
		pr.Get("/v1/videos/{task_id}/content", s.handleGetVideoContent)
		pr.Head("/v1/videos/{task_id}/content", s.handleGetVideoContent)

		// Admin overview & settings
		pr.Get("/admin/status", s.handleAdminStatus)
		pr.Get("/admin/generation-queue", s.handleGetGenerationQueue)
		pr.Put("/admin/generation-queue", s.handleSaveGenerationQueue)
		pr.Get("/admin/apikey", s.handleGetAPIKey)
		pr.Post("/admin/apikey/rotate", s.handleRotateAPIKey)

		// Admin accounts
		pr.Get("/admin/accounts", s.handleListAccounts)
		pr.Post("/admin/accounts", s.handleAddAccount)
		pr.Patch("/admin/accounts/{aid}", s.handlePatchAccount)
		pr.Delete("/admin/accounts/{aid}", s.handleDeleteAccount)
		pr.Post("/admin/accounts/{aid}/proxy/test", s.handleTestAccountProxy)
		pr.Post("/admin/accounts/{aid}/webhook", s.handleSaveAccountWebhook)
		pr.Post("/admin/accounts/{aid}/webhook/test", s.handleTestAccountWebhook)
		pr.Get("/admin/webhooks/status", s.handleWebhooksStatus)
		pr.Post("/admin/accounts/{aid}/test", s.handleTestAccount)
		pr.Post("/admin/accounts/{aid}/relogin", s.handleTestAccount)
		pr.Post("/admin/accounts/{aid}/cookies", s.handleUpdateAccountCookies)
		pr.Post("/admin/relogin", s.handleRelogin)
		pr.Post("/admin/accounts/{aid}/quota", s.handleQueryAccountQuota)
		pr.Post("/admin/quota", s.handleQueryAnyQuota)

		// Admin keepalive
		pr.Post("/admin/accounts/keepalive", s.handleTriggerKeepaliveAll)
		pr.Post("/admin/accounts/{aid}/keepalive", s.handleTriggerKeepaliveSingle)
		pr.Get("/admin/keepalive/status", s.handleKeepaliveStatus)

		// Admin tasks & media
		pr.Get("/admin/tasks", s.handleAdminTasks)
		pr.Delete("/admin/tasks/{tid}", s.handleDeleteTask)
		pr.Post("/admin/tasks/clear", s.handleClearTasks)
		pr.Get("/admin/media", s.handleAdminMedia)
		pr.Post("/admin/media/delete", s.handleDeleteMediaBatch)
		pr.Delete("/admin/media/{name}", s.handleDeleteSingleMedia)

		// Admin repo / upgrade
		pr.Post("/admin/update/upgrade", s.handleUpgradeNow)
		pr.Post("/admin/repo/pull", s.handleUpgradeNow)
		pr.Post("/admin/repo/push", s.handleRepoPush)
	})

	return r
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		w.Header().Set("Access-Control-Expose-Headers", "*")
		w.Header().Set("Access-Control-Max-Age", "600")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiKey := s.Cfg.APIKey()
		if apiKey == "" {
			next.ServeHTTP(w, r)
			return
		}
		token := ""
		if xk := strings.TrimSpace(r.Header.Get("x-api-key")); xk != "" {
			token = xk
		} else if authz := r.Header.Get("Authorization"); len(authz) > 7 && strings.EqualFold(authz[:7], "bearer ") {
			token = strings.TrimSpace(authz[7:])
		}
		if token == "" || token != apiKey {
			WriteError(w, r, http.StatusUnauthorized, "API key 无效或缺失 (需提供 x-api-key 或 Authorization: Bearer)", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"time":   time.Now().Unix(),
	})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	accs := 0
	for _, a := range s.Store.ListAccounts() {
		if accountEnabled(a) {
			accs++
		}
	}
	status := "no_account"
	if accs > 0 {
		status = "ready"
	}
	running := s.Engine != nil && s.Engine.IsBrowserRunning()
	WriteJSON(w, http.StatusOK, map[string]any{
		"status":          status,
		"accounts":        accs,
		"browser_running": running,
	})
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   Models,
	})
}

func (s *Server) frontendDistDir() string {
	primary := filepath.Join(s.BaseDir, "frontend", "dist")
	if st, err := os.Stat(filepath.Join(primary, "index.html")); err == nil && !st.IsDir() {
		return primary
	}
	alt := filepath.Join(s.BaseDir, "..", "frontend", "dist")
	if st, err := os.Stat(filepath.Join(alt, "index.html")); err == nil && !st.IsDir() {
		return alt
	}
	return primary
}

func (s *Server) handleAdminRedirect(w http.ResponseWriter, r *http.Request) {
	target := "/"
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	http.Redirect(w, r, target, http.StatusFound)
}

func (s *Server) handleSPAIndex(w http.ResponseWriter, r *http.Request) {
	indexPath := filepath.Join(s.frontendDistDir(), "index.html")
	data, err := os.ReadFile(indexPath)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "<!doctype html><meta charset=utf-8><body style='font-family:system-ui;padding:40px'><h2>Muse2API</h2><p>Frontend bundle (frontend/dist/index.html) is not built yet.</p></body>")
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleSPANotFound(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) ||
		strings.HasPrefix(p, "/v1/") || p == "/v1" ||
		strings.HasPrefix(p, "/admin/") || p == "/admin" {
		WriteError(w, r, http.StatusNotFound, "Not Found", nil)
		return
	}

	cleaned := path.Clean("/" + p)
	rel := strings.TrimPrefix(cleaned, "/")
	distDir := s.frontendDistDir()

	if rel != "" && rel != "." {
		candidate := filepath.Join(distDir, filepath.FromSlash(rel))
		absDist, errDist := filepath.Abs(distDir)
		absCand, errCand := filepath.Abs(candidate)
		if errDist == nil && errCand == nil && strings.HasPrefix(absCand, absDist+string(os.PathSeparator)) {
			if st, err := os.Stat(absCand); err == nil && !st.IsDir() {
				if strings.HasPrefix(cleaned, "/assets/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				}
				http.ServeFile(w, r, absCand)
				return
			}
		}
		if strings.HasPrefix(cleaned, "/assets/") {
			WriteError(w, r, http.StatusNotFound, "Not Found", nil)
			return
		}
	}

	s.handleSPAIndex(w, r)
}

// ---- shared helpers ----

func (s *Server) publicBase() string {
	return strings.TrimRight(s.Cfg.PublicBase, "/")
}

func (s *Server) mediaURL(name string) string {
	base := s.publicBase()
	if base != "" {
		return base + "/v1/media/" + name
	}
	return "/v1/media/" + name
}

func (s *Server) chatUsage(prompt, completion string) map[string]int {
	if !s.Cfg.EstimateUsage {
		return map[string]int{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}
	}
	p := EstimateTokens(prompt)
	c := EstimateTokens(completion)
	return map[string]int{"prompt_tokens": p, "completion_tokens": c, "total_tokens": p + c}
}

func (s *Server) applyUsageHeaders(w http.ResponseWriter, extra map[string]string) {
	for k, v := range extra {
		w.Header().Set(k, v)
	}
	if s.Cfg.EstimateUsage {
		w.Header().Set("X-Muse2api-Usage", "estimated")
	}
}

func (s *Server) prepareReferenceImages(ctx context.Context, images []string) ([]string, error) {
	if len(images) == 0 {
		return nil, nil
	}
	var sess *engine.WorkerSession
	if s.Engine != nil {
		sess = s.Engine.NewSession(nil, false)
	} else {
		sess = engine.New(s.Cfg).NewSession(nil, false)
	}
	prepared := make([]string, 0, len(images))
	totalBytes := 0
	for idx, img := range images {
		data, mimeType, err := sess.NormalizeReference(ctx, img)
		if err != nil {
			return nil, NewHTTPError(http.StatusBadRequest, fmt.Sprintf("images[%d]: %v", idx, err))
		}
		totalBytes += len(data)
		if totalBytes > engine.MaxReferenceTotalBytes {
			return nil, NewHTTPError(http.StatusBadRequest, fmt.Sprintf("参考素材总大小超过 %d MiB 限制", engine.MaxReferenceTotalBytes/(1024*1024)))
		}
		prepared = append(prepared, "data:"+mimeType+";base64,"+base64.StdEncoding.EncodeToString(data))
	}
	return prepared, nil
}

func decodeJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return NewHTTPError(http.StatusUnprocessableEntity, "empty request body")
	}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return NewHTTPError(http.StatusUnprocessableEntity, "请求参数校验失败："+err.Error())
	}
	return nil
}

// isGenerationError matches Python's MuseGenerationError hierarchy, which includes
// MuseServiceBusyError, MuseModelRefusalError, RefImageSafetyError, MuseProxyError,
// MuseSessionUnavailable, GenerationCancelledError, and MuseCancelledError.
func isGenerationError(err error) bool {
	var genErr *engine.MuseGenerationError
	var busyErr *engine.MuseServiceBusyError
	var refErr *engine.MuseModelRefusalError
	var safetyErr *engine.RefImageSafetyError
	var proxyErr *engine.MuseProxyError
	var sessionErr *engine.MuseSessionUnavailable
	var engCancelErr *engine.GenerationCancelledError
	var cancelErr *MuseCancelledError
	return errors.As(err, &genErr) || errors.As(err, &busyErr) || errors.As(err, &refErr) ||
		errors.As(err, &safetyErr) || errors.As(err, &proxyErr) || errors.As(err, &sessionErr) ||
		errors.As(err, &engCancelErr) || errors.As(err, &cancelErr)
}

func writeHTTPError(w http.ResponseWriter, r *http.Request, err error) {
	var he *HTTPError
	if errors.As(err, &he) {
		WriteError(w, r, he.Status, he.Detail, he.Headers)
		return
	}
	var valErr *engine.ValidationError
	if errors.As(err, &valErr) {
		WriteError(w, r, http.StatusBadRequest, valErr.Error(), nil)
		return
	}
	var authErr *engine.MuseAuthError
	if errors.As(err, &authErr) {
		WriteError(w, r, http.StatusUnauthorized, authErr.Error(), nil)
		return
	}
	if isGenerationError(err) {
		WriteError(w, r, http.StatusBadGateway, err.Error(), nil)
		return
	}
	WriteError(w, r, http.StatusInternalServerError, err.Error(), nil)
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// marshalJSONNoEscape encodes v to compact JSON without HTML-escaping '<', '>', or '&',
// matching Python's json.dumps(..., ensure_ascii=False).
func marshalJSONNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func writeSSEData(w http.ResponseWriter, flusher http.Flusher, obj any) {
	b, _ := marshalJSONNoEscape(obj)
	_, _ = w.Write([]byte("data: "))
	_, _ = w.Write(b)
	_, _ = w.Write([]byte("\n\n"))
	if flusher != nil {
		flusher.Flush()
	}
}

func writeSSEEvent(w http.ResponseWriter, flusher http.Flusher, event string, obj any) {
	b, _ := marshalJSONNoEscape(obj)
	_, _ = w.Write([]byte("event: " + event + "\ndata: "))
	_, _ = w.Write(b)
	_, _ = w.Write([]byte("\n\n"))
	if flusher != nil {
		flusher.Flush()
	}
}

func setSSEHeaders(w http.ResponseWriter, contentType string) {
	if contentType == "" {
		contentType = "text/event-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Connection", "keep-alive")
}

func paceText(ctx context.Context, text string, chunkSize int, delay time.Duration, emit func(string)) {
	if text == "" {
		return
	}
	runes := []rune(text)
	if len(runes) <= 3 || delay <= 0 {
		emit(text)
		return
	}
	for i := 0; i < len(runes); i += chunkSize {
		end := i + chunkSize
		if end > len(runes) {
			end = len(runes)
		}
		emit(string(runes[i:end]))
		if end < len(runes) {
			t := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
		}
	}
}

func (s *Server) safeChatStream(ctx context.Context, params ChatStreamParams, onChunk func(string) error) error {
	if s.TestChatStreamFn != nil {
		return s.TestChatStreamFn(ctx, params, onChunk)
	}
	return s.Runner.SafeChatStream(ctx, params, onChunk)
}

func (s *Server) safeRenameThread(ctx context.Context, cookies map[string]string, threadID, title string, expires map[string]int64, timeout time.Duration, accountID string) (map[string]any, error) {
	if s.TestRenameThreadFn != nil {
		return s.TestRenameThreadFn(ctx, cookies, threadID, title, expires, timeout, accountID)
	}
	return s.Runner.SafeRenameThread(ctx, cookies, threadID, title, expires, timeout, accountID)
}

func (s *Server) safeListApprovals(ctx context.Context, cookies map[string]string, expires map[string]int64, timeout time.Duration, accountID string) ([]map[string]any, error) {
	if s.TestListApprovalsFn != nil {
		return s.TestListApprovalsFn(ctx, cookies, expires, timeout, accountID)
	}
	return s.Runner.SafeListApprovals(ctx, cookies, expires, timeout, accountID)
}

func (s *Server) safeDecideApprovals(ctx context.Context, cookies map[string]string, approvalID, decision string, expectedRev *int, decideAll bool, expires map[string]int64, timeout time.Duration, accountID string) (map[string]any, error) {
	if s.TestDecideApprovalsFn != nil {
		return s.TestDecideApprovalsFn(ctx, cookies, approvalID, decision, expectedRev, decideAll, expires, timeout, accountID)
	}
	return s.Runner.SafeDecideApprovals(ctx, cookies, approvalID, decision, expectedRev, decideAll, expires, timeout, accountID)
}

func logWarn(format string, args ...any) {
	log.Printf("[WARN] muse2api: "+format, args...)
}

// decodeURLParam returns the decoded path parameter, handling chi's RawPath behavior
// when percent-encoded characters like %23 (#) or %5C (\) appear in the request path.
func decodeURLParam(r *http.Request, key string) (string, error) {
	val := chi.URLParam(r, key)
	if r != nil && r.URL != nil && r.URL.RawPath != "" {
		return url.PathUnescape(val)
	}
	return val, nil
}
