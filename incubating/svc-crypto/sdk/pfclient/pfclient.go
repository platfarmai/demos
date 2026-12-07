// Package pfclient provides PlatFarm's zero-dependency inter-service Go client SDK.
//
// It automates:
//   - client_credentials service token acquisition & proactive refresh (/auth/service-token)
//   - On-Behalf-Of (OBO) X-PF-User-Token and X-Request-Id context propagation
//   - East-West internal plaintext JSON calls to built-in capability services and official plugins
//     (svc-billing, svc-audit, svc-notify, svc-jobs, svc-pay, svc-realtime)
package pfclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ctxKey int

const (
	ctxKeyRequestID ctxKey = iota + 1
	ctxKeyUserToken
	ctxKeyMeshHop
	ctxKeyMeshTrace
)

const (
	// HeaderMeshHop tracks recursive Agent-to-Agent delegation depth across svc-mesh to prevent infinite loops.
	HeaderMeshHop = "X-PF-Mesh-Hop"
	// HeaderMeshTrace correlates multi-agent / multi-tool executions across svc-mesh and svc-audit.
	HeaderMeshTrace = "X-PF-Mesh-Trace"
)

// WithMeshHop binds the current Agent Mesh hop depth into ctx for loop-guard propagation.
func WithMeshHop(ctx context.Context, hop int) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ctxKeyMeshHop, hop)
}

// WithMeshTrace binds an Agent Mesh correlation trace ID into ctx.
func WithMeshTrace(ctx context.Context, traceID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ctxKeyMeshTrace, strings.TrimSpace(traceID))
}

// WithRequestID attaches X-Request-Id for downstream East-West propagation.
func WithRequestID(ctx context.Context, requestID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ctxKeyRequestID, strings.TrimSpace(requestID))
}

// WithUserToken attaches a user access JWT as X-PF-User-Token for On-Behalf-Of (OBO) calls.
func WithUserToken(ctx context.Context, userAccessJWT string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	tok := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(userAccessJWT), "Bearer "))
	return context.WithValue(ctx, ctxKeyUserToken, tok)
}

