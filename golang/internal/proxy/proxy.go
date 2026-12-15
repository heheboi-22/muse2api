package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// Config represents a per-account proxy configuration stored in accounts.json.
type Config struct {
	Server   string `json:"server"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

// PublicConfig is the redacted proxy representation returned by admin APIs.
type PublicConfig struct {
	Server      string `json:"server"`
	Username    string `json:"username"`
	HasPassword bool   `json:"has_password"`
}

// NormalizeServer accepts HTTP or SOCKS5 proxy origins; credentials must use separate fields.
// Mirrors proxy.py normalize_server() 1:1.
func NormalizeServer(value string) (string, error) {
	const errMsg = "Use http://host:port, socks5://host:port or socks5h://host:port"
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", errors.New(errMsg)
	}
	for _, r := range value {
		if unicode.IsSpace(r) || r < 32 {
			return "", errors.New(errMsg)
		}
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", errors.New(errMsg)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "socks5" && scheme != "socks5h" {
		return "", errors.New(errMsg)
	}
	if parsed.User != nil {
		return "", errors.New(errMsg)
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return "", errors.New(errMsg)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" || strings.Contains(trimmed, "?") || strings.Contains(trimmed, "#") {
		return "", errors.New(errMsg)
	}
	host := parsed.Hostname()
	if host == "" || strings.ContainsAny(host, `/\@%`) {
		return "", errors.New(errMsg)
	}

	var port int
	if ps := parsed.Port(); ps != "" {
		p, err := strconv.Atoi(ps)
		if err != nil || p < 1 || p > 65535 {
			return "", errors.New(errMsg)
		}
		port = p
	} else {
		if scheme == "socks5" || scheme == "socks5h" {
			port = 1080
		} else {
			port = 80
		}
	}

	if strings.Contains(host, ":") {
		// IPv6 literal
		if net.ParseIP(host) == nil {
			return "", errors.New(errMsg)
		}
		host = "[" + strings.ToLower(host) + "]"
	} else {
		asciiHost, err := idna.ToASCII(host)
		if err != nil || asciiHost == "" {
			return "", errors.New(errMsg)
		}
		host = strings.ToLower(asciiHost)
	}
	return fmt.Sprintf("%s://%s:%d", scheme, host, port), nil
}

// SplitProxyURL normalizes a pasted proxy URL before field validation; URL credentials take precedence.
// Mirrors proxy.py split_proxy_url() 1:1.
func SplitProxyURL(raw Config) (Config, error) {
	cfg, _, err := SplitProxyURLWithInfo(raw)
	return cfg, err
}

// SplitProxyURLWithInfo behaves like SplitProxyURL and also reports whether the URL
// carried an explicit userinfo component (even with an empty password, e.g. http://user:@host:8080).
func SplitProxyURLWithInfo(raw Config) (Config, bool, error) {
	const errMsg = "Invalid proxy URL; use http://user:password@host:port or socks5://user:password@host:port"
	trimmed := strings.TrimSpace(raw.Server)
	if trimmed == "" {
		return raw, false, nil
	}
	schemeIdx := strings.Index(trimmed, "://")
	if schemeIdx <= 0 {
		return raw, false, nil
	}
	scheme := trimmed[:schemeIdx]
	rest := trimmed[schemeIdx+3:]
	authEnd := strings.IndexAny(rest, "/?#")
	var authority, suffix string
	if authEnd >= 0 {
		authority = rest[:authEnd]
		suffix = rest[authEnd:]
	} else {
		authority = rest
	}
	atIdx := strings.LastIndex(authority, "@")
	if atIdx < 0 {
		return raw, false, nil
	}
	userinfo := authority[:atIdx]
	hostport := authority[atIdx+1:]

	rawUser, rawPass, _ := strings.Cut(userinfo, ":")
	username, err := url.PathUnescape(rawUser)
	if err != nil || !utf8.ValidString(username) {
		return Config{}, false, errors.New(errMsg)
	}
	password, err := url.PathUnescape(rawPass)
	if err != nil || !utf8.ValidString(password) {
		return Config{}, false, errors.New(errMsg)
	}

	origin := scheme + "://" + hostport + suffix
	normalized, err := NormalizeServer(origin)
	if err != nil {
		return Config{}, false, errors.New(errMsg)
	}
	return Config{
		Server:   normalized,
		Username: username,
		Password: password,
	}, true, nil
}

// ValidateConfig performs full validation matching AccountProxy in app.py + proxy.py.
func ValidateConfig(raw Config) (*Config, error) {
	split, err := SplitProxyURL(raw)
	if err != nil {
		return nil, err
	}
	server, err := NormalizeServer(split.Server)
	if err != nil {
		return nil, err
	}
	if len(split.Username) > 256 || len(split.Password) > 256 {
		return nil, errors.New("Proxy credentials are too long")
	}
	if err := validateLatin1(split.Username, true); err != nil {
		return nil, err
	}
	if err := validateLatin1(split.Password, false); err != nil {
		return nil, err
	}
	parsed, _ := url.Parse(server)
	if parsed.Scheme == "socks5" || parsed.Scheme == "socks5h" {
		if len(encodeLatin1(split.Username)) > 255 || len(encodeLatin1(split.Password)) > 255 {
			return nil, errors.New("SOCKS5 credentials must not exceed 255 bytes")
		}
	}
	return &Config{
		Server:   server,
		Username: split.Username,
		Password: split.Password,
	}, nil
}

func validateLatin1(s string, isUsername bool) error {
	for _, r := range s {
		if r > 0xff || r < 32 || r == 127 {
			return errors.New("Proxy credentials must use printable Latin-1 characters")
		}
		if isUsername && r == ':' {
			return errors.New("Proxy username must not contain ':'")
		}
	}
	return nil
}

func encodeLatin1(s string) []byte {
	b := make([]byte, 0, len(s))
	for _, r := range s {
		b = append(b, byte(r))
	}
	return b
}

// Public returns the redacted representation of a proxy config.
func Public(p *Config) *PublicConfig {
	if p == nil || p.Server == "" {
		return nil
	}
	return &PublicConfig{
		Server:      p.Server,
		Username:    p.Username,
		HasPassword: p.Password != "",
	}
}

// Equal compares two proxy configs (including credentials).
func Equal(a, b *Config) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Server == b.Server && a.Username == b.Username && a.Password == b.Password
}

// NewHTTPTransport creates an *http.Transport configured to route exclusively through p (never direct when p != nil).
func NewHTTPTransport(p *Config) (*http.Transport, error) {
	tr := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		ForceAttemptHTTP2:     false,
	}
	if p == nil || p.Server == "" {
		return tr, nil
	}
	server, err := NormalizeServer(p.Server)
	if err != nil {
		return nil, err
	}
	parsed, err := url.Parse(server)
	if err != nil {
		return nil, err
	}
	if parsed.Scheme == "socks5" || parsed.Scheme == "socks5h" {
		userBytes := encodeLatin1(p.Username)
		passBytes := encodeLatin1(p.Password)
		if len(userBytes) > 255 || len(passBytes) > 255 {
			return nil, errors.New("SOCKS5 credentials must not exceed 255 bytes")
		}
		proxyAddr := net.JoinHostPort(parsed.Hostname(), parsed.Port())
		tr.Proxy = nil
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, portStr, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			port, err := strconv.Atoi(portStr)
			if err != nil || port < 1 || port > 65535 {
				return nil, fmt.Errorf("invalid target port: %s", portStr)
			}
			return DialSOCKS5(ctx, proxyAddr, userBytes, passBytes, host, port)
		}
		return tr, nil
	}

	// HTTP proxy
	proxyURL := &url.URL{
		Scheme: "http",
		Host:   parsed.Host,
	}
	if p.Username != "" || p.Password != "" {
		proxyURL.User = url.UserPassword(p.Username, p.Password)
	}
	tr.Proxy = http.ProxyURL(proxyURL)
	return tr, nil
}
