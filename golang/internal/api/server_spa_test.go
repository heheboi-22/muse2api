package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"muse2api/internal/config"
	"muse2api/internal/store"
)

func TestSPAServingAndFallback(t *testing.T) {
	tmp := t.TempDir()
	distDir := filepath.Join(tmp, "frontend", "dist")
	assetsDir := filepath.Join(distDir, "assets")
	if err := os.MkdirAll(assetsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(distDir, "index.html"), []byte("<!doctype html><html><body>MUSE2API_SPA</body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assetsDir, "app-abc123.js"), []byte("console.log('ok');"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Load()
	cfg.BaseDir = tmp
	cfg.SetAPIKey("")
	_ = cfg.EnsureDirs()
	st := store.New(cfg)
	srv := NewServer(cfg, st, nil, nil, tmp)

	// 1. Root serves index.html with no-store
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /: want 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "MUSE2API_SPA") {
		t.Fatalf("GET /: expected SPA html, got %q", rec.Body.String())
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("GET /: expected no-store Cache-Control, got %q", rec.Header().Get("Cache-Control"))
	}

	// 2. /admin redirects to /
	req = httptest.NewRequest(http.MethodGet, "/admin", nil)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/" {
		t.Fatalf("GET /admin: want 302 -> /, got %d -> %q", rec.Code, rec.Header().Get("Location"))
	}

	// 3. Static asset under /assets/ gets immutable cache
	req = httptest.NewRequest(http.MethodGet, "/assets/app-abc123.js", nil)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /assets/app-abc123.js: want 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("GET /assets/*: expected immutable Cache-Control, got %q", rec.Header().Get("Cache-Control"))
	}

	// 4. Deep SPA route falls back to index.html
	req = httptest.NewRequest(http.MethodGet, "/webhooks", nil)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "MUSE2API_SPA") {
		t.Fatalf("GET /webhooks: want 200 SPA fallback, got %d %q", rec.Code, rec.Body.String())
	}

	// 5. Missing API route under /admin/ returns JSON 404 (not index.html)
	req = httptest.NewRequest(http.MethodGet, "/admin/does-not-exist", nil)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /admin/does-not-exist: want 404, got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "MUSE2API_SPA") {
		t.Fatalf("GET /admin/does-not-exist: should not return SPA HTML")
	}

	// 6. Missing asset under /assets/ returns 404
	req = httptest.NewRequest(http.MethodGet, "/assets/missing.js", nil)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /assets/missing.js: want 404, got %d", rec.Code)
	}
}