// APIError represents a non-2xx HTTP response from an upstream PlatFarm service.
type APIError struct {
	StatusCode int
	Message    string
	RawBody    string
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("pfclient: HTTP %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("pfclient: HTTP %d: %s", e.StatusCode, e.RawBody)
}

// IsInsufficientCredits reports whether err is a 402 Payment Required from svc-billing.
func IsInsufficientCredits(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusPaymentRequired
}

var (
	// ErrExternalURLForbidden is returned when DoJSON is called with an external or non-root-relative URL,
	// preventing accidental leakage of internal service/OBO tokens outside the gateway.
	ErrExternalURLForbidden = errors.New("pfclient: external URLs are forbidden; use relative /api/... gateway paths")
	// ErrCapabilityUnavailable is returned when Kong reports no route is mounted for an optional service/plugin.
	ErrCapabilityUnavailable = errors.New("pfclient: target service or capability is not installed")
)

const negativeCacheTTL = 30 * time.Second

// Config configures a PlatFarm inter-service Client.
type Config struct {
	// GatewayURL is the internal gateway base URL (default: GATEWAY_URL or "http://gateway:8000").
	GatewayURL string
	// AuthURL overrides the base URL for POST /auth/service-token (defaults to AUTH_URL or GatewayURL).
	AuthURL string
	// ClientID & ClientSecret are issued by pctl install (PF_CLIENT_ID / PF_CLIENT_SECRET).
	ClientID     string
	ClientSecret string
	// StaticToken optionally provides a pre-issued Bearer token (e.g. PF_SERVICE_TOKEN in tests).
	StaticToken string
	// HTTPClient overrides the underlying *http.Client (default: 15s timeout).
	HTTPClient *http.Client
}

// Client is a concurrency-safe PlatFarm service-to-service HTTP client.
type Client struct {
	gatewayURL   string
	authURL      string
	clientID     string
	clientSecret string
	staticToken  string
	httpClient   *http.Client

	mu        sync.Mutex
	cachedTok string
	expiresAt time.Time

	negMu    sync.RWMutex
	negCache map[string]time.Time
}

// FromEnv constructs a Client from standard PlatFarm container environment variables.
func FromEnv() *Client {
	return New(Config{
		GatewayURL:   os.Getenv("GATEWAY_URL"),
		AuthURL:      os.Getenv("AUTH_URL"),
		ClientID:     os.Getenv("PF_CLIENT_ID"),
		ClientSecret: os.Getenv("PF_CLIENT_SECRET"),
		StaticToken:  os.Getenv("PF_SERVICE_TOKEN"),
	})
}

// New constructs a Client with sensible defaults.
func New(cfg Config) *Client {
	gw := strings.TrimRight(strings.TrimSpace(cfg.GatewayURL), "/")
	if gw == "" {
		gw = "http://gateway:8000"
	}
	au := strings.TrimRight(strings.TrimSpace(cfg.AuthURL), "/")
	if au == "" {
		au = gw
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	return &Client{
		gatewayURL:   gw,
		authURL:      au,
		clientID:     strings.TrimSpace(cfg.ClientID),
		clientSecret: strings.TrimSpace(cfg.ClientSecret),
		staticToken:  strings.TrimSpace(cfg.StaticToken),
		httpClient:   hc,
		negCache:     make(map[string]time.Time),
	}
}

// ServiceToken returns a valid service Bearer token, refreshing automatically 30s before expiry.
func (c *Client) ServiceToken(ctx context.Context) (string, error) {
	if c.staticToken != "" {
		return c.staticToken, nil
	}
	if c.clientID == "" || c.clientSecret == "" {
		return "", nil
	}

	c.mu.Lock()
	if c.cachedTok != "" && time.Now().Add(30*time.Second).Before(c.expiresAt) {
		tok := c.cachedTok
		c.mu.Unlock()
		return tok, nil
	}
	c.mu.Unlock()

	return c.refreshServiceToken(ctx)
}

func (c *Client) refreshServiceToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.cachedTok != "" && time.Now().Add(30*time.Second).Before(c.expiresAt) {
		return c.cachedTok, nil
	}

	body, _ := json.Marshal(map[string]string{
		"clientId":     c.clientID,
		"clientSecret": c.clientSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.authURL+"/auth/service-token", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("pfclient: fetch service-token: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", parseAPIError(resp.StatusCode, raw)
	}
	var out struct {
		AccessToken string `json:"accessToken"`
		ExpiresIn   int    `json:"expiresIn"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.AccessToken == "" {
		return "", errors.New("pfclient: invalid /auth/service-token response")
	}
	ttl := time.Duration(out.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	c.cachedTok = out.AccessToken
	c.expiresAt = time.Now().Add(ttl)
	return c.cachedTok, nil
}

// InvalidateToken clears the cached service token so the next ServiceToken call
// fetches a fresh token from /auth/service-token (useful when custom callers retry 401).
func (c *Client) InvalidateToken() {
	c.invalidateToken()
}

func (c *Client) invalidateToken() {
	c.mu.Lock()
	c.cachedTok = ""
	c.expiresAt = time.Time{}
	c.mu.Unlock()
}

func attachContextHeaders(ctx context.Context, req *http.Request, tok string) {
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if reqID, _ := ctx.Value(ctxKeyRequestID).(string); reqID != "" {
		req.Header.Set("X-Request-Id", reqID)
	}
	if userTok, _ := ctx.Value(ctxKeyUserToken).(string); userTok != "" {
		req.Header.Set("X-PF-User-Token", userTok)
	}
	if hop, ok := ctx.Value(ctxKeyMeshHop).(int); ok && hop > 0 {
		req.Header.Set(HeaderMeshHop, strconv.Itoa(hop))
	}
	if traceID, _ := ctx.Value(ctxKeyMeshTrace).(string); traceID != "" {
		req.Header.Set(HeaderMeshTrace, traceID)
	}
}

func extractMountPrefix(path string) string {
	p := strings.TrimSpace(path)
	if idx := strings.IndexByte(p, '?'); idx >= 0 {
		p = p[:idx]
	}
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") {
		return ""
	}
	p = strings.TrimRight(p, "/")
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "/api/") {
		rest := strings.TrimPrefix(p, "/api/")
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			rest = rest[:slash]
		}
		if rest != "" {
			return "/api/" + rest
		}
		return "/api"
	}
	rest := strings.TrimPrefix(p, "/")
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		rest = rest[:slash]
	}
	if rest == "" {
		return ""
	}
	return "/" + rest
}

func isKongUnmatchedRoute(status int, raw []byte) bool {
	return status == http.StatusNotFound &&
		strings.Contains(strings.ToLower(string(raw)), "no route matched with those values")
}

func (c *Client) markCapabilityUnavailable(mountPrefix string) {
	if mountPrefix == "" {
		return
	}
	c.negMu.Lock()
	if c.negCache == nil {
		c.negCache = make(map[string]time.Time)
	}
	c.negCache[mountPrefix] = time.Now().Add(negativeCacheTTL)
	c.negMu.Unlock()
}

func (c *Client) isCachedUnavailable(mountPrefix string) bool {
	if mountPrefix == "" {
		return false
	}
	now := time.Now()
	c.negMu.RLock()
	exp, ok := c.negCache[mountPrefix]
	c.negMu.RUnlock()
	if !ok {
		return false
	}
	if now.Before(exp) {
		return true
	}
	c.negMu.Lock()
	if exp2, ok2 := c.negCache[mountPrefix]; ok2 && !now.Before(exp2) {
		delete(c.negCache, mountPrefix)
	}
	c.negMu.Unlock()
	return false
}

// ClearNegativeCache resets the 30s Kong 404 capability negative cache.
func (c *Client) ClearNegativeCache() {
	c.negMu.Lock()
	c.negCache = make(map[string]time.Time)
	c.negMu.Unlock()
}

// IsCapabilityAvailable reports whether mountPrefix (e.g. "/api/realtime" or "/api/rag") is currently
// mounted on the gateway. If mountPrefix is in the 30s negative cache, it returns false immediately
// without network I/O; otherwise it probes mountPrefix + "/healthz" via the gateway.
func (c *Client) IsCapabilityAvailable(ctx context.Context, mountPrefix string) bool {
	prefix := extractMountPrefix(mountPrefix)
	if prefix == "" {
		return false
	}
	if c.isCachedUnavailable(prefix) {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, c.gatewayURL+prefix+"/healthz", nil)
	if err != nil {
		return false
	}
	if tok, terr := c.ServiceToken(probeCtx); terr == nil {
		attachContextHeaders(probeCtx, req, tok)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body.Close()

	if isKongUnmatchedRoute(resp.StatusCode, raw) {
		c.markCapabilityUnavailable(prefix)
		return false
	}
	if resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout {
		return false
	}
	return true
}

// DoJSON sends an authenticated JSON request to a relative gateway path (e.g. "/api/billing/charge")
// and decodes a 2xx JSON response into respOut (when non-nil). Retries once on 401 if token rotated.
func (c *Client) DoJSON(ctx context.Context, method, path string, reqBody any, respOut any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	lowerPath := strings.ToLower(path)
	if strings.HasPrefix(lowerPath, "http://") ||
		strings.HasPrefix(lowerPath, "https://") ||
		strings.HasPrefix(path, "//") ||
		strings.HasPrefix(path, "/\\") ||
		!strings.HasPrefix(path, "/") ||
		strings.ContainsAny(path, "\r\n") {
		return ErrExternalURLForbidden
	}
	target := c.gatewayURL + path

	var payload []byte
	if reqBody != nil {
		var err error
		payload, err = json.Marshal(reqBody)
		if err != nil {
			return err
		}
	}

	for attempt := 0; attempt < 2; attempt++ {
		tok, err := c.ServiceToken(ctx)
		if err != nil {
			return err
		}
		var bodyReader io.Reader
		if payload != nil {
			bodyReader = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, target, bodyReader)
		if err != nil {
			return err
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json; charset=utf-8")
		}
		attachContextHeaders(ctx, req, tok)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return err
		}
		raw, rErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if rErr != nil {
			return rErr
		}

		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 && c.staticToken == "" && c.clientID != "" {
			c.invalidateToken()
			continue
		}
		if isKongUnmatchedRoute(resp.StatusCode, raw) {
			svcPrefix := extractMountPrefix(path)
			c.markCapabilityUnavailable(svcPrefix)
			return fmt.Errorf("%w: %s", ErrCapabilityUnavailable, svcPrefix)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return parseAPIError(resp.StatusCode, raw)
		}
		if respOut != nil && len(raw) > 0 {
			if err := json.Unmarshal(raw, respOut); err != nil {
				return fmt.Errorf("pfclient: decode response: %w", err)
			}
		}
		return nil
	}
	return errors.New("pfclient: unauthorized after token refresh")
}

func parseAPIError(status int, raw []byte) error {
	var body struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(raw, &body)
	return &APIError{
		StatusCode: status,
		Message:    body.Error,
		RawBody:    strings.TrimSpace(string(raw)),
	}
}

// ── Typed Capability Helpers ────────────────────────────────────────

type WalletView struct {
	TenantID    int   `json:"tenantId"`
	Balance     int64 `json:"balance"`
	HeldBalance int64 `json:"heldBalance,omitempty"`
}

type LedgerMutationRequest struct {
	TenantID       int    `json:"tenantId"`
	Amount         int64  `json:"amount"`
	Subject        string `json:"subject"`
	IdempotencyKey string `json:"idempotencyKey"`
}

type LedgerMutationResult struct {
	OK        bool  `json:"ok"`
	Duplicate bool  `json:"duplicate"`
	TenantID  int   `json:"tenantId"`
	Balance   int64 `json:"balance"`
	EntryID   int64 `json:"entryId"`
}

func (c *Client) BillingWallet(ctx context.Context, tenantID int) (*WalletView, error) {
	var out WalletView
	err := c.DoJSON(ctx, http.MethodGet, fmt.Sprintf("/api/billing/wallet?tenantId=%d", tenantID), nil, &out)
	return &out, err
}

func (c *Client) BillingCharge(ctx context.Context, in LedgerMutationRequest) (*LedgerMutationResult, error) {
	var out LedgerMutationResult
	err := c.DoJSON(ctx, http.MethodPost, "/api/billing/charge", in, &out)
	return &out, err
}

func (c *Client) BillingTopup(ctx context.Context, in LedgerMutationRequest) (*LedgerMutationResult, error) {
	var out LedgerMutationResult
	err := c.DoJSON(ctx, http.MethodPost, "/api/billing/topup", in, &out)
	return &out, err
}

func (c *Client) BillingRefund(ctx context.Context, in LedgerMutationRequest) (*LedgerMutationResult, error) {
	var out LedgerMutationResult
	err := c.DoJSON(ctx, http.MethodPost, "/api/billing/refund", in, &out)
	return &out, err
}

// ── Two-Phase Balance Holds (svc-billing:hold) ──────────────────────

type BillingHold struct {
	ID                  int64           `json:"id"`
	HoldNo              string          `json:"holdNo"`
	TenantID            int             `json:"tenantId"`
	IdempotencyKey      string          `json:"idempotencyKey"`
	Amount              int64           `json:"amount"`
	CapturedAmount      int64           `json:"capturedAmount"`
	ReleasedAmount      int64           `json:"releasedAmount"`
	RemainingAmount     int64           `json:"remainingAmount"`
	Status              string          `json:"status"` // "held" | "captured" | "released" | "expired"
	OnExpire            string          `json:"onExpire"`
	AllowPartialCapture bool            `json:"allowPartialCapture"`
	TargetTenantID      int             `json:"targetTenantId"`
	ExpiresAt           string          `json:"expiresAt,omitempty"`
	Reason              string          `json:"reason,omitempty"`
	Metadata            json.RawMessage `json:"metadata,omitempty"`
	CreatedAt           string          `json:"createdAt"`
	UpdatedAt           string          `json:"updatedAt"`
}

type BillingHoldResult struct {
	OK          bool        `json:"ok"`
	Duplicate   bool        `json:"duplicate"`
	Balance     int64       `json:"balance"`
	HeldBalance int64       `json:"heldBalance"`
	Hold        BillingHold `json:"hold"`
}

type BillingCreateHoldRequest struct {
	TenantID            int            `json:"tenantId,omitempty"`
	Amount              int64          `json:"amount"`
	IdempotencyKey      string         `json:"idempotencyKey"`
	TTLSeconds          int64          `json:"ttlSeconds,omitempty"`
	OnExpire            string         `json:"onExpire,omitempty"`            // "release" (default) | "manual"
	AllowPartialCapture *bool          `json:"allowPartialCapture,omitempty"` // defaults to true
	TargetTenantID      int            `json:"targetTenantId,omitempty"`      // >0 enables P2P escrow settlement
	Reason              string         `json:"reason,omitempty"`
	Metadata            map[string]any `json:"metadata,omitempty"`
}

type BillingCaptureHoldRequest struct {
	Amount           *int64 `json:"amount,omitempty"`           // defaults to remaining held amount
	ReleaseRemainder *bool  `json:"releaseRemainder,omitempty"` // defaults to true when allowPartialCapture
	TargetTenantID   int    `json:"targetTenantId,omitempty"`   // optional override only if hold.targetTenantId == 0
	Reason           string `json:"reason,omitempty"`
}

type BillingReleaseHoldRequest struct {
	Amount *int64 `json:"amount,omitempty"` // defaults to full remaining held amount
	Reason string `json:"reason,omitempty"`
}

func (c *Client) BillingCreateHold(ctx context.Context, in BillingCreateHoldRequest) (*BillingHoldResult, error) {
	var out BillingHoldResult
	err := c.DoJSON(ctx, http.MethodPost, "/api/billing/holds", in, &out)
	return &out, err
}

func (c *Client) BillingCaptureHold(ctx context.Context, holdID string, in BillingCaptureHoldRequest) (*BillingHoldResult, error) {
	var out BillingHoldResult
	err := c.DoJSON(ctx, http.MethodPost, "/api/billing/holds/"+url.PathEscape(strings.TrimSpace(holdID))+"/capture", in, &out)
	return &out, err
}

func (c *Client) BillingReleaseHold(ctx context.Context, holdID string, in BillingReleaseHoldRequest) (*BillingHoldResult, error) {
	var out BillingHoldResult
	err := c.DoJSON(ctx, http.MethodPost, "/api/billing/holds/"+url.PathEscape(strings.TrimSpace(holdID))+"/release", in, &out)
	return &out, err
}

func (c *Client) BillingGetHold(ctx context.Context, holdID string) (*BillingHold, error) {
	var out struct {
		Hold BillingHold `json:"hold"`
	}
	err := c.DoJSON(ctx, http.MethodGet, "/api/billing/holds/"+url.PathEscape(strings.TrimSpace(holdID)), nil, &out)
	return &out.Hold, err
}

type AuditEvent struct {
	TenantID  int    `json:"tenantId"`
	Service   string `json:"service"`
	Actor     string `json:"actor"`
	Action    string `json:"action"`
	Target    string `json:"target"`
	Detail    string `json:"detail,omitempty"`
	IP        string `json:"ip,omitempty"`
	RequestID string `json:"requestId,omitempty"`
}

func (c *Client) AuditRecord(ctx context.Context, ev AuditEvent) error {
	return c.DoJSON(ctx, http.MethodPost, "/api/audit/events", ev, nil)
}

type NotifyRequest struct {
	Channel   string `json:"channel"` // "email" | "webhook" | "inbox"
	To        string `json:"to"`
	Recipient string `json:"recipient,omitempty"`
	Subject   string `json:"subject"`
	Body      string `json:"body"`
	TenantID  int    `json:"tenantId,omitempty"`
}

// NotifySendRequest aliases NotifyRequest for backward compatibility.
type NotifySendRequest = NotifyRequest

func (c *Client) NotifySend(ctx context.Context, req NotifyRequest) error {
	if req.To == "" && req.Recipient != "" {
		req.To = req.Recipient
	}
	if req.Recipient == "" && req.To != "" {
		req.Recipient = req.To
	}
	return c.DoJSON(ctx, http.MethodPost, "/api/notify/send", req, nil)
}

type JobEnqueueRequest struct {
	Type         string `json:"type"`
	Payload      string `json:"payload"`
	Webhook      string `json:"webhook"`
	DelaySeconds int    `json:"delaySeconds,omitempty"`
	RunAt        string `json:"runAt,omitempty"`
	MaxAttempts  int    `json:"maxAttempts,omitempty"`
}

// EnqueueJobRequest aliases JobEnqueueRequest for backward compatibility.
type EnqueueJobRequest = JobEnqueueRequest

func (c *Client) JobsEnqueue(ctx context.Context, req JobEnqueueRequest) (int64, error) {
	if req.RunAt == "" && req.DelaySeconds > 0 {
		req.RunAt = time.Now().UTC().Add(time.Duration(req.DelaySeconds) * time.Second).Format(time.RFC3339)
	}
	var out struct {
		ID int64 `json:"id"`
	}
	err := c.DoJSON(ctx, http.MethodPost, "/api/jobs/enqueue", req, &out)
	return out.ID, err
}

type PayCreateOrderRequest struct {
	MchOrderNo    string            `json:"mchOrderNo"`
	IfCode        string            `json:"ifCode"`
	BizOrderNo    string            `json:"bizOrderNo,omitempty"`
	Channel       string            `json:"channel,omitempty"`
	WayCode       string            `json:"wayCode,omitempty"`
	Amount        int64             `json:"amount"`
	Currency      string            `json:"currency,omitempty"`
	Subject       string            `json:"subject"`
	Body          string            `json:"body,omitempty"`
	NotifyURL     string            `json:"notifyUrl,omitempty"`
	ReturnURL     string            `json:"returnUrl,omitempty"`
	TopupTenantID *int              `json:"topupTenantId,omitempty"`
	ExpireMinutes int               `json:"expireMinutes,omitempty"`
	Extra         map[string]string `json:"extra,omitempty"`
}

type PayCreateOrderResult struct {
	OrderNo        string         `json:"orderNo"`
	MchOrderNo     string         `json:"mchOrderNo,omitempty"`
	IfCode         string         `json:"ifCode,omitempty"`
	WayCode        string         `json:"wayCode,omitempty"`
	Amount         int64          `json:"amount,omitempty"`
	AmountDecimal  string         `json:"amountDecimal,omitempty"`
	RefundedAmount int64          `json:"refundedAmount,omitempty"`
	Currency       string         `json:"currency,omitempty"`
	Subject        string         `json:"subject,omitempty"`
	State          string         `json:"state,omitempty"`
	Status         string         `json:"status,omitempty"`
	ChannelOrderNo string         `json:"channelOrderNo,omitempty"`
	PayURL         string         `json:"payUrl"`
	Credential     map[string]any `json:"credential,omitempty"`
	Deduplicated   bool           `json:"deduplicated,omitempty"`
	ExpireAt       string         `json:"expireAt,omitempty"`
	PaidAt         string         `json:"paidAt,omitempty"`
	CreatedAt      string         `json:"createdAt,omitempty"`
}

func normalizePayOrderResult(out *PayCreateOrderResult) {
	if out == nil {
		return
	}
	if out.Status == "" && out.State != "" {
		out.Status = out.State
	}
	if out.State == "" && out.Status != "" {
		out.State = out.Status
	}
}

func (c *Client) PayCreateOrder(ctx context.Context, in PayCreateOrderRequest) (*PayCreateOrderResult, error) {
	if in.MchOrderNo == "" && in.BizOrderNo != "" {
		in.MchOrderNo = in.BizOrderNo
	}
	if in.BizOrderNo == "" && in.MchOrderNo != "" {
		in.BizOrderNo = in.MchOrderNo
	}
	if in.IfCode == "" && in.Channel != "" {
		in.IfCode = in.Channel
	}
	if in.Channel == "" && in.IfCode != "" {
		in.Channel = in.IfCode
	}
	var out PayCreateOrderResult
	err := c.DoJSON(ctx, http.MethodPost, "/api/pay/v1/orders", in, &out)
	normalizePayOrderResult(&out)
	return &out, err
}

func (c *Client) PayGetOrder(ctx context.Context, orderNo string) (*PayCreateOrderResult, error) {
	var out PayCreateOrderResult
	err := c.DoJSON(ctx, http.MethodGet, "/api/pay/v1/orders/"+url.PathEscape(strings.TrimSpace(orderNo)), nil, &out)
	normalizePayOrderResult(&out)
	return &out, err
}

type PayRefundRequest struct {
	OrderNo     string `json:"orderNo,omitempty"`
	MchOrderNo  string `json:"mchOrderNo,omitempty"`
	MchRefundNo string `json:"mchRefundNo"`
	Amount      int64  `json:"amount"`
	Reason      string `json:"reason,omitempty"`
}

type PayRefundResult struct {
	RefundNo        string `json:"refundNo"`
	TenantID        int    `json:"tenantId,omitempty"`
	OrderNo         string `json:"orderNo"`
	MchRefundNo     string `json:"mchRefundNo"`
	IfCode          string `json:"ifCode"`
	Amount          int64  `json:"amount"`
	Currency        string `json:"currency"`
	Reason          string `json:"reason,omitempty"`
	State           string `json:"state"`
	Status          string `json:"status,omitempty"`
	ChannelRefundNo string `json:"channelRefundNo,omitempty"`
	ErrMsg          string `json:"errMsg,omitempty"`
	Actor           string `json:"actor,omitempty"`
	CreatedAt       string `json:"createdAt,omitempty"`
	CompletedAt     string `json:"completedAt,omitempty"`
}

func (c *Client) PayRefundOrder(ctx context.Context, in PayRefundRequest) (*PayRefundResult, error) {
	var out PayRefundResult
	err := c.DoJSON(ctx, http.MethodPost, "/api/pay/v1/refunds", in, &out)
	if out.Status == "" && out.State != "" {
		out.Status = out.State
	}
	if out.State == "" && out.Status != "" {
		out.State = out.Status
	}
	return &out, err
}

type ExternalIdentity struct {
	Provider    string `json:"provider"`
	ExternalID  string `json:"externalId"`
	UserID      int    `json:"userId,omitempty"`
	DisplayName string `json:"displayName,omitempty"`
	CreatedAt   string `json:"createdAt,omitempty"`
}

// UserIdentities queries bound external OAuth / Web3 identities for the authenticated user via GET /auth/identities.
func (c *Client) UserIdentities(ctx context.Context) ([]ExternalIdentity, error) {
	var raw json.RawMessage
	if err := c.DoJSON(ctx, http.MethodGet, "/auth/identities", nil, &raw); err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return []ExternalIdentity{}, nil
	}
	if trimmed[0] == '[' {
		var list []ExternalIdentity
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return nil, fmt.Errorf("pfclient: decode identities array: %w", err)
		}
		return list, nil
	}
	var env struct {
		Items      []ExternalIdentity `json:"items"`
		Identities []ExternalIdentity `json:"identities"`
	}
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, fmt.Errorf("pfclient: decode identities envelope: %w", err)
	}
	if env.Identities != nil {
		return env.Identities, nil
	}
	if env.Items != nil {
		return env.Items, nil
	}
	return []ExternalIdentity{}, nil
}

type RealtimePushRequest struct {
	TenantID int    `json:"tenantId,omitempty"`
	UserID   int    `json:"userId,omitempty"`
	Topic    string `json:"topic,omitempty"`
	Event    string `json:"event"`
	Data     any    `json:"data"`
}

func (c *Client) RealtimePush(ctx context.Context, in RealtimePushRequest) error {
	if c.isCachedUnavailable("/api/realtime") {
		return fmt.Errorf("%w: /api/realtime", ErrCapabilityUnavailable)
	}
	return c.DoJSON(ctx, http.MethodPost, "/api/realtime/publish", in, nil)
}

// ── Agent Mesh (svc-mesh) Delegation & Governed Tool Execution ──────

type MeshDelegateRequest struct {
	AgentID    string         `json:"agentId"`
	Task       string         `json:"task"`
	Context    map[string]any `json:"context,omitempty"`
	MaxHops    int            `json:"maxHops,omitempty"`
	MaxCredits int64          `json:"maxCredits,omitempty"`
}

type MeshDelegateResult struct {
	RunID           string `json:"runId"`
	AgentID         string `json:"agentId"`
	Status          string `json:"status"` // "succeeded" | "awaiting_approval" | "halted" | "failed"
	Output          string `json:"output"`
	HopsUsed        int    `json:"hopsUsed"`
	CreditsConsumed int64  `json:"creditsConsumed"`
	ApprovalID      int64  `json:"approvalId,omitempty"`
}

// MeshDelegate dispatches an autonomous or A2A subtask to a specialist agent registered in svc-mesh.
func (c *Client) MeshDelegate(ctx context.Context, in MeshDelegateRequest) (*MeshDelegateResult, error) {
	var out MeshDelegateResult
	err := c.DoJSON(ctx, http.MethodPost, "/api/mesh/a2a/tasks", in, &out)
	return &out, err
}

// MeshCallTool invokes a governed platform MCP tool through svc-mesh (enforcing OBO tenant, scope, and HITL gates).
func (c *Client) MeshCallTool(ctx context.Context, toolName string, arguments map[string]any) (map[string]any, error) {
	var out map[string]any
	err := c.DoJSON(ctx, http.MethodPost, "/api/mesh/tools/call", map[string]any{
		"name":      toolName,
		"arguments": arguments,
	}, &out)
	return out, err
}

// ── File Service (svc-file) Presigned Upload & Download Helpers ─────

type FileUploadRequest struct {
	Filename   string `json:"filename"`
	Mime       string `json:"mime"`
	Size       int64  `json:"size"`
	Visibility string `json:"visibility,omitempty"` // "private" (default) | "public"
}

type FileUploadTicket struct {
	FileID      int64  `json:"fileId"`
	UploadURL   string `json:"uploadUrl"`
	ExpiresIn   int    `json:"expiresIn"`
	PublicToken string `json:"publicToken,omitempty"`
}

type FileMeta struct {
	ID         int64  `json:"id"`
	OwnerID    int    `json:"ownerId"`
	TenantID   int    `json:"tenantId"`
	Visibility string `json:"visibility"`
	Filename   string `json:"filename"`
	Mime       string `json:"mime"`
	Size       int64  `json:"size"`
	CreatedAt  string `json:"createdAt"`
}

type FileDownloadTicket struct {
	DownloadURL string   `json:"downloadUrl"`
	ExpiresIn   int      `json:"expiresIn"`
	File        FileMeta `json:"file"`
}

func (c *Client) FilePresignUpload(ctx context.Context, in FileUploadRequest) (*FileUploadTicket, error) {
	var out FileUploadTicket
	err := c.DoJSON(ctx, http.MethodPost, "/api/file/upload-url", in, &out)
	return &out, err
}

func (c *Client) FilePresignDownload(ctx context.Context, fileID int64) (*FileDownloadTicket, error) {
	var out FileDownloadTicket
	err := c.DoJSON(ctx, http.MethodGet, fmt.Sprintf("/api/file/%d/download-url", fileID), nil, &out)
	return &out, err
}

// FileUploadBytes requests a presigned PUT URL from svc-file and uploads data directly to S3/MinIO.
func (c *Client) FileUploadBytes(ctx context.Context, filename, mime string, data []byte, visibility string) (*FileUploadTicket, error) {
	if mime == "" {
		mime = "application/octet-stream"
	}
	ticket, err := c.FilePresignUpload(ctx, FileUploadRequest{
		Filename:   filename,
		Mime:       mime,
		Size:       int64(len(data)),
		Visibility: visibility,
	})
	if err != nil {
		return nil, err
	}
	putReq, err := buildPresignedRequest(ctx, http.MethodPut, ticket.UploadURL, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	putReq.ContentLength = int64(len(data))
	putReq.Header.Set("Content-Type", mime)

	resp, err := c.httpClient.Do(putReq)
	if err != nil {
		return nil, fmt.Errorf("pfclient: presigned PUT failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
		return nil, parseAPIError(resp.StatusCode, raw)
	}
	return ticket, nil
}

// FileDownloadBytes resolves a presigned GET URL from svc-file and downloads the object payload.
func (c *Client) FileDownloadBytes(ctx context.Context, fileID int64, maxBytes int64) ([]byte, *FileMeta, error) {
	if maxBytes <= 0 {
		maxBytes = 64 << 20 // 64 MiB default cap
	}
	ticket, err := c.FilePresignDownload(ctx, fileID)
	if err != nil {
		return nil, nil, err
	}
	getReq, err := buildPresignedRequest(ctx, http.MethodGet, ticket.DownloadURL, nil)
	if err != nil {
		return nil, nil, err
	}
	resp, err := c.httpClient.Do(getReq)
	if err != nil {
		return nil, nil, fmt.Errorf("pfclient: presigned GET failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
		return nil, nil, parseAPIError(resp.StatusCode, raw)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return nil, nil, err
	}
	return body, &ticket.File, nil
}

// buildPresignedRequest supports optional S3_INTERNAL_ENDPOINT (e.g. http://minio:9000 inside core-net
// when S3_PUBLIC_ENDPOINT was signed for localhost:19000) while preserving Host for AWS SigV4 validity.
func buildPresignedRequest(ctx context.Context, method, rawURL string, body io.Reader) (*http.Request, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	origHost := u.Host
	if internalEndpoint := strings.TrimSpace(os.Getenv("S3_INTERNAL_ENDPOINT")); internalEndpoint != "" {
		if iu, ierr := url.Parse(internalEndpoint); ierr == nil && iu.Host != "" &&
			(strings.HasPrefix(origHost, "localhost:") || strings.HasPrefix(origHost, "127.0.0.1:")) {
			u.Scheme = iu.Scheme
			u.Host = iu.Host
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	req.Host = origHost
	return req, nil
}

// ConfigGet fetches a single raw configuration value from svc-config via its Nacos compatibility endpoint,
// propagating service token auth (with 401 refresh retry), OBO headers, and both group & namespace query keys.
func (c *Client) ConfigGet(ctx context.Context, namespace, key string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if c.isCachedUnavailable("/api/config") {
		return "", fmt.Errorf("%w: /api/config", ErrCapabilityUnavailable)
	}
	ns := strings.TrimSpace(namespace)
	if ns == "" {
		ns = "DEFAULT_GROUP"
	}
	q := url.Values{}
	q.Set("dataId", strings.TrimSpace(key))
	q.Set("group", ns)
	q.Set("namespace", ns)
	target := c.gatewayURL + "/api/config/compat/nacos/v1/cs/configs?" + q.Encode()

	for attempt := 0; attempt < 2; attempt++ {
		tok, err := c.ServiceToken(ctx)
		if err != nil {
			return "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return "", err
		}
		attachContextHeaders(ctx, req, tok)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return "", err
		}
		b, rErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if rErr != nil {
			return "", rErr
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 && c.staticToken == "" && c.clientID != "" {
			c.invalidateToken()
			continue
		}
		if isKongUnmatchedRoute(resp.StatusCode, b) {
			c.markCapabilityUnavailable("/api/config")
			return "", fmt.Errorf("%w: /api/config", ErrCapabilityUnavailable)
		}
		if resp.StatusCode != http.StatusOK {
			return "", parseAPIError(resp.StatusCode, b)
		}
		return string(b), nil
	}
	return "", errors.New("pfclient: unauthorized after token refresh")
}

// ---------------------------------------------------------------------------
// Typed Capability Helpers: svc-chain (Multi-Chain Non-Custodial RPC & Asset Query)
// ---------------------------------------------------------------------------

type ChainOwnerRequest struct {
	Chain         string `json:"chain"`                   // e.g. "ethereum", "base", "solana"
	Contract      string `json:"contract"`                // NFT contract or mint address
	TokenID       string `json:"tokenId,omitempty"`       // ERC-721/1155 tokenId (optional for Solana SPL NFT mint)
	TokenStandard string `json:"tokenStandard,omitempty"` // "erc721" | "erc1155" | "spl"
}

type ChainOwnerResult struct {
	Chain    string `json:"chain"`
	Contract string `json:"contract"`
	TokenID  string `json:"tokenId,omitempty"`
	Owner    string `json:"owner"`
	Cached   bool   `json:"cached,omitempty"`
	Source   string `json:"source,omitempty"`
}

func (c *Client) ChainOwnerOf(ctx context.Context, req ChainOwnerRequest) (*ChainOwnerResult, error) {
	var out ChainOwnerResult
	err := c.DoJSON(ctx, http.MethodPost, "/api/chain/query/owner-of", req, &out)
	return &out, err
}

type ChainBalanceRequest struct {
	Chain         string `json:"chain"`
	Address       string `json:"address"`
	Contract      string `json:"contract,omitempty"`      // empty = native coin (ETH/BNB/MATIC/SOL); set = ERC-20/721/1155/SPL
	TokenID       string `json:"tokenId,omitempty"`       // for ERC-1155
	TokenStandard string `json:"tokenStandard,omitempty"` // "native" | "erc20" | "erc721" | "erc1155" | "spl"
}

type ChainBalanceResult struct {
	Chain    string `json:"chain"`
	Address  string `json:"address"`
	Contract string `json:"contract,omitempty"`
	Balance  string `json:"balance"` // decimal string in base units (wei / lamports / token count)
	Decimals int    `json:"decimals,omitempty"`
	Cached   bool   `json:"cached,omitempty"`
}

func (c *Client) ChainBalanceOf(ctx context.Context, req ChainBalanceRequest) (*ChainBalanceResult, error) {
	var out ChainBalanceResult
	err := c.DoJSON(ctx, http.MethodPost, "/api/chain/query/balance", req, &out)
	return &out, err
}

type ChainResolveRequest struct {
	Name  string `json:"name"`            // e.g. "vitalik.eth", "alice.sol", or direct wallet address
	Chain string `json:"chain,omitempty"` // default "ethereum" for .eth, "solana" for .sol
}

type ChainResolveResult struct {
	Name     string `json:"name"`
	Chain    string `json:"chain"`
	Address  string `json:"address"`
	Resolved bool   `json:"resolved"`
	Source   string `json:"source,omitempty"`
}

func (c *Client) ChainResolveName(ctx context.Context, req ChainResolveRequest) (*ChainResolveResult, error) {
	var out ChainResolveResult
	err := c.DoJSON(ctx, http.MethodPost, "/api/chain/query/resolve", req, &out)
	return &out, err
}

type ChainReadCallRequest struct {
	Chain    string `json:"chain"`
	Method   string `json:"method"`             // e.g. "eth_call", "eth_blockNumber", "getBalance"
	Params   any    `json:"params,omitempty"`   // JSON-RPC params array
	To       string `json:"to,omitempty"`       // convenience shortcut for eth_call
	Data     string `json:"data,omitempty"`     // convenience shortcut for eth_call 0x calldata
	BlockTag string `json:"blockTag,omitempty"` // default "latest"
}

type ChainReadCallResult struct {
	Chain    string          `json:"chain"`
	Endpoint string          `json:"endpoint,omitempty"`
	Result   json.RawMessage `json:"result"`
	Cached   bool            `json:"cached,omitempty"`
}

func (c *Client) ChainReadCall(ctx context.Context, req ChainReadCallRequest) (*ChainReadCallResult, error) {
	var out ChainReadCallResult
	err := c.DoJSON(ctx, http.MethodPost, "/api/chain/rpc/call", req, &out)
	return &out, err
}

// ── svc-config (Dynamic Config & AES-256-GCM Secret Vault) ───────────────────

type ConfigItem struct {
	ID        int64  `json:"id,omitempty"`
	TenantID  int    `json:"tenantId,omitempty"`
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
	Value     string `json:"value"`
	ValType   string `json:"valType,omitempty"`
	Encrypted bool   `json:"encrypted,omitempty"`
	Version   int64  `json:"version,omitempty"`
	UpdatedBy string `json:"updatedBy,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

type ConfigListResponse struct {
	Backend string       `json:"backend,omitempty"`
	Version int64        `json:"version"`
	Items   []ConfigItem `json:"items"`
}

type ConfigWatchResponse struct {
	Changed bool              `json:"changed"`
	Version int64             `json:"version"`
	Configs map[string]string `json:"configs,omitempty"`
	Items   []ConfigItem      `json:"items,omitempty"`
}

type ConfigUpsertRequest struct {
	Value     string `json:"value"`
	ValType   string `json:"valType,omitempty"` // string | json | yaml | secret
	Encrypted bool   `json:"encrypted,omitempty"`
}

// ConfigList lists all config items in namespace (decrypted automatically when authenticated with a service token).
func (c *Client) ConfigList(ctx context.Context, namespace string) (*ConfigListResponse, error) {
	q := ""
	if ns := strings.TrimSpace(namespace); ns != "" {
		q = "?namespace=" + url.QueryEscape(ns)
	}
	var out ConfigListResponse
	err := c.DoJSON(ctx, http.MethodGet, "/api/config/items"+q, nil, &out)
	return &out, err
}

// ConfigWatch polls a namespace for changes newer than sinceVersion.
func (c *Client) ConfigWatch(ctx context.Context, namespace string, sinceVersion int64) (*ConfigWatchResponse, error) {
	ns := strings.TrimSpace(namespace)
	if ns == "" {
		ns = "default"
	}
	path := fmt.Sprintf("/api/config/watch?namespace=%s&sinceVersion=%d", url.QueryEscape(ns), sinceVersion)
	var out ConfigWatchResponse
	err := c.DoJSON(ctx, http.MethodGet, path, nil, &out)
	return &out, err
}

// ConfigNamespace fetches the current decrypted key->value map and max version for namespace.
func (c *Client) ConfigNamespace(ctx context.Context, namespace string) (map[string]string, int64, error) {
	res, err := c.ConfigWatch(ctx, namespace, 0)
	if err != nil {
		return nil, 0, err
	}
	if res.Configs != nil {
		return res.Configs, res.Version, nil
	}
	kv := make(map[string]string, len(res.Items))
	for _, it := range res.Items {
		kv[it.Key] = it.Value
	}
	return kv, res.Version, nil
}

// ConfigUpsert creates or updates a single key in svc-config (requires admin or svc-config:write scope).
func (c *Client) ConfigUpsert(ctx context.Context, namespace, key string, req ConfigUpsertRequest) error {
	path := fmt.Sprintf("/api/config/items/%s/%s", url.PathEscape(strings.TrimSpace(namespace)), url.PathEscape(strings.TrimSpace(key)))
	return c.DoJSON(ctx, http.MethodPut, path, req, nil)
}

// ConfigDelete removes a key from svc-config (requires admin or svc-config:write scope).
func (c *Client) ConfigDelete(ctx context.Context, namespace, key string) error {
	path := fmt.Sprintf("/api/config/items/%s/%s", url.PathEscape(strings.TrimSpace(namespace)), url.PathEscape(strings.TrimSpace(key)))
	return c.DoJSON(ctx, http.MethodDelete, path, nil, nil)
}
