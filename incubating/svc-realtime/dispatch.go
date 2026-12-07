package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pfnet"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

const (
	defaultRouteTimeoutMS = 5000
	minRouteTimeoutMS     = 100
	maxRouteTimeoutMS     = 30000
	maxRPCResponseBytes   = 2 << 20
)

// RealtimeRouteRow maps to rt_routes for upstream event-to-HTTP RPC dispatch.
type RealtimeRouteRow struct {
	ID           int64     `gorm:"primaryKey;column:id" json:"id"`
	TenantID     int       `gorm:"column:tenant_id" json:"tenantId"`
	EventPattern string    `gorm:"column:event_pattern" json:"eventPattern"`
	TargetURL    string    `gorm:"column:target_url" json:"targetUrl"`
	TimeoutMS    int       `gorm:"column:timeout_ms" json:"timeoutMs"`
	Enabled      bool      `gorm:"column:enabled" json:"enabled"`
	CreatedAt    time.Time `gorm:"column:created_at" json:"createdAt"`
	UpdatedAt    time.Time `gorm:"column:updated_at" json:"updatedAt"`
}

func (RealtimeRouteRow) TableName() string {
	return pform.TableName("rt_routes")
}

// Dispatcher resolves rt_routes and forwards inbound client RPC events to upstream HTTP services.
type Dispatcher struct {
	db         *gorm.DB
	pfc        *pfclient.Client
	gatewayHC  *http.Client
	externalHC *http.Client
}

// NewDispatcher creates a new upstream HTTP RPC dispatcher backed by db.
func NewDispatcher(db *gorm.DB) *Dispatcher {
	return &Dispatcher{
		db:         db,
		pfc:        pfclient.FromEnv(),
		gatewayHC:  &http.Client{Timeout: 35 * time.Second},
		externalHC: pfnet.NewSafeExternalClient(35 * time.Second),
	}
}

