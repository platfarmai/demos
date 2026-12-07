package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	wsGUID          = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	wsOpcodeText    = 0x1
	wsOpcodeClose   = 0x8
	wsOpcodePing    = 0x9
	wsOpcodePong    = 0xA
	wsMaxClientSize = 1 << 20 // 1 MiB
)

func computeWSAcceptKey(secKey string) string {
	sum := sha1.Sum([]byte(strings.TrimSpace(secKey) + wsGUID))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func headerContainsToken(hdrValue, token string) bool {
	for _, part := range strings.Split(hdrValue, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}

// wsConn wraps a hijacked TCP socket with zero-dependency RFC 6455 frame read/write operations.
type wsConn struct {
	conn      net.Conn
	rw        *bufio.ReadWriter
	writeMu   sync.Mutex
	closeOnce sync.Once
}

func isCookieAuthenticatedWS(c *gin.Context) bool {
	if strings.TrimSpace(c.GetHeader("Authorization")) != "" {
		return false
	}
	if strings.TrimSpace(c.Query("token")) != "" {
		return false
	}
	ck, err := c.Cookie("pf_access")
	return err == nil && strings.TrimSpace(ck) != ""
}

func validateWSOriginForCookieAuth(c *gin.Context) bool {
	origin := strings.TrimSpace(c.GetHeader("Origin"))
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	if allowRaw := strings.TrimSpace(os.Getenv("REALTIME_ALLOWED_ORIGINS")); allowRaw != "" {
		for _, item := range strings.Split(allowRaw, ",") {
			item = strings.TrimSpace(item)
			if item != "" && strings.EqualFold(item, origin) {
				return true
			}
		}
	}
	candidates := []string{c.Request.Host}
	if xfh := strings.TrimSpace(c.GetHeader("X-Forwarded-Host")); xfh != "" {
		for _, part := range strings.Split(xfh, ",") {
			if p := strings.TrimSpace(part); p != "" {
				candidates = append(candidates, p)
			}
		}
	}
	for _, hostCand := range candidates {
		hostCand = strings.TrimSpace(hostCand)
		if hostCand == "" {
			continue
		}
		if strings.EqualFold(u.Host, hostCand) {
			return true
		}
	}
	return false
}

func upgradeWebSocket(c *gin.Context) (*wsConn, error) {
	if isCookieAuthenticatedWS(c) && !validateWSOriginForCookieAuth(c) {
		c.JSON(http.StatusForbidden, gin.H{"error": "cross-origin cookie WebSocket upgrade forbidden"})
		return nil, errors.New("cross-origin cookie websocket upgrade forbidden")
	}
	if !headerContainsToken(c.GetHeader("Connection"), "upgrade") ||
		!strings.EqualFold(strings.TrimSpace(c.GetHeader("Upgrade")), "websocket") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "expected WebSocket Upgrade headers"})
		return nil, errors.New("missing upgrade headers")
	}
	if ver := strings.TrimSpace(c.GetHeader("Sec-WebSocket-Version")); ver != "" && ver != "13" {
		c.Header("Sec-WebSocket-Version", "13")
		c.JSON(http.StatusUpgradeRequired, gin.H{"error": "Sec-WebSocket-Version 13 required"})
		return nil, errors.New("unsupported websocket version")
	}
	secKey := strings.TrimSpace(c.GetHeader("Sec-WebSocket-Key"))
	if secKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing Sec-WebSocket-Key"})
		return nil, errors.New("missing Sec-WebSocket-Key")
	}
	hj, ok := c.Writer.(http.Hijacker)
	if !ok {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "streaming hijack unsupported"})
		return nil, errors.New("hijacker unsupported")
	}

	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))

	accept := computeWSAcceptKey(secKey)
	resp := fmt.Sprintf(
		"HTTP/1.1 101 Switching Protocols\r\n"+
			"Upgrade: websocket\r\n"+
			"Connection: Upgrade\r\n"+
			"Sec-WebSocket-Accept: %s\r\n\r\n",
		accept,
	)
	if _, err := rw.WriteString(resp); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetWriteDeadline(time.Time{})

	return &wsConn{conn: conn, rw: rw}, nil
}

// WriteFrame writes an unmasked server->client RFC 6455 frame.
func (w *wsConn) WriteFrame(opcode byte, payload []byte) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()

	_ = w.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	defer func() { _ = w.conn.SetWriteDeadline(time.Time{}) }()

	var hdr [10]byte
	hdr[0] = 0x80 | (opcode & 0x0F) // FIN=1
	n := len(payload)
	hdrLen := 2
	switch {
	case n < 126:
		hdr[1] = byte(n)
	case n <= 65535:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}

	if _, err := w.rw.Write(hdr[:hdrLen]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := w.rw.Write(payload); err != nil {
			return err
		}
	}
	return w.rw.Flush()
}

// WriteText sends a UTF-8 JSON/text message frame (opcode 0x1).
func (w *wsConn) WriteText(payload []byte) error {
	return w.WriteFrame(wsOpcodeText, payload)
}

// ReadFrame reads a single RFC 6455 frame from the client, unmasking payload if masked.
func (w *wsConn) ReadFrame() (opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err := io.ReadFull(w.rw.Reader, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode = hdr[0] & 0x0F
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7F)

	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(w.rw.Reader, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(w.rw.Reader, ext[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}

	if length > wsMaxClientSize {
		_ = w.sendCloseCode(1009) // Message Too Big
		return 0, nil, errors.New("client websocket frame exceeds limit")
	}

	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(w.rw.Reader, maskKey[:]); err != nil {
			return 0, nil, err
		}
	}

	if length > 0 {
		payload = make([]byte, int(length))
		if _, err := io.ReadFull(w.rw.Reader, payload); err != nil {
			return 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= maskKey[i%4]
			}
		}
	}
	return opcode, payload, nil
}

// PumpClientControlLoop processes client Ping (0x9 -> 0xA Pong) and Close (0x8) frames
// until EOF, close handshake, or socket error.
func (w *wsConn) PumpClientControlLoop(closedCh chan<- struct{}) {
	w.PumpClientLoop(closedCh, nil)
}

// PumpClientLoop processes client Ping, Pong, Close, and bidirectional Text (0x1) frames
// until EOF, close handshake, or socket error.
func (w *wsConn) PumpClientLoop(closedCh chan<- struct{}, onText func(payload []byte)) {
	defer close(closedCh)
	for {
		_ = w.conn.SetReadDeadline(time.Now().Add(90 * time.Second))
		opcode, payload, err := w.ReadFrame()
		if err != nil {
			return
		}
		switch opcode {
		case wsOpcodePing:
			pongData := payload
			if len(pongData) > 125 {
				pongData = pongData[:125]
			}
			if err := w.WriteFrame(wsOpcodePong, pongData); err != nil {
				return
			}
		case wsOpcodeClose:
			reply := payload
			if len(reply) > 125 {
				reply = reply[:125]
			}
			_ = w.WriteFrame(wsOpcodeClose, reply)
			return
		case wsOpcodePong:
			// Keepalive acknowledged.
		case wsOpcodeText:
			if onText != nil && len(payload) > 0 {
				onText(payload)
			}
		default:
			// Ignore unsupported opcodes.
		}
	}
}

func (w *wsConn) sendCloseCode(code uint16) error {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], code)
	return w.WriteFrame(wsOpcodeClose, b[:])
}

// Close closes the underlying hijacked TCP socket once.
func (w *wsConn) Close() {
	w.closeOnce.Do(func() {
		_ = w.conn.Close()
	})
}
