package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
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
	wsGUID         = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	wsOpcodeCont   = 0x0
	wsOpcodeText   = 0x1
	wsOpcodeBinary = 0x2
	wsOpcodeClose  = 0x8
	wsOpcodePing   = 0x9
	wsOpcodePong   = 0xA

	// 8 MiB max HTTP body -> ~10.67 MiB Base64; cap single WS message at 16 MiB.
	maxEdgeBodyBytes  = 8 << 20
	wsMaxMessageBytes = 16 << 20
)

// TunnelEnvelope defines the multiplexed JSON/Base64 RPC wire protocol over RFC 6455 WebSocket.
// Frame types:
//   - "hello"     : Agent -> Hub (declares agentVersion & local capability names, never LAN IPs)
//   - "hello_ack" : Hub -> Agent (confirms nodeKey & admin-intersected allowed capabilities)
//   - "ping"      : Hub -> Agent (every 15s + initial probe to measure live rtt_ms)
//   - "pong"      : Agent -> Hub (echoes pingId & sentAtUnixMs)
//   - "http_req"  : Hub -> Agent (multiplexed HTTP request with platform credentials stripped)
//   - "http_resp" : Agent -> Hub (multiplexed HTTP response correlated by reqId)
//   - "revoke"    : Hub -> Agent (admin revoked or rotated token; precedes immediate close)
type TunnelEnvelope struct {
	Type         string              `json:"type"`
	AgentVersion string              `json:"agentVersion,omitempty"`
	Targets      []string            `json:"targets,omitempty"`
	NodeKey      string              `json:"nodeKey,omitempty"`
	Allowed      []string            `json:"allowed,omitempty"`
	PingID       string              `json:"pingId,omitempty"`
	SentAtUnixMs int64               `json:"sentAtUnixMs,omitempty"`
	ReqID        string              `json:"reqId,omitempty"`
	Capability   string              `json:"capability,omitempty"`
	Method       string              `json:"method,omitempty"`
	Path         string              `json:"path,omitempty"`
	Query        string              `json:"query,omitempty"`
	Headers      map[string][]string `json:"headers,omitempty"`
	BodyB64      string              `json:"bodyB64,omitempty"`
	TimeoutMs    int64               `json:"timeoutMs,omitempty"`
	Status       int                 `json:"status,omitempty"`
	Error        string              `json:"error,omitempty"`
}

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

// wsConn wraps a hijacked or dialed TCP/TLS connection with zero-dependency RFC 6455 framing.
// When isClient is true, outbound frames are masked with a 4-byte CSPRNG key per RFC 6455 §5.3.
type wsConn struct {
	conn      net.Conn
	rw        *bufio.ReadWriter
	isClient  bool
	writeMu   sync.Mutex
	closeOnce sync.Once
}

func upgradeWebSocket(c *gin.Context) (*wsConn, error) {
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

	return &wsConn{conn: conn, rw: rw, isClient: false}, nil
}

