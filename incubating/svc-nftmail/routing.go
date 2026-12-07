package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

var slugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

var verifiedIdentitySources = []string{"signature", "pf_auth_sso"}

type ssoBoundWallet struct {
	Canonical   string
	Display     string
	ChainFamily string
}

func isSocialOnlyProvider(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "google", "discord", "github", "wechat", "feishu", "lark", "oidc", "oauth2", "password", "email":
		return true
	default:
		return false
	}
}

func parseExternalWalletIdentity(ext pfclient.ExternalIdentity) (ssoBoundWallet, bool) {
	if isSocialOnlyProvider(ext.Provider) {
		return ssoBoundWallet{}, false
	}
	rawID := strings.TrimSpace(ext.ExternalID)
	if rawID == "" {
		return ssoBoundWallet{}, false
	}
	// Unwrap optional CAIP-10 format: eip155:<chainId>:0x... or solana:<cluster>:<base58>
	if strings.Contains(rawID, ":") {
		parts := strings.Split(rawID, ":")
		rawID = strings.TrimSpace(parts[len(parts)-1])
	}
	provLower := strings.ToLower(strings.TrimSpace(ext.Provider))
	familyHint := ""
	if strings.Contains(provLower, "sol") || strings.Contains(provLower, "siws") {
		familyHint = "solana"
	} else if strings.Contains(provLower, "evm") || strings.Contains(provLower, "eth") || strings.Contains(provLower, "siwe") {
		familyHint = "evm"
	}
	canonical, display, cf, err := normalizeWalletAddress(rawID, familyHint)
	if err != nil || canonical == "" {
		return ssoBoundWallet{}, false
	}
	return ssoBoundWallet{
		Canonical:   canonical,
		Display:     display,
		ChainFamily: cf,
	}, true
}

func fetchSSOUserWallets(ctx context.Context, pfc *pfclient.Client, callerUserID int) []ssoBoundWallet {
	if pfc == nil || callerUserID <= 0 {
		return nil
	}
	uCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	extList, err := pfc.UserIdentities(uCtx)
	if err != nil || len(extList) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(extList))
	out := make([]ssoBoundWallet, 0, len(extList))
	for _, ext := range extList {
		if ext.UserID > 0 && ext.UserID != callerUserID {
			continue
		}
		w, ok := parseExternalWalletIdentity(ext)
		if !ok {
			continue
		}
		key := normalizeOwnerString(w.Canonical)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, w)
	}
	return out
}

func listVerifiedUserIdentities(ctx context.Context, r *repos, pfc *pfclient.Client, tenantID int, userID int) ([]WalletIdentity, error) {
	items, err := r.identities.All(ctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("user_id = ? AND verified_via IN ?", userID, verifiedIdentitySources).Order("id ASC")
	})
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(items))
	for _, it := range items {
		seen[normalizeOwnerString(it.WalletAddress)] = true
	}
	for _, sso := range fetchSSOUserWallets(ctx, pfc, userID) {
		key := normalizeOwnerString(sso.Canonical)
		if seen[key] {
			continue
		}
		seen[key] = true
		items = append(items, WalletIdentity{
			TenantID:       tenantID,
			UserID:         userID,
			WalletAddress:  sso.Canonical,
			DisplayAddress: sso.Display,
			ChainFamily:    sso.ChainFamily,
			VerifiedVia:    "pf_auth_sso",
		})
	}
	return items, nil
}

func verifiedWalletSetForUser(ctx context.Context, r *repos, pfc *pfclient.Client, userID int) (map[string]WalletIdentity, error) {
	q, err := r.identities.Query(ctx)
	if err != nil {
		return nil, err
	}
	var bound []WalletIdentity
	if err := q.Where("user_id = ? AND verified_via IN ?", userID, verifiedIdentitySources).Find(&bound).Error; err != nil {
		return nil, err
	}
	walletMap := make(map[string]WalletIdentity, len(bound)+2)
	for _, id := range bound {
		k := normalizeOwnerString(id.WalletAddress)
		if k != "" {
			walletMap[k] = id
		}
	}
	tid, _ := pform.TenantIDFromContext(ctx)
	for _, sso := range fetchSSOUserWallets(ctx, pfc, userID) {
		k := normalizeOwnerString(sso.Canonical)
		if k != "" {
			if _, exists := walletMap[k]; !exists {
				walletMap[k] = WalletIdentity{
					TenantID:       tid,
					UserID:         userID,
					WalletAddress:  sso.Canonical,
					DisplayAddress: sso.Display,
					ChainFamily:    sso.ChainFamily,
					VerifiedVia:    "pf_auth_sso",
				}
			}
		}
	}
	return walletMap, nil
}

