package proxy

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"time"

	"golang.org/x/net/idna"
)

// DialSOCKS5 connects to target host:port via an RFC 1928 SOCKS5/SOCKS5h proxy.
// Always sends domain names as ATYP=0x03 (remote DNS resolution, matching proxy.py).
func DialSOCKS5(ctx context.Context, proxyAddr string, username, password []byte, targetHost string, targetPort int) (net.Conn, error) {
	if len(username) > 255 || len(password) > 255 {
		return nil, errors.New("SOCKS5 credentials must not exceed 255 bytes")
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, err
	}

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	}

	if err := socks5Handshake(conn, username, password, targetHost, targetPort); err != nil {
		_ = conn.Close()
		return nil, err
	}
	// Clear handshake deadline for tunnel phase
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func socks5Handshake(conn net.Conn, username, password []byte, targetHost string, targetPort int) error {
	method := byte(0)
	if len(username) > 0 || len(password) > 0 {
		method = 2
	}
	if _, err := conn.Write([]byte{5, 1, method}); err != nil {
		return err
	}
	var authReply [2]byte
	if _, err := io.ReadFull(conn, authReply[:]); err != nil {
		return errors.New("SOCKS5 proxy closed the connection")
	}
	if authReply[0] != 5 || authReply[1] != method {
		return errors.New("SOCKS5 authentication method rejected")
	}
	if method == 2 {
		buf := make([]byte, 0, 3+len(username)+len(password))
		buf = append(buf, 1, byte(len(username)))
		buf = append(buf, username...)
		buf = append(buf, byte(len(password)))
		buf = append(buf, password...)
		if _, err := conn.Write(buf); err != nil {
			return err
		}
		var credReply [2]byte
		if _, err := io.ReadFull(conn, credReply[:]); err != nil {
			return errors.New("SOCKS5 proxy closed the connection")
		}
		if credReply[0] != 1 || credReply[1] != 0 {
			return errors.New("SOCKS5 authentication failed")
		}
	}

	// Build CONNECT request
	var dest []byte
	if ip := net.ParseIP(targetHost); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			dest = append([]byte{1}, ip4...)
		} else {
			dest = append([]byte{4}, ip.To16()...)
		}
	} else {
		domain, err := idna.ToASCII(targetHost)
		if err != nil || len(domain) < 1 || len(domain) > 255 {
			return errors.New("SOCKS5 hostname is invalid")
		}
		dest = make([]byte, 0, 2+len(domain))
		dest = append(dest, 3, byte(len(domain)))
		dest = append(dest, domain...)
	}

	req := make([]byte, 0, 3+len(dest)+2)
	req = append(req, 5, 1, 0)
	req = append(req, dest...)
	var portBuf [2]byte
	binary.BigEndian.PutUint16(portBuf[:], uint16(targetPort))
	req = append(req, portBuf[:]...)
	if _, err := conn.Write(req); err != nil {
		return err
	}

	var reply [4]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil {
		return errors.New("SOCKS5 proxy closed the connection")
	}
	if reply[0] != 5 || reply[1] != 0 || reply[2] != 0 {
		return errors.New("SOCKS5 connection rejected")
	}

	var addrLen int
	switch reply[3] {
	case 1:
		addrLen = 4
	case 4:
		addrLen = 16
	case 3:
		var l [1]byte
		if _, err := io.ReadFull(conn, l[:]); err != nil {
			return errors.New("SOCKS5 proxy closed the connection")
		}
		addrLen = int(l[0])
	default:
		return errors.New("SOCKS5 response is invalid")
	}
	discard := make([]byte, addrLen+2)
	if _, err := io.ReadFull(conn, discard); err != nil {
		return errors.New("SOCKS5 proxy closed the connection")
	}
	return nil
}