// dialWebSocket establishes an outbound RFC 6455 client connection over ws:// or wss://.
// On non-101 HTTP responses (e.g. 401 Unauthorized), resp is returned with its StatusCode and body intact.
func dialWebSocket(ctx context.Context, rawURL string, extraHeaders http.Header, tlsCfg *tls.Config) (*wsConn, *http.Response, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, nil, fmt.Errorf("invalid hub websocket URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http":
		scheme = "ws"
	case "https":
		scheme = "wss"
	case "ws", "wss":
	default:
		return nil, nil, fmt.Errorf("unsupported websocket scheme %q (use ws:// or wss://)", u.Scheme)
	}
	if u.Host == "" {
		return nil, nil, errors.New("websocket URL host is required")
	}

	host := u.Hostname()
	port := u.Port()
	if port == "" {
		if scheme == "wss" {
			port = "443"
		} else {
			port = "80"
		}
	}
	targetAddr := net.JoinHostPort(host, port)

	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	rawConn, err := dialTCPMaybeViaProxy(ctx, dialer, host, targetAddr)
	if err != nil {
		return nil, nil, err
	}

	netConn := rawConn
	if scheme == "wss" {
		var cfg *tls.Config
		if tlsCfg != nil {
			cfg = tlsCfg.Clone()
		} else {
			cfg = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		if cfg.ServerName == "" {
			cfg.ServerName = host
		}
		tlsConn := tls.Client(rawConn, cfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, nil, fmt.Errorf("tls handshake failed: %w", err)
		}
		netConn = tlsConn
	}

	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		_ = netConn.Close()
		return nil, nil, err
	}
	secKey := base64.StdEncoding.EncodeToString(keyBytes[:])

	reqURI := u.RequestURI()
	if reqURI == "" {
		reqURI = "/"
	}

	httpURL := *u
	if scheme == "wss" {
		httpURL.Scheme = "https"
	} else {
		httpURL.Scheme = "http"
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, httpURL.String(), nil)
	if err != nil {
		_ = netConn.Close()
		return nil, nil, err
	}
	for k, vals := range extraHeaders {
		for _, v := range vals {
			httpReq.Header.Add(k, v)
		}
	}
	httpReq.Header.Set("Host", u.Host)
	httpReq.Header.Set("Upgrade", "websocket")
	httpReq.Header.Set("Connection", "Upgrade")
	httpReq.Header.Set("Sec-WebSocket-Version", "13")
	httpReq.Header.Set("Sec-WebSocket-Key", secKey)

	deadline := time.Now().Add(15 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = netConn.SetDeadline(deadline)

	var reqBuf bytes.Buffer
	fmt.Fprintf(&reqBuf, "GET %s HTTP/1.1\r\n", reqURI)
	fmt.Fprintf(&reqBuf, "Host: %s\r\n", u.Host)
	for k, vals := range httpReq.Header {
		if strings.EqualFold(k, "Host") {
			continue
		}
		for _, v := range vals {
			cleanVal := strings.NewReplacer("\r", "", "\n", "").Replace(v)
			fmt.Fprintf(&reqBuf, "%s: %s\r\n", k, cleanVal)
		}
	}
	reqBuf.WriteString("\r\n")

	if _, err := netConn.Write(reqBuf.Bytes()); err != nil {
		_ = netConn.Close()
		return nil, nil, fmt.Errorf("write websocket handshake: %w", err)
	}

	br := bufio.NewReaderSize(netConn, 32*1024)
	resp, err := http.ReadResponse(br, httpReq)
	if err != nil {
		_ = netConn.Close()
		return nil, nil, fmt.Errorf("read websocket handshake response: %w", err)
	}

	if resp.StatusCode != http.StatusSwitchingProtocols {
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		_ = netConn.Close()
		return nil, resp, fmt.Errorf("websocket upgrade rejected: HTTP %d (%s)", resp.StatusCode, strings.TrimSpace(string(bodyBytes)))
	}

	expectedAccept := computeWSAcceptKey(secKey)
	if got := strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")); got != expectedAccept {
		_ = netConn.Close()
		return nil, resp, errors.New("invalid Sec-WebSocket-Accept from server")
	}

	_ = netConn.SetDeadline(time.Time{})
	rw := bufio.NewReadWriter(br, bufio.NewWriterSize(netConn, 32*1024))
	return &wsConn{conn: netConn, rw: rw, isClient: true}, resp, nil
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" || h == "127.0.0.1" || h == "::1" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

func dialTCPMaybeViaProxy(ctx context.Context, dialer *net.Dialer, host, targetAddr string) (net.Conn, error) {
	if isLoopbackHost(host) {
		return dialer.DialContext(ctx, "tcp", targetAddr)
	}
	rawProxy := strings.TrimSpace(os.Getenv("EDGE_PROXY_URL"))
	if rawProxy == "" {
		return dialer.DialContext(ctx, "tcp", targetAddr)
	}
	pu, err := url.Parse(rawProxy)
	if err != nil || pu.Host == "" {
		return nil, fmt.Errorf("invalid EDGE_PROXY_URL: %w", err)
	}
	proxyHost := pu.Host
	if pu.Port() == "" {
		if strings.EqualFold(pu.Scheme, "https") {
			proxyHost = net.JoinHostPort(pu.Hostname(), "443")
		} else {
			proxyHost = net.JoinHostPort(pu.Hostname(), "80")
		}
	}
	conn, err := dialer.DialContext(ctx, "tcp", proxyHost)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	connectReq := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n", targetAddr, targetAddr)
	if pu.User != nil {
		creds := base64.StdEncoding.EncodeToString([]byte(pu.User.String()))
		connectReq += "Proxy-Authorization: Basic " + creds + "\r\n"
	}
	connectReq += "\r\n"
	if _, err := io.WriteString(conn, connectReq); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = conn.Close()
		return nil, fmt.Errorf("proxy CONNECT rejected: HTTP %d", resp.StatusCode)
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

// WriteFrame writes an RFC 6455 frame (masked when w.isClient == true, unmasked when false).
func (w *wsConn) WriteFrame(opcode byte, payload []byte) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()

	_ = w.conn.SetWriteDeadline(time.Now().Add(20 * time.Second))
	defer func() { _ = w.conn.SetWriteDeadline(time.Time{}) }()

	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0F) // FIN=1
	n := len(payload)
	hdrLen := 2
	maskBit := byte(0)
	if w.isClient {
		maskBit = 0x80
	}

	switch {
	case n < 126:
		hdr[1] = maskBit | byte(n)
	case n <= 65535:
		hdr[1] = maskBit | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = maskBit | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}

	var maskKey [4]byte
	if w.isClient {
		if _, err := rand.Read(maskKey[:]); err != nil {
			return err
		}
		copy(hdr[hdrLen:hdrLen+4], maskKey[:])
		hdrLen += 4
	}

	if _, err := w.rw.Write(hdr[:hdrLen]); err != nil {
		return err
	}
	if n > 0 {
		if w.isClient {
			masked := make([]byte, n)
			for i := 0; i < n; i++ {
				masked[i] = payload[i] ^ maskKey[i%4]
			}
			if _, err := w.rw.Write(masked); err != nil {
				return err
			}
		} else {
			if _, err := w.rw.Write(payload); err != nil {
				return err
			}
		}
	}
	return w.rw.Flush()
}

