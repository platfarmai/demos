package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
)

type jwtTestHarness struct {
	priv *rsa.PrivateKey
}

func newJWTTestHarness(t *testing.T) *jwtTestHarness {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubPath := filepath.Join(t.TempDir(), "jwt.pub")
	if err := os.WriteFile(pubPath, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JWT_PUBLIC_KEY_FILE", pubPath)
	t.Setenv("PF_ACCEPT_SERVICE_TOKENS", "*")
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "1")
	pfauth.Load()
	return &jwtTestHarness{priv: priv}
}

func (h *jwtTestHarness) mintAccess(t *testing.T, tenantID, userID int, username, role string) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"aud":       "platfarm",
		"tokenType": "access",
		"tenantId":  tenantID,
		"userId":    userID,
		"username":  username,
		"role":      role,
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	s, err := tok.SignedString(h.priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (h *jwtTestHarness) mintService(t *testing.T, svcName string, scopes []string) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"aud":       "platfarm",
		"tokenType": "service",
		"svc":       svcName,
		"scopes":    scopes,
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	s, err := tok.SignedString(h.priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func openTestRouter(t *testing.T) (*gin.Engine, *Hub) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := initRealtimeDB(db); err != nil {
		t.Fatal(err)
	}
	hub := NewHub()
	return newRouter(db, hub, nil), hub
}

type parsedSSEFrame struct {
	ID    int64
	Event string
	Data  OutboundEvent
}

func readNextSSEEvent(t *testing.T, r *bufio.Reader, timeout time.Duration) parsedSSEFrame {
	t.Helper()
	type res struct {
		frame parsedSSEFrame
		err   error
	}
	ch := make(chan res, 1)
	go func() {
		var (
			idStr   string
			evName  string
			dataBuf strings.Builder
		)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				ch <- res{err: err}
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if strings.HasPrefix(line, ":") {
				// SSE comment / heartbeat
				continue
			}
			if line == "" {
				if dataBuf.Len() == 0 && idStr == "" && evName == "" {
					continue
				}
				id, _ := strconv.ParseInt(idStr, 10, 64)
				var out OutboundEvent
				if uErr := json.Unmarshal([]byte(dataBuf.String()), &out); uErr != nil {
					ch <- res{err: fmt.Errorf("unmarshal sse data %q: %w", dataBuf.String(), uErr)}
					return
				}
				ch <- res{frame: parsedSSEFrame{ID: id, Event: evName, Data: out}}
				return
			}
			if v, ok := strings.CutPrefix(line, "id:"); ok {
				idStr = strings.TrimSpace(v)
			} else if v, ok := strings.CutPrefix(line, "event:"); ok {
				evName = strings.TrimSpace(v)
			} else if v, ok := strings.CutPrefix(line, "data:"); ok {
				if dataBuf.Len() > 0 {
					dataBuf.WriteByte('\n')
				}
				dataBuf.WriteString(strings.TrimSpace(v))
			}
		}
	}()

	select {
	case out := <-ch:
		if out.err != nil {
			t.Fatalf("readNextSSEEvent error: %v", out.err)
		}
		return out.frame
	case <-time.After(timeout):
		t.Fatalf("timed out after %v waiting for SSE event", timeout)
		return parsedSSEFrame{}
	}
}

