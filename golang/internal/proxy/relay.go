package proxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// HTTPProxyRelay forwards Chromium's requests to one authenticated HTTP or SOCKS5 proxy, never direct.
// Mirrors proxy.py HTTPProxyRelay 1:1.
type HTTPProxyRelay struct {
	URL           string
	scheme        string
	address       string
	username      []byte
	password      []byte
	authorization []byte

	listener net.Listener
	mu       sync.Mutex
	closed   bool
	conns    map[net.Conn]struct{}
	wg       sync.WaitGroup
}

// NewHTTPProxyRelay starts a loopback HTTP proxy relay bound to 127.0.0.1:0.
func NewHTTPProxyRelay(cfg Config) (*HTTPProxyRelay, error) {
	server, err := NormalizeServer(cfg.Server)
	if err != nil {
		return nil, err
	}
	parsed, err := url.Parse(server)
	if err != nil {
		return nil, err
	}
	if err := validateLatin1(cfg.Username, true); err != nil {
		return nil, err
	}
	if err := validateLatin1(cfg.Password, false); err != nil {
		return nil, err
	}
	userBytes := encodeLatin1(cfg.Username)
	passBytes := encodeLatin1(cfg.Password)
	if (parsed.Scheme == "socks5" || parsed.Scheme == "socks5h") && (len(userBytes) > 255 || len(passBytes) > 255) {
		return nil, errors.New("SOCKS5 credentials must not exceed 255 bytes")
	}

	var auth []byte
	if len(userBytes) > 0 || len(passBytes) > 0 {
		creds := make([]byte, 0, len(userBytes)+1+len(passBytes))
		creds = append(creds, userBytes...)
		creds = append(creds, ':')
		creds = append(creds, passBytes...)
		auth = append([]byte("Basic "), []byte(base64.StdEncoding.EncodeToString(creds))...)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	addr := ln.Addr().(*net.TCPAddr)
	r := &HTTPProxyRelay{
		URL:           fmt.Sprintf("http://127.0.0.1:%d", addr.Port),
		scheme:        parsed.Scheme,
		address:       net.JoinHostPort(parsed.Hostname(), parsed.Port()),
		username:      userBytes,
		password:      passBytes,
		authorization: auth,
		listener:      ln,
		conns:         make(map[net.Conn]struct{}),
	}
	r.wg.Add(1)
	go r.serve()
	return r, nil
}

func (r *HTTPProxyRelay) serve() {
	defer r.wg.Done()
	for {
		conn, err := r.listener.Accept()
		if err != nil {
			if r.isClosed() {
				return
			}
			continue
		}
		r.wg.Add(1)
		go func(c net.Conn) {
			defer r.wg.Done()
			r.handleConn(c)
		}(conn)
	}
}

func (r *HTTPProxyRelay) isClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

func (r *HTTPProxyRelay) track(c net.Conn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		_ = c.Close()
		return false
	}
	r.conns[c] = struct{}{}
	return true
}

func (r *HTTPProxyRelay) untrack(c net.Conn) {
	r.mu.Lock()
	delete(r.conns, c)
	r.mu.Unlock()
}

// Close shuts down the listener and forcefully closes all tracked connections.
func (r *HTTPProxyRelay) Close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	for c := range r.conns {
		_ = c.Close()
	}
	r.conns = make(map[net.Conn]struct{})
	r.mu.Unlock()

	_ = r.listener.Close()
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}

