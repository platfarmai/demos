package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type SwapQuoteRequest struct {
	Chain           string `json:"chain"`
	ChainID         int    `json:"chainId"`
	TokenIn         string `json:"tokenIn"`
	TokenOut        string `json:"tokenOut"`
	AmountIn        string `json:"amountIn"`
	SlippageBps     *int   `json:"slippageBps"`
	RouterAddress   string `json:"routerAddress,omitempty"`
	Recipient       string `json:"recipient,omitempty"`
	To              string `json:"to,omitempty"`
	Sender          string `json:"sender,omitempty"`
	Deadline        int64  `json:"deadline,omitempty"`
	ForceHighImpact bool   `json:"forceHighImpact,omitempty"`
}

type SwapHop struct {
	PoolID        int64  `json:"poolId"`
	DexName       string `json:"dexName"`
	PoolAddress   string `json:"poolAddress"`
	RouterAddress string `json:"routerAddress"`
	TokenIn       string `json:"tokenIn"`
	SymbolIn      string `json:"symbolIn"`
	TokenOut      string `json:"tokenOut"`
	SymbolOut     string `json:"symbolOut"`
	FeeBps        int    `json:"feeBps"`
	AmountIn      string `json:"amountIn"`
	AmountOut     string `json:"amountOut"`
}

type SwapRouteQuote struct {
	RouteType        string    `json:"routeType"` // "single_hop" | "multi_hop" | "external_aggregator"
	Chain            string    `json:"chain"`
	ChainID          int       `json:"chainId"`
	DexNames         []string  `json:"dexNames"`
	RouterAddress    string    `json:"routerAddress"`
	AllowanceTarget  string    `json:"allowanceTarget"`
	Path             []string  `json:"path"`
	Symbols          []string  `json:"symbols"`
	Hops             []SwapHop `json:"hops"`
	TokenIn          string    `json:"tokenIn"`
	SymbolIn         string    `json:"symbolIn"`
	TokenOut         string    `json:"tokenOut"`
	SymbolOut        string    `json:"symbolOut"`
	AmountIn         string    `json:"amountIn"`
	GrossAmountOut   string    `json:"grossAmountOut"`
	PartnerFeeBps    int       `json:"partnerFeeBps"`
	PartnerFeeAmount string    `json:"partnerFeeAmount"`
	NetAmountOut     string    `json:"netAmountOut"`
	MinAmountOut     string    `json:"minAmountOut"`
	SlippageBps      int       `json:"slippageBps"`
	PriceImpactBps   int       `json:"priceImpactBps"`
	netBig           *big.Int
	minBig           *big.Int
}

var bigTenThousand = big.NewInt(10000)

// ammConstantProductOut computes exact constant-product (x * y = k) output with pool fee_bps.
func ammConstantProductOut(amountIn, reserveIn, reserveOut *big.Int, feeBps int) (*big.Int, error) {
	if amountIn == nil || amountIn.Sign() <= 0 {
		return nil, errors.New("amountIn must be positive")
	}
	if reserveIn == nil || reserveIn.Sign() <= 0 || reserveOut == nil || reserveOut.Sign() <= 0 {
		return nil, errors.New("pool reserves must be positive")
	}
	if feeBps < 0 || feeBps >= 10000 {
		return nil, errors.New("invalid pool feeBps")
	}
	feeFactor := big.NewInt(int64(10000 - feeBps))
	amountInWithFee := new(big.Int).Mul(amountIn, feeFactor)
	numerator := new(big.Int).Mul(amountInWithFee, reserveOut)
	denominator := new(big.Int).Mul(reserveIn, bigTenThousand)
	denominator.Add(denominator, amountInWithFee)
	if denominator.Sign() <= 0 {
		return nil, errors.New("zero AMM denominator")
	}
	out := new(big.Int).Quo(numerator, denominator)
	return out, nil
}

func computePriceImpactBps(idealOut, actualOut *big.Int) int {
	if idealOut == nil || idealOut.Sign() <= 0 || actualOut == nil {
		return 0
	}
	if actualOut.Cmp(idealOut) >= 0 {
		return 0
	}
	diff := new(big.Int).Sub(idealOut, actualOut)
	diff.Mul(diff, bigTenThousand)
	bps := new(big.Int).Quo(diff, idealOut)
	if bps.Cmp(bigTenThousand) > 0 {
		return 10000
	}
	return int(bps.Int64())
}

