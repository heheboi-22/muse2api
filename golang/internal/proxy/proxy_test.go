package proxy

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func TestNormalizeAndSplitProxy(t *testing.T) {
	got, err := NormalizeServer("http://example.com")
	if err != nil || got != "http://example.com:80" {
		t.Fatalf("unexpected normalize: %q, %v", got, err)
	}
	got, err = NormalizeServer("http://EXAMPLE.COM:8080")
	if err != nil || got != "http://example.com:8080" {
		t.Fatalf("expected lowercase hostname normalize, got %q, %v", got, err)
	}
	got, err = NormalizeServer("socks5://[2001:DB8::1]:1080")
	if err != nil || got != "socks5://[2001:db8::1]:1080" {
		t.Fatalf("expected lowercase ipv6 normalize, got %q, %v", got, err)
	}
	got, err = NormalizeServer("socks5h://[::1]:1080")
	if err != nil || got != "socks5h://[::1]:1080" {
		t.Fatalf("unexpected ipv6 normalize: %q, %v", got, err)
	}
	if _, err := NormalizeServer("https://example.com:443"); err == nil {
		t.Fatalf("expected https scheme rejected")
	}
	if _, err := NormalizeServer("http://user:pass@example.com:8080"); err == nil {
		t.Fatalf("expected credentials in NormalizeServer rejected")
	}

	split, err := SplitProxyURL(Config{Server: "socks5://alice:s%3Aecret@127.0.0.1:1080"})
	if err != nil {
		t.Fatalf("SplitProxyURL failed: %v", err)
	}
	if split.Server != "socks5://127.0.0.1:1080" || split.Username != "alice" || split.Password != "s:ecret" {
		t.Fatalf("unexpected split result: %+v", split)
	}

	pub := Public(&split)
	if pub == nil || pub.Server != split.Server || pub.Username != "alice" || !pub.HasPassword {
		t.Fatalf("unexpected public proxy: %+v", pub)
	}

	// Empty password with explicit userinfo must report hadUserInfo=true
	splitEmpty, hadUser, err := SplitProxyURLWithInfo(Config{Server: "http://alice:@127.0.0.1:8080"})
	if err != nil || !hadUser || splitEmpty.Username != "alice" || splitEmpty.Password != "" {
		t.Fatalf("expected userinfo with empty password accepted, got cfg=%+v hadUser=%v err=%v", splitEmpty, hadUser, err)
	}

	// Invalid percent-encoded UTF-8 in credentials must be rejected (matches Python unquote errors="strict")
	if _, err := SplitProxyURL(Config{Server: "http://%ff:pass@127.0.0.1:8080"}); err == nil {
		t.Fatalf("expected invalid UTF-8 percent-encoding in proxy credentials rejected")
	}

	// Unencoded '@' in password must split on the last '@' (matches Python urlsplit + netloc.rsplit("@", 1))
	splitAt, hadUserAt, err := SplitProxyURLWithInfo(Config{Server: "http://alice:p@ss@word@127.0.0.1:8080"})
	if err != nil || !hadUserAt || splitAt.Server != "http://127.0.0.1:8080" || splitAt.Username != "alice" || splitAt.Password != "p@ss@word" {
		t.Fatalf("expected unencoded '@' in password accepted, got cfg=%+v hadUser=%v err=%v", splitAt, hadUserAt, err)
	}
	splitIPv6At, _, err := SplitProxyURLWithInfo(Config{Server: "socks5://bob:pa@ss:123@[::1]:1080"})
	if err != nil || splitIPv6At.Server != "socks5://[::1]:1080" || splitIPv6At.Username != "bob" || splitIPv6At.Password != "pa@ss:123" {
		t.Fatalf("expected unencoded '@' with IPv6 accepted, got cfg=%+v err=%v", splitIPv6At, err)
	}
	if _, err := SplitProxyURL(Config{Server: "http://alice:secret@pass@bad host:8080"}); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("expected error without leaking credentials, got %v", err)
	}
}