func (r *HTTPProxyRelay) handleConn(client net.Conn) {
	var upstream net.Conn
	defer func() {
		if upstream != nil {
			r.untrack(upstream)
			_ = upstream.Close()
		}
		r.untrack(client)
		_ = client.Close()
	}()

	if !r.track(client) {
		return
	}

	_ = client.SetReadDeadline(time.Now().Add(15 * time.Second))
	// Read byte-by-byte through the exact header boundary (\r\n\r\n) so TLS bytes
	// following CONNECT are never swallowed into a read buffer.
	head := make([]byte, 0, 512)
	var b [1]byte
	for !bytes.HasSuffix(head, []byte("\r\n\r\n")) {
		n, err := client.Read(b[:])
		if err != nil || n == 0 {
			return
		}
		head = append(head, b[0])
		if len(head) > 65536 {
			return
		}
	}

	lines := bytes.Split(head[:len(head)-4], []byte("\r\n"))
	if len(lines) == 0 {
		r.sendBadGateway(client)
		return
	}
	parts := bytes.SplitN(lines[0], []byte(" "), 3)
	if len(parts) != 3 {
		r.sendBadGateway(client)
		return
	}
	method, target, version := parts[0], parts[1], parts[2]
	isConnect := bytes.Equal(method, []byte("CONNECT"))

	if !isConnect {
		u, err := url.Parse(string(target))
		if err != nil || strings.ToLower(u.Scheme) != "http" {
			return
		}
	}

	headers := make([][]byte, 0, len(lines))
	for _, line := range lines[1:] {
		name, _, _ := bytes.Cut(line, []byte(":"))
		lower := strings.ToLower(strings.TrimSpace(string(name)))
		if lower == "proxy-authorization" || lower == "proxy-connection" || lower == "connection" {
			continue
		}
		headers = append(headers, line)
	}

	if r.scheme == "socks5" || r.scheme == "socks5h" {
		rawTarget := string(target)
		if isConnect {
			rawTarget = "//" + rawTarget
		}
		parsed, err := url.Parse(rawTarget)
		if err != nil || parsed.User != nil {
			return
		}
		host := parsed.Hostname()
		if host == "" {
			return
		}
		port := 80
		if isConnect {
			port = 443
		}
		if ps := parsed.Port(); ps != "" {
			p, err := strconv.Atoi(ps)
			if err != nil || p < 1 || p > 65535 {
				return
			}
			port = p
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		upstream, err = DialSOCKS5(ctx, r.address, r.username, r.password, host, port)
		cancel()
		if err != nil {
			r.sendBadGateway(client)
			return
		}
		if !r.track(upstream) {
			return
		}
		if isConnect {
			if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
				return
			}
		} else {
			path := parsed.EscapedPath()
			if path == "" {
				path = "/"
			}
			if parsed.RawQuery != "" {
				path += "?" + parsed.RawQuery
			}
			reqLine := bytes.Join([][]byte{method, []byte(path), version}, []byte(" "))
			headers = append(headers, []byte("Connection: close"))
			if err := writeHead(upstream, reqLine, headers); err != nil {
				r.sendBadGateway(client)
				return
			}
		}
	} else {
		var err error
		upstream, err = net.DialTimeout("tcp", r.address, 15*time.Second)
		if err != nil {
			r.sendBadGateway(client)
			return
		}
		if !r.track(upstream) {
			return
		}
		if len(r.authorization) > 0 {
			headers = append(headers, append([]byte("Proxy-Authorization: "), r.authorization...))
		}
		if !isConnect {
			headers = append(headers, []byte("Connection: close"))
		}
		if err := writeHead(upstream, lines[0], headers); err != nil {
			r.sendBadGateway(client)
			return
		}
	}

	// Bidirectional tunnel: do not enforce a read deadline on idle tunnels
	// (mirrors proxy.py select loop; connections end on EOF, write error, or relay.Close).
	_ = client.SetReadDeadline(time.Time{})
	_ = upstream.SetReadDeadline(time.Time{})
	done := make(chan struct{}, 2)
	pipe := func(dst, src net.Conn) {
		defer func() { done <- struct{}{} }()
		buf := make([]byte, 65536)
		for !r.isClosed() {
			n, err := src.Read(buf)
			if n > 0 {
				_ = dst.SetWriteDeadline(time.Now().Add(30 * time.Second))
				if _, werr := dst.Write(buf[:n]); werr != nil {
					return
				}
				_ = dst.SetWriteDeadline(time.Time{})
			}
			if err != nil {
				return
			}
		}
	}
	go pipe(upstream, client)
	go pipe(client, upstream)
	<-done
}

func writeHead(w io.Writer, firstLine []byte, headers [][]byte) error {
	var buf bytes.Buffer
	buf.Write(firstLine)
	for _, h := range headers {
		buf.WriteString("\r\n")
		buf.Write(h)
	}
	buf.WriteString("\r\n\r\n")
	_, err := w.Write(buf.Bytes())
	return err
}

func (r *HTTPProxyRelay) sendBadGateway(c net.Conn) {
	_, _ = c.Write([]byte("HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\nContent-Length: 0\r\n\r\n"))
}
