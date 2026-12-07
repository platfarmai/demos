package main

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"

	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
)

// DeliveryDecision captures the outcome of evaluating a recipient's Token-Gated & Postage policy.
type DeliveryDecision struct {
	Folder         string
	PostageCredits int64
	PostageStatus  string
	PostageHoldID  string
	GatePassed     bool
	PolicyApplied  *MailPolicy
}

func isBillingHoldsFallback(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, pfclient.ErrCapabilityUnavailable) {
		return true
	}
	var apiErr *pfclient.APIError
	if errors.As(err, &apiErr) {
		if apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusBadRequest || apiErr.StatusCode == http.StatusNotImplemented {
			return true
		}
		lower := strings.ToLower(apiErr.Message + " " + apiErr.RawBody)
		if strings.Contains(lower, "holds_disabled") {
			return true
		}
	}
	return false
}

// PolicyBlockError maps anti-spam / postage failures cleanly to HTTP status codes (402 or 403).
type PolicyBlockError struct {
	HTTPStatus      int
	Code            string
	Message         string
	RequiredCredits int64
}

func (e *PolicyBlockError) Error() string {
	return e.Message
}

// FindApplicablePolicy locates a MailPolicy for resolvedTarget (checking canonical NFT/wallet handle first,
// then live owner wallet fallback for NFTs).
func FindApplicablePolicy(ctx context.Context, r *repos, target *ResolvedHandle) (*MailPolicy, error) {
	if target == nil {
		return nil, nil
	}
	if pol, err := r.policies.FirstWhere(ctx, "target_handle = ?", target.CanonicalHandle); err == nil && pol != nil {
		return pol, nil
	} else if err != nil && !pform.IsNotFound(err) {
		return nil, err
	}

	if target.RecipientKind == "nft" {
		alt := fmt.Sprintf("%s:%s:%s", target.NFTChain, target.NFTContract, target.NFTTokenID)
		if alt != target.CanonicalHandle {
			if pol, err := r.policies.FirstWhere(ctx, "target_handle = ?", alt); err == nil && pol != nil {
				return pol, nil
			}
		}
		if target.ResolvedWallet != "" {
			if pol, err := r.policies.FirstWhere(ctx, "target_handle = ?", target.ResolvedWallet); err == nil && pol != nil {
				return pol, nil
			}
		}
	}
	return nil, nil
}

