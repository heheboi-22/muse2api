package config

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

var repoNameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// Config holds all runtime configuration matching Python config.py + app.py env vars 1:1.
type Config struct {
	mu sync.RWMutex

	BaseDir string
	Host    string
	Port    int

	// Browser
	Chromium    string
	CDPPort     int
	HomeDir     string
	ExtraPath   string
	SiteURL     string
	LoginWait   int
	ProfileRoot string

	// Auth & Network
	apiKey      string
	PublicBase  string
	CORSOrigins string

	// Generation & Concurrency
	ImageTimeout   int
	VideoTimeout   int
	ChatTimeout    int
	MaxConcurrency int

	// Feature Flags
	RefImageLocalFiles        bool
	RefImagePrivateFetch      bool
	ToolProtocol              bool
	EstimateUsage             bool
	KeepaliveDisabledAccounts bool

	// Storage Cleanup
	DownloadTempTTL    int
	MediaRetentionDays int

	// Retry & Video Hedge (from app.py)
	BusyRetries           int
	BusyRetryDelay        float64
	BusyRetryMinRemaining float64
	VideoHedge            bool
	VideoHedgeWindow      float64
	VideoHedgeLeaseTimeout float64

	// Updater / Repo (from app.py)
	Repository        string
	RepoRef           string
	ManagedDeployment bool
	BuildSHA          string
	GitHubToken       string
}

// DefaultBaseDir resolves the repository root containing admin.html if available,
// falling back to the current working directory.
func DefaultBaseDir() string {
	cwd, err := os.Getwd()
	if err != nil {
		return "."
	}
	if fileExists(filepath.Join(cwd, "admin.html")) {
		return cwd
	}
	parent := filepath.Dir(cwd)
	if parent != cwd && fileExists(filepath.Join(parent, "admin.html")) {
		return parent
	}
	return cwd
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

// LoadDotenv reads <baseDir>/.env and sets environment variables that are not already present in the OS environment.
func LoadDotenv(baseDir string) {
	envPath := filepath.Join(baseDir, ".env")
	f, err := os.Open(envPath)
	if err != nil {
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		s := strings.TrimSpace(scanner.Text())
		if s == "" || strings.HasPrefix(s, "#") || !strings.Contains(s, "=") {
			continue
		}
		k, v, ok := strings.Cut(s, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), "'\"")
		if k == "" {
			continue
		}
		if _, exists := os.LookupEnv(k); !exists {
			_ = os.Setenv(k, v)
		}
	}
}

// ReadDotenvKey reads a single key directly from <baseDir>/.env without mutating OS env.
func ReadDotenvKey(baseDir, key string) string {
	envPath := filepath.Join(baseDir, ".env")
	f, err := os.Open(envPath)
	if err != nil {
		return ""
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		s := strings.TrimSpace(scanner.Text())
		if s == "" || strings.HasPrefix(s, "#") || !strings.Contains(s, "=") {
			continue
		}
		k, v, ok := strings.Cut(s, "=")
		if !ok {
			continue
		}
		if strings.TrimSpace(k) == key {
			return strings.Trim(strings.TrimSpace(v), "'\"")
		}
	}
	return ""
}

// Load creates a Config from environment variables, loading <baseDir>/.env first (without overriding OS env).
func Load() *Config {
	baseDir := os.Getenv("MUSE2API_HOME")
	if baseDir == "" {
		baseDir = DefaultBaseDir()
	}
	LoadDotenv(baseDir)

	userHome, err := os.UserHomeDir()
	if err != nil || userHome == "" {
		userHome = os.Getenv("HOME")
	}

	repo := strings.TrimSpace(envStr("MUSE2API_REPOSITORY", "czg86389-hub/muse2api"))
	if !repoNameRe.MatchString(repo) {
		repo = "czg86389-hub/muse2api"
	}

	ghToken := strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	if ghToken == "" {
		ghToken = strings.TrimSpace(ReadDotenvKey(baseDir, "GITHUB_TOKEN"))
	}

	c := &Config{
		BaseDir: baseDir,
		Host:    envStr("MUSE2API_HOST", "0.0.0.0"),
		Port:    envInt("MUSE2API_PORT", 18610),

		Chromium:    DetectChromium(),
		CDPPort:     envInt("MUSE2API_CDP_PORT", 19210),
		HomeDir:     envStr("MUSE2API_HOME_DIR", userHome),
		ExtraPath:   envStr("MUSE2API_EXTRA_PATH", "/snap/bin"),
		SiteURL:     envStr("MUSE2API_SITE", "https://muse.ai/"),
		LoginWait:   envInt("MUSE2API_LOGIN_WAIT", 60),
		ProfileRoot: envStr("MUSE2API_PROFILE_ROOT", filepath.Join(userHome, "muse2api-profiles")),

		apiKey:      envStr("MUSE2API_KEY", ""),
		PublicBase:  envStr("MUSE2API_PUBLIC_BASE", ""),
		CORSOrigins: envStr("MUSE2API_CORS_ORIGINS", "https://muse.ai,https://www.muse.ai"),

		ImageTimeout:   envInt("MUSE2API_IMAGE_TIMEOUT", 240),
		VideoTimeout:   envInt("MUSE2API_VIDEO_TIMEOUT", 600),
		ChatTimeout:    envInt("MUSE2API_CHAT_TIMEOUT", 300),
		MaxConcurrency: max(1, envInt("MUSE2API_CONCURRENCY", 8)),

		RefImageLocalFiles:        strings.TrimSpace(envStr("MUSE2API_REF_IMAGE_LOCAL_FILES", "0")) == "1",
		RefImagePrivateFetch:      strings.TrimSpace(envStr("MUSE2API_REF_IMAGE_PRIVATE_FETCH", "0")) == "1",
		ToolProtocol:              strings.TrimSpace(envStr("MUSE2API_TOOL_PROTOCOL", "0")) != "0",
		EstimateUsage:             strings.TrimSpace(envStr("MUSE2API_ESTIMATE_USAGE", "0")) == "1",
		KeepaliveDisabledAccounts: strings.TrimSpace(envStr("MUSE2API_KEEPALIVE_DISABLED_ACCOUNTS", "0")) != "0",

		DownloadTempTTL:    max(600, envInt("MUSE2API_DOWNLOAD_TEMP_TTL", 7200)),
		MediaRetentionDays: max(0, envInt("MUSE2API_MEDIA_RETENTION_DAYS", 0)),

		BusyRetries:            max(0, envInt("MUSE2API_BUSY_RETRIES", 3)),
		BusyRetryDelay:         maxFloat(0, envFloat("MUSE2API_BUSY_RETRY_DELAY", 20.0)),
		BusyRetryMinRemaining:  maxFloat(0, envFloat("MUSE2API_BUSY_RETRY_MIN_REMAINING", 180.0)),
		VideoHedge:             strings.TrimSpace(envStr("MUSE2API_VIDEO_HEDGE", "1")) != "0",
		VideoHedgeWindow:       maxFloat(0, envFloat("MUSE2API_VIDEO_HEDGE_WINDOW", 1200.0)),
		VideoHedgeLeaseTimeout: maxFloat(0.1, envFloat("MUSE2API_VIDEO_HEDGE_LEASE_TIMEOUT", 5.0)),

		Repository:        repo,
		RepoRef:           strings.TrimSpace(envStr("MUSE2API_REPO_REF", "main")),
		ManagedDeployment: strings.TrimSpace(envStr("MUSE2API_MANAGED_DEPLOYMENT", "0")) == "1",
		BuildSHA:          strings.TrimSpace(envStr("MUSE2API_BUILD_SHA", "")),
		GitHubToken:       ghToken,
	}
	if c.RepoRef == "" {
		c.RepoRef = "main"
	}
	return c
}