// ResolvedHandle represents a parsed and resolved recipient mailbox target.
type ResolvedHandle struct {
	RawHandle        string `json:"rawHandle"`
	CanonicalHandle  string `json:"canonicalHandle"`
	RecipientKind    string `json:"recipientKind"` // "wallet" | "nft"
	ChainFamily      string `json:"chainFamily,omitempty"`
	ResolvedWallet   string `json:"resolvedWallet,omitempty"`
	ResolvedFromName string `json:"resolvedFromName,omitempty"`
	CollectionSlug   string `json:"collectionSlug,omitempty"`
	NFTChain         string `json:"nftChain,omitempty"`
	NFTContract      string `json:"nftContract,omitempty"`
	NFTTokenID       string `json:"nftTokenId,omitempty"`
	NFTTokenStandard string `json:"nftTokenStandard,omitempty"`
}

func normalizeOwnerString(addr string) string {
	s := strings.TrimSpace(addr)
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		return strings.ToLower(s)
	}
	return s
}

func normalizeContractForChain(chain, contract string) string {
	c := strings.TrimSpace(contract)
	ch := strings.ToLower(strings.TrimSpace(chain))
	if ch == "solana" {
		return c
	}
	if strings.HasPrefix(c, "0x") || strings.HasPrefix(c, "0X") {
		return strings.ToLower(c)
	}
	return strings.ToLower(c)
}

func inferChainFromDomain(domain string) string {
	lower := strings.ToLower(strings.TrimSpace(domain))
	if strings.HasSuffix(lower, ".sol") {
		return "solana"
	}
	if strings.HasSuffix(lower, ".base.eth") {
		return "base"
	}
	return "ethereum"
}