// EvaluateDeliveryPolicy enforces Token-Gated balance checks (via svc-chain) and Stranger Micro-Postage
// credit escrow (via svc-billing) before accepting an inbound message.
func EvaluateDeliveryPolicy(
	ctx context.Context,
	r *repos,
	pfc *pfclient.Client,
	senderTenantID int,
	senderWallet string,
	messageUID string,
	target *ResolvedHandle,
) (*DeliveryDecision, error) {
	decision := &DeliveryDecision{
		Folder:         "inbox",
		PostageCredits: 0,
		PostageStatus:  "none",
		GatePassed:     false,
	}

	// Self-mail (sender wallet == recipient wallet) never charges stranger postage.
	if target != nil && target.ResolvedWallet != "" && normalizeOwnerString(senderWallet) == normalizeOwnerString(target.ResolvedWallet) {
		return decision, nil
	}

	pol, err := FindApplicablePolicy(ctx, r, target)
	if err != nil {
		return nil, err
	}
	if pol == nil {
		return decision, nil
	}
	decision.PolicyApplied = pol

	gateContract := strings.TrimSpace(pol.GateContract)
	if gateContract != "" {
		gateChain := strings.ToLower(strings.TrimSpace(pol.GateChain))
		if gateChain == "" {
			if target != nil && target.NFTChain != "" {
				gateChain = target.NFTChain
			} else {
				gateChain = "ethereum"
			}
		}
		minBalStr := strings.TrimSpace(pol.GateMinBalance)
		if minBalStr == "" {
			minBalStr = "1"
		}
		minBal, ok := new(big.Int).SetString(minBalStr, 10)
		if !ok || minBal.Sign() <= 0 {
			minBal = big.NewInt(1)
		}

		if pfc != nil {
			balRes, bErr := pfc.ChainBalanceOf(ctx, pfclient.ChainBalanceRequest{
				Chain:         gateChain,
				Address:       senderWallet,
				Contract:      gateContract,
				TokenStandard: pol.GateTokenStandard,
			})
			if bErr == nil && balRes != nil {
				if actualBal, parsed := new(big.Int).SetString(strings.TrimSpace(balRes.Balance), 10); parsed && actualBal.Cmp(minBal) >= 0 {
					decision.Folder = "inbox"
					decision.PostageCredits = 0
					decision.PostageStatus = "none"
					decision.GatePassed = true
					return decision, nil
				}
			}
		}

		// Sender did not satisfy Token-Gate: fall back to stranger postage stake if > 0; otherwise deny.
		if pol.StrangerPostageCredits <= 0 {
			return nil, &PolicyBlockError{
				HTTPStatus: http.StatusForbidden,
				Code:       "token_gate_denied",
				Message:    fmt.Sprintf("sender wallet %s does not meet token-gate balance >= %s on %s:%s", senderWallet, minBal.String(), gateChain, gateContract),
			}
		}
	}

	if pol.StrangerPostageCredits > 0 {
		if pfc == nil {
			return nil, errors.New("svc-billing client unavailable for postage escrow")
		}
		recipientTenantID, _ := pform.TenantIDFromContext(ctx)
		targetTenant := 0
		if recipientTenantID > 0 && recipientTenantID != senderTenantID {
			targetTenant = recipientTenantID
		}
		holdRes, hErr := pfc.BillingCreateHold(ctx, pfclient.BillingCreateHoldRequest{
			TenantID:       senderTenantID,
			Amount:         pol.StrangerPostageCredits,
			IdempotencyKey: "nftmail-postage-" + messageUID,
			OnExpire:       "release",
			TargetTenantID: targetTenant,
			Reason:         fmt.Sprintf("NFTMail postage stake to %s (%s)", target.CanonicalHandle, messageUID),
		})
		if hErr == nil && holdRes != nil {
			holdID := strings.TrimSpace(holdRes.Hold.HoldNo)
			if holdID == "" && holdRes.Hold.ID > 0 {
				holdID = strconv.FormatInt(holdRes.Hold.ID, 10)
			}
			decision.Folder = "staked"
			decision.PostageCredits = pol.StrangerPostageCredits
			decision.PostageStatus = "escrowed"
			decision.PostageHoldID = holdID
			return decision, nil
		}
		if pfclient.IsInsufficientCredits(hErr) {
			return nil, &PolicyBlockError{
				HTTPStatus:      http.StatusPaymentRequired,
				Code:            "postage_required",
				Message:         fmt.Sprintf("insufficient credits to stake %d postage for %s", pol.StrangerPostageCredits, target.CanonicalHandle),
				RequiredCredits: pol.StrangerPostageCredits,
			}
		}
		if !isBillingHoldsFallback(hErr) {
			return nil, &PolicyBlockError{
				HTTPStatus:      http.StatusBadGateway,
				Code:            "billing_unavailable",
				Message:         fmt.Sprintf("failed to create postage hold via svc-billing: %v", hErr),
				RequiredCredits: pol.StrangerPostageCredits,
			}
		}

		// Clean fallback to BillingCharge when svc-billing holds are disabled (404/400)
		_, cErr := pfc.BillingCharge(ctx, pfclient.LedgerMutationRequest{
			TenantID:       senderTenantID,
			Amount:         pol.StrangerPostageCredits,
			Subject:        fmt.Sprintf("NFTMail postage stake to %s (%s)", target.CanonicalHandle, messageUID),
			IdempotencyKey: "nftmail-postage-" + messageUID,
		})
		if cErr != nil {
			if pfclient.IsInsufficientCredits(cErr) {
				return nil, &PolicyBlockError{
					HTTPStatus:      http.StatusPaymentRequired,
					Code:            "postage_required",
					Message:         fmt.Sprintf("insufficient credits to stake %d postage for %s", pol.StrangerPostageCredits, target.CanonicalHandle),
					RequiredCredits: pol.StrangerPostageCredits,
				}
			}
			return nil, &PolicyBlockError{
				HTTPStatus:      http.StatusBadGateway,
				Code:            "billing_unavailable",
				Message:         fmt.Sprintf("failed to escrow postage via svc-billing: %v", cErr),
				RequiredCredits: pol.StrangerPostageCredits,
			}
		}
		decision.Folder = "staked"
		decision.PostageCredits = pol.StrangerPostageCredits
		decision.PostageStatus = "escrowed"
	}

	return decision, nil
}

