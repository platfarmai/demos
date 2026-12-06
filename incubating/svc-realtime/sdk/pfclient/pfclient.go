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
	"strings"
	"sync"
	"time"
)

type ctxKey int

const (
	ctxKeyRequestID ctxKey = iota + 1
	ctxKeyUserToken
)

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

func (c *Client) invalidateToken() {
	c.mu.Lock()
	c.cachedTok = ""
	c.expiresAt = time.Time{}
	c.mu.Unlock()
}

// DoJSON sends an authenticated JSON request to path (relative to GatewayURL, or full http://svc-*:8080 URL)
// and decodes a 2xx JSON response into respOut (when non-nil). Retries once on 401 if token rotated.
func (c *Client) DoJSON(ctx context.Context, method, path string, reqBody any, respOut any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	target := path
	if !strings.HasPrefix(path, "http://") && !strings.HasPrefix(path, "https://") {
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		target = c.gatewayURL + path
	}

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
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if reqID, _ := ctx.Value(ctxKeyRequestID).(string); reqID != "" {
			req.Header.Set("X-Request-Id", reqID)
		}
		if userTok, _ := ctx.Value(ctxKeyUserToken).(string); userTok != "" {
			req.Header.Set("X-PF-User-Token", userTok)
		}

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
	TenantID int   `json:"tenantId"`
	Balance  int64 `json:"balance"`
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

type NotifySendRequest struct {
	Channel   string `json:"channel"` // "email" | "webhook" | "inbox"
	Recipient string `json:"recipient"`
	Subject   string `json:"subject"`
	Body      string `json:"body"`
	TenantID  int    `json:"tenantId,omitempty"`
}

func (c *Client) NotifySend(ctx context.Context, in NotifySendRequest) error {
	return c.DoJSON(ctx, http.MethodPost, "/api/notify/send", in, nil)
}

type EnqueueJobRequest struct {
	Type         string `json:"type"`
	Payload      string `json:"payload"`
	Webhook      string `json:"webhook"`
	DelaySeconds int    `json:"delaySeconds,omitempty"`
	MaxAttempts  int    `json:"maxAttempts,omitempty"`
}

func (c *Client) JobsEnqueue(ctx context.Context, in EnqueueJobRequest) (int64, error) {
	var out struct {
		ID int64 `json:"id"`
	}
	err := c.DoJSON(ctx, http.MethodPost, "/api/jobs/enqueue", in, &out)
	return out.ID, err
}

type PayCreateOrderRequest struct {
	BizOrderNo string `json:"bizOrderNo"`
	Channel    string `json:"channel"`
	Amount     int64  `json:"amount"`
	Currency   string `json:"currency,omitempty"`
	Subject    string `json:"subject"`
	NotifyURL  string `json:"notifyUrl,omitempty"`
}

type PayCreateOrderResult struct {
	OrderNo string `json:"orderNo"`
	Status  string `json:"status"`
	PayURL  string `json:"payUrl"`
}

func (c *Client) PayCreateOrder(ctx context.Context, in PayCreateOrderRequest) (*PayCreateOrderResult, error) {
	var out PayCreateOrderResult
	err := c.DoJSON(ctx, http.MethodPost, "/api/pay/orders", in, &out)
	return &out, err
}

type RealtimePushRequest struct {
	TenantID int    `json:"tenantId,omitempty"`
	UserID   int    `json:"userId,omitempty"`
	Topic    string `json:"topic,omitempty"`
	Event    string `json:"event"`
	Data     any    `json:"data"`
}

func (c *Client) RealtimePush(ctx context.Context, in RealtimePushRequest) error {
	return c.DoJSON(ctx, http.MethodPost, "/api/realtime/publish", in, nil)
}

// ConfigWatch fetches hot configuration entries from svc-config.
func (c *Client) ConfigGet(ctx context.Context, namespace, key string) (string, error) {
	q := url.Values{}
	if namespace != "" {
		q.Set("namespace", namespace)
	}
	q.Set("dataId", key)
	q.Set("group", "DEFAULT_GROUP")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.gatewayURL+"/api/config/compat/nacos/v1/cs/configs?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	if tok, terr := c.ServiceToken(ctx); terr == nil && tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", parseAPIError(resp.StatusCode, b)
	}
	return string(b), nil
}
