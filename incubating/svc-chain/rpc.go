package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
)

const (
	defaultReadCacheTTL       = 15 * time.Second
	circuitBreakerThreshold   = 3
	circuitBreakerOpenSeconds = 30 * time.Second
	rpcRequestTimeout         = 10 * time.Second
)

var (
	ErrForbiddenRPCMethod = errors.New("non-custodial guardrail: method is forbidden")
	ErrSSRFBlocked        = errors.New("ssrf guard: private, loopback, or metadata RPC URL is blocked")
	ErrNoHealthyEndpoint  = errors.New("no healthy RPC endpoint available for chain")
)

// Strict non-custodial read-only JSON-RPC allowlist for POST /api/chain/rpc/call.
var allowedReadRPCMethods = map[string]bool{
	// EVM read-only methods
	"eth_call":                  true,
	"eth_blockNumber":           true,
	"eth_getBalance":            true,
	"eth_getCode":               true,
	"eth_getLogs":               true,
	"eth_getTransactionByHash":  true,
	"eth_getTransactionReceipt": true,
	"eth_estimateGas":           true,
	"eth_gasPrice":              true,
	"eth_chainId":               true,
	// Solana read-only methods
	"getBalance":             true,
	"getAccountInfo":         true,
	"getLatestBlockhash":     true,
	"getTokenAccountsByOwner": true,
}

// Custodial / key-management / signing methods explicitly prohibited across the entire platform.
var explicitlyForbiddenCustodialMethods = map[string]bool{
	"eth_sendTransaction":     true,
	"eth_sign":                true,
	"personal_sign":           true,
	"eth_signTypedData":       true,
	"eth_signTypedData_v3":    true,
	"eth_signTypedData_v4":    true,
	"eth_accounts":            true,
	"importRawKey":            true,
	"personal_importRawKey":   true,
	"personal_unlockAccount":  true,
	"personal_newAccount":     true,
	"personal_sendTransaction": true,
}

// ValidateReadRPCMethod enforces the 100% non-custodial read-only allowlist on /api/chain/rpc/call.
func ValidateReadRPCMethod(method string) error {
	m := strings.TrimSpace(method)
	if m == "" {
		return fmt.Errorf("%w: empty rpc method", ErrForbiddenRPCMethod)
	}
	if explicitlyForbiddenCustodialMethods[m] {
		return fmt.Errorf("%w: %s requires private key custody or server-side signing, which svc-chain strictly prohibits", ErrForbiddenRPCMethod, m)
	}
	if !allowedReadRPCMethods[m] {
		return fmt.Errorf("%w: method %q is not in the non-custodial read allowlist", ErrForbiddenRPCMethod, m)
	}
	return nil
}

// ── Short-TTL In-Memory Read Cache (15s) ────────────────────────────

type cacheEntry struct {
	val       any
	expiresAt time.Time
}

type ttlCache struct {
	mu    sync.RWMutex
	ttl   time.Duration
	items map[string]cacheEntry
}

func newTTLCache(ttl time.Duration) *ttlCache {
	if ttl <= 0 {
		ttl = defaultReadCacheTTL
	}
	return &ttlCache{
		ttl:   ttl,
		items: make(map[string]cacheEntry),
	}
}

func (c *ttlCache) Get(key string) (any, bool) {
	now := time.Now()
	c.mu.RLock()
	ent, ok := c.items[key]
	c.mu.RUnlock()
	if !ok {
		return nil, false
	}
	if now.After(ent.expiresAt) {
		c.mu.Lock()
		if cur, exists := c.items[key]; exists && now.After(cur.expiresAt) {
			delete(c.items, key)
		}
		c.mu.Unlock()
		return nil, false
	}
	return ent.val, true
}

func (c *ttlCache) Set(key string, val any) {
	c.mu.Lock()
	if len(c.items) > 4096 {
		now := time.Now()
		for k, v := range c.items {
			if now.After(v.expiresAt) {
				delete(c.items, k)
			}
		}
	}
	c.items[key] = cacheEntry{
		val:       val,
		expiresAt: time.Now().Add(c.ttl),
	}
	c.mu.Unlock()
}