// VerifyMessageRecipientAccess checks whether callerUserID is the live recipient owner of msg
// (either bound wallet owner for wallet mail, or live on-chain NFT owner via ChainOwnerOf for NFT mail).
func VerifyMessageRecipientAccess(ctx context.Context, r *repos, pfc *pfclient.Client, callerUserID int, msg *MailMessage) (liveOwner string, allowed bool, reason string) {
	if msg == nil {
		return "", false, "message not found"
	}
	if msg.RecipientKind == "nft" {
		owner, isOwner, err := VerifyLiveNFTOwnership(ctx, r, pfc, callerUserID, msg.NFTChain, msg.NFTContract, msg.NFTTokenID, msg.NFTTokenStandard)
		if err != nil {
			return owner, false, "not current NFT owner: " + err.Error()
		}
		if !isOwner {
			return owner, false, "not current NFT owner"
		}
		// Enforce strict_post_transfer for personal-locked messages when ownership has changed.
		if msg.PersonalLocked && msg.RecipientWalletSnapshot != "" && normalizeOwnerString(msg.RecipientWalletSnapshot) != owner {
			strict := true
			if pol, pErr := r.policies.FirstWhere(ctx, "target_handle = ?", msg.RecipientHandle); pErr == nil && pol != nil {
				strict = pol.StrictPostTransfer
			}
			if strict {
				return owner, false, "message was personal-locked to previous NFT holder before transfer"
			}
		}
		return owner, true, ""
	}

	// Wallet mailbox check (requires verified signature or pf_auth_sso identity)
	walletMap, err := verifiedWalletSetForUser(ctx, r, pfc, callerUserID)
	if err != nil {
		return "", false, err.Error()
	}
	normRecipient := normalizeOwnerString(msg.RecipientHandle)
	if _, ok := walletMap[normRecipient]; ok {
		return normRecipient, true, ""
	}
	return "", false, "wallet address is not bound to current user"
}

// AcceptAndRefundMessage moves a message to inbox and releases/refunds any escrowed postage back to the sender's tenant.
func AcceptAndRefundMessage(ctx context.Context, r *repos, pfc *pfclient.Client, msg *MailMessage) error {
	newStatus := msg.PostageStatus
	if msg.PostageStatus == "escrowed" && msg.PostageCredits > 0 {
		if pfc == nil {
			return errors.New("svc-billing client unavailable for postage refund")
		}
		if holdID := strings.TrimSpace(msg.PostageHoldID); holdID != "" {
			_, err := pfc.BillingReleaseHold(ctx, holdID, pfclient.BillingReleaseHoldRequest{
				Reason: fmt.Sprintf("NFTMail accepted postage release (%s)", msg.MessageUID),
			})
			if err != nil {
				return fmt.Errorf("release escrowed postage hold via svc-billing: %w", err)
			}
		} else {
			refundTenant := msg.SenderTenantID
			if refundTenant <= 0 {
				refundTenant = msg.TenantID
			}
			_, err := pfc.BillingTopup(ctx, pfclient.LedgerMutationRequest{
				TenantID:       refundTenant,
				Amount:         msg.PostageCredits,
				Subject:        fmt.Sprintf("NFTMail accepted postage refund (%s)", msg.MessageUID),
				IdempotencyKey: "nftmail-refund-" + msg.MessageUID,
			})
			if err != nil {
				return fmt.Errorf("refund escrowed postage via svc-billing: %w", err)
			}
		}
		newStatus = "refunded"
	}
	if err := r.messages.Updates(ctx, msg.ID, map[string]any{
		"folder":         "inbox",
		"postage_status": newStatus,
	}); err != nil {
		return err
	}
	msg.Folder = "inbox"
	msg.PostageStatus = newStatus
	return nil
}

// SlashSpamMessage marks a message as spam and captures/forfeits any escrowed stranger postage.
func SlashSpamMessage(ctx context.Context, r *repos, pfc *pfclient.Client, msg *MailMessage) error {
	newStatus := msg.PostageStatus
	if msg.PostageStatus == "escrowed" && msg.PostageCredits > 0 {
		if holdID := strings.TrimSpace(msg.PostageHoldID); holdID != "" {
			if pfc == nil {
				return errors.New("svc-billing client unavailable for postage capture")
			}
			captureTarget := 0
			if msg.TenantID > 0 && msg.TenantID != msg.SenderTenantID {
				captureTarget = msg.TenantID
			}
			_, err := pfc.BillingCaptureHold(ctx, holdID, pfclient.BillingCaptureHoldRequest{
				TargetTenantID: captureTarget,
				Reason:         fmt.Sprintf("NFTMail spam postage slashed (%s)", msg.MessageUID),
			})
			if err != nil {
				return fmt.Errorf("capture slashed postage hold via svc-billing: %w", err)
			}
		}
		newStatus = "slashed"
	}
	if err := r.messages.Updates(ctx, msg.ID, map[string]any{
		"folder":         "spam",
		"postage_status": newStatus,
	}); err != nil {
		return err
	}
	msg.Folder = "spam"
	msg.PostageStatus = newStatus
	return nil
}