// WriteJSON marshals v as UTF-8 JSON and sends an RFC 6455 Text frame (opcode 0x1).
func (w *wsConn) WriteJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return w.WriteFrame(wsOpcodeText, raw)
}

func (w *wsConn) readRawFrame() (fin bool, opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err := io.ReadFull(w.rw.Reader, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	fin = (hdr[0] & 0x80) != 0
	opcode = hdr[0] & 0x0F
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7F)

	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(w.rw.Reader, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(w.rw.Reader, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}

	if length > wsMaxMessageBytes {
		_ = w.sendCloseCode(1009) // Message Too Big
		return false, 0, nil, errors.New("websocket frame exceeds 16 MiB limit")
	}

	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(w.rw.Reader, maskKey[:]); err != nil {
			return false, 0, nil, err
		}
	}

	if length > 0 {
		payload = make([]byte, int(length))
		if _, err := io.ReadFull(w.rw.Reader, payload); err != nil {
			return false, 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= maskKey[i%4]
			}
		}
	}
	return fin, opcode, payload, nil
}

// ReadMessage reads a complete (possibly fragmented) RFC 6455 data message while automatically
// answering interleaved Ping (0x9) and Close (0x8) control frames.
func (w *wsConn) ReadMessage(readTimeout time.Duration) (byte, []byte, error) {
	var fragBuf bytes.Buffer
	var msgOpcode byte
	inFragment := false

	for {
		if readTimeout > 0 {
			_ = w.conn.SetReadDeadline(time.Now().Add(readTimeout))
		} else {
			_ = w.conn.SetReadDeadline(time.Time{})
		}
		fin, op, payload, err := w.readRawFrame()
		if err != nil {
			return 0, nil, err
		}

		switch op {
		case wsOpcodePing:
			pong := payload
			if len(pong) > 125 {
				pong = pong[:125]
			}
			if wErr := w.WriteFrame(wsOpcodePong, pong); wErr != nil {
				return 0, nil, wErr
			}
		case wsOpcodePong:
			// Control keepalive acknowledged.
		case wsOpcodeClose:
			reply := payload
			if len(reply) > 125 {
				reply = reply[:125]
			}
			_ = w.WriteFrame(wsOpcodeClose, reply)
			return wsOpcodeClose, nil, io.EOF
		case wsOpcodeText, wsOpcodeBinary:
			if inFragment {
				_ = w.sendCloseCode(1002)
				return 0, nil, errors.New("unexpected new data frame during continuation")
			}
			if fin {
				return op, payload, nil
			}
			inFragment = true
			msgOpcode = op
			fragBuf.Reset()
			fragBuf.Write(payload)
		case wsOpcodeCont:
			if !inFragment {
				_ = w.sendCloseCode(1002)
				return 0, nil, errors.New("unexpected continuation frame")
			}
			if fragBuf.Len()+len(payload) > wsMaxMessageBytes {
				_ = w.sendCloseCode(1009)
				return 0, nil, errors.New("reassembled websocket message exceeds 16 MiB limit")
			}
			fragBuf.Write(payload)
			if fin {
				out := append([]byte(nil), fragBuf.Bytes()...)
				fragBuf.Reset()
				inFragment = false
				return msgOpcode, out, nil
			}
		default:
			// Ignore unknown extension opcodes.
		}
	}
}