func poolReservesForDirection(p DexPool, chain, tokenIn, tokenOut string) (rIn, rOut *big.Int, symIn, symOut, addrIn, addrOut string, ok bool) {
	if equalAddress(chain, p.TokenA, tokenIn) && equalAddress(chain, p.TokenB, tokenOut) {
		ra, errA := parseUint256Big(p.ReserveA)
		rb, errB := parseUint256Big(p.ReserveB)
		if errA != nil || errB != nil || ra.Sign() <= 0 || rb.Sign() <= 0 {
			return nil, nil, "", "", "", "", false
		}
		return ra, rb, p.SymbolA, p.SymbolB, p.TokenA, p.TokenB, true
	}
	if equalAddress(chain, p.TokenB, tokenIn) && equalAddress(chain, p.TokenA, tokenOut) {
		rb, errB := parseUint256Big(p.ReserveB)
		ra, errA := parseUint256Big(p.ReserveA)
		if errA != nil || errB != nil || ra.Sign() <= 0 || rb.Sign() <= 0 {
			return nil, nil, "", "", "", "", false
		}
		return rb, ra, p.SymbolB, p.SymbolA, p.TokenB, p.TokenA, true
	}
	return nil, nil, "", "", "", "", false
}

func poolMatchesIn(p DexPool, chain, tokenIn string) (rIn, rMid *big.Int, symIn, symMid, addrIn, addrMid string, ok bool) {
	if equalAddress(chain, p.TokenA, tokenIn) {
		ra, errA := parseUint256Big(p.ReserveA)
		rb, errB := parseUint256Big(p.ReserveB)
		if errA != nil || errB != nil || ra.Sign() <= 0 || rb.Sign() <= 0 {
			return nil, nil, "", "", "", "", false
		}
		return ra, rb, p.SymbolA, p.SymbolB, p.TokenA, p.TokenB, true
	}
	if equalAddress(chain, p.TokenB, tokenIn) {
		rb, errB := parseUint256Big(p.ReserveB)
		ra, errA := parseUint256Big(p.ReserveA)
		if errA != nil || errB != nil || ra.Sign() <= 0 || rb.Sign() <= 0 {
			return nil, nil, "", "", "", "", false
		}
		return rb, ra, p.SymbolB, p.SymbolA, p.TokenB, p.TokenA, true
	}
	return nil, nil, "", "", "", "", false
}

func finalizeRouteAmounts(grossOut *big.Int, partnerFeeBps, slippageBps int) (feeAmt, netOut, minOut *big.Int) {
	feeAmt = new(big.Int).Mul(grossOut, big.NewInt(int64(partnerFeeBps)))
	feeAmt.Quo(feeAmt, bigTenThousand)
	netOut = new(big.Int).Sub(grossOut, feeAmt)
	minOut = new(big.Int).Mul(netOut, big.NewInt(int64(10000-slippageBps)))
	minOut.Quo(minOut, bigTenThousand)
	return feeAmt, netOut, minOut
}

func newProxyAwareHTTPClient(timeout time.Duration) *http.Client {
	tr := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if proxyRaw := strings.TrimSpace(os.Getenv("PF_OUTBOUND_PROXY")); proxyRaw != "" {
		if pu, err := url.Parse(proxyRaw); err == nil && pu.Host != "" {
			tr.Proxy = http.ProxyURL(pu)
		}
	}
	return &http.Client{Timeout: timeout, Transport: tr}
}