func TestMeAuthAndPublishPermissions(t *testing.T) {
	jh := newJWTTestHarness(t)
	r, _ := openTestRouter(t)

	// 1. Unauthenticated /api/realtime/me -> 401
	wNoTok := httptest.NewRecorder()
	r.ServeHTTP(wNoTok, httptest.NewRequest(http.MethodGet, "/api/realtime/me", nil))
	if wNoTok.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", wNoTok.Code)
	}

	// 2. Valid access token -> 200 with accurate claims
	memberTok := jh.mintAccess(t, 7, 42, "alice", "member")
	reqMe := httptest.NewRequest(http.MethodGet, "/api/realtime/me", nil)
	reqMe.Header.Set("Authorization", "Bearer "+memberTok)
	wMe := httptest.NewRecorder()
	r.ServeHTTP(wMe, reqMe)
	if wMe.Code != http.StatusOK {
		t.Fatalf("expected 200 on /me, got %d: %s", wMe.Code, wMe.Body.String())
	}
	var meBody map[string]any
	_ = json.Unmarshal(wMe.Body.Bytes(), &meBody)
	if meBody["username"] != "alice" || int(meBody["tenantId"].(float64)) != 7 || meBody["service"] != "svc-realtime" {
		t.Fatalf("unexpected /me body: %+v", meBody)
	}

	// 3. Tampered token -> 401
	reqTampered := httptest.NewRequest(http.MethodGet, "/api/realtime/me", nil)
	reqTampered.Header.Set("Authorization", "Bearer "+memberTok[:len(memberTok)-2]+"xx")
	wTampered := httptest.NewRecorder()
	r.ServeHTTP(wTampered, reqTampered)
	if wTampered.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for tampered token, got %d", wTampered.Code)
	}

	// 4. Non-admin member cannot publish -> 403
	pubPayload := []byte(`{"topic":"orders","event":"order.paid","data":{"amount":100}}`)
	reqMemberPub := httptest.NewRequest(http.MethodPost, "/api/realtime/publish", bytes.NewReader(pubPayload))
	reqMemberPub.Header.Set("Content-Type", "application/json")
	reqMemberPub.Header.Set("Authorization", "Bearer "+memberTok)
	wMemberPub := httptest.NewRecorder()
	r.ServeHTTP(wMemberPub, reqMemberPub)
	if wMemberPub.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin publish, got %d", wMemberPub.Code)
	}

	// 5. Service token without svc-realtime scope -> 403
	unscopedSvcTok := jh.mintService(t, "svc-other", []string{"svc-billing:charge"})
	reqUnscoped := httptest.NewRequest(http.MethodPost, "/api/realtime/publish", bytes.NewReader(pubPayload))
	reqUnscoped.Header.Set("Content-Type", "application/json")
	reqUnscoped.Header.Set("Authorization", "Bearer "+unscopedSvcTok)
	wUnscoped := httptest.NewRecorder()
	r.ServeHTTP(wUnscoped, reqUnscoped)
	if wUnscoped.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unscoped service token, got %d", wUnscoped.Code)
	}

	// 6. Service token WITH svc-realtime:publish scope -> 200
	scopedSvcTok := jh.mintService(t, "svc-orders", []string{"svc-realtime:publish"})
	reqScoped := httptest.NewRequest(http.MethodPost, "/api/realtime/publish", bytes.NewReader(pubPayload))
	reqScoped.Header.Set("Content-Type", "application/json")
	reqScoped.Header.Set("Authorization", "Bearer "+scopedSvcTok)
	wScoped := httptest.NewRecorder()
	r.ServeHTTP(wScoped, reqScoped)
	if wScoped.Code != http.StatusOK {
		t.Fatalf("expected 200 for scoped service token, got %d: %s", wScoped.Code, wScoped.Body.String())
	}
}