// ReadJSON reads the next RFC 6455 Text message and unmarshals it into dst.
func (w *wsConn) ReadJSON(readTimeout time.Duration, dst any) error {
	op, payload, err := w.ReadMessage(readTimeout)
	if err != nil {
		return err
	}
	if op != wsOpcodeText && op != wsOpcodeBinary {
		return fmt.Errorf("unexpected websocket opcode 0x%x", op)
	}
	return json.Unmarshal(payload, dst)
}

func (w *wsConn) sendCloseCode(code uint16) error {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], code)
	return w.WriteFrame(wsOpcodeClose, b[:])
}

// Close closes the underlying socket once.
func (w *wsConn) Close() {
	w.closeOnce.Do(func() {
		_ = w.conn.Close()
	})
}

// ── Credential & Hop-by-Hop Header Sanitization ────────────────────

var hopByHopHeaders = map[string]bool{
	"connection":                true,
	"proxy-connection":          true,
	"keep-alive":                true,
	"proxy-authenticate":        true,
	"proxy-authorization":       true,
	"te":                        true,
	"trailer":                   true,
	"transfer-encoding":         true,
	"upgrade":                   true,
	"host":                      true,
	"content-length":            true,
	"authorization":             true,
	"cookie":                    true,
	"set-cookie":                true,
	"x-forwarded-authorization": true,
}

func isSensitiveOrHopHeader(k string) bool {
	lk := strings.ToLower(strings.TrimSpace(k))
	if lk == "" || hopByHopHeaders[lk] {
		return true
	}
	if strings.HasPrefix(lk, "x-pf-") ||
		strings.HasPrefix(lk, "sec-websocket-") ||
		strings.HasPrefix(lk, "x-consumer-") ||
		strings.HasPrefix(lk, "x-credential-") ||
		strings.HasPrefix(lk, "x-authenticated-") ||
		strings.HasPrefix(lk, "x-inertia") {
		return true
	}
	return false
}

// sanitizeOutboundRequestHeaders strips Authorization, Cookie, X-PF-*, Kong consumer headers,
// and HTTP/1.1 hop-by-hop headers so platform credentials NEVER leak to edge workers.
func sanitizeOutboundRequestHeaders(src http.Header) map[string][]string {
	out := make(map[string][]string)
	for k, vals := range src {
		if isSensitiveOrHopHeader(k) {
			continue
		}
		cleanVals := make([]string, 0, len(vals))
		for _, v := range vals {
			cleanVals = append(cleanVals, strings.NewReplacer("\r", "", "\n", "").Replace(v))
		}
		if len(cleanVals) > 0 {
			out[http.CanonicalHeaderKey(k)] = cleanVals
		}
	}
	return out
}

// sanitizeCustomHeaderMap sanitizes caller-provided JSON header maps before dispatching to edge workers.
func sanitizeCustomHeaderMap(src map[string]string) map[string][]string {
	out := make(map[string][]string)
	for k, v := range src {
		if isSensitiveOrHopHeader(k) {
			continue
		}
		cleanVal := strings.NewReplacer("\r", "", "\n", "").Replace(v)
		out[http.CanonicalHeaderKey(strings.TrimSpace(k))] = []string{cleanVal}
	}
	return out
}

// sanitizeInboundResponseHeaders strips hop-by-hop headers and Set-Cookie before writing edge responses back.
func sanitizeInboundResponseHeaders(src map[string][]string) map[string][]string {
	out := make(map[string][]string)
	for k, vals := range src {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" || hopByHopHeaders[lk] || strings.HasPrefix(lk, "sec-websocket-") {
			continue
		}
		cleanVals := make([]string, 0, len(vals))
		for _, v := range vals {
			cleanVals = append(cleanVals, strings.NewReplacer("\r", "", "\n", "").Replace(v))
		}
		if len(cleanVals) > 0 {
			out[http.CanonicalHeaderKey(k)] = cleanVals
		}
	}
	return out
}
