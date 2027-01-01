package health

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"
)

// DialSOCKS5Context opens a TCP connection to targetAddr ("host:port") through
// a local no-auth SOCKS5 proxy at socksAddr ("127.0.0.1:20001"), honoring ctx
// cancellation and deadlines throughout both TCP connect and the SOCKS5 handshake.
func DialSOCKS5Context(ctx context.Context, socksAddr, targetAddr string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(targetAddr)
	if err != nil {
		return nil, fmt.Errorf("invalid target address %q: %w", targetAddr, err)
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum < 1 || portNum > 65535 {
		return nil, fmt.Errorf("invalid target port %q", portStr)
	}

	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", socksAddr)
	if err != nil {
		return nil, fmt.Errorf("dial socks5 %s: %w", socksAddr, err)
	}

	// Ensure context cancellation aborts blocked SOCKS5 handshake reads/writes immediately.
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	if err := socks5Handshake(conn, host, uint16(portNum)); err != nil {
		stopCancel()
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}

	stopCancel()
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func socks5Handshake(conn net.Conn, host string, port uint16) error {
	// 1. Greeting: VER=5, NMETHODS=1, METHOD=0 (no auth)
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return fmt.Errorf("socks5 greeting write: %w", err)
	}

	var methodResp [2]byte
	if _, err := io.ReadFull(conn, methodResp[:]); err != nil {
		return fmt.Errorf("socks5 greeting read: %w", err)
	}
	if methodResp[0] != 0x05 || methodResp[1] != 0x00 {
		return fmt.Errorf("socks5 unsupported auth reply: ver=%d method=%d", methodResp[0], methodResp[1])
	}

	// 2. CONNECT request: VER=5, CMD=1 (CONNECT), RSV=0, ATYP, DST.ADDR, DST.PORT
	req := make([]byte, 0, 7+len(host))
	req = append(req, 0x05, 0x01, 0x00)

	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			req = append(req, 0x01)
			req = append(req, ip4...)
		} else {
			req = append(req, 0x04)
			req = append(req, ip.To16()...)
		}
	} else {
		if len(host) > 255 {
			return errors.New("socks5 domain name exceeds 255 bytes")
		}
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}

	var portBuf [2]byte
	binary.BigEndian.PutUint16(portBuf[:], port)
	req = append(req, portBuf[:]...)

	if _, err := conn.Write(req); err != nil {
		return fmt.Errorf("socks5 connect write: %w", err)
	}

	// 3. CONNECT reply: VER, REP, RSV, ATYP, BND.ADDR, BND.PORT
	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return fmt.Errorf("socks5 connect reply read: %w", err)
	}
	if hdr[0] != 0x05 {
		return fmt.Errorf("socks5 invalid reply version %d", hdr[0])
	}
	if hdr[1] != 0x00 {
		return fmt.Errorf("socks5 connect failed with reply code 0x%02x", hdr[1])
	}

	var drainLen int
	switch hdr[3] {
	case 0x01: // IPv4
		drainLen = 4 + 2
	case 0x04: // IPv6
		drainLen = 16 + 2
	case 0x03: // Domain
		var lenBuf [1]byte
		if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
			return fmt.Errorf("socks5 reply domain len read: %w", err)
		}
		drainLen = int(lenBuf[0]) + 2
	default:
		return fmt.Errorf("socks5 unknown reply address type 0x%02x", hdr[3])
	}

	if _, err := io.CopyN(io.Discard, conn, int64(drainLen)); err != nil {
		return fmt.Errorf("socks5 reply address drain: %w", err)
	}
	return nil
}