func isRelativeRealtimeGatewayPath(raw string) bool {
	s := strings.TrimSpace(raw)
	return strings.HasPrefix(s, "/api/") && !strings.HasPrefix(s, "//") && !strings.HasPrefix(s, `/\`) && !strings.ContainsAny(s, "\r\n\t\\")
}

func validateRealtimeRouteTargetURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("targetUrl is required")
	}
	if isRelativeRealtimeGatewayPath(s) {
		return s, nil
	}
	if err := pfnet.ValidateExternalURL(s); err != nil {
		return "", fmt.Errorf("invalid targetUrl: %w", err)
	}
	return s, nil
}

func internalGatewayBaseURL() string {
	gw := strings.TrimRight(strings.TrimSpace(os.Getenv("GATEWAY_URL")), "/")
	if gw == "" {
		gw = "http://gateway:8000"
	}
	return gw
}

type upstreamRPCBody struct {
	TenantID int             `json:"tenantId"`
	UserID   int             `json:"userId"`
	Username string          `json:"username"`
	Protocol string          `json:"protocol"`
	Event    string          `json:"event"`
	Data     json.RawMessage `json:"data"`
}

func matchRoutePattern(pattern, event string) (matched bool, exact bool, prefixLen int) {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false, false, 0
	}
	if pattern == event {
		return true, true, len(pattern)
	}
	if strings.HasSuffix(pattern, "*") {
		prefix := strings.TrimSuffix(pattern, "*")
		if strings.HasPrefix(event, prefix) {
			return true, false, len(prefix)
		}
	}
	return false, false, 0
}

func selectBestRoute(routes []RealtimeRouteRow, tenantID int, event string) *RealtimeRouteRow {
	var (
		best         *RealtimeRouteRow
		bestScore    int
		bestPrefix   int
		bestPriority int
	)
	for i := range routes {
		r := &routes[i]
		if !r.Enabled {
			continue
		}
		if r.TenantID != tenantID && r.TenantID != 0 {
			continue
		}
		matched, exact, pLen := matchRoutePattern(r.EventPattern, event)
		if !matched {
			continue
		}
		// Priority tiers:
		// 4: tenant exact, 3: tenant wildcard, 2: global exact, 1: global wildcard
		score := 1
		switch {
		case r.TenantID == tenantID && exact:
			score = 4
		case r.TenantID == tenantID && !exact:
			score = 3
		case r.TenantID == 0 && exact:
			score = 2
		default:
			score = 1
		}
		if best == nil ||
			score > bestScore ||
			(score == bestScore && pLen > bestPrefix) ||
			(score == bestScore && pLen == bestPrefix && int(r.ID) > bestPriority) {
			best = r
			bestScore = score
			bestPrefix = pLen
			bestPriority = int(r.ID)
		}
	}
	return best
}

// DispatchRPC finds the matching rt_routes rule for sub.TenantID (or global tenant_id=0)
// and POSTs the inbound event to target_url, returning the parsed JSON response.
func (d *Dispatcher) DispatchRPC(ctx context.Context, sub *Subscriber, event string, data json.RawMessage) (json.RawMessage, error) {
	if d == nil || d.db == nil {
		return nil, errors.New("rpc dispatcher not initialized")
	}
	if sub == nil {
		return nil, errors.New("missing subscriber context")
	}
	event = strings.TrimSpace(event)
	if event == "" {
		return nil, errors.New("event name is required")
	}

	var routes []RealtimeRouteRow
	if err := d.db.WithContext(ctx).
		Where("enabled = ? AND (tenant_id = ? OR tenant_id = 0)", true, sub.TenantID).
		Find(&routes).Error; err != nil {
		return nil, fmt.Errorf("lookup routes: %w", err)
	}
	route := selectBestRoute(routes, sub.TenantID, event)
	if route == nil {
		return nil, fmt.Errorf("no upstream route matched event %q", event)
	}

	timeoutMS := route.TimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = defaultRouteTimeoutMS
	}
	if timeoutMS < minRouteTimeoutMS {
		timeoutMS = minRouteTimeoutMS
	}
	if timeoutMS > maxRouteTimeoutMS {
		timeoutMS = maxRouteTimeoutMS
	}

	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()

	payloadData := bytes.TrimSpace(data)
	if len(payloadData) == 0 || !json.Valid(payloadData) {
		payloadData = json.RawMessage(`{}`)
	}

	bodyBytes, err := json.Marshal(upstreamRPCBody{
		TenantID: sub.TenantID,
		UserID:   sub.UserID,
		Username: sub.Username,
		Protocol: sub.Protocol,
		Event:    event,
		Data:     payloadData,
	})
	if err != nil {
		return nil, err
	}

	targetURL := strings.TrimSpace(route.TargetURL)
	isInternalGateway := isRelativeRealtimeGatewayPath(targetURL)
	var hc *http.Client
	if isInternalGateway {
		targetURL = internalGatewayBaseURL() + targetURL
		hc = d.gatewayHC
	} else {
		if err := pfnet.ValidateExternalURL(targetURL); err != nil {
			return nil, fmt.Errorf("blocked unsafe upstream route: %w", err)
		}
		hc = d.externalHC
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("build upstream request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-PF-Tenant-Id", strconv.Itoa(sub.TenantID))
	req.Header.Set("X-PF-User-Id", strconv.Itoa(sub.UserID))
	req.Header.Set("X-PF-Username", sub.Username)
	req.Header.Set("X-PF-Protocol", sub.Protocol)
	if isInternalGateway && d.pfc != nil {
		if tok, tErr := d.pfc.ServiceToken(reqCtx); tErr == nil && tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}

	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("upstream rpc error: %w", err)
	}
	defer resp.Body.Close()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxRPCResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read upstream response: %w", err)
	}
	trimmed := bytes.TrimSpace(rawResp)

	if resp.StatusCode >= 400 {
		if len(trimmed) > 0 && json.Valid(trimmed) {
			var errObj struct {
				Error string `json:"error"`
			}
			if json.Unmarshal(trimmed, &errObj) == nil && errObj.Error != "" {
				return nil, fmt.Errorf("upstream %d: %s", resp.StatusCode, errObj.Error)
			}
		}
		return nil, fmt.Errorf("upstream returned status %d", resp.StatusCode)
	}

	if len(trimmed) == 0 {
		return json.RawMessage(`{"ok":true}`), nil
	}
	if json.Valid(trimmed) {
		var compact bytes.Buffer
		if json.Compact(&compact, trimmed) == nil {
			return json.RawMessage(compact.Bytes()), nil
		}
		return json.RawMessage(trimmed), nil
	}
	wrapped, _ := json.Marshal(map[string]any{
		"ok":   true,
		"body": string(trimmed),
	})
	return json.RawMessage(wrapped), nil
}