func (c *ttlCache) InvalidatePrefix(prefix string) {
	c.mu.Lock()
	for k := range c.items {
		if strings.HasPrefix(k, prefix) {
			delete(c.items, k)
		}
	}
	c.mu.Unlock()
}

// ── SSRF Guard & Outbound Proxy Transport ───────────────────────────

func allowLocalRPC() bool {
	return strings.TrimSpace(os.Getenv("CHAIN_ALLOW_LOCAL_RPC")) == "1"
}

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

func isBlockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	if addr, ok := netip.AddrFromSlice(ip); ok {
		addr = addr.Unmap()
		if cgnatPrefix.Contains(addr) {
			return true
		}
	}
	return false
}

// ValidateRPCURL validates an upstream JSON-RPC endpoint URL against SSRF rules.
func ValidateRPCURL(rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	if strings.HasPrefix(strings.ToLower(trimmed), "sandbox://") {
		return nil
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid rpc_url %q", rawURL)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("unsupported rpc_url scheme %q (expected http or https)", u.Scheme)
	}
	if allowLocalRPC() {
		return nil
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" ||
		host == "localhost" ||
		strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") ||
		host == "metadata.google.internal" {
		return fmt.Errorf("%w: host %q is not permitted", ErrSSRFBlocked, host)
	}
	if ip := net.ParseIP(host); ip != nil && isBlockedIP(ip) {
		return fmt.Errorf("%w: IP %s is private/loopback/link-local", ErrSSRFBlocked, ip.String())
	}
	return nil
}

func resolveOutboundProxy(req *http.Request) (*url.URL, error) {
	if req != nil && req.URL != nil {
		h := strings.ToLower(req.URL.Hostname())
		if h == "127.0.0.1" || h == "::1" || h == "localhost" {
			return nil, nil
		}
	}
	if p, err := http.ProxyFromEnvironment(req); err != nil || p != nil {
		return p, err
	}
	if raw := strings.TrimSpace(os.Getenv("PF_OUTBOUND_PROXY")); raw != "" {
		return url.Parse(raw)
	}
	return nil, nil
}

func newSafeRPCClient() *http.Client {
	dialer := &net.Dialer{
		Timeout:   6 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy:                 resolveOutboundProxy,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   6 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if allowLocalRPC() {
				return dialer.DialContext(ctx, network, addr)
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("no IP addresses resolved for %s", host)
			}
			for _, ipAddr := range ips {
				if isBlockedIP(ipAddr.IP) {
					return nil, fmt.Errorf("%w: %s resolved to restricted IP %s", ErrSSRFBlocked, host, ipAddr.IP.String())
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
		},
	}
	return &http.Client{
		Transport: transport,
		Timeout:   rpcRequestTimeout,
	}
}

// ── Health-Aware Failover RPC Pool & Sandbox Engine ─────────────────

type jsonRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type ChainGateway struct {
	db         *gorm.DB
	httpClient *http.Client
	cache      *ttlCache
}

func NewChainGateway(db *gorm.DB) *ChainGateway {
	return &ChainGateway{
		db:         db,
		httpClient: newSafeRPCClient(),
		cache:      newTTLCache(defaultReadCacheTTL),
	}
}

// SelectHealthyEndpoints loads enabled tenant + platform-default RPC nodes ordered by (priority ASC, ewma_ms ASC).
func (g *ChainGateway) SelectHealthyEndpoints(ctx context.Context, tenantID int, chain string) ([]ChainEndpoint, error) {
	c := strings.ToLower(strings.TrimSpace(chain))
	var rows []ChainEndpoint
	err := g.db.WithContext(ctx).
		Where("chain = ? AND enabled = ? AND tenant_id IN ?", c, true, []int{tenantID, 0}).
		Order("priority ASC, ewma_ms ASC, id ASC").
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	healthy := make([]ChainEndpoint, 0, len(rows))
	for _, ep := range rows {
		if ep.CircuitUntil != nil && ep.CircuitUntil.After(now) {
			continue
		}
		healthy = append(healthy, ep)
	}
	return healthy, nil
}

func (g *ChainGateway) recordEndpointFailure(ctx context.Context, ep ChainEndpoint, reason string) {
	now := time.Now().UTC()
	newFails := ep.FailCount + 1
	updates := map[string]any{
		"fail_count": newFails,
		"last_error": truncateString(reason, 280),
		"updated_at": now,
	}
	if newFails >= circuitBreakerThreshold {
		until := now.Add(circuitBreakerOpenSeconds)
		updates["circuit_until"] = until
	}
	_ = g.db.WithContext(ctx).Model(&ChainEndpoint{}).Where("id = ?", ep.ID).Updates(updates).Error
}

func (g *ChainGateway) recordEndpointSuccess(ctx context.Context, ep ChainEndpoint, elapsedMs float64, headBlock int64) {
	now := time.Now().UTC()
	ewma := elapsedMs
	if ep.EwmaMs > 0 {
		ewma = ep.EwmaMs*0.7 + elapsedMs*0.3
	}
	updates := map[string]any{
		"ewma_ms":       ewma,
		"fail_count":    0,
		"circuit_until": nil,
		"last_error":    "",
		"updated_at":    now,
	}
	if headBlock > 0 {
		updates["last_head_block"] = headBlock
	}
	_ = g.db.WithContext(ctx).Model(&ChainEndpoint{}).Where("id = ?", ep.ID).Updates(updates).Error
}

func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}

// CallRPC executes a JSON-RPC request across the health-ordered endpoint pool with automatic failover.
func (g *ChainGateway) CallRPC(ctx context.Context, tenantID int, chain, method string, params any) (json.RawMessage, *ChainEndpoint, error) {
	c := strings.ToLower(strings.TrimSpace(chain))
	if params == nil {
		params = []any{}
	}

	endpoints, err := g.SelectHealthyEndpoints(ctx, tenantID, c)
	if err != nil {
		return nil, nil, err
	}
	if len(endpoints) == 0 {
		return nil, nil, fmt.Errorf("%w: %s", ErrNoHealthyEndpoint, c)
	}

	var errs []string
	for i := range endpoints {
		ep := endpoints[i]

		// Built-in zero-config deterministic sandbox execution
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(ep.RPCURL)), "sandbox://") {
			start := time.Now()
			res, sErr := g.execSandboxRPC(ctx, tenantID, ep, method, params)
			if sErr != nil {
				return nil, &ep, sErr
			}
			elapsedMs := float64(time.Since(start).Microseconds()) / 1000.0
			var hb int64
			if method == "eth_blockNumber" {
				var hexStr string
				if json.Unmarshal(res, &hexStr) == nil {
					hb, _ = DecodeInt64Hex(hexStr)
				}
			}
			g.recordEndpointSuccess(ctx, ep, elapsedMs, hb)
			return res, &ep, nil
		}

		if vErr := ValidateRPCURL(ep.RPCURL); vErr != nil {
			g.recordEndpointFailure(ctx, ep, vErr.Error())
			errs = append(errs, fmt.Sprintf("%s: %v", ep.Name, vErr))
			continue
		}

		payload, mErr := json.Marshal(jsonRPCRequest{
			JSONRPC: "2.0",
			ID:      1,
			Method:  method,
			Params:  params,
		})
		if mErr != nil {
			return nil, nil, mErr
		}

		start := time.Now()
		req, rErr := http.NewRequestWithContext(ctx, http.MethodPost, ep.RPCURL, bytes.NewReader(payload))
		if rErr != nil {
			g.recordEndpointFailure(ctx, ep, rErr.Error())
			errs = append(errs, fmt.Sprintf("%s: %v", ep.Name, rErr))
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")

		resp, doErr := g.httpClient.Do(req)
		elapsedMs := float64(time.Since(start).Microseconds()) / 1000.0
		if doErr != nil {
			if errors.Is(doErr, ErrSSRFBlocked) {
				return nil, nil, doErr
			}
			g.recordEndpointFailure(ctx, ep, doErr.Error())
			errs = append(errs, fmt.Sprintf("%s: %v", ep.Name, doErr))
			continue
		}

		rawBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if readErr != nil {
			g.recordEndpointFailure(ctx, ep, readErr.Error())
			errs = append(errs, fmt.Sprintf("%s: %v", ep.Name, readErr))
			continue
		}

		// Upstream HTTP 429 / 5xx (or 4xx when backup endpoints exist) triggers automatic failover
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 || resp.StatusCode < 200 || resp.StatusCode >= 300 {
			reason := fmt.Sprintf("upstream HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawBody)))
			g.recordEndpointFailure(ctx, ep, reason)
			errs = append(errs, fmt.Sprintf("%s: %s", ep.Name, reason))
			continue
		}

		var rpcResp jsonRPCResponse
		if uErr := json.Unmarshal(rawBody, &rpcResp); uErr != nil {
			reason := fmt.Sprintf("invalid JSON-RPC response: %v", uErr)
			g.recordEndpointFailure(ctx, ep, reason)
			errs = append(errs, fmt.Sprintf("%s: %s", ep.Name, reason))
			continue
		}

		if rpcResp.Error != nil {
			rpcErrMsg := fmt.Sprintf("rpc error %d: %s", rpcResp.Error.Code, rpcResp.Error.Message)
			// Rate-limit (-32005) or internal node error (-32603) fails over if another node is available
			if (rpcResp.Error.Code == -32005 || rpcResp.Error.Code == -32603) && i+1 < len(endpoints) {
				g.recordEndpointFailure(ctx, ep, rpcErrMsg)
				errs = append(errs, fmt.Sprintf("%s: %s", ep.Name, rpcErrMsg))
				continue
			}
			return nil, &ep, errors.New(rpcErrMsg)
		}

		var headBlock int64
		if method == "eth_blockNumber" {
			var hexStr string
			if json.Unmarshal(rpcResp.Result, &hexStr) == nil {
				headBlock, _ = DecodeInt64Hex(hexStr)
			}
		}
		g.recordEndpointSuccess(ctx, ep, elapsedMs, headBlock)
		return rpcResp.Result, &ep, nil
	}

	return nil, nil, fmt.Errorf("all RPC endpoints failed for %s: %s", c, strings.Join(errs, "; "))
}

// execSandboxRPC provides deterministic offline JSON-RPC responses for the built-in "sandbox" chain (31337).
func (g *ChainGateway) execSandboxRPC(ctx context.Context, tenantID int, ep ChainEndpoint, method string, params any) (json.RawMessage, error) {
	head := ep.LastHeadBlock
	if head <= 0 {
		head = 128
	}
	marshalStr := func(s string) (json.RawMessage, error) {
		return json.Marshal(s)
	}

	switch method {
	case "eth_chainId":
		return marshalStr("0x7a69") // 31337
	case "eth_blockNumber":
		return marshalStr(FormatHexQuantity(head))
	case "eth_gasPrice":
		return marshalStr("0x3b9aca00") // 1 gwei
	case "eth_estimateGas":
		return marshalStr("0x5208") // 21000
	case "eth_getCode":
		return marshalStr("0x6080604052")
	case "eth_getBalance":
		pSlice, _ := params.([]any)
		addr := ""
		if len(pSlice) > 0 {
			addr, _ = pSlice[0].(string)
		}
		bal, _, err := g.lookupSandboxBalance(ctx, tenantID, addr, "", "")
		if err != nil {
			return nil, err
		}
		bi, err := ParseUint256(bal)
		if err != nil {
			bi = big.NewInt(0)
		}
		return marshalStr("0x" + bi.Text(16))

	case "eth_call":
		var toAddr, callData string
		switch pv := params.(type) {
		case []any:
			if len(pv) > 0 {
				if m, ok := pv[0].(map[string]any); ok {
					toAddr, _ = m["to"].(string)
					callData, _ = m["data"].(string)
				} else if m2, ok := pv[0].(map[string]string); ok {
					toAddr = m2["to"]
					callData = m2["data"]
				}
			}
		}
		cleanData := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(callData), "0x"))
		if len(cleanData) >= 72 && strings.HasPrefix("0x"+cleanData, SelectorOwnerOf) {
			tokInt, err := DecodeUint256Hex("0x" + cleanData[8:72])
			if err == nil {
				owner, oErr := g.lookupSandboxOwner(ctx, tenantID, toAddr, tokInt.String())
				if oErr == nil && owner != "" {
					word, _ := EncodeAddressWord(owner)
					return marshalStr("0x" + hex.EncodeToString(word))
				}
			}
			return marshalStr("0x" + strings.Repeat("0", 64))
		}
		if len(cleanData) >= 72 && strings.HasPrefix("0x"+cleanData, SelectorBalanceOfERC20) {
			holder, err := DecodeAddressWord("0x" + cleanData[8:72])
			if err == nil {
				bal, _, _ := g.lookupSandboxBalance(ctx, tenantID, holder, toAddr, "")
				bi, _ := ParseUint256(bal)
				if bi == nil {
					bi = big.NewInt(0)
				}
				word, _ := EncodeUint256Word(bi)
				return marshalStr("0x" + hex.EncodeToString(word))
			}
		}
		if len(cleanData) >= 136 && strings.HasPrefix("0x"+cleanData, SelectorBalanceOfERC1155) {
			holder, err := DecodeAddressWord("0x" + cleanData[8:72])
			tokInt, err2 := DecodeUint256Hex("0x" + cleanData[72:136])
			if err == nil && err2 == nil {
				bal, _, _ := g.lookupSandboxBalance(ctx, tenantID, holder, toAddr, tokInt.String())
				bi, _ := ParseUint256(bal)
				if bi == nil {
					bi = big.NewInt(0)
				}
				word, _ := EncodeUint256Word(bi)
				return marshalStr("0x" + hex.EncodeToString(word))
			}
		}
		return marshalStr("0x" + strings.Repeat("0", 64))

	case "eth_getBlockByNumber":
		pSlice, _ := params.([]any)
		blkNum := head
		if len(pSlice) > 0 {
			if s, ok := pSlice[0].(string); ok && s != "latest" && s != "" {
				if parsed, err := DecodeInt64Hex(s); err == nil {
					blkNum = parsed
				}
			}
		}
		blkHash := "0x" + hex.EncodeToString(Keccak256([]byte(fmt.Sprintf("sandbox-block:%d", blkNum))))
		parentHash := "0x" + hex.EncodeToString(Keccak256([]byte(fmt.Sprintf("sandbox-block:%d", blkNum-1))))
		return json.Marshal(map[string]any{
			"number":     FormatHexQuantity(blkNum),
			"hash":       blkHash,
			"parentHash": parentHash,
		})

	case "eth_getLogs":
		return json.Marshal([]any{})

	case "eth_sendRawTransaction":
		pSlice, _ := params.([]any)
		rawTx := ""
		if len(pSlice) > 0 {
			rawTx, _ = pSlice[0].(string)
		}
		txHash := "0x" + hex.EncodeToString(Keccak256([]byte(rawTx)))
		return marshalStr(txHash)

	default:
		return json.Marshal(map[string]any{"sandbox": true, "method": method})
	}
}