// ResolveRecipientHandle parses flexible Web3 recipient handles:
//   - Direct wallet: "0x71C...", "0x71c...@nftmail.local", or Solana Base58
//   - Web3 domain: "vitalik.eth", "vitalik.eth@nftmail.local", "alice.sol" (via pfclient.ChainResolveName + local fallback)
//   - NFT collection handle: "bayc-8888@nftmail.local", "bayc#8888", "bayc-8888@nftmail.eth"
//   - Explicit NFT asset: "ethereum:0xBC4CA0...:8888" or "solana:<MintAddr>:0"
func ResolveRecipientHandle(ctx context.Context, r *repos, pfc *pfclient.Client, rawInput string, resolveLiveNFTOwner bool) (*ResolvedHandle, error) {
	decoded, err := url.PathUnescape(strings.TrimSpace(rawInput))
	if err != nil {
		decoded = strings.TrimSpace(rawInput)
	}
	if decoded == "" {
		return nil, errors.New("empty recipient handle")
	}

	localPart := decoded
	if atIdx := strings.IndexByte(decoded, '@'); atIdx > 0 {
		localPart = strings.TrimSpace(decoded[:atIdx])
	}
	if localPart == "" {
		return nil, errors.New("invalid recipient handle")
	}

	// 1. Explicit Chain:Contract[:TokenID] NFT format (e.g. "ethereum:0xBC4CA0...:8888")
	if strings.Contains(localPart, ":") {
		parts := strings.Split(localPart, ":")
		if len(parts) < 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
			return nil, errors.New("invalid chain:contract:tokenId handle format")
		}
		chain := strings.ToLower(strings.TrimSpace(parts[0]))
		contract := normalizeContractForChain(chain, parts[1])
		tokenID := "0"
		if len(parts) >= 3 && strings.TrimSpace(parts[2]) != "" {
			tokenID = strings.TrimSpace(parts[2])
		}
		standard := "erc721"
		if chain == "solana" {
			standard = "spl"
		}
		canonical := fmt.Sprintf("%s:%s:%s", chain, contract, tokenID)
		slug := ""

		if col, cErr := r.collections.FirstWhere(ctx, "chain = ? AND contract_address = ?", chain, contract); cErr == nil && col != nil {
			slug = col.Slug
			if col.TokenStandard != "" {
				standard = col.TokenStandard
			}
			canonical = fmt.Sprintf("%s#%s", col.Slug, tokenID)
		}

		out := &ResolvedHandle{
			RawHandle:        rawInput,
			CanonicalHandle:  canonical,
			RecipientKind:    "nft",
			CollectionSlug:   slug,
			NFTChain:         chain,
			NFTContract:      contract,
			NFTTokenID:       tokenID,
			NFTTokenStandard: standard,
		}
		if resolveLiveNFTOwner && pfc != nil {
			if ownerRes, oErr := pfc.ChainOwnerOf(ctx, pfclient.ChainOwnerRequest{
				Chain:         chain,
				Contract:      contract,
				TokenID:       tokenID,
				TokenStandard: standard,
			}); oErr == nil && ownerRes != nil && strings.TrimSpace(ownerRes.Owner) != "" {
				out.ResolvedWallet = normalizeOwnerString(ownerRes.Owner)
			}
		}
		return out, nil
	}

	// 2. Direct EVM 0x wallet address
	if evmAddrRE.MatchString(localPart) {
		lower := strings.ToLower(localPart)
		return &ResolvedHandle{
			RawHandle:       rawInput,
			CanonicalHandle: lower,
			RecipientKind:   "wallet",
			ChainFamily:     "evm",
			ResolvedWallet:  lower,
		}, nil
	}

	// 3. Direct Solana 32-byte Base58 wallet address
	if !strings.ContainsAny(localPart, ".#:-") {
		if pub, bErr := decodeBase58(localPart); bErr == nil && len(pub) == 32 {
			return &ResolvedHandle{
				RawHandle:       rawInput,
				CanonicalHandle: localPart,
				RecipientKind:   "wallet",
				ChainFamily:     "solana",
				ResolvedWallet:  localPart,
			}, nil
		}
	}

	// 4. ENS / SNS Web3 Domain Name (e.g. "vitalik.eth", "alice.sol")
	if strings.Contains(localPart, ".") {
		nameLower := strings.ToLower(localPart)
		resolvedAddr := ""
		if pfc != nil {
			if res, rErr := pfc.ChainResolveName(ctx, pfclient.ChainResolveRequest{
				Name:  nameLower,
				Chain: inferChainFromDomain(nameLower),
			}); rErr == nil && res != nil && res.Resolved && strings.TrimSpace(res.Address) != "" {
				resolvedAddr = strings.TrimSpace(res.Address)
			}
		}
		if resolvedAddr == "" {
			if ident, iErr := r.identities.FirstWhere(ctx, "LOWER(ens_name) = ? AND verified_via IN ?", nameLower, verifiedIdentitySources); iErr == nil && ident != nil {
				resolvedAddr = ident.WalletAddress
			}
		}
		if resolvedAddr == "" {
			return nil, fmt.Errorf("unable to resolve Web3 domain name %q", localPart)
		}
		normWallet, _, cf, wErr := normalizeWalletAddress(resolvedAddr, "")
		if wErr != nil {
			normWallet = normalizeOwnerString(resolvedAddr)
			cf = "evm"
		}
		return &ResolvedHandle{
			RawHandle:        rawInput,
			CanonicalHandle:  normWallet,
			RecipientKind:    "wallet",
			ChainFamily:      cf,
			ResolvedWallet:   normWallet,
			ResolvedFromName: nameLower,
		}, nil
	}

	// 5. NFT Collection Slug Handle: "bayc#8888" or "bayc-8888"
	slug, tokenID, ok := splitCollectionHandle(localPart)
	if !ok {
		return nil, fmt.Errorf("unrecognized Web3 wallet, ENS domain, or NFT handle %q", rawInput)
	}
	col, err := r.collections.FirstWhere(ctx, "slug = ?", slug)
	if err != nil {
		if pform.IsNotFound(err) {
			return nil, fmt.Errorf("unknown NFT collection slug %q", slug)
		}
		return nil, err
	}

	out := &ResolvedHandle{
		RawHandle:        rawInput,
		CanonicalHandle:  fmt.Sprintf("%s#%s", col.Slug, tokenID),
		RecipientKind:    "nft",
		CollectionSlug:   col.Slug,
		NFTChain:         col.Chain,
		NFTContract:      col.ContractAddress,
		NFTTokenID:       tokenID,
		NFTTokenStandard: col.TokenStandard,
	}
	if resolveLiveNFTOwner && pfc != nil {
		if ownerRes, oErr := pfc.ChainOwnerOf(ctx, pfclient.ChainOwnerRequest{
			Chain:         col.Chain,
			Contract:      col.ContractAddress,
			TokenID:       tokenID,
			TokenStandard: col.TokenStandard,
		}); oErr == nil && ownerRes != nil && strings.TrimSpace(ownerRes.Owner) != "" {
			out.ResolvedWallet = normalizeOwnerString(ownerRes.Owner)
		}
	}
	return out, nil
}