func TestSSELiveDeliveryCrossTenantIsolationAndLastEventIDReplay(t *testing.T) {
	jh := newJWTTestHarness(t)
	r, _ := openTestRouter(t)
	ts := httptest.NewServer(r)
	defer ts.Close()

	tenantATok := jh.mintAccess(t, 10, 101, "tenantA-user", "member")
	tenantBTok := jh.mintAccess(t, 20, 202, "tenantB-user", "member")
	adminTok := jh.mintAccess(t, 0, 1, "superadmin", "admin")

	httpClient := &http.Client{}

	// Open live SSE stream for Tenant A (tenantId=10, userId=101, topics=orders)
	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	reqA, _ := http.NewRequestWithContext(ctxA, http.MethodGet, ts.URL+"/api/realtime/stream?topics=orders", nil)
	reqA.Header.Set("Authorization", "Bearer "+tenantATok)
	respA, err := httpClient.Do(reqA)
	if err != nil {
		t.Fatal(err)
	}
	defer respA.Body.Close()
	if respA.StatusCode != http.StatusOK {
		t.Fatalf("SSE connect A failed: %d", respA.StatusCode)
	}
	readerA := bufio.NewReader(respA.Body)

	// Open live SSE stream for Tenant B (tenantId=20, userId=202, wildcard topics=*)
	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	reqB, _ := http.NewRequestWithContext(ctxB, http.MethodGet, ts.URL+"/api/realtime/stream?topics=*", nil)
	reqB.AddCookie(&http.Cookie{Name: "pf_access", Value: tenantBTok})
	respB, err := httpClient.Do(reqB)
	if err != nil {
		t.Fatal(err)
	}
	defer respB.Body.Close()
	if respB.StatusCode != http.StatusOK {
		t.Fatalf("SSE connect B failed: %d", respB.StatusCode)
	}
	readerB := bufio.NewReader(respB.Body)

	publish := func(tenantID, userID int, topic, event string, data any) (int64, int) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{
			"tenantId": tenantID,
			"userId":   userID,
			"topic":    topic,
			"event":    event,
			"data":     data,
		})
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/realtime/publish", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+adminTok)
		res, pErr := httpClient.Do(req)
		if pErr != nil {
			t.Fatal(pErr)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(res.Body)
			t.Fatalf("publish failed (%d): %s", res.StatusCode, string(b))
		}
		var out struct {
			ID             int64 `json:"id"`
			DeliveredLocal int   `json:"deliveredLocal"`
		}
		_ = json.NewDecoder(res.Body).Decode(&out)
		return out.ID, out.DeliveredLocal
	}

	// 1. Publish Event #1 to Tenant A (tenantId=10) -> Tenant A receives immediately, Tenant B gets 0!
	id1, deliv1 := publish(10, 0, "orders", "order.paid", map[string]any{"orderNo": "A-1001"})
	if deliv1 != 1 {
		t.Fatalf("expected deliveredLocal=1 (only Tenant A), got %d", deliv1)
	}
	evA1 := readNextSSEEvent(t, readerA, 2*time.Second)
	if evA1.ID != id1 || evA1.Event != "order.paid" || !strings.Contains(string(evA1.Data.Data), "A-1001") {
		t.Fatalf("unexpected SSE event for Tenant A: %+v", evA1)
	}

	// 2. Publish Event #2 to Tenant B (tenantId=20) -> Tenant B's VERY FIRST event MUST be id2 (never saw id1!)
	id2, deliv2 := publish(20, 0, "orders", "order.paid", map[string]any{"orderNo": "B-2002"})
	if deliv2 != 1 {
		t.Fatalf("expected deliveredLocal=1 (only Tenant B), got %d", deliv2)
	}
	evB1 := readNextSSEEvent(t, readerB, 2*time.Second)
	if evB1.ID != id2 || evB1.Data.TenantID != 20 || !strings.Contains(string(evB1.Data.Data), "B-2002") {
		t.Fatalf("cross-tenant leak or wrong event on Tenant B: got %+v", evB1)
	}

	// 3. Disconnect Tenant A, publish missed messages across tenants/users/topics, then reconnect with Last-Event-ID
	cancelA()
	_ = respA.Body.Close()

	// Missed broadcast for Tenant A on subscribed topic "orders" -> MUST replay
	id3, _ := publish(10, 0, "orders", "order.packed", map[string]any{"orderNo": "A-1002"})
	// Event for Tenant B -> MUST NOT replay to Tenant A
	_, _ = publish(20, 0, "orders", "order.packed", map[string]any{"orderNo": "B-LEAK"})
	// Event for another user (userId=999) in Tenant A -> MUST NOT replay to userId=101
	_, _ = publish(10, 999, "orders", "order.secret", map[string]any{"secret": "other-user"})
	// Event on unsubscribed topic "chat" in Tenant A -> MUST NOT replay to topics=orders
	_, _ = publish(10, 0, "chat", "chat.msg", map[string]any{"text": "wrong-topic"})
	// Targeted event specifically for userId=101 in Tenant A on "orders" -> MUST replay
	id7, _ := publish(10, 101, "orders", "order.shipped", map[string]any{"orderNo": "A-1003"})

	ctxA2, cancelA2 := context.WithCancel(context.Background())
	defer cancelA2()
	reqReplay, _ := http.NewRequestWithContext(ctxA2, http.MethodGet, ts.URL+"/api/realtime/stream?topics=orders", nil)
	reqReplay.Header.Set("Authorization", "Bearer "+tenantATok)
	reqReplay.Header.Set("Last-Event-ID", strconv.FormatInt(id1, 10))
	respReplay, err := httpClient.Do(reqReplay)
	if err != nil {
		t.Fatal(err)
	}
	defer respReplay.Body.Close()
	readerReplay := bufio.NewReader(respReplay.Body)

	replayed1 := readNextSSEEvent(t, readerReplay, 2*time.Second)
	replayed2 := readNextSSEEvent(t, readerReplay, 2*time.Second)
	if replayed1.ID != id3 || replayed1.Event != "order.packed" {
		t.Fatalf("expected first replayed event id=%d (order.packed), got %+v", id3, replayed1)
	}
	if replayed2.ID != id7 || replayed2.Event != "order.shipped" {
		t.Fatalf("expected second replayed event id=%d (order.shipped), got %+v", id7, replayed2)
	}
}