func (g *ChainGateway) lookupSandboxOwner(ctx context.Context, tenantID int, contract, tokenID string) (string, error) {
	cLower := strings.ToLower(strings.TrimSpace(contract))
	tid := strings.TrimSpace(tokenID)
	var row ChainSandboxAsset
	err := g.db.WithContext(ctx).
		Where("chain = ? AND contract = ? AND token_id = ? AND balance <> '0' AND tenant_id IN ?",
			"sandbox", cLower, tid, []int{tenantID, 0}).
		Order("tenant_id DESC, id DESC").
		First(&row).Error
	if err != nil {
		return "", err
	}
	if cs, csErr := EIP55Checksum(row.Owner); csErr == nil {
		return cs, nil
	}
	return row.Owner, nil
}

func (g *ChainGateway) lookupSandboxBalance(ctx context.Context, tenantID int, owner, contract, tokenID string) (string, int, error) {
	oLower := strings.ToLower(strings.TrimSpace(owner))
	cLower := strings.ToLower(strings.TrimSpace(contract))
	tid := strings.TrimSpace(tokenID)

	var row ChainSandboxAsset
	err := g.db.WithContext(ctx).
		Where("chain = ? AND owner = ? AND contract = ? AND token_id = ? AND tenant_id IN ?",
			"sandbox", oLower, cLower, tid, []int{tenantID, 0}).
		Order("tenant_id DESC, id DESC").
		First(&row).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			defDec := 18
			if cLower != "" && tid != "" {
				defDec = 0
			}
			return "0", defDec, nil
		}
		return "0", 0, err
	}
	return row.Balance, row.Decimals, nil
}
