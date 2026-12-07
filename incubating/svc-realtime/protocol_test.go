package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pform"
	"github.com/quic-go/quic-go"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"platfarm/sdk/go/metrics"
)

func openTestGateway(t *testing.T) (*Gateway, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := initRealtimeDB(db); err != nil {
		t.Fatal(err)
	}
	gw := NewGateway(db, NewHub(), nil)
	gw.ProtocolSecret = "test-proto-secret-2026"
	return gw, newRouterWithGateway(gw)
}

func startMockUpstreamRPC(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			TenantID int            `json:"tenantId"`
			UserID   int            `json:"userId"`
			Username string         `json:"username"`
			Protocol string         `json:"protocol"`
			Event    string         `json:"event"`
			Data     map[string]any `json:"data"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"bad json"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":             true,
			"handledEvent":   body.Event,
			"echoProtocol":   body.Protocol,
			"headerTenant":   r.Header.Get("X-PF-Tenant-Id"),
			"headerUser":     r.Header.Get("X-PF-User-Id"),
			"headerUsername": r.Header.Get("X-PF-Username"),
			"headerProtocol": r.Header.Get("X-PF-Protocol"),
			"echoData":       body.Data,
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func createRouteViaHTTP(t *testing.T, baseURL, adminTok string, tenantID int, pattern, targetURL string) int64 {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{
		"tenantId":     tenantID,
		"eventPattern": pattern,
		"targetUrl":    targetURL,
		"timeoutMs":    3000,
		"enabled":      true,
	})
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/realtime/routes", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+adminTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST /routes failed (%d): %s", resp.StatusCode, string(b))
	}
	var out RealtimeRouteRow
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out.ID
}

func publishViaHTTP(t *testing.T, baseURL, adminTok string, tenantID, userID int, topic, event string, data any) PublishResult {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{
		"tenantId": tenantID,
		"userId":   userID,
		"topic":    topic,
		"event":    event,
		"data":     data,
	})
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/realtime/publish", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+adminTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST /publish failed (%d): %s", resp.StatusCode, string(b))
	}
	var out PublishResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func dialRawWS(t *testing.T, addr, pathWithQuery, token string) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	upgradeReq := fmt.Sprintf(
		"GET %s HTTP/1.1\r\n"+
			"Host: %s\r\n"+
			"Upgrade: websocket\r\n"+
			"Connection: Upgrade\r\n"+
			"Sec-WebSocket-Version: 13\r\n"+
			"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n"+
			"Authorization: Bearer %s\r\n\r\n",
		pathWithQuery, addr, token,
	)
	if _, err := io.WriteString(conn, upgradeReq); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		t.Fatalf("WS handshake error: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		t.Fatalf("expected 101 Switching Protocols, got %d", resp.StatusCode)
	}
	return conn, br
}

func TestBidirectionalWebSocketSubscribeRPCPingAndMetrics(t *testing.T) {
	jh := newJWTTestHarness(t)
	_, r := openTestGateway(t)
	// Wrap router in metrics.Middleware to verify Hijack() & Flush() work end-to-end!
	ts := httptest.NewServer(metrics.Middleware("svc-realtime", r))
	defer ts.Close()

	upstream := startMockUpstreamRPC(t)
	adminTok := jh.mintAccess(t, 11, 1, "admin", "admin")
	userTok := jh.mintAccess(t, 11, 55, "alice", "member")

	// Register wildcard route "chat.*" via Admin CRUD API
	routeID := createRouteViaHTTP(t, ts.URL, adminTok, 11, "chat.*", upstream.URL)
	if routeID <= 0 {
		t.Fatalf("expected positive route ID")
	}

	// Verify GET /routes returns our rule
	reqList, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/realtime/routes?tenantId=11", nil)
	reqList.Header.Set("Authorization", "Bearer "+adminTok)
	resList, err := http.DefaultClient.Do(reqList)
	if err != nil {
		t.Fatal(err)
	}
	var listOut struct {
		Items []RealtimeRouteRow `json:"items"`
	}
	_ = json.NewDecoder(resList.Body).Decode(&listOut)
	resList.Body.Close()
	if len(listOut.Items) != 1 || listOut.Items[0].EventPattern != "chat.*" {
		t.Fatalf("unexpected routes list: %+v", listOut.Items)
	}

	conn, br := dialRawWS(t, ts.Listener.Addr().String(), "/api/realtime/ws?topics=default", userTok)
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	// 1. JSON ping -> pong
	if err := writeMaskedClientWSFrame(conn, wsOpcodeText, []byte(`{"op":"ping"}`)); err != nil {
		t.Fatal(err)
	}
	op, payload, err := readServerWSFrame(br)
	if err != nil || op != wsOpcodeText {
		t.Fatalf("read pong text frame: op=0x%x err=%v", op, err)
	}
	var pong ServerPong
	if err := json.Unmarshal(payload, &pong); err != nil || pong.Event != "pong" || pong.TS == 0 {
		t.Fatalf("expected pong with ts, got %s", string(payload))
	}

	// 2. Live subscribe to "alerts" -> __ack
	if err := writeMaskedClientWSFrame(conn, wsOpcodeText, []byte(`{"op":"subscribe","topics":["alerts"],"ackId":"sub-1"}`)); err != nil {
		t.Fatal(err)
	}
	_, subAckRaw, err := readServerWSFrame(br)
	if err != nil {
		t.Fatal(err)
	}
	var subAck ServerAck
	if err := json.Unmarshal(subAckRaw, &subAck); err != nil || subAck.Event != "__ack" || subAck.AckID != "sub-1" || !strings.Contains(string(subAck.Data), "alerts") {
		t.Fatalf("unexpected subscribe ack: %s", string(subAckRaw))
	}

	// Publish to "alerts" via HTTP -> WS client receives it immediately
	publishViaHTTP(t, ts.URL, adminTok, 11, 0, "alerts", "alert.fired", map[string]any{"level": "high"})
	_, evRaw, err := readServerWSFrame(br)
	if err != nil {
		t.Fatal(err)
	}
	var gotEv OutboundEvent
	if err := json.Unmarshal(evRaw, &gotEv); err != nil || gotEv.Topic != "alerts" || gotEv.Event != "alert.fired" {
		t.Fatalf("expected live alert event, got %s", string(evRaw))
	}

	// 3. Upstream HTTP RPC dispatch over WebSocket -> __ack with upstream JSON
	if err := writeMaskedClientWSFrame(conn, wsOpcodeText, []byte(`{"op":"rpc","event":"chat.send","ackId":"rpc-1","data":{"text":"hello ws"}}`)); err != nil {
		t.Fatal(err)
	}
	_, rpcAckRaw, err := readServerWSFrame(br)
	if err != nil {
		t.Fatal(err)
	}
	var rpcAck struct {
		Event string         `json:"event"`
		AckID string         `json:"ackId"`
		Data  map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rpcAckRaw, &rpcAck); err != nil {
		t.Fatal(err)
	}
	if rpcAck.Event != "__ack" || rpcAck.AckID != "rpc-1" || rpcAck.Data["handledEvent"] != "chat.send" || rpcAck.Data["headerProtocol"] != "ws" {
		t.Fatalf("unexpected RPC ack: %s", string(rpcAckRaw))
	}

	// 4. DELETE /routes/:id works
	reqDel, _ := http.NewRequest(http.MethodDelete, fmt.Sprintf("%s/api/realtime/routes/%d", ts.URL, routeID), nil)
	reqDel.Header.Set("Authorization", "Bearer "+adminTok)
	resDel, err := http.DefaultClient.Do(reqDel)
	if err != nil {
		t.Fatal(err)
	}
	resDel.Body.Close()
	if resDel.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on DELETE /routes/:id, got %d", resDel.StatusCode)
	}

	// 5. Verify /metrics exposes Prometheus metrics
	mResp, err := http.Get(ts.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	mBody, _ := io.ReadAll(mResp.Body)
	mResp.Body.Close()
	if mResp.StatusCode != http.StatusOK || !strings.Contains(string(mBody), "http_requests_total") {
		t.Fatalf("expected Prometheus /metrics output, got %d", mResp.StatusCode)
	}
}

func writeLenPrefixedFrame(w io.Writer, payload []byte) error {
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func readLenPrefixedFrame(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	buf := make([]byte, int(n))
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func TestNativeTCPNDJSONAndLengthPrefixedFraming(t *testing.T) {
	jh := newJWTTestHarness(t)
	gw, r := openTestGateway(t)
	ts := httptest.NewServer(r)
	defer ts.Close()

	upstream := startMockUpstreamRPC(t)
	adminTok := jh.mintAccess(t, 22, 1, "admin", "admin")
	superAdminTok := jh.mintAccess(t, 0, 1, "superadmin", "admin")
	userTok := jh.mintAccess(t, 22, 301, "tcp-ndjson-user", "member")
	createRouteViaHTTP(t, ts.URL, superAdminTok, 0, "order.*", upstream.URL)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tcpGW, err := StartTCPGateway(ctx, "127.0.0.1:0", gw)
	if err != nil {
		t.Fatal(err)
	}
	defer tcpGW.Close()

	// --- Case A: NDJSON Framing (JWT auth) ---
	c1, err := net.DialTimeout("tcp", tcpGW.Addr(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	_ = c1.SetDeadline(time.Now().Add(5 * time.Second))
	r1 := bufio.NewReader(c1)

	// Auth with RS256 JWT
	fmt.Fprintf(c1, "{\"op\":\"auth\",\"ackId\":\"a1\",\"token\":%q,\"topics\":[\"default\"]}\n", userTok)
	line1, err := r1.ReadBytes('\n')
	if err != nil {
		t.Fatalf("NDJSON auth read err: %v", err)
	}
	if !strings.Contains(string(line1), `"__ack"`) || !strings.Contains(string(line1), `"protocol":"tcp"`) {
		t.Fatalf("unexpected NDJSON auth ack: %s", string(line1))
	}

	// Subscribe to "orders"
	_, _ = io.WriteString(c1, "{\"op\":\"subscribe\",\"ackId\":\"s1\",\"topics\":[\"orders\"]}\n")
	lineSub, err := r1.ReadBytes('\n')
	if err != nil || !strings.Contains(string(lineSub), `"orders"`) {
		t.Fatalf("unexpected NDJSON subscribe ack: %s (err=%v)", string(lineSub), err)
	}

	// --- Case B: 4-Byte Length-Prefixed Framing (Shared Secret auth) ---
	c2, err := net.DialTimeout("tcp", tcpGW.Addr(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	_ = c2.SetDeadline(time.Now().Add(5 * time.Second))

	authLP := []byte(`{"op":"auth","ackId":"lp-auth","secret":"test-proto-secret-2026","tenantId":22,"userId":302,"username":"tcp-lp-user","topics":["orders"]}`)
	if err := writeLenPrefixedFrame(c2, authLP); err != nil {
		t.Fatal(err)
	}
	lpAck, err := readLenPrefixedFrame(c2)
	if err != nil || !strings.Contains(string(lpAck), `"lp-auth"`) || !strings.Contains(string(lpAck), `"ok":true`) {
		t.Fatalf("unexpected length-prefixed auth ack: %s (err=%v)", string(lpAck), err)
	}

	// Verify HubStats reports 2 TCP connections
	stats := gw.Hub.Snapshot(22, true, false, false)
	if stats.TCPConnections != 2 || stats.ByProtocol["tcp"] != 2 {
		t.Fatalf("expected 2 TCP connections in HubStats, got %+v", stats)
	}

	// Cross-protocol HTTP publish -> BOTH NDJSON and Length-Prefixed TCP clients receive it!
	pubRes := publishViaHTTP(t, ts.URL, adminTok, 22, 0, "orders", "order.created", map[string]any{"sku": "GPU-9090"})
	if pubRes.DeliveredLocal != 2 {
		t.Fatalf("expected deliveredLocal=2 across both TCP clients, got %d", pubRes.DeliveredLocal)
	}

	ndEv, err := r1.ReadBytes('\n')
	if err != nil || !strings.Contains(string(ndEv), `"GPU-9090"`) {
		t.Fatalf("NDJSON client did not receive HTTP event: %s (err=%v)", string(ndEv), err)
	}
	lpEv, err := readLenPrefixedFrame(c2)
	if err != nil || !strings.Contains(string(lpEv), `"GPU-9090"`) {
		t.Fatalf("length-prefixed client did not receive HTTP event: %s (err=%v)", string(lpEv), err)
	}

	// Send RPC over 4-Byte Length-Prefixed TCP -> receive __ack from upstream HTTP service
	rpcReq := []byte(`{"op":"rpc","event":"order.lock","ackId":"lp-rpc-1","data":{"orderId":"O-99"}}`)
	if err := writeLenPrefixedFrame(c2, rpcReq); err != nil {
		t.Fatal(err)
	}
	lpRpcAck, err := readLenPrefixedFrame(c2)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(lpRpcAck), `"lp-rpc-1"`) || !strings.Contains(string(lpRpcAck), `"order.lock"`) || !strings.Contains(string(lpRpcAck), `"tcp"`) {
		t.Fatalf("unexpected TCP RPC ack: %s", string(lpRpcAck))
	}
}

func TestNativeGRPCUnaryPublishPresenceAndBidiStream(t *testing.T) {
	jh := newJWTTestHarness(t)
	gw, r := openTestGateway(t)
	ts := httptest.NewServer(r)
	defer ts.Close()

	upstream := startMockUpstreamRPC(t)
	adminTok := jh.mintAccess(t, 33, 1, "admin", "admin")
	userTok := jh.mintAccess(t, 33, 401, "grpc-user", "member")
	createRouteViaHTTP(t, ts.URL, adminTok, 33, "game.*", upstream.URL)

	grpcGW, err := StartGRPCGateway("127.0.0.1:0", gw)
	if err != nil {
		t.Fatal(err)
	}
	defer grpcGW.Stop()

	conn, err := grpc.NewClient(
		grpcGW.Addr(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.CallContentSubtype(grpcJSONCodecName)),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// 1. Open full-duplex Bidi Stream authenticated with Bearer JWT
	streamCtx, streamCancel := context.WithTimeout(
		metadata.NewOutgoingContext(context.Background(), metadata.Pairs(
			"authorization", "Bearer "+userTok,
			"x-pf-topics", "room:arena",
		)),
		5*time.Second,
	)
	defer streamCancel()

	bidiDesc := &grpc.StreamDesc{
		StreamName:    "Stream",
		ServerStreams: true,
		ClientStreams: true,
	}
	stream, err := conn.NewStream(streamCtx, bidiDesc, "/"+grpcServiceName+"/Stream")
	if err != nil {
		t.Fatalf("open gRPC bidi stream: %v", err)
	}

	// Read automatic room:arena presence.join event!
	var joinMsg GRPCStreamMessage
	if err := stream.RecvMsg(&joinMsg); err != nil {
		t.Fatalf("recv presence.join on gRPC stream: %v", err)
	}
	if joinMsg.Event != "presence.join" || joinMsg.Topic != "room:arena" {
		t.Fatalf("expected presence.join on room:arena, got %+v", joinMsg)
	}

	// 2. Unary Presence via gRPC (using protocol secret metadata)
	adminCtx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(
		"x-pf-protocol-secret", "test-proto-secret-2026",
		"x-pf-tenant-id", "33",
		"x-pf-user-id", "1",
		"x-pf-role", "admin",
	))
	var pres PresenceSnapshot
	if err := conn.Invoke(adminCtx, "/"+grpcServiceName+"/Presence", &GRPCPresenceRequest{Topic: "room:arena"}, &pres); err != nil {
		t.Fatalf("gRPC Presence failed: %v", err)
	}
	if pres.OnlineUsers != 1 || pres.ConnectionCount != 1 || pres.Protocols["grpc"] != 1 {
		t.Fatalf("unexpected gRPC Presence snapshot: %+v", pres)
	}

	// 3. Unary Publish via gRPC -> Bidi Stream receives live Hub event!
	t33 := 33
	var pubOut PublishResult
	if err := conn.Invoke(adminCtx, "/"+grpcServiceName+"/Publish", &GRPCPublishRequest{
		TenantID: &t33,
		Topic:    "room:arena",
		Event:    "match.started",
		Data:     json.RawMessage(`{"round":1}`),
	}, &pubOut); err != nil {
		t.Fatalf("gRPC Publish failed: %v", err)
	}
	if !pubOut.OK || pubOut.DeliveredLocal != 1 {
		t.Fatalf("unexpected gRPC Publish result: %+v", pubOut)
	}

	var liveMsg GRPCStreamMessage
	if err := stream.RecvMsg(&liveMsg); err != nil {
		t.Fatalf("recv live event on gRPC stream: %v", err)
	}
	if liveMsg.Event != "match.started" || !strings.Contains(string(liveMsg.Data), `"round":1`) {
		t.Fatalf("unexpected live gRPC stream event: %+v", liveMsg)
	}

	// 4. Send upstream RPC over gRPC Bidi Stream -> receive __ack
	if err := stream.SendMsg(&ClientFrame{
		Op:    "rpc",
		Event: "game.move",
		AckID: "g-rpc-1",
		Data:  json.RawMessage(`{"x":10,"y":20}`),
	}); err != nil {
		t.Fatalf("send rpc over gRPC stream: %v", err)
	}
	var ackMsg GRPCStreamMessage
	if err := stream.RecvMsg(&ackMsg); err != nil {
		t.Fatalf("recv rpc ack on gRPC stream: %v", err)
	}
	if ackMsg.Event != "__ack" || ackMsg.AckID != "g-rpc-1" || !strings.Contains(string(ackMsg.Data), `"grpc"`) {
		t.Fatalf("unexpected gRPC RPC ack: %+v", ackMsg)
	}
	_ = stream.CloseSend()
}

func TestNativeQUICBidiStreamCrossProtocolAndRPC(t *testing.T) {
	jh := newJWTTestHarness(t)
	gw, r := openTestGateway(t)
	ts := httptest.NewServer(r)
	defer ts.Close()

	upstream := startMockUpstreamRPC(t)
	adminTok := jh.mintAccess(t, 44, 1, "admin", "admin")
	userTok := jh.mintAccess(t, 44, 501, "quic-user", "member")
	createRouteViaHTTP(t, ts.URL, adminTok, 44, "telemetry.*", upstream.URL)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	quicGW, err := StartQUICGateway(ctx, "127.0.0.1:0", "", "", gw)
	if err != nil {
		t.Fatalf("StartQUICGateway: %v", err)
	}
	defer quicGW.Close()

	dialCtx, dialCancel := context.WithTimeout(ctx, 5*time.Second)
	defer dialCancel()

	qConn, err := quic.DialAddr(dialCtx, quicGW.Addr(), &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{quicALPN},
		MinVersion:         tls.VersionTLS13,
	}, nil)
	if err != nil {
		t.Fatalf("quic.DialAddr: %v", err)
	}
	defer qConn.CloseWithError(0, "done")

	stream, err := qConn.OpenStreamSync(dialCtx)
	if err != nil {
		t.Fatalf("OpenStreamSync: %v", err)
	}
	defer stream.Close()
	_ = stream.SetDeadline(time.Now().Add(5 * time.Second))

	br := bufio.NewReader(stream)

	// 1. Auth via NDJSON over QUIC stream
	fmt.Fprintf(stream, "{\"op\":\"auth\",\"ackId\":\"q-auth\",\"token\":%q,\"topics\":[\"default\"]}\n", userTok)
	authLine, err := br.ReadBytes('\n')
	if err != nil {
		t.Fatalf("QUIC auth read err: %v", err)
	}
	if !strings.Contains(string(authLine), `"q-auth"`) || !strings.Contains(string(authLine), `"protocol":"quic"`) {
		t.Fatalf("unexpected QUIC auth ack: %s", string(authLine))
	}

	// 2. Subscribe to "sensors"
	_, _ = io.WriteString(stream, "{\"op\":\"subscribe\",\"ackId\":\"q-sub\",\"topics\":[\"sensors\"]}\n")
	subLine, err := br.ReadBytes('\n')
	if err != nil || !strings.Contains(string(subLine), `"sensors"`) {
		t.Fatalf("unexpected QUIC subscribe ack: %s (err=%v)", string(subLine), err)
	}

	// Check HubStats reports QUIC connection
	stats := gw.Hub.Snapshot(44, true, false, false)
	if stats.QUICConnections != 1 || stats.ByProtocol["quic"] != 1 {
		t.Fatalf("expected 1 QUIC connection in HubStats, got %+v", stats)
	}

	// 3. Publish via HTTP -> QUIC subscriber receives cross-protocol event!
	pub := publishViaHTTP(t, ts.URL, adminTok, 44, 0, "sensors", "sensor.reading", map[string]any{"tempC": 26.5})
	if pub.DeliveredLocal != 1 {
		t.Fatalf("expected deliveredLocal=1 on QUIC subscriber, got %d", pub.DeliveredLocal)
	}
	evLine, err := br.ReadBytes('\n')
	if err != nil || !strings.Contains(string(evLine), `"sensor.reading"`) || !strings.Contains(string(evLine), `26.5`) {
		t.Fatalf("unexpected QUIC event: %s (err=%v)", string(evLine), err)
	}

	// 4. Send RPC over QUIC -> receive __ack from upstream HTTP service
	_, _ = io.WriteString(stream, "{\"op\":\"rpc\",\"event\":\"telemetry.ingest\",\"ackId\":\"q-rpc-1\",\"data\":{\"rpm\":4200}}\n")
	rpcLine, err := br.ReadBytes('\n')
	if err != nil {
		t.Fatalf("QUIC rpc read err: %v", err)
	}
	if !strings.Contains(string(rpcLine), `"q-rpc-1"`) || !strings.Contains(string(rpcLine), `"telemetry.ingest"`) || !strings.Contains(string(rpcLine), `"quic"`) {
		t.Fatalf("unexpected QUIC RPC ack: %s", string(rpcLine))
	}
}

func TestPresenceRoomsJoinLeaveAndAdminKick(t *testing.T) {
	jh := newJWTTestHarness(t)
	gw, r := openTestGateway(t)
	ts := httptest.NewServer(r)
	defer ts.Close()

	adminTok := jh.mintAccess(t, 55, 1, "admin", "admin")
	aliceTok := jh.mintAccess(t, 55, 601, "alice", "member")
	bobTok := jh.mintAccess(t, 55, 602, "bob", "member")

	// Alice connects via WS to room:lobby
	connA, brA := dialRawWS(t, ts.Listener.Addr().String(), "/api/realtime/ws?topics=room:lobby", aliceTok)
	defer connA.Close()
	_ = connA.SetDeadline(time.Now().Add(5 * time.Second))

	// Alice receives her own presence.join
	_, rawJoinA, err := readServerWSFrame(brA)
	if err != nil {
		t.Fatalf("read Alice self join: %v", err)
	}
	var joinA OutboundEvent
	if err := json.Unmarshal(rawJoinA, &joinA); err != nil || joinA.Event != "presence.join" || joinA.Topic != "room:lobby" {
		t.Fatalf("expected presence.join for Alice, got %s", string(rawJoinA))
	}

	// Bob connects via WS to room:lobby -> Alice receives Bob's presence.join
	connB, brB := dialRawWS(t, ts.Listener.Addr().String(), "/api/realtime/ws?topics=room:lobby", bobTok)
	defer connB.Close()
	_ = connB.SetDeadline(time.Now().Add(5 * time.Second))

	_, rawJoinBOnA, err := readServerWSFrame(brA)
	if err != nil {
		t.Fatalf("read Bob join on Alice: %v", err)
	}
	if !strings.Contains(string(rawJoinBOnA), `"presence.join"`) || !strings.Contains(string(rawJoinBOnA), `"bob"`) {
		t.Fatalf("expected Bob presence.join on Alice, got %s", string(rawJoinBOnA))
	}
	// Drain Bob's own join frame
	_, _, _ = readServerWSFrame(brB)

	// Query GET /api/realtime/presence?topic=room:lobby -> onlineUsers == 2, connectionCount == 2
	reqPres, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/realtime/presence?topic=room:lobby", nil)
	reqPres.Header.Set("Authorization", "Bearer "+aliceTok)
	resPres, err := http.DefaultClient.Do(reqPres)
	if err != nil {
		t.Fatal(err)
	}
	var pres PresenceSnapshot
	_ = json.NewDecoder(resPres.Body).Decode(&pres)
	resPres.Body.Close()
	if pres.OnlineUsers != 2 || pres.ConnectionCount != 2 || pres.Protocols["ws"] != 2 {
		t.Fatalf("expected 2 online users in room:lobby, got %+v", pres)
	}

	// Non-admin cannot kick -> 403
	reqBadKick, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/realtime/kick", bytes.NewReader([]byte(`{"userId":602}`)))
	reqBadKick.Header.Set("Content-Type", "application/json")
	reqBadKick.Header.Set("Authorization", "Bearer "+aliceTok)
	resBadKick, err := http.DefaultClient.Do(reqBadKick)
	if err != nil {
		t.Fatal(err)
	}
	resBadKick.Body.Close()
	if resBadKick.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin kick, got %d", resBadKick.StatusCode)
	}

	// Admin kicks Bob (userId=602) -> Bob's connection closes AND Alice receives presence.leave!
	reqKick, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/realtime/kick", bytes.NewReader([]byte(`{"tenantId":55,"userId":602}`)))
	reqKick.Header.Set("Content-Type", "application/json")
	reqKick.Header.Set("Authorization", "Bearer "+adminTok)
	resKick, err := http.DefaultClient.Do(reqKick)
	if err != nil {
		t.Fatal(err)
	}
	var kickOut struct {
		OK     bool `json:"ok"`
		Kicked int  `json:"kicked"`
	}
	_ = json.NewDecoder(resKick.Body).Decode(&kickOut)
	resKick.Body.Close()
	if resKick.StatusCode != http.StatusOK || !kickOut.OK || kickOut.Kicked != 1 {
		t.Fatalf("expected kicked=1, got status=%d body=%+v", resKick.StatusCode, kickOut)
	}

	// Alice receives Bob's presence.leave
	_, rawLeave, err := readServerWSFrame(brA)
	if err != nil {
		t.Fatalf("expected presence.leave on Alice after Bob kicked: %v", err)
	}
	if !strings.Contains(string(rawLeave), `"presence.leave"`) || !strings.Contains(string(rawLeave), `"bob"`) {
		t.Fatalf("expected Bob presence.leave, got %s", string(rawLeave))
	}

	// Bob's socket should now be closed (Read returns EOF/error or Close frame)
	_, _, bErr := readServerWSFrame(brB)
	if bErr == nil {
		// If server sent Close frame first, next read MUST return error
		_, _, bErr = readServerWSFrame(brB)
	}
	if bErr == nil {
		t.Fatalf("expected kicked Bob socket to close")
	}

	// Verify presence dropped to 1
	finalPres := gw.Hub.PresenceSnapshot(55, "room:lobby")
	if finalPres.OnlineUsers != 1 || finalPres.ConnectionCount != 1 {
		t.Fatalf("expected 1 online user after kick, got %+v", finalPres)
	}
}