func splitCollectionHandle(localPart string) (slug string, tokenID string, ok bool) {
	if idx := strings.IndexByte(localPart, '#'); idx > 0 {
		s := strings.ToLower(strings.TrimSpace(localPart[:idx]))
		t := strings.TrimSpace(localPart[idx+1:])
		if s != "" && t != "" && slugRE.MatchString(s) {
			return s, t, true
		}
	}
	if idx := strings.LastIndexByte(localPart, '-'); idx > 0 {
		s := strings.ToLower(strings.TrimSpace(localPart[:idx]))
		t := strings.TrimSpace(localPart[idx+1:])
		if s != "" && t != "" && slugRE.MatchString(s) {
			return s, t, true
		}
	}
	return "", "", false
}

// VerifyLiveNFTOwnership queries svc-chain ownerOf in real time and verifies that one of callerUserID's
// bound nftmail_identities in the current tenant owns (chain, contract, tokenID) right now.
func VerifyLiveNFTOwnership(ctx context.Context, r *repos, pfc *pfclient.Client, callerUserID int, chain, contract, tokenID, tokenStandard string) (liveOwner string, isOwner bool, err error) {
	if pfc == nil {
		return "", false, errors.New("svc-chain client unavailable")
	}
	res, err := pfc.ChainOwnerOf(ctx, pfclient.ChainOwnerRequest{
		Chain:         chain,
		Contract:      contract,
		TokenID:       tokenID,
		TokenStandard: tokenStandard,
	})
	if err != nil {
		return "", false, fmt.Errorf("query live NFT ownerOf failed: %w", err)
	}
	liveOwner = normalizeOwnerString(res.Owner)
	if liveOwner == "" {
		return "", false, errors.New("NFT has no live on-chain owner")
	}

	walletMap, err := verifiedWalletSetForUser(ctx, r, pfc, callerUserID)
	if err != nil {
		return liveOwner, false, err
	}
	if _, ok := walletMap[liveOwner]; ok {
		return liveOwner, true, nil
	}
	return liveOwner, false, nil
}

// ResolveRecipientTenantID determines which tenant hosts a target Web3 mailbox handle when a sender
// from another PlatFarm tenant dispatches mail (allowing per-tenant svc-billing wallets to exchange Web3 mail).
func ResolveRecipientTenantID(ctx context.Context, db *gorm.DB, defaultTenantID int, rawInput string) int {
	if db == nil {
		return defaultTenantID
	}
	decoded, err := url.PathUnescape(strings.TrimSpace(rawInput))
	if err != nil {
		decoded = strings.TrimSpace(rawInput)
	}
	localPart := decoded
	if atIdx := strings.IndexByte(decoded, '@'); atIdx > 0 {
		localPart = strings.TrimSpace(decoded[:atIdx])
	}
	if localPart == "" {
		return defaultTenantID
	}

	normAddr := normalizeOwnerString(localPart)
	if evmAddrRE.MatchString(localPart) || (!strings.ContainsAny(localPart, ".#:-") && len(localPart) >= 32) {
		var pol MailPolicy
		if db.WithContext(ctx).Where("tenant_id = ? AND target_handle = ?", defaultTenantID, normAddr).First(&pol).Error == nil {
			return defaultTenantID
		}
		var ident WalletIdentity
		if db.WithContext(ctx).Where("tenant_id = ? AND wallet_address = ?", defaultTenantID, normAddr).First(&ident).Error == nil {
			return defaultTenantID
		}
		if db.WithContext(ctx).Where("target_handle = ?", normAddr).Order("id ASC").First(&pol).Error == nil && pol.TenantID > 0 {
			return pol.TenantID
		}
		if db.WithContext(ctx).Where("wallet_address = ?", normAddr).Order("id ASC").First(&ident).Error == nil && ident.TenantID > 0 {
			return ident.TenantID
		}
		return defaultTenantID
	}

	if strings.Contains(localPart, ".") {
		lowerName := strings.ToLower(localPart)
		var ident WalletIdentity
		if db.WithContext(ctx).Where("tenant_id = ? AND LOWER(ens_name) = ?", defaultTenantID, lowerName).First(&ident).Error == nil {
			return defaultTenantID
		}
		if db.WithContext(ctx).Where("LOWER(ens_name) = ?", lowerName).Order("id ASC").First(&ident).Error == nil && ident.TenantID > 0 {
			return ident.TenantID
		}
		return defaultTenantID
	}

	if slug, _, ok := splitCollectionHandle(localPart); ok {
		var col NFTCollection
		if db.WithContext(ctx).Where("tenant_id = ? AND slug = ?", defaultTenantID, slug).First(&col).Error == nil {
			return defaultTenantID
		}
		if db.WithContext(ctx).Where("slug = ?", slug).Order("id ASC").First(&col).Error == nil && col.TenantID > 0 {
			return col.TenantID
		}
	}

	return defaultTenantID
}