func TestRelayHTTPUpstreamAndFailClosed(t *testing.T) {
	// Mock upstream HTTP proxy that verifies Proxy-Authorization and returns 200 OK
	var sawAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Proxy-Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("proxied-ok"))
	}))
	defer upstream.Close()

	relay, err := NewHTTPProxyRelay(Config{
		Server:   upstream.URL,
		Username: "bob",
		Password: "secret",
	})
	if err != nil {
		t.Fatalf("NewHTTPProxyRelay failed: %v", err)
	}
	defer relay.Close()

	relayURL, _ := url.Parse(relay.URL)
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(relayURL)},
	}
	resp, err := client.Get("http://example.invalid/test")
	if err != nil {
		t.Fatalf("GET via relay failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "proxied-ok" {
		t.Fatalf("unexpected response: %d %q", resp.StatusCode, string(body))
	}
	if !strings.HasPrefix(sawAuth, "Basic ") {
		t.Fatalf("expected Basic Proxy-Authorization, got %q", sawAuth)
	}

	// Fail-closed test: dead upstream must return 502 Bad Gateway
	deadLn, _ := net.Listen("tcp", "127.0.0.1:0")
	deadAddr := deadLn.Addr().String()
	_ = deadLn.Close()

	deadRelay, err := NewHTTPProxyRelay(Config{Server: "http://" + deadAddr})
	if err != nil {
		t.Fatalf("NewHTTPProxyRelay dead failed: %v", err)
	}
	defer deadRelay.Close()

	deadURL, _ := url.Parse(deadRelay.URL)
	deadClient := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(deadURL)},
	}
	resp2, err := deadClient.Get("http://example.invalid/test")
	if err != nil {
		t.Fatalf("expected 502 HTTP response, got transport error: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 Bad Gateway, got %d", resp2.StatusCode)
	}
}

func TestRelaySOCKS5ConnectTunnel(t *testing.T) {
	// Target echo server
	targetLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer targetLn.Close()
	go func() {
		c, err := targetLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 64)
		n, _ := c.Read(buf)
		_, _ = c.Write([]byte("ECHO:" + string(buf[:n])))
	}()

	// Mock SOCKS5 server requiring username/password
	socksLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer socksLn.Close()
	go func() {
		c, err := socksLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		var hdr [3]byte
		if _, err := io.ReadFull(c, hdr[:]); err != nil {
			return
		}
		_, _ = c.Write([]byte{5, 2})
		var ulen [2]byte
		_, _ = io.ReadFull(c, ulen[:])
		u := make([]byte, ulen[1])
		_, _ = io.ReadFull(c, u)
		var plen [1]byte
		_, _ = io.ReadFull(c, plen[:])
		p := make([]byte, plen[0])
		_, _ = io.ReadFull(c, p)
		if string(u) != "u1" || string(p) != "p1" {
			_, _ = c.Write([]byte{1, 1})
			return
		}
		_, _ = c.Write([]byte{1, 0})

		var req [4]byte
		_, _ = io.ReadFull(c, req[:])
		var host string
		switch req[3] {
		case 1:
			var ip [4]byte
			_, _ = io.ReadFull(c, ip[:])
			host = net.IP(ip[:]).String()
		case 3:
			var l [1]byte
			_, _ = io.ReadFull(c, l[:])
			d := make([]byte, l[0])
			_, _ = io.ReadFull(c, d)
			host = string(d)
		}
		var pb [2]byte
		_, _ = io.ReadFull(c, pb[:])
		port := int(binary.BigEndian.Uint16(pb[:]))

		up, err := net.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			return
		}
		defer up.Close()
		_, _ = c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0})
		go io.Copy(up, c)
		io.Copy(c, up)
	}()

	relay, err := NewHTTPProxyRelay(Config{
		Server:   "socks5h://" + socksLn.Addr().String(),
		Username: "u1",
		Password: "p1",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()

	relayURL, _ := url.Parse(relay.URL)
	conn, err := net.Dial("tcp", relayURL.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	_, _ = fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", targetLn.Addr().String(), targetLn.Addr().String())
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "200") {
		t.Fatalf("expected 200 Connection Established, got %q (%v)", statusLine, err)
	}
	// Read trailing blank line
	_, _ = br.ReadString('\n')

	_, _ = conn.Write([]byte("hello-socks"))
	reply := make([]byte, 32)
	n, err := br.Read(reply)
	if err != nil || string(reply[:n]) != "ECHO:hello-socks" {
		t.Fatalf("unexpected tunnel reply: %q (%v)", string(reply[:n]), err)
	}
}