func fetchExternalAggregatorQuote(
	ctx context.Context,
	chain string,
	chainID int,
	tokenIn, symIn, tokenOut, symOut string,
	amountIn *big.Int,
	partnerFeeBps, slippageBps int,
	allowlistedRouters map[string]bool,
) (*SwapRouteQuote, error) {
	upstreamURL := strings.TrimSpace(os.Getenv("DEX_UPSTREAM_QUOTE_URL"))
	if upstreamURL == "" {
		return nil, nil
	}
	reqPayload, _ := json.Marshal(map[string]any{
		"chain":       chain,
		"chainId":     chainID,
		"tokenIn":     tokenIn,
		"tokenOut":    tokenOut,
		"amountIn":    amountIn.String(),
		"slippageBps": slippageBps,
	})
	hc := newProxyAwareHTTPClient(4 * time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstreamURL, bytes.NewReader(reqPayload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("upstream aggregator HTTP %d", resp.StatusCode)
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	var ext struct {
		DexName        string   `json:"dexName"`
		RouterAddress  string   `json:"routerAddress"`
		AmountOut      string   `json:"amountOut"`
		PriceImpactBps int      `json:"priceImpactBps"`
		Path           []string `json:"path"`
	}
	if err := json.Unmarshal(raw, &ext); err != nil {
		return nil, err
	}
	routerKey := strings.ToLower(strings.TrimSpace(ext.RouterAddress))
	if chain == "solana" {
		routerKey = strings.TrimSpace(ext.RouterAddress)
	}
	if !allowlistedRouters[routerKey] {
		return nil, errors.New("upstream router address is not allowlisted")
	}
	grossOut, err := parseUint256Big(ext.AmountOut)
	if err != nil || grossOut.Sign() <= 0 {
		return nil, errors.New("invalid upstream amountOut")
	}
	feeAmt, netOut, minOut := finalizeRouteAmounts(grossOut, partnerFeeBps, slippageBps)
	path := ext.Path
	if len(path) < 2 {
		path = []string{tokenIn, tokenOut}
	}
	dexLabel := strings.TrimSpace(ext.DexName)
	if dexLabel == "" {
		dexLabel = "ExternalAggregator"
	}
	return &SwapRouteQuote{
		RouteType:        "external_aggregator",
		Chain:            chain,
		ChainID:          chainID,
		DexNames:         []string{dexLabel},
		RouterAddress:    ext.RouterAddress,
		AllowanceTarget:  ext.RouterAddress,
		Path:             path,
		Symbols:          []string{symIn, symOut},
		TokenIn:          tokenIn,
		SymbolIn:         symIn,
		TokenOut:         tokenOut,
		SymbolOut:        symOut,
		AmountIn:         amountIn.String(),
		GrossAmountOut:   grossOut.String(),
		PartnerFeeBps:    partnerFeeBps,
		PartnerFeeAmount: feeAmt.String(),
		NetAmountOut:     netOut.String(),
		MinAmountOut:     minOut.String(),
		SlippageBps:      slippageBps,
		PriceImpactBps:   ext.PriceImpactBps,
		netBig:           netOut,
		minBig:           minOut,
	}, nil
}

type routeEvalError struct {
	Status int
	Code   string
	Detail string
}

func (e *routeEvalError) Error() string {
	return e.Code + ": " + e.Detail
}

func evaluateSwapQuote(ctx context.Context, db *gorm.DB, tenantID int, req SwapQuoteRequest) (*SwapRouteQuote, []SwapRouteQuote, *routeEvalError) {
	cfg := loadTenantConfig(ctx, db, tenantID)

	slippageBps := 50 // 0.50% sensible default
	if req.SlippageBps != nil {
		slippageBps = *req.SlippageBps
	}
	if slippageBps < 0 {
		return nil, nil, &routeEvalError{Status: http.StatusBadRequest, Code: "invalid_slippage", Detail: "slippageBps must be >= 0"}
	}
	maxSlippage := cfg.MaxSlippageBps
	if maxSlippage <= 0 || maxSlippage > 500 {
		maxSlippage = 500 // Hard 5% cap enforced by protocol
	}
	if slippageBps > maxSlippage {
		return nil, nil, &routeEvalError{
			Status: http.StatusBadRequest,
			Code:   "slippage_too_high",
			Detail: fmt.Sprintf("slippageBps %d exceeds maximum allowed %d bps (5.00%%)", slippageBps, maxSlippage),
		}
	}

	amountIn, err := parseUint256Big(req.AmountIn)
	if err != nil || amountIn.Sign() <= 0 {
		return nil, nil, &routeEvalError{Status: http.StatusBadRequest, Code: "invalid_amount_in", Detail: "amountIn must be a positive integer string"}
	}

	chain := strings.ToLower(strings.TrimSpace(req.Chain))
	chainID := req.ChainID
	if chain == "" {
		switch chainID {
		case 8453:
			chain = "base"
		case 101:
			chain = "solana"
		default:
			chain = "ethereum"
		}
	}
	if chainID <= 0 {
		switch chain {
		case "base":
			chainID = 8453
		case "solana":
			chainID = 101
		default:
			chainID = 1
		}
	}

	allPools, err := loadTenantPools(ctx, db, tenantID)
	if err != nil {
		return nil, nil, &routeEvalError{Status: http.StatusInternalServerError, Code: "db_error", Detail: err.Error()}
	}

	var chainPools []DexPool
	allowlistedRouters := make(map[string]bool)
	seenRouters := make(map[string]bool)
	for _, p := range allPools {
		if !strings.EqualFold(p.Chain, chain) && p.ChainID != chainID {
			continue
		}
		rk := strings.ToLower(strings.TrimSpace(p.RouterAddress))
		if chain == "solana" {
			rk = strings.TrimSpace(p.RouterAddress)
		}
		seenRouters[rk] = true
		if p.Allowlisted {
			allowlistedRouters[rk] = true
			chainPools = append(chainPools, p)
		}
	}

	if explicitRouter := strings.TrimSpace(req.RouterAddress); explicitRouter != "" {
		rk := strings.ToLower(explicitRouter)
		if chain == "solana" {
			rk = explicitRouter
		}
		if !allowlistedRouters[rk] {
			return nil, nil, &routeEvalError{
				Status: http.StatusForbidden,
				Code:   "router_not_allowlisted",
				Detail: fmt.Sprintf("router %s is not in tenant allowlist", explicitRouter),
			}
		}
		filtered := chainPools[:0]
		for _, p := range chainPools {
			if equalAddress(chain, p.RouterAddress, explicitRouter) {
				filtered = append(filtered, p)
			}
		}
		chainPools = filtered
	}

	tokenInAddr, symIn := resolveTokenOrSymbol(allPools, chain, req.TokenIn)
	tokenOutAddr, symOut := resolveTokenOrSymbol(allPools, chain, req.TokenOut)
	if tokenInAddr == "" || tokenOutAddr == "" {
		return nil, nil, &routeEvalError{Status: http.StatusBadRequest, Code: "missing_tokens", Detail: "tokenIn and tokenOut are required"}
	}
	if equalAddress(chain, tokenInAddr, tokenOutAddr) {
		return nil, nil, &routeEvalError{Status: http.StatusBadRequest, Code: "identical_tokens", Detail: "tokenIn and tokenOut must differ"}
	}
	if symIn == "" {
		symIn = shortenTokenLabel(tokenInAddr)
	}
	if symOut == "" {
		symOut = shortenTokenLabel(tokenOutAddr)
	}

	var candidates []SwapRouteQuote

	// 1. Evaluate all direct 1-hop allowlisted pools
	for _, p := range chainPools {
		rIn, rOut, sIn, sOut, aIn, aOut, ok := poolReservesForDirection(p, chain, tokenInAddr, tokenOutAddr)
		if !ok {
			continue
		}
		grossOut, aErr := ammConstantProductOut(amountIn, rIn, rOut, p.FeeBps)
		if aErr != nil || grossOut.Sign() <= 0 {
			continue
		}
		idealNum := new(big.Int).Mul(amountIn, big.NewInt(int64(10000-p.FeeBps)))
		idealNum.Mul(idealNum, rOut)
		idealDen := new(big.Int).Mul(rIn, bigTenThousand)
		idealOut := new(big.Int).Quo(idealNum, idealDen)

		impactBps := computePriceImpactBps(idealOut, grossOut)
		feeAmt, netOut, minOut := finalizeRouteAmounts(grossOut, cfg.PartnerFeeBps, slippageBps)
		if netOut.Sign() <= 0 {
			continue
		}
		candidates = append(candidates, SwapRouteQuote{
			RouteType:        "single_hop",
			Chain:            chain,
			ChainID:          p.ChainID,
			DexNames:         []string{p.DexName},
			RouterAddress:    p.RouterAddress,
			AllowanceTarget:  p.RouterAddress,
			Path:             []string{aIn, aOut},
			Symbols:          []string{sIn, sOut},
			Hops: []SwapHop{{
				PoolID:        p.ID,
				DexName:       p.DexName,
				PoolAddress:   p.PoolAddress,
				RouterAddress: p.RouterAddress,
				TokenIn:       aIn,
				SymbolIn:      sIn,
				TokenOut:      aOut,
				SymbolOut:     sOut,
				FeeBps:        p.FeeBps,
				AmountIn:      amountIn.String(),
				AmountOut:     grossOut.String(),
			}},
			TokenIn:          aIn,
			SymbolIn:         sIn,
			TokenOut:         aOut,
			SymbolOut:        sOut,
			AmountIn:         amountIn.String(),
			GrossAmountOut:   grossOut.String(),
			PartnerFeeBps:    cfg.PartnerFeeBps,
			PartnerFeeAmount: feeAmt.String(),
			NetAmountOut:     netOut.String(),
			MinAmountOut:     minOut.String(),
			SlippageBps:      slippageBps,
			PriceImpactBps:   impactBps,
			netBig:           netOut,
			minBig:           minOut,
		})
	}

	// 2. Evaluate 2-hop paths (TokenIn -> Intermediate -> TokenOut)
	for _, p1 := range chainPools {
		r1In, r1Mid, s1In, s1Mid, a1In, a1Mid, ok1 := poolMatchesIn(p1, chain, tokenInAddr)
		if !ok1 || equalAddress(chain, a1Mid, tokenOutAddr) || equalAddress(chain, a1Mid, tokenInAddr) {
			continue
		}
		midOut, err1 := ammConstantProductOut(amountIn, r1In, r1Mid, p1.FeeBps)
		if err1 != nil || midOut.Sign() <= 0 {
			continue
		}
		for _, p2 := range chainPools {
			if p2.ID == p1.ID {
				continue
			}
			// Require unified allowlisted router so swapExactTokensForTokens(path=[A,Mid,B]) executes atomically on-chain
			if !equalAddress(chain, p1.RouterAddress, p2.RouterAddress) {
				continue
			}
			r2Mid, r2Out, _, s2Out, _, a2Out, ok2 := poolReservesForDirection(p2, chain, a1Mid, tokenOutAddr)
			if !ok2 {
				continue
			}
			grossOut, err2 := ammConstantProductOut(midOut, r2Mid, r2Out, p2.FeeBps)
			if err2 != nil || grossOut.Sign() <= 0 {
				continue
			}

			// Exact 2-hop marginal output without reserve depletion:
			// idealOut = amountIn * (10000 - f1) * r1Mid * (10000 - f2) * r2Out / (r1In * 10000 * r2Mid * 10000)
			idealNum := new(big.Int).Mul(amountIn, big.NewInt(int64(10000-p1.FeeBps)))
			idealNum.Mul(idealNum, r1Mid)
			idealNum.Mul(idealNum, big.NewInt(int64(10000-p2.FeeBps)))
			idealNum.Mul(idealNum, r2Out)

			idealDen := new(big.Int).Mul(r1In, bigTenThousand)
			idealDen.Mul(idealDen, r2Mid)
			idealDen.Mul(idealDen, bigTenThousand)
			idealOut := new(big.Int).Quo(idealNum, idealDen)

			impactBps := computePriceImpactBps(idealOut, grossOut)
			feeAmt, netOut, minOut := finalizeRouteAmounts(grossOut, cfg.PartnerFeeBps, slippageBps)
			if netOut.Sign() <= 0 {
				continue
			}

			candidates = append(candidates, SwapRouteQuote{
				RouteType:       "multi_hop",
				Chain:           chain,
				ChainID:         p1.ChainID,
				DexNames:        []string{p1.DexName, p2.DexName},
				RouterAddress:   p1.RouterAddress,
				AllowanceTarget: p1.RouterAddress,
				Path:            []string{a1In, a1Mid, a2Out},
				Symbols:         []string{s1In, s1Mid, s2Out},
				Hops: []SwapHop{
					{
						PoolID:        p1.ID,
						DexName:       p1.DexName,
						PoolAddress:   p1.PoolAddress,
						RouterAddress: p1.RouterAddress,
						TokenIn:       a1In,
						SymbolIn:      s1In,
						TokenOut:      a1Mid,
						SymbolOut:     s1Mid,
						FeeBps:        p1.FeeBps,
						AmountIn:      amountIn.String(),
						AmountOut:     midOut.String(),
					},
					{
						PoolID:        p2.ID,
						DexName:       p2.DexName,
						PoolAddress:   p2.PoolAddress,
						RouterAddress: p2.RouterAddress,
						TokenIn:       a1Mid,
						SymbolIn:      s1Mid,
						TokenOut:      a2Out,
						SymbolOut:     s2Out,
						FeeBps:        p2.FeeBps,
						AmountIn:      midOut.String(),
						AmountOut:     grossOut.String(),
					},
				},
				TokenIn:          a1In,
				SymbolIn:         s1In,
				TokenOut:         a2Out,
				SymbolOut:        s2Out,
				AmountIn:         amountIn.String(),
				GrossAmountOut:   grossOut.String(),
				PartnerFeeBps:    cfg.PartnerFeeBps,
				PartnerFeeAmount: feeAmt.String(),
				NetAmountOut:     netOut.String(),
				MinAmountOut:     minOut.String(),
				SlippageBps:      slippageBps,
				PriceImpactBps:   impactBps,
				netBig:           netOut,
				minBig:           minOut,
			})
		}
	}

	// 3. Optional external HTTP aggregator adapter (via PF_OUTBOUND_PROXY)
	if extQuote, extErr := fetchExternalAggregatorQuote(
		ctx, chain, chainID, tokenInAddr, symIn, tokenOutAddr, symOut, amountIn, cfg.PartnerFeeBps, slippageBps, allowlistedRouters,
	); extErr == nil && extQuote != nil {
		candidates = append(candidates, *extQuote)
	}

	if len(candidates) == 0 {
		if len(seenRouters) > 0 && len(allowlistedRouters) == 0 {
			return nil, nil, &routeEvalError{
				Status: http.StatusForbidden,
				Code:   "router_not_allowlisted",
				Detail: "no allowlisted liquidity routers available on target chain",
			}
		}
		return nil, nil, &routeEvalError{
			Status: http.StatusNotFound,
			Code:   "no_liquidity_route",
			Detail: fmt.Sprintf("no allowlisted direct or 2-hop liquidity route found for %s -> %s on %s", symIn, symOut, chain),
		}
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		cmp := candidates[i].netBig.Cmp(candidates[j].netBig)
		if cmp != 0 {
			return cmp > 0
		}
		return candidates[i].PriceImpactBps < candidates[j].PriceImpactBps
	})

	best := candidates[0]
	maxImpact := cfg.MaxPriceImpactBps
	if maxImpact <= 0 {
		maxImpact = 1000 // 10% circuit breaker default
	}
	if best.PriceImpactBps > maxImpact && !req.ForceHighImpact {
		return nil, candidates, &routeEvalError{
			Status: http.StatusBadRequest,
			Code:   "price_impact_too_high",
			Detail: fmt.Sprintf("priceImpactBps %d exceeds safety circuit breaker %d bps (10.00%%); reduce trade size or set forceHighImpact=true", best.PriceImpactBps, maxImpact),
		}
	}

	return &best, candidates, nil
}

func shortenTokenLabel(addr string) string {
	a := strings.TrimSpace(addr)
	if len(a) <= 10 {
		return a
	}
	return a[:6] + ".." + a[len(a)-4:]
}

func handleSwapQuote(c *gin.Context, db *gorm.DB) {
	claims, ok := requireScope(c, "dex.read", "dex.trade")
	if !ok {
		return
	}
	var req SwapQuoteRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request_json", "detail": err.Error()})
		return
	}
	tenantID := resolveTenantID(c, claims, 0)
	best, candidates, rErr := evaluateSwapQuote(c.Request.Context(), db, tenantID, req)
	if rErr != nil {
		c.JSON(rErr.Status, gin.H{"error": rErr.Code, "detail": rErr.Detail})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"nonCustodial":     true,
		"routeType":        best.RouteType,
		"chain":            best.Chain,
		"chainId":          best.ChainID,
		"dexNames":         best.DexNames,
		"routerAddress":    best.RouterAddress,
		"allowanceTarget":  best.AllowanceTarget,
		"path":             best.Path,
		"symbols":          best.Symbols,
		"hops":             best.Hops,
		"tokenIn":          best.TokenIn,
		"symbolIn":         best.SymbolIn,
		"tokenOut":         best.TokenOut,
		"symbolOut":        best.SymbolOut,
		"amountIn":         best.AmountIn,
		"grossAmountOut":   best.GrossAmountOut,
		"partnerFeeBps":    best.PartnerFeeBps,
		"partnerFeeAmount": best.PartnerFeeAmount,
		"netAmountOut":     best.NetAmountOut,
		"minAmountOut":     best.MinAmountOut,
		"slippageBps":      best.SlippageBps,
		"priceImpactBps":   best.PriceImpactBps,
		"quote":            best,
		"candidates":       candidates,
	})
}