// DetectChromium mirrors config.py _detect_chromium().
func DetectChromium() string {
	configured := strings.TrimSpace(os.Getenv("MUSE2API_CHROMIUM"))
	if configured != "" {
		if fileExists(configured) {
			return configured
		}
		if _, err := exec.LookPath(configured); err == nil {
			return configured
		}
	}
	candidates := []string{
		"/usr/bin/chromium",
		"/usr/bin/chromium-browser",
		"/snap/bin/chromium",
		"/usr/bin/google-chrome",
		"/usr/bin/google-chrome-stable",
		"chromium",
		"chromium-browser",
		"google-chrome",
		"chrome",
		`C:\Program Files\Google\Chrome\Application\chrome.exe`,
		`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
		`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
	}
	for _, c := range candidates {
		if fileExists(c) {
			return c
		}
		if _, err := exec.LookPath(c); err == nil {
			return c
		}
	}
	if configured != "" {
		return configured
	}
	return "chromium"
}

func (c *Config) APIKey() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.apiKey
}

func (c *Config) SetAPIKey(key string) {
	c.mu.Lock()
	c.apiKey = key
	c.mu.Unlock()
}

func (c *Config) DataDir() string       { return filepath.Join(c.BaseDir, "data") }
func (c *Config) MediaDir() string      { return filepath.Join(c.DataDir(), "media") }
func (c *Config) ThumbnailsDir() string { return filepath.Join(c.DataDir(), "thumbnails") }
func (c *Config) DownloadDir() string   { return filepath.Join(c.DataDir(), "downloads") }
func (c *Config) ProfileDir() string    { return filepath.Join(c.ProfileRoot, "generate") }
func (c *Config) AccountsFile() string  { return filepath.Join(c.DataDir(), "accounts.json") }
func (c *Config) TasksFile() string     { return filepath.Join(c.DataDir(), "tasks.json") }
func (c *Config) EnvFile() string       { return filepath.Join(c.BaseDir, ".env") }

func (c *Config) EnsureDirs() error {
	dirs := []string{
		c.BaseDir,
		c.DataDir(),
		c.MediaDir(),
		c.DownloadDir(),
		c.ProfileDir(),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	return nil
}

// PersistEnv atomically updates or appends KEY=VALUE in <BaseDir>/.env.
func (c *Config) PersistEnv(key, value string) error {
	envPath := c.EnvFile()
	if err := os.MkdirAll(filepath.Dir(envPath), 0o755); err != nil {
		return err
	}

	var lines []string
	found := false
	if raw, err := os.ReadFile(envPath); err == nil {
		existing := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
		// Drop trailing empty line caused by final newline so we don't accumulate blanks.
		if len(existing) > 0 && existing[len(existing)-1] == "" {
			existing = existing[:len(existing)-1]
		}
		for _, line := range existing {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
				if k, _, ok := strings.Cut(trimmed, "="); ok && strings.TrimSpace(k) == key {
					lines = append(lines, fmt.Sprintf("%s=%s", key, value))
					found = true
					continue
				}
			}
			lines = append(lines, line)
		}
	}
	if !found {
		lines = append(lines, fmt.Sprintf("%s=%s", key, value))
	}

	content := strings.Join(lines, "\n") + "\n"
	tmp, err := os.CreateTemp(filepath.Dir(envPath), ".env.tmp.*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, envPath); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func envStr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return def
	}
	return n
}

func envFloat(key string, def float64) float64 {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		return def
	}
	return f
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
