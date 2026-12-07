package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

const (
	edgeTokenPrefix       = "pf_edge_"
	defaultPingInterval   = 15 * time.Second
	defaultSessionReadTTL = 90 * time.Second
	defaultInvokeTimeout  = 30 * time.Second
	maxInvokeTimeout      = 120 * time.Second
)

var (
	errEdgeCapabilityOffline = errors.New("edge_capability_offline")
	errEdgeNodeNotFound      = errors.New("edge_node_not_found")
	errEdgeTunnelClosed      = errors.New("edge_tunnel_disconnected")
	errEdgeInvokeTimeout     = errors.New("edge_invoke_timeout")

	nodeKeyRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	capNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

// ── GORM Domain Models ──────────────────────────────────────────────

type EdgeNode struct {
	ID                     int64          `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID               int            `gorm:"column:tenant_id" json:"tenantId"`
	NodeKey                string         `gorm:"column:node_key" json:"nodeKey"`
	Name                   string         `gorm:"column:name" json:"name"`
	TokenHash              string         `gorm:"column:token_hash" json:"-"`
	TokenPrefix            string         `gorm:"column:token_prefix" json:"tokenPrefix"`
	AllowedCapabilitiesRaw pform.RawJSON  `gorm:"column:allowed_capabilities" json:"-"`
	AllowedCapabilities    []string       `gorm:"-" json:"allowedCapabilities"`
	Status                 string         `gorm:"column:status" json:"status"`
	Online                 bool           `gorm:"column:online" json:"online"`
	LastSeenAt             *time.Time     `gorm:"column:last_seen_at" json:"lastSeenAt"`
	RemoteIP               string         `gorm:"column:remote_ip" json:"remoteIp"`
	AgentVersion           string         `gorm:"column:agent_version" json:"agentVersion"`
	RTTMs                  int            `gorm:"column:rtt_ms" json:"rttMs"`
	ExposedTargetsRaw      pform.RawJSON  `gorm:"column:exposed_targets_json" json:"-"`
	ExposedTargets         []string       `gorm:"-" json:"exposedTargets"`
	EffectiveCapabilities  []string       `gorm:"-" json:"effectiveCapabilities"`
	TotalRequests          int64          `gorm:"column:total_requests" json:"totalRequests"`
	CreatedAt              time.Time      `gorm:"column:created_at" json:"createdAt"`
}

func (EdgeNode) TableName() string {
	return pform.TableName("edge_nodes")
}

func (n *EdgeNode) Hydrate() {
	if n == nil {
		return
	}
	n.AllowedCapabilities = parseCapJSON(n.AllowedCapabilitiesRaw)
	n.ExposedTargets = parseCapJSON(n.ExposedTargetsRaw)
	if n.Online && n.Status == "active" {
		n.EffectiveCapabilities = intersectCapabilities(n.AllowedCapabilities, n.ExposedTargets)
	} else {
		n.EffectiveCapabilities = []string{}
	}
}

type EdgeInvocation struct {
	ID         int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID   int       `gorm:"column:tenant_id" json:"tenantId"`
	ReqID      string    `gorm:"column:req_id" json:"reqId"`
	NodeKey    string    `gorm:"column:node_key" json:"nodeKey"`
	Capability string    `gorm:"column:capability" json:"capability"`
	Method     string    `gorm:"column:method" json:"method"`
	TargetPath string    `gorm:"column:target_path" json:"targetPath"`
	StatusCode int       `gorm:"column:status_code" json:"statusCode"`
	DurationMs int64     `gorm:"column:duration_ms" json:"durationMs"`
	Caller     string    `gorm:"column:caller" json:"caller"`
	ErrorMsg   string    `gorm:"column:error_msg" json:"errorMsg"`
	CreatedAt  time.Time `gorm:"column:created_at" json:"createdAt"`
}

func (EdgeInvocation) TableName() string {
	return pform.TableName("edge_invocations")
}

// ── Token & Capability Helpers ──────────────────────────────────────

func generateEnrollmentToken() (rawToken, tokenHash, prefix string, err error) {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", "", err
	}
	hexPart := hex.EncodeToString(b[:]) // 48 hex chars
	rawToken = edgeTokenPrefix + hexPart
	tokenHash = hashEdgeToken(rawToken)
	prefix = edgeTokenPrefix + hexPart[:8] + "..."
	return rawToken, tokenHash, prefix, nil
}

func hashEdgeToken(rawToken string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(rawToken)))
	return hex.EncodeToString(sum[:])
}

func generateReqID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

func normalizeNodeKey(raw string) (string, error) {
	k := strings.ToLower(strings.TrimSpace(raw))
	if !nodeKeyRE.MatchString(k) {
		return "", errors.New("nodeKey must match ^[a-z0-9][a-z0-9_-]{0,63}$ (e.g. lab-4090-01)")
	}
	return k, nil
}

func normalizeCapabilities(list []string) []string {
	seen := make(map[string]bool, len(list))
	out := make([]string, 0, len(list))
	for _, item := range list {
		c := strings.ToLower(strings.TrimSpace(item))
		if c == "" || !capNameRE.MatchString(c) || seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

func marshalCapJSON(caps []string) pform.RawJSON {
	clean := normalizeCapabilities(caps)
	b, err := json.Marshal(clean)
	if err != nil {
		return pform.RawJSON(`[]`)
	}
	return pform.RawJSON(b)
}

func parseCapJSON(raw pform.RawJSON) []string {
	if len(raw) == 0 {
		return []string{}
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err != nil {
		return []string{}
	}
	return normalizeCapabilities(list)
}

// intersectCapabilities returns sorted capabilities present in BOTH allowed (Hub admin policy)
// and exposed (Edge Agent local bindings).
func intersectCapabilities(allowed, exposed []string) []string {
	allowSet := make(map[string]bool, len(allowed))
	for _, a := range normalizeCapabilities(allowed) {
		allowSet[a] = true
	}
	out := make([]string, 0)
	for _, e := range normalizeCapabilities(exposed) {
		if allowSet[e] {
			out = append(out, e)
		}
	}
	return out
}

// ── Live Multiplexed WebSocket Session Registry (EdgeHub) ───────────

type hubSessionKey struct {
	TenantID int
	NodeKey  string
}

type hubSession struct {
	sessionID uint64
	tenantID  int
	nodeID    int64
	nodeKey   string
	ws        *wsConn

	closedCh  chan struct{}
	closeOnce sync.Once

	helloCh   chan struct{}
	helloOnce sync.Once

	mu             sync.RWMutex
	allowedCaps    []string
	exposedTargets []string
	effectiveSet   map[string]bool
	effectiveList  []string
	agentVersion   string
	remoteIP       string
	rttMs          int
	hasRTT         bool
	lastSeen       time.Time

	pendingMu sync.Mutex
	pending   map[string]chan *TunnelEnvelope
}

func (s *hubSession) markHelloDone() {
	s.helloOnce.Do(func() {
		close(s.helloCh)
	})
}

func (s *hubSession) shutdown(reason string) {
	s.closeOnce.Do(func() {
		close(s.closedCh)
		s.markHelloDone()
		if reason != "" {
			_ = s.ws.WriteJSON(TunnelEnvelope{
				Type:  "revoke",
				Error: reason,
			})
			_ = s.ws.sendCloseCode(1008)
		}
		s.ws.Close()

		s.pendingMu.Lock()
		for k, ch := range s.pending {
			select {
			case ch <- &TunnelEnvelope{Type: "http_resp", ReqID: k, Status: http.StatusBadGateway, Error: "tunnel closed: " + reason}:
			default:
			}
			delete(s.pending, k)
		}
		s.pendingMu.Unlock()
	})
}

func (s *hubSession) isClosed() bool {
	select {
	case <-s.closedCh:
		return true
	default:
		return false
	}
}

func (s *hubSession) waitHelloBriefly(maxWait time.Duration) {
	select {
	case <-s.helloCh:
	case <-s.closedCh:
	case <-time.After(maxWait):
	}
}

func (s *hubSession) HasCapability(capName string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.effectiveSet[strings.ToLower(strings.TrimSpace(capName))]
}

type EdgeHub struct {
	db           *gorm.DB
	pfc          *pfclient.Client
	pingInterval time.Duration
	readTimeout  time.Duration

	seq atomic.Uint64

	mu       sync.RWMutex
	sessions map[hubSessionKey]*hubSession
}

func NewEdgeHub(db *gorm.DB, pfc *pfclient.Client) *EdgeHub {
	return &EdgeHub{
		db:           db,
		pfc:          pfc,
		pingInterval: defaultPingInterval,
		readTimeout:  defaultSessionReadTTL,
		sessions:     make(map[hubSessionKey]*hubSession),
	}
}

func resetStaleOnlineNodes(db *gorm.DB) error {
	return db.Table(pform.TableName("edge_nodes")).
		Where("online = ?", true).
		Updates(map[string]any{"online": false}).Error
}

// OverlayLiveState enriches DB EdgeNode snapshots with sub-millisecond live Hub state.
func (h *EdgeHub) OverlayLiveState(n *EdgeNode) {
	if n == nil {
		return
	}
	n.Hydrate()
	h.mu.RLock()
	sess := h.sessions[hubSessionKey{TenantID: n.TenantID, NodeKey: n.NodeKey}]
	h.mu.RUnlock()

	if sess == nil || sess.isClosed() || n.Status != "active" {
		n.Online = false
		n.EffectiveCapabilities = []string{}
		return
	}
	sess.mu.RLock()
	n.Online = true
	if sess.rttMs > 0 {
		n.RTTMs = sess.rttMs
	}
	if sess.agentVersion != "" {
		n.AgentVersion = sess.agentVersion
	}
	if sess.remoteIP != "" {
		n.RemoteIP = sess.remoteIP
	}
	if !sess.lastSeen.IsZero() {
		ts := sess.lastSeen
		n.LastSeenAt = &ts
	}
	if len(sess.exposedTargets) > 0 {
		n.ExposedTargets = append([]string(nil), sess.exposedTargets...)
	}
	n.EffectiveCapabilities = intersectCapabilities(n.AllowedCapabilities, n.ExposedTargets)
	sess.mu.RUnlock()
}

// RefreshAllowedCapabilities updates an online session's capability intersection immediately when admin edits policy.
func (h *EdgeHub) RefreshAllowedCapabilities(tenantID int, nodeKey string, allowed []string) {
	h.mu.RLock()
	sess := h.sessions[hubSessionKey{TenantID: tenantID, NodeKey: nodeKey}]
	h.mu.RUnlock()
	if sess == nil || sess.isClosed() {
		return
	}
	cleanAllowed := normalizeCapabilities(allowed)
	sess.mu.Lock()
	sess.allowedCaps = cleanAllowed
	eff := intersectCapabilities(sess.allowedCaps, sess.exposedTargets)
	effSet := make(map[string]bool, len(eff))
	for _, c := range eff {
		effSet[c] = true
	}
	sess.effectiveList = eff
	sess.effectiveSet = effSet
	sess.mu.Unlock()

	_ = sess.ws.WriteJSON(TunnelEnvelope{
		Type:    "hello_ack",
		NodeKey: sess.nodeKey,
		Allowed: eff,
	})
}

// DisconnectNode immediately terminates any active WebSocket session for (tenantID, nodeKey).
func (h *EdgeHub) DisconnectNode(tenantID int, nodeKey, reason string) bool {
	key := hubSessionKey{TenantID: tenantID, NodeKey: nodeKey}
	h.mu.Lock()
	sess, ok := h.sessions[key]
	if ok {
		delete(h.sessions, key)
	}
	h.mu.Unlock()
	if !ok || sess == nil {
		return false
	}
	sess.shutdown(reason)
	return true
}

// CloseAll terminates all active WebSocket sessions during graceful server shutdown.
func (h *EdgeHub) CloseAll() {
	h.mu.Lock()
	list := make([]*hubSession, 0, len(h.sessions))
	for k, s := range h.sessions {
		list = append(list, s)
		delete(h.sessions, k)
	}
	h.mu.Unlock()
	for _, s := range list {
		s.shutdown("hub_draining")
	}
}

// SelectNodeForCapability selects the lowest-rtt_ms online node in tenantID exposing capability.
func (h *EdgeHub) SelectNodeForCapability(tenantID int, capability string) *hubSession {
	capKey := strings.ToLower(strings.TrimSpace(capability))
	if capKey == "" {
		return nil
	}

	h.mu.RLock()
	candidates := make([]*hubSession, 0, 4)
	for k, s := range h.sessions {
		if k.TenantID == tenantID && !s.isClosed() {
			candidates = append(candidates, s)
		}
	}
	h.mu.RUnlock()

	var best *hubSession
	bestHasRTT := false
	bestRTT := 0

	for _, s := range candidates {
		s.waitHelloBriefly(300 * time.Millisecond)
		if s.isClosed() {
			continue
		}
		s.mu.RLock()
		ok := s.effectiveSet[capKey]
		hasRTT := s.hasRTT
		rtt := s.rttMs
		nKey := s.nodeKey
		s.mu.RUnlock()
		if !ok {
			continue
		}

		if best == nil {
			best = s
			bestHasRTT = hasRTT
			bestRTT = rtt
			continue
		}

		// Prefer measured RTT over unmeasured; then lowest RTT; then deterministic lexical nodeKey.
		better := false
		switch {
		case hasRTT && !bestHasRTT:
			better = true
		case hasRTT == bestHasRTT && rtt < bestRTT:
			better = true
		case hasRTT == bestHasRTT && rtt == bestRTT && nKey < best.nodeKey:
			better = true
		}
		if better {
			best = s
			bestHasRTT = hasRTT
			bestRTT = rtt
		}
	}
	return best
}

// GetOnlineSession retrieves a specific node's online session in tenantID.
func (h *EdgeHub) GetOnlineSession(tenantID int, nodeKey string) *hubSession {
	h.mu.RLock()
	sess := h.sessions[hubSessionKey{TenantID: tenantID, NodeKey: nodeKey}]
	h.mu.RUnlock()
	if sess == nil || sess.isClosed() {
		return nil
	}
	sess.waitHelloBriefly(300 * time.Millisecond)
	if sess.isClosed() {
		return nil
	}
	return sess
}

type EdgeDispatchRequest struct {
	TenantID   int
	NodeKey    string // empty = lowest-RTT pool load-balancing
	Capability string
	Method     string
	Path       string
	Query      string
	Headers    map[string][]string
	Body       []byte
	Timeout    time.Duration
	Caller     string
}

type EdgeDispatchResponse struct {
	ReqID      string
	NodeKey    string
	NodeRTTMs  int
	Status     int
	Headers    map[string][]string
	Body       []byte
	DurationMs int64
}

// Dispatch executes a multiplexed HTTP request over an authenticated Edge Agent WebSocket tunnel
// and records telemetry in edge_invocations.
func (h *EdgeHub) Dispatch(ctx context.Context, in EdgeDispatchRequest) (*EdgeDispatchResponse, error) {
	start := time.Now()
	reqID := generateReqID("ereq")
	capKey := strings.ToLower(strings.TrimSpace(in.Capability))
	method := strings.ToUpper(strings.TrimSpace(in.Method))
	if method == "" {
		method = http.MethodPost
	}
	targetPath := strings.TrimSpace(in.Path)
	if targetPath == "" {
		targetPath = "/"
	}
	if !strings.HasPrefix(targetPath, "/") {
		targetPath = "/" + targetPath
	}

	if len(in.Body) > maxEdgeBodyBytes {
		return nil, fmt.Errorf("request body exceeds %d MiB limit", maxEdgeBodyBytes>>20)
	}

	timeout := in.Timeout
	if timeout <= 0 {
		timeout = defaultInvokeTimeout
	} else if timeout > maxInvokeTimeout {
		timeout = maxInvokeTimeout
	}

	var sess *hubSession
	resolvedNodeKey := in.NodeKey
	if in.NodeKey != "" {
		// Verify node exists inside this tenant first (strict tenant isolation -> 404 on foreign/missing node).
		tctx := pform.WithTenantID(ctx, in.TenantID)
		nodeRepo := pform.NewTenantRepo[EdgeNode](h.db)
		nodeRow, err := nodeRepo.FirstWhere(tctx, "node_key = ?", in.NodeKey)
		if err != nil {
			if pform.IsNotFound(err) {
				return nil, errEdgeNodeNotFound
			}
			return nil, err
		}
		if nodeRow.Status != "active" {
			h.recordInvocation(in.TenantID, reqID, in.NodeKey, capKey, method, targetPath, http.StatusServiceUnavailable, time.Since(start).Milliseconds(), in.Caller, "node revoked or inactive")
			return nil, errEdgeCapabilityOffline
		}
		sess = h.GetOnlineSession(in.TenantID, in.NodeKey)
		if sess == nil || !sess.HasCapability(capKey) {
			h.recordInvocation(in.TenantID, reqID, in.NodeKey, capKey, method, targetPath, http.StatusServiceUnavailable, time.Since(start).Milliseconds(), in.Caller, "edge_capability_offline")
			return nil, errEdgeCapabilityOffline
		}
	} else {
		sess = h.SelectNodeForCapability(in.TenantID, capKey)
		if sess == nil {
			h.recordInvocation(in.TenantID, reqID, "", capKey, method, targetPath, http.StatusServiceUnavailable, time.Since(start).Milliseconds(), in.Caller, "edge_capability_offline")
			return nil, errEdgeCapabilityOffline
		}
		resolvedNodeKey = sess.nodeKey
	}

	respCh := make(chan *TunnelEnvelope, 1)
	sess.pendingMu.Lock()
	if sess.isClosed() {
		sess.pendingMu.Unlock()
		h.recordInvocation(in.TenantID, reqID, resolvedNodeKey, capKey, method, targetPath, http.StatusServiceUnavailable, time.Since(start).Milliseconds(), in.Caller, "edge_capability_offline")
		return nil, errEdgeCapabilityOffline
	}
	sess.pending[reqID] = respCh
	sess.pendingMu.Unlock()

	defer func() {
		sess.pendingMu.Lock()
		delete(sess.pending, reqID)
		sess.pendingMu.Unlock()
	}()

	var bodyB64 string
	if len(in.Body) > 0 {
		bodyB64 = base64.StdEncoding.EncodeToString(in.Body)
	}

	env := TunnelEnvelope{
		Type:       "http_req",
		ReqID:      reqID,
		Capability: capKey,
		Method:     method,
		Path:       targetPath,
		Query:      in.Query,
		Headers:    in.Headers,
		BodyB64:    bodyB64,
		TimeoutMs:  timeout.Milliseconds(),
	}
	if err := sess.ws.WriteJSON(env); err != nil {
		sess.shutdown("write_error")
		dur := time.Since(start).Milliseconds()
		h.recordInvocation(in.TenantID, reqID, resolvedNodeKey, capKey, method, targetPath, http.StatusBadGateway, dur, in.Caller, err.Error())
		return nil, errEdgeTunnelClosed
	}

	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	select {
	case respEnv := <-respCh:
		dur := time.Since(start).Milliseconds()
		if respEnv == nil {
			h.recordInvocation(in.TenantID, reqID, resolvedNodeKey, capKey, method, targetPath, http.StatusBadGateway, dur, in.Caller, "empty tunnel response")
			return nil, errEdgeTunnelClosed
		}
		if respEnv.Error != "" && respEnv.Status == 0 {
			h.recordInvocation(in.TenantID, reqID, resolvedNodeKey, capKey, method, targetPath, http.StatusBadGateway, dur, in.Caller, respEnv.Error)
			return nil, fmt.Errorf("%w: %s", errEdgeTunnelClosed, respEnv.Error)
		}
		var respBody []byte
		if respEnv.BodyB64 != "" {
			decoded, decErr := base64.StdEncoding.DecodeString(respEnv.BodyB64)
			if decErr != nil {
				h.recordInvocation(in.TenantID, reqID, resolvedNodeKey, capKey, method, targetPath, http.StatusBadGateway, dur, in.Caller, "corrupt base64 payload from edge")
				return nil, errors.New("corrupt base64 payload from edge")
			}
			if len(decoded) > maxEdgeBodyBytes {
				h.recordInvocation(in.TenantID, reqID, resolvedNodeKey, capKey, method, targetPath, http.StatusBadGateway, dur, in.Caller, "edge response exceeded 8 MiB limit")
				return nil, errors.New("edge response exceeded 8 MiB limit")
			}
			respBody = decoded
		}
		statusCode := respEnv.Status
		if statusCode <= 0 {
			statusCode = http.StatusOK
		}

		sess.mu.RLock()
		nodeRTT := sess.rttMs
		sess.mu.RUnlock()

		h.incrementNodeRequests(in.TenantID, resolvedNodeKey)
		h.recordInvocation(in.TenantID, reqID, resolvedNodeKey, capKey, method, targetPath, statusCode, dur, in.Caller, respEnv.Error)

		return &EdgeDispatchResponse{
			ReqID:      reqID,
			NodeKey:    resolvedNodeKey,
			NodeRTTMs:  nodeRTT,
			Status:     statusCode,
			Headers:    sanitizeInboundResponseHeaders(respEnv.Headers),
			Body:       respBody,
			DurationMs: dur,
		}, nil

	case <-sess.closedCh:
		dur := time.Since(start).Milliseconds()
		h.recordInvocation(in.TenantID, reqID, resolvedNodeKey, capKey, method, targetPath, http.StatusBadGateway, dur, in.Caller, "tunnel closed during invocation")
		return nil, errEdgeTunnelClosed

	case <-callCtx.Done():
		dur := time.Since(start).Milliseconds()
		h.recordInvocation(in.TenantID, reqID, resolvedNodeKey, capKey, method, targetPath, http.StatusGatewayTimeout, dur, in.Caller, "invocation timed out")
		return nil, errEdgeInvokeTimeout
	}
}

func (h *EdgeHub) incrementNodeRequests(tenantID int, nodeKey string) {
	now := time.Now().UTC()
	_ = h.db.Table(pform.TableName("edge_nodes")).
		Where("tenant_id = ? AND node_key = ?", tenantID, nodeKey).
		Updates(map[string]any{
			"total_requests": gorm.Expr("total_requests + 1"),
			"last_seen_at":   now,
		}).Error
}

func (h *EdgeHub) recordInvocation(tenantID int, reqID, nodeKey, capability, method, targetPath string, status int, durationMs int64, caller, errMsg string) {
	tctx := pform.WithTenantID(context.Background(), tenantID)
	invRepo := pform.NewTenantRepo[EdgeInvocation](h.db)
	_ = invRepo.Create(tctx, &EdgeInvocation{
		TenantID:   tenantID,
		ReqID:      reqID,
		NodeKey:    nodeKey,
		Capability: capability,
		Method:     method,
		TargetPath: targetPath,
		StatusCode: status,
		DurationMs: durationMs,
		Caller:     caller,
		ErrorMsg:   errMsg,
		CreatedAt:  time.Now().UTC(),
	})
}

// extractEdgeTokenFromRequest reads pf_edge_<token> from Authorization: Bearer or X-PF-Edge-Token.
func extractEdgeTokenFromRequest(c *gin.Context) string {
	if hdr := strings.TrimSpace(c.GetHeader("X-PF-Edge-Token")); hdr != "" {
		return hdr
	}
	authz := strings.TrimSpace(c.GetHeader("Authorization"))
	if len(authz) >= 7 && strings.EqualFold(authz[:7], "Bearer ") {
		return strings.TrimSpace(authz[7:])
	}
	return ""
}

// ServeTunnel handles GET /api/edge/public/tunnel:
// 1. Authenticates pf_edge_... via SHA-256 hash + constant-time comparison where status == "active";
// 2. Upgrades connection to RFC 6455 WebSocket;
// 3. Registers session in Hub, runs 15s ping/pong RTT telemetry, and processes multiplexed responses.
func (h *EdgeHub) ServeTunnel(c *gin.Context) {
	rawToken := extractEdgeTokenFromRequest(c)
	if rawToken == "" || !strings.HasPrefix(rawToken, edgeTokenPrefix) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "missing or invalid pf_edge enrollment token"})
		return
	}

	wantHash := hashEdgeToken(rawToken)
	var node EdgeNode
	err := h.db.WithContext(c.Request.Context()).
		Where("token_hash = ?", wantHash).
		First(&node).Error
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid edge enrollment token"})
		return
	}
	if subtle.ConstantTimeCompare([]byte(node.TokenHash), []byte(wantHash)) != 1 || node.Status != "active" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "edge enrollment token is invalid or revoked"})
		return
	}
	node.Hydrate()

	ws, err := upgradeWebSocket(c)
	if err != nil {
		return
	}

	now := time.Now().UTC()
	remoteIP := c.ClientIP()
	sessID := h.seq.Add(1)

	sess := &hubSession{
		sessionID:    sessID,
		tenantID:     node.TenantID,
		nodeID:       node.ID,
		nodeKey:      node.NodeKey,
		ws:           ws,
		closedCh:     make(chan struct{}),
		helloCh:      make(chan struct{}),
		allowedCaps:  node.AllowedCapabilities,
		effectiveSet: make(map[string]bool),
		remoteIP:     remoteIP,
		lastSeen:     now,
		pending:      make(map[string]chan *TunnelEnvelope),
	}

	key := hubSessionKey{TenantID: node.TenantID, NodeKey: node.NodeKey}
	h.mu.Lock()
	prev := h.sessions[key]
	h.sessions[key] = sess
	h.mu.Unlock()
	if prev != nil {
		prev.shutdown("replaced_by_new_connection")
	}

	tctx := pform.WithTenantID(context.Background(), node.TenantID)
	nodeRepo := pform.NewTenantRepo[EdgeNode](h.db)
	_ = nodeRepo.Updates(tctx, node.ID, map[string]any{
		"online":       true,
		"last_seen_at": now,
		"remote_ip":    remoteIP,
	})

	h.emitRealtimeAsync(node.TenantID, "edge.node.online", map[string]any{
		"nodeKey":  node.NodeKey,
		"remoteIp": remoteIP,
		"onlineAt": now.Format(time.RFC3339),
	})
	h.emitAuditAsync(pfclient.AuditEvent{
		TenantID: node.TenantID,
		Service:  "svc-edge",
		Actor:    "edge:" + node.NodeKey,
		Action:   "edge.node.connect",
		Target:   node.NodeKey,
		Detail:   "remoteIp=" + remoteIP,
		IP:       remoteIP,
	})

	defer func() {
		sess.shutdown("")
		var stillCurrent bool
		h.mu.Lock()
		if cur, ok := h.sessions[key]; ok && cur.sessionID == sess.sessionID {
			delete(h.sessions, key)
			stillCurrent = true
		}
		h.mu.Unlock()

		if stillCurrent {
			offNow := time.Now().UTC()
			_ = h.db.Table(pform.TableName("edge_nodes")).
				Where("tenant_id = ? AND id = ? AND status = ?", node.TenantID, node.ID, "active").
				Updates(map[string]any{
					"online":       false,
					"last_seen_at": offNow,
				}).Error

			h.emitRealtimeAsync(node.TenantID, "edge.node.offline", map[string]any{
				"nodeKey":   node.NodeKey,
				"offlineAt": offNow.Format(time.RFC3339),
			})
			h.emitAuditAsync(pfclient.AuditEvent{
				TenantID: node.TenantID,
				Service:  "svc-edge",
				Actor:    "edge:" + node.NodeKey,
				Action:   "edge.node.disconnect",
				Target:   node.NodeKey,
				IP:       remoteIP,
			})
		}
	}()

	// Periodic 15s application-level ping for live RTT telemetry.
	go h.runPingLoop(sess)

	// Main multiplexed frame reader loop.
	for {
		var env TunnelEnvelope
		if err := ws.ReadJSON(h.readTimeout, &env); err != nil {
			return
		}

		switch env.Type {
		case "hello":
			// Reload fresh DB row to enforce latest status & allowed_capabilities.
			fresh, dbErr := nodeRepo.Find(tctx, node.ID)
			if dbErr != nil || fresh.Status != "active" {
				sess.shutdown("token_revoked")
				return
			}
			fresh.Hydrate()
			cleanTargets := normalizeCapabilities(env.Targets)
			eff := intersectCapabilities(fresh.AllowedCapabilities, cleanTargets)
			effSet := make(map[string]bool, len(eff))
			for _, cp := range eff {
				effSet[cp] = true
			}
			ver := strings.TrimSpace(env.AgentVersion)
			if len(ver) > 64 {
				ver = ver[:64]
			}
			seenNow := time.Now().UTC()

			sess.mu.Lock()
			sess.allowedCaps = fresh.AllowedCapabilities
			sess.exposedTargets = cleanTargets
			sess.effectiveList = eff
			sess.effectiveSet = effSet
			sess.agentVersion = ver
			sess.lastSeen = seenNow
			sess.mu.Unlock()

			_ = nodeRepo.Updates(tctx, node.ID, map[string]any{
				"agent_version":        ver,
				"exposed_targets_json": marshalCapJSON(cleanTargets),
				"last_seen_at":         seenNow,
				"online":               true,
			})

			_ = ws.WriteJSON(TunnelEnvelope{
				Type:    "hello_ack",
				NodeKey: node.NodeKey,
				Allowed: eff,
			})
			sess.markHelloDone()

			// Send an immediate initial ping so rtt_ms is measured right after connect.
			_ = ws.WriteJSON(TunnelEnvelope{
				Type:         "ping",
				PingID:       generateReqID("ping"),
				SentAtUnixMs: time.Now().UnixMilli(),
			})

		case "pong":
			if env.SentAtUnixMs > 0 {
				elapsed := int(time.Now().UnixMilli() - env.SentAtUnixMs)
				if elapsed < 1 {
					elapsed = 1
				}
				seenNow := time.Now().UTC()
				sess.mu.Lock()
				sess.rttMs = elapsed
				sess.hasRTT = true
				sess.lastSeen = seenNow
				sess.mu.Unlock()

				_ = nodeRepo.Updates(tctx, node.ID, map[string]any{
					"rtt_ms":       elapsed,
					"last_seen_at": seenNow,
				})
			}

		case "http_resp":
			if env.ReqID != "" {
				sess.pendingMu.Lock()
				ch, ok := sess.pending[env.ReqID]
				sess.pendingMu.Unlock()
				if ok {
					envCopy := env
					select {
					case ch <- &envCopy:
					default:
					}
				}
			}
		}
	}
}

func (h *EdgeHub) runPingLoop(sess *hubSession) {
	iv := h.pingInterval
	if iv <= 0 {
		iv = defaultPingInterval
	}
	ticker := time.NewTicker(iv)
	defer ticker.Stop()

	for {
		select {
		case <-sess.closedCh:
			return
		case <-ticker.C:
			err := sess.ws.WriteJSON(TunnelEnvelope{
				Type:         "ping",
				PingID:       generateReqID("ping"),
				SentAtUnixMs: time.Now().UnixMilli(),
			})
			if err != nil {
				sess.shutdown("ping_failed")
				return
			}
		}
	}
}

func (h *EdgeHub) emitRealtimeAsync(tenantID int, event string, data map[string]any) {
	if h.pfc == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = h.pfc.RealtimePush(ctx, pfclient.RealtimePushRequest{
			TenantID: tenantID,
			Topic:    "edge:nodes",
			Event:    event,
			Data:     data,
		})
	}()
}

func (h *EdgeHub) emitAuditAsync(ev pfclient.AuditEvent) {
	if h.pfc == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = h.pfc.AuditRecord(ctx, ev)
	}()
}