func handleSwapBuildTx(c *gin.Context, db *gorm.DB) {
	claims, ok := requireScope(c, "dex.trade")
	if !ok {
		return
	}
	var req SwapQuoteRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request_json", "detail": err.Error()})
		return
	}
	tenantID := resolveTenantID(c, claims, 0)
	best, candidates, rErr := evaluateSwapQuote(c.Request.Context(), db, tenantID, req)
	if rErr != nil {
		c.JSON(rErr.Status, gin.H{"error": rErr.Code, "detail": rErr.Detail})
		return
	}

	recipient := strings.TrimSpace(req.Recipient)
	if recipient == "" {
		recipient = strings.TrimSpace(req.To)
	}
	if recipient == "" {
		recipient = strings.TrimSpace(req.Sender)
	}
	if recipient == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing_recipient", "detail": "recipient wallet address is required to build unsigned swap calldata"})
		return
	}
	if best.Chain != "solana" {
		cs, err := eip55Checksum(recipient)
		if err != nil || strings.EqualFold(cs, zeroEVMAddress) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_recipient", "detail": "recipient must be a valid non-zero EVM 0x address"})
			return
		}
		recipient = cs
	} else {
		pub, err := decodeBase58(recipient)
		if err != nil || len(pub) != 32 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_recipient", "detail": "recipient must be a valid 32-byte Solana Base58 address"})
			return
		}
	}

	deadline := req.Deadline
	if deadline <= 0 {
		deadline = time.Now().UTC().Add(20 * time.Minute).Unix()
	}
	amtInBig, _ := parseUint256Big(best.AmountIn)
	calldata, err := encodeSwapCalldata(best.Chain, amtInBig, best.minBig, best.Path, recipient, deadline)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "encode_swap_calldata_failed", "detail": err.Error()})
		return
	}

	txObj := gin.H{
		"chain":           best.Chain,
		"chainId":         best.ChainID,
		"to":              best.RouterAddress,
		"data":            calldata,
		"value":           "0",
		"allowanceTarget": best.AllowanceTarget,
		"minAmountOut":    best.MinAmountOut,
		"priceImpactBps":  best.PriceImpactBps,
		"recipient":       recipient,
		"deadline":        deadline,
	}

	c.JSON(http.StatusOK, gin.H{
		"nonCustodial":    true,
		"chain":           best.Chain,
		"chainId":         best.ChainID,
		"to":              best.RouterAddress,
		"data":            calldata,
		"value":           "0",
		"allowanceTarget": best.AllowanceTarget,
		"minAmountOut":    best.MinAmountOut,
		"netAmountOut":    best.NetAmountOut,
		"priceImpactBps":  best.PriceImpactBps,
		"slippageBps":     best.SlippageBps,
		"path":            best.Path,
		"symbols":         best.Symbols,
		"routeType":       best.RouteType,
		"quote":           best,
		"tx":              txObj,
		"candidates":      candidates,
	})
}
