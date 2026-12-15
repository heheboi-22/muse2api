package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadDotenvAndPrecedence(t *testing.T) {
	dir := t.TempDir()
	envContent := strings.Join([]string{
		"# comment",
		"MUSE2API_PORT=19999",
		`MUSE2API_KEY="from_dotenv"`,
		"MUSE2API_ESTIMATE_USAGE=1",
		"MUSE2API_TOOL_PROTOCOL=1",
		"MUSE2API_VIDEO_HEDGE=0",
		"MUSE2API_DOWNLOAD_TEMP_TTL=100",
		"MUSE2API_CONCURRENCY=0",
		"MUSE2API_BUSY_RETRIES=5",
		"MUSE2API_BUSY_RETRY_DELAY=12.5",
		"MUSE2API_REPOSITORY=heheboi-22/muse2api",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(envContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// OS env must take precedence over .env
	t.Setenv("MUSE2API_HOME", dir)
	t.Setenv("MUSE2API_PORT", "18777")
	// Clear keys we want loaded from .env
	for _, k := range []string{
		"MUSE2API_KEY", "MUSE2API_ESTIMATE_USAGE", "MUSE2API_TOOL_PROTOCOL",
		"MUSE2API_VIDEO_HEDGE", "MUSE2API_DOWNLOAD_TEMP_TTL", "MUSE2API_CONCURRENCY",
		"MUSE2API_BUSY_RETRIES", "MUSE2API_BUSY_RETRY_DELAY", "MUSE2API_REPOSITORY",
	} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}

	cfg := Load()
	if cfg.Port != 18777 {
		t.Fatalf("expected OS env port 18777, got %d", cfg.Port)
	}
	if cfg.APIKey() != "from_dotenv" {
		t.Fatalf("expected api key from dotenv, got %q", cfg.APIKey())
	}
	if !cfg.EstimateUsage {
		t.Fatalf("expected EstimateUsage=true")
	}
	if !cfg.ToolProtocol {
		t.Fatalf("expected ToolProtocol=true")
	}
	if cfg.VideoHedge {
		t.Fatalf("expected VideoHedge=false")
	}
	if cfg.DownloadTempTTL != 600 {
		t.Fatalf("expected DownloadTempTTL clamped to 600, got %d", cfg.DownloadTempTTL)
	}
	if cfg.MaxConcurrency != 1 {
		t.Fatalf("expected MaxConcurrency clamped to 1, got %d", cfg.MaxConcurrency)
	}
	if cfg.BusyRetries != 5 || cfg.BusyRetryDelay != 12.5 {
		t.Fatalf("unexpected busy retry config: %d / %v", cfg.BusyRetries, cfg.BusyRetryDelay)
	}
	if cfg.Repository != "heheboi-22/muse2api" {
		t.Fatalf("expected repository heheboi-22/muse2api, got %q", cfg.Repository)
	}
}

func TestPersistEnvAtomic(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MUSE2API_HOME", dir)
	cfg := Load()

	if err := os.WriteFile(cfg.EnvFile(), []byte("# header\nMUSE2API_KEY=old\nOTHER=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cfg.PersistEnv("MUSE2API_KEY", "m2a_new"); err != nil {
		t.Fatalf("PersistEnv update failed: %v", err)
	}
	if err := cfg.PersistEnv("NEW_VAR", "hello"); err != nil {
		t.Fatalf("PersistEnv append failed: %v", err)
	}

	raw, err := os.ReadFile(cfg.EnvFile())
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	want := "# header\nMUSE2API_KEY=m2a_new\nOTHER=1\nNEW_VAR=hello\n"
	if got != want {
		t.Fatalf("unexpected .env content:\ngot:\n%s\nwant:\n%s", got, want)
	}
}