func writeMaskedClientWSFrame(w io.Writer, opcode byte, payload []byte) error {
	maskKey := [4]byte{0x37, 0xFA, 0x21, 0x3D}
	var buf bytes.Buffer
	buf.WriteByte(0x80 | (opcode & 0x0F))
	if len(payload) < 126 {
		buf.WriteByte(0x80 | byte(len(payload)))
	} else {
		buf.WriteByte(0x80 | 126)
		var ext [2]byte
		binary.BigEndian.PutUint16(ext[:], uint16(len(payload)))
		buf.Write(ext[:])
	}
	buf.Write(maskKey[:])
	masked := make([]byte, len(payload))
	for i := range payload {
		masked[i] = payload[i] ^ maskKey[i%4]
	}
	buf.Write(masked)
	_, err := w.Write(buf.Bytes())
	return err
}

func readServerWSFrame(r *bufio.Reader) (opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode = hdr[0] & 0x0F
	if (hdr[1] & 0x80) != 0 {
		return 0, nil, fmt.Errorf("RFC 6455 violation: server->client frame must not be masked")
	}
	length := uint64(hdr[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > 0 {
		payload = make([]byte, int(length))
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
	}
	return opcode, payload, nil
}

func TestRFC6455WebSocketHandshakePingPongAndLiveFrame(t *testing.T) {
	jh := newJWTTestHarness(t)
	r, hub := openTestRouter(t)
	ts := httptest.NewServer(r)
	defer ts.Close()

	userTok := jh.mintAccess(t, 5, 88, "ws-client", "member")
	svcTok := jh.mintService(t, "svc-pay", []string{"svc-realtime:publish"})

	conn, err := net.DialTimeout("tcp", ts.Listener.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// Standard RFC 6455 §1.3 sample Sec-WebSocket-Key -> expected Sec-WebSocket-Accept
	const sampleKey = "dGhlIHNhbXBsZSBub25jZQ=="
	const expectedAccept = "s3pPLMBiTxaQ9kYGzzhZRbK+xOo="

	upgradeReq := fmt.Sprintf(
		"GET /api/realtime/ws?topics=payments HTTP/1.1\r\n"+
			"Host: %s\r\n"+
			"Upgrade: websocket\r\n"+
			"Connection: Upgrade\r\n"+
			"Sec-WebSocket-Version: 13\r\n"+
			"Sec-WebSocket-Key: %s\r\n"+
			"Authorization: Bearer %s\r\n\r\n",
		ts.Listener.Addr().String(), sampleKey, userTok,
	)
	if _, err := io.WriteString(conn, upgradeReq); err != nil {
		t.Fatal(err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read WS upgrade response: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101 Switching Protocols, got %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Sec-WebSocket-Accept"); got != expectedAccept {
		t.Fatalf("Sec-WebSocket-Accept mismatch: want %q, got %q", expectedAccept, got)
	}

	// Wait until subscriber is registered in Hub
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if hub.Snapshot(5, true, false, false).WSConnections == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 1. Send masked RFC 6455 Ping (0x9) -> expect unmasked Pong (0xA) with identical payload
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if err := writeMaskedClientWSFrame(conn, wsOpcodePing, []byte("hb-check")); err != nil {
		t.Fatal(err)
	}
	op, pongPayload, err := readServerWSFrame(br)
	if err != nil {
		t.Fatalf("read pong frame: %v", err)
	}
	if op != wsOpcodePong || string(pongPayload) != "hb-check" {
		t.Fatalf("expected Pong(0xA) 'hb-check', got opcode=0x%x payload=%q", op, string(pongPayload))
	}

	// 2. Push event via pfclient.RealtimePush -> verify live RFC 6455 Text frame reception
	cli := pfclient.New(pfclient.Config{
		GatewayURL:  ts.URL,
		StaticToken: svcTok,
	})
	if err := cli.RealtimePush(context.Background(), pfclient.RealtimePushRequest{
		TenantID: 5,
		UserID:   88,
		Topic:    "payments",
		Event:    "payment.succeeded",
		Data:     map[string]any{"orderNo": "PAY-2026-77", "amount": 5200},
	}); err != nil {
		t.Fatalf("pfclient.RealtimePush failed: %v", err)
	}

	op2, txtPayload, err := readServerWSFrame(br)
	if err != nil {
		t.Fatalf("read live text frame: %v", err)
	}
	if op2 != wsOpcodeText {
		t.Fatalf("expected Text frame (0x1), got 0x%x", op2)
	}
	var gotEv OutboundEvent
	if err := json.Unmarshal(txtPayload, &gotEv); err != nil {
		t.Fatalf("invalid WS JSON frame %q: %v", string(txtPayload), err)
	}
	if gotEv.Event != "payment.succeeded" || gotEv.TenantID != 5 || !strings.Contains(string(gotEv.Data), "PAY-2026-77") {
		t.Fatalf("unexpected WS event payload: %+v", gotEv)
	}

	// 3. Send masked Close frame (0x8) and verify server echoes Close frame cleanly
	if err := writeMaskedClientWSFrame(conn, wsOpcodeClose, []byte{0x03, 0xE8}); err != nil {
		t.Fatal(err)
	}
	opClose, _, err := readServerWSFrame(br)
	if err != nil || opClose != wsOpcodeClose {
		t.Fatalf("expected server Close frame (0x8), got op=0x%x err=%v", opClose, err)
	}
}

func TestRedisBusMultiReplicaFanoutWithoutOriginDuplicate(t *testing.T) {
	// Start minimal in-process RESP2 Pub/Sub broker to verify multi-replica RedisBus fanout.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var (
		subMu sync.Mutex
		subs  []*bufio.Writer
	)
	go func() {
		for {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				r := bufio.NewReader(conn)
				w := bufio.NewWriter(conn)
				for {
					val, rErr := readRESPValue(r)
					if rErr != nil {
						return
					}
					arr, ok := val.([]any)
					if !ok || len(arr) == 0 {
						continue
					}
					cmd, _ := arr[0].(string)
					switch strings.ToUpper(cmd) {
					case "SUBSCRIBE":
						ch, _ := arr[1].(string)
						subMu.Lock()
						subs = append(subs, w)
						subMu.Unlock()
						_, _ = fmt.Fprintf(w, "*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:1\r\n", len(ch), ch)
						_ = w.Flush()
					case "PUBLISH":
						ch, _ := arr[1].(string)
						msg, _ := arr[2].(string)
						subMu.Lock()
						targets := append([]*bufio.Writer(nil), subs...)
						subMu.Unlock()
						for _, sw := range targets {
							_, _ = fmt.Fprintf(sw, "*3\r\n$7\r\nmessage\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(ch), ch, len(msg), msg)
							_ = sw.Flush()
						}
						_, _ = fmt.Fprintf(w, ":%d\r\n", len(targets))
						_ = w.Flush()
					}
				}
			}(c)
		}
	}()

	redisURL := "redis://" + ln.Addr().String() + "/0"
	hub1 := NewHub()
	hub2 := NewHub()

	subNode1 := hub1.Register(1, 10, "u1", "sse", "orders")
	subNode2 := hub2.Register(1, 20, "u2", "sse", "orders")

	bus1 := NewRedisBus(redisURL, hub1.NodeID(), func(ev OutboundEvent) {
		hub1.DeliverLocal(ev)
	})
	defer bus1.Close()

	bus2 := NewRedisBus(redisURL, hub2.NodeID(), func(ev OutboundEvent) {
		hub2.DeliverLocal(ev)
	})
	defer bus2.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if bus1.Connected() && bus2.Connected() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !bus1.Connected() || !bus2.Connected() {
		t.Fatal("expected both RedisBus instances to connect to mock RESP broker")
	}

	ev := OutboundEvent{
		ID:        99,
		TenantID:  1,
		UserID:    0,
		Topic:     "orders",
		Event:     "order.created",
		Data:      json.RawMessage(`{"ok":true}`),
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	// Simulate Node 1 publishing locally + over Redis bus
	hub1.DeliverLocal(ev)
	if err := bus1.Publish(ev); err != nil {
		t.Fatalf("bus1.Publish failed: %v", err)
	}

	// Node 2 subscriber MUST receive the event from Redis Pub/Sub
	select {
	case got := <-subNode2.Ch:
		if got.ID != 99 || got.Event != "order.created" {
			t.Fatalf("unexpected event on replica 2: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("replica 2 did not receive event over RedisBus")
	}

	// Node 1 subscriber received exactly 1 local copy and MUST NOT get a duplicate from Redis loopback!
	if got1 := <-subNode1.Ch; got1.ID != 99 {
		t.Fatalf("unexpected local event on replica 1: %+v", got1)
	}
	time.Sleep(60 * time.Millisecond)
	select {
	case dup := <-subNode1.Ch:
		t.Fatalf("origin node double-delivered event from Redis loopback: %+v", dup)
	default:
	}
}

func TestRealtimeSecurityTenantIsolationWSPublishOriginAndSSRF(t *testing.T) {
	jh := newJWTTestHarness(t)
	_, r := openTestGateway(t)
	ts := httptest.NewServer(r)
	defer ts.Close()

	t1AdminTok := jh.mintAccess(t, 10, 1, "t1admin", "admin")
	superTok := jh.mintAccess(t, 0, 1, "root", "admin")
	userTok := jh.mintAccess(t, 10, 42, "enduser", "user")

	doJSON := func(method, path, tok string, body any) *http.Response {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, ts.URL+path, rdr)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 1. Tenant admin (tenantId=10) CANNOT publish, query presence/history, kick, or upsert global tenantId=0 routes across tenants!
	for _, resp := range []*http.Response{
		doJSON(http.MethodPost, "/api/realtime/publish", t1AdminTok, map[string]any{"tenantId": 20, "event": "x", "data": map[string]any{}}),
		doJSON(http.MethodGet, "/api/realtime/presence?tenantId=20", t1AdminTok, nil),
		doJSON(http.MethodGet, "/api/realtime/history?tenantId=20", t1AdminTok, nil),
		doJSON(http.MethodGet, "/api/realtime/history?tenantId=all", t1AdminTok, nil),
		doJSON(http.MethodPost, "/api/realtime/kick", t1AdminTok, map[string]any{"tenantId": 20, "userId": 1}),
		doJSON(http.MethodPost, "/api/realtime/routes", t1AdminTok, map[string]any{"tenantId": 0, "eventPattern": "sys.*", "targetUrl": "https://api.example.com/rpc"}),
	} {
		code := resp.StatusCode
		resp.Body.Close()
		if code != http.StatusForbidden {
			t.Fatalf("expected 403 Forbidden on cross-tenant / global operation by tenant admin, got %d", code)
		}
	}
	// Superadmin CAN create global route and relative /api/... gateway route
	okResp := doJSON(http.MethodPost, "/api/realtime/routes", superTok, map[string]any{
		"tenantId":     0,
		"eventPattern": "sys.*",
		"targetUrl":    "/api/demo/rpc",
	})
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for superadmin relative /api/... global route, got %d", okResp.StatusCode)
	}

	// 2. SSRF guard on POST /api/realtime/routes when PFNET_ALLOW_LOCAL_TEST=0
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "0")
	for _, badURL := range []string{"http://auth:8080/internal/keys", "http://169.254.169.254/latest/meta-data", "http://127.0.0.1:8080/echo"} {
		sr := doJSON(http.MethodPost, "/api/realtime/routes", superTok, map[string]any{
			"tenantId":     10,
			"eventPattern": "evil.*",
			"targetUrl":    badURL,
		})
		code := sr.StatusCode
		sr.Body.Close()
		if code != http.StatusBadRequest {
			t.Fatalf("expected 400 SSRF block for route targetUrl=%q, got %d", badURL, code)
		}
	}
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "1")

	// 3. Cookie-authenticated WebSocket upgrade MUST check Origin header
	dialCookieWS := func(originHeader string) int {
		conn, err := net.DialTimeout("tcp", ts.Listener.Addr().String(), 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		origLine := ""
		if originHeader != "" {
			origLine = "Origin: " + originHeader + "\r\n"
		}
		rawReq := fmt.Sprintf(
			"GET /api/realtime/ws HTTP/1.1\r\n"+
				"Host: %s\r\n"+
				"Upgrade: websocket\r\n"+
				"Connection: Upgrade\r\n"+
				"Sec-WebSocket-Version: 13\r\n"+
				"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n"+
				"%s"+
				"Cookie: pf_access=%s\r\n\r\n",
			ts.Listener.Addr().String(), origLine, userTok,
		)
		_, _ = io.WriteString(conn, rawReq)
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodGet})
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode
	}
	if code := dialCookieWS("https://evil.attacker.com"); code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin cookie WS upgrade, got %d", code)
	}
	if code := dialCookieWS(""); code != http.StatusForbidden {
		t.Fatalf("expected 403 for missing Origin on cookie WS upgrade, got %d", code)
	}
	if code := dialCookieWS("http://" + ts.Listener.Addr().String()); code != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101 for same-origin cookie WS upgrade, got %d", code)
	}

	// 4. Unprivileged WS client frame cannot publish to arbitrary tenant topics; allowed on client.* with forced sender/userId
	conn, br := dialRawWS(t, ts.Listener.Addr().String(), "/api/realtime/ws?topics=client.cursor", userTok)
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(4 * time.Second))

	_ = writeMaskedClientWSFrame(conn, wsOpcodeText, []byte(`{"op":"publish","ackId":"p-bad","topic":"orders","event":"order.paid","data":{"amount":9999}}`))
	_, badAck, err := readServerWSFrame(br)
	if err != nil || !strings.Contains(string(badAck), `"ok":false`) {
		t.Fatalf("expected unprivileged client publish to 'orders' to fail, got %s (err=%v)", string(badAck), err)
	}

	_ = writeMaskedClientWSFrame(conn, wsOpcodeText, []byte(`{"op":"publish","ackId":"p-ok","topic":"client.cursor","event":"cursor.move","data":{"userId":1,"sender":"spoofed-admin","x":50}}`))
	var gotBroadcast OutboundEvent
	for i := 0; i < 2; i++ {
		_, rawF, fErr := readServerWSFrame(br)
		if fErr != nil {
			t.Fatal(fErr)
		}
		var cand OutboundEvent
		if json.Unmarshal(rawF, &cand) == nil && cand.Event == "cursor.move" {
			gotBroadcast = cand
		}
	}
	if gotBroadcast.Sender != "enduser" || strings.Contains(string(gotBroadcast.Data), "spoofed-admin") || !strings.Contains(string(gotBroadcast.Data), `"userId":42`) {
		t.Fatalf("expected forced verified userId=42 and sender=enduser, got %+v data=%s", gotBroadcast, string(gotBroadcast.Data))
	}
}
