package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
)

// ── svc-relay Outbound Dispatch ─────────────────────────────────────

type RelaySendRequest struct {
	MsgType    string        `json:"msgType"`
	Text       string        `json:"text"`
	Media      pform.RawJSON `json:"media,omitempty"`
	SenderID   string        `json:"senderId,omitempty"`
	SenderName string        `json:"senderName,omitempty"`
}

type RelaySendResult struct {
	OK            bool   `json:"ok"`
	ExternalMsgID string `json:"externalMsgId"`
	MessageID     any    `json:"messageId,omitempty"`
}

func resolveServiceEndpoint(baseOverride, defaultPath string) string {
	base := strings.TrimRight(strings.TrimSpace(baseOverride), "/")
	if base == "" {
		return defaultPath
	}
	return base + defaultPath
}

func dispatchToRelay(
	ctx context.Context,
	pfc *pfclient.Client,
	cfg DeskRuntimeConfig,
	convNo string,
	req RelaySendRequest,
) (*RelaySendResult, error) {
	if pfc == nil {
		return nil, errors.New("pfclient not configured")
	}
	callCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	endpoint := resolveServiceEndpoint(cfg.RelayURL, "/api/relay/conversations/"+url.PathEscape(convNo)+"/send")
	var out RelaySendResult
	if err := pfc.DoJSON(callCtx, http.MethodPost, endpoint, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ── svc-realtime Push ───────────────────────────────────────────────

func pushRealtimeBestEffort(ctx context.Context, pfc *pfclient.Client, cfg DeskRuntimeConfig, req pfclient.RealtimePushRequest) {
	if pfc == nil {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if cfg.RealtimeURL != "" {
		_ = pfc.DoJSON(callCtx, http.MethodPost, resolveServiceEndpoint(cfg.RealtimeURL, "/api/realtime/publish"), req, nil)
		return
	}
	_ = pfc.RealtimePush(callCtx, req)
}

// ── svc-audit Trail ─────────────────────────────────────────────────

func recordAuditBestEffort(ctx context.Context, pfc *pfclient.Client, claims *pfauth.Claims, action, target, detail string) {
	if pfc == nil {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_ = pfc.AuditRecord(callCtx, pfclient.AuditEvent{
		TenantID: effectiveTenantID(claims),
		Service:  "svc-desk",
		Actor:    actorName(claims),
		Action:   action,
		Target:   target,
		Detail:   detail,
	})
}

// ── AI Copilot Draft (svc-rag + svc-ai + Deterministic Fallback) ────

type AICitation struct {
	DocTitle  string  `json:"docTitle"`
	Snippet   string  `json:"snippet"`
	Score     float64 `json:"score"`
	SourceURL string  `json:"sourceUrl,omitempty"`
}

type AIDraftResult struct {
	Draft     string       `json:"draft"`
	Citations []AICitation `json:"citations"`
	Model     string       `json:"model"`
	Fallback  bool         `json:"fallback"`
}

func generateAICopilotDraft(
	ctx context.Context,
	pfc *pfclient.Client,
	cfg DeskRuntimeConfig,
	conv *DeskConversation,
	msgs []DeskMessage,
	ticket *DeskTicket,
	promptOverride string,
	collectionOverride int64,
) AIDraftResult {
	query := strings.TrimSpace(promptOverride)
	if query == "" {
		for i := len(msgs) - 1; i >= 0; i-- {
			if !msgs[i].IsInternalNote && msgs[i].SenderType == "customer" && strings.TrimSpace(msgs[i].TextContent) != "" {
				query = strings.TrimSpace(msgs[i].TextContent)
				break
			}
		}
	}
	if query == "" && len(msgs) > 0 {
		query = strings.TrimSpace(msgs[len(msgs)-1].TextContent)
	}
	if query == "" {
		query = "Customer inquiry on conversation " + conv.ConvNo
	}

	citations := make([]AICitation, 0)
	var contextPrompt string

	kbID := collectionOverride
	if kbID <= 0 {
		kbID = cfg.RagKBID
	}

	// 1. Optional svc-rag hybrid retrieval
	if pfc != nil && kbID > 0 {
		ragCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		var ragResp struct {
			Hits []struct {
				DocTitle  string  `json:"docTitle"`
				Content   string  `json:"content"`
				Snippet   string  `json:"snippet"`
				Score     float64 `json:"score"`
				SourceURL string  `json:"sourceUrl"`
				URL       string  `json:"url"`
			} `json:"hits"`
			ContextPrompt string `json:"contextPrompt"`
		}
		ragEndpoint := resolveServiceEndpoint(cfg.RagURL, "/api/rag/query")
		if err := pfc.DoJSON(ragCtx, http.MethodPost, ragEndpoint, map[string]any{
			"collectionId": kbID,
			"query":        query,
			"topK":         4,
		}, &ragResp); err == nil {
			contextPrompt = strings.TrimSpace(ragResp.ContextPrompt)
			for _, h := range ragResp.Hits {
				snip := strings.TrimSpace(h.Snippet)
				if snip == "" {
					snip = truncatePreview(h.Content, 220)
				}
				citations = append(citations, AICitation{
					DocTitle:  firstNonEmpty(h.DocTitle, "Knowledge Base"),
					Snippet:   snip,
					Score:     h.Score,
					SourceURL: firstNonEmpty(h.SourceURL, h.URL),
				})
			}
		}
		cancel()
	}

	// 2. Call svc-ai OpenAI-compatible chat completions
	model := firstNonEmpty(cfg.AIModel, defaultAIModel)
	if pfc != nil {
		var transcript strings.Builder
		start := 0
		if len(msgs) > 10 {
			start = len(msgs) - 10
		}
		for _, m := range msgs[start:] {
			if m.IsInternalNote {
				continue
			}
			roleLabel := m.SenderType
			if m.SenderName != "" {
				roleLabel = m.SenderType + "(" + m.SenderName + ")"
			}
			transcript.WriteString(fmt.Sprintf("- %s: %s\n", roleLabel, strings.TrimSpace(m.TextContent)))
		}
		if ticket != nil {
			transcript.WriteString(fmt.Sprintf("\nLinked Ticket %s: status=%s, progress=%d/%d units, totalCents=%d %s\n",
				ticket.TicketNo, ticket.Status, ticket.DeliveredUnits, ticket.TotalUnits, ticket.TotalCents, ticket.Currency))
		}
		if contextPrompt != "" {
			transcript.WriteString("\nKnowledge Base Context:\n" + contextPrompt + "\n")
		} else if len(citations) > 0 {
			transcript.WriteString("\nKnowledge Base Citations:\n")
			for _, c := range citations {
				if c.SourceURL != "" {
					transcript.WriteString(fmt.Sprintf("[%s (%s)] %s\n", c.DocTitle, c.SourceURL, c.Snippet))
				} else {
					transcript.WriteString(fmt.Sprintf("[%s] %s\n", c.DocTitle, c.Snippet))
				}
			}
		}

		aiCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		var aiResp struct {
			Model   string `json:"model"`
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
			Draft string `json:"draft"`
		}
		aiEndpoint := resolveServiceEndpoint(cfg.AIURL, "/api/ai/v1/chat/completions")
		err := pfc.DoJSON(aiCtx, http.MethodPost, aiEndpoint, map[string]any{
			"model": model,
			"messages": []map[string]string{
				{
					"role":    "system",
					"content": "You are a concise, polite omnichannel customer support copilot. Draft a clear, actionable reply for the agent to review and send. Ground facts strictly in the conversation, ticket status, and knowledge base citations.",
				},
				{
					"role":    "user",
					"content": fmt.Sprintf("Customer latest question: %s\n\nConversation & context:\n%s", query, transcript.String()),
				},
			},
		}, &aiResp)
		cancel()

		if err == nil {
			draftText := ""
			if len(aiResp.Choices) > 0 {
				draftText = strings.TrimSpace(aiResp.Choices[0].Message.Content)
			}
			if draftText == "" {
				draftText = strings.TrimSpace(aiResp.Draft)
			}
			if draftText != "" {
				usedModel := firstNonEmpty(aiResp.Model, model)
				return AIDraftResult{
					Draft:     draftText,
					Citations: citations,
					Model:     usedModel,
					Fallback:  false,
				}
			}
		}
	}

	// 3. Deterministic fallback when svc-ai is unconfigured or unavailable
	peer := firstNonEmpty(conv.PeerName, "Customer")
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Hello %s, thank you for reaching out regarding \"%s\".", peer, truncatePreview(query, 120)))
	if ticket != nil {
		sb.WriteString(fmt.Sprintf(" Your ticket %s is currently %s (%d/%d units completed).",
			ticket.TicketNo, ticket.Status, ticket.DeliveredUnits, ticket.TotalUnits))
	}
	if len(citations) > 0 {
		if citations[0].SourceURL != "" {
			sb.WriteString(fmt.Sprintf(" Based on our policy (%s - %s): %s", citations[0].DocTitle, citations[0].SourceURL, citations[0].Snippet))
		} else {
			sb.WriteString(fmt.Sprintf(" Based on our policy (%s): %s", citations[0].DocTitle, citations[0].Snippet))
		}
	} else {
		sb.WriteString(" Our support team has received your request and will follow up with the next update shortly.")
	}

	return AIDraftResult{
		Draft:     sb.String(),
		Citations: citations,
		Model:     "fallback-deterministic",
		Fallback:  true,
	}
}

// ── Proportional Refund Calculation & svc-pay Integration ───────────

func computeProportionalRefund(totalCents, refundedCents, totalUnits, deliveredUnits int64, explicitCents *int64) (refundCents int64, proportional bool, err error) {
	if totalCents <= 0 {
		return 0, false, errors.New("ticket has no refundable totalCents")
	}
	remaining := totalCents - refundedCents
	if remaining <= 0 {
		return 0, false, errors.New("ticket has already been fully refunded")
	}

	if explicitCents != nil {
		if *explicitCents <= 0 {
			return 0, false, errors.New("refundCents must be positive")
		}
		if *explicitCents > remaining {
			return 0, false, fmt.Errorf("refundCents (%d) exceeds remaining refundable balance (%d)", *explicitCents, remaining)
		}
		return *explicitCents, false, nil
	}

	if totalUnits <= 0 {
		return remaining, true, nil
	}
	undelivered := totalUnits - deliveredUnits
	if undelivered <= 0 {
		return 0, true, errors.New("all units are already delivered; specify explicit refundCents for goodwill refund")
	}
	calc := int64(math.Round(float64(totalCents) * float64(undelivered) / float64(totalUnits)))
	if calc > remaining {
		calc = remaining
	}
	if calc <= 0 {
		return 0, true, errors.New("computed proportional refund amount is 0")
	}
	return calc, true, nil
}

type PayRefundRequest = pfclient.PayRefundRequest
type PayRefundResult = pfclient.PayRefundResult

func callPayRefund(ctx context.Context, pfc *pfclient.Client, cfg DeskRuntimeConfig, req pfclient.PayRefundRequest) (*pfclient.PayRefundResult, error) {
	if pfc == nil {
		return nil, errors.New("pfclient not configured for svc-pay refund")
	}
	callCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	if strings.TrimSpace(cfg.PayURL) != "" {
		endpoint := resolveServiceEndpoint(cfg.PayURL, "/api/pay/v1/refunds")
		var out pfclient.PayRefundResult
		if err := pfc.DoJSON(callCtx, http.MethodPost, endpoint, req, &out); err != nil {
			return nil, err
		}
		return &out, nil
	}
	return pfc.PayRefundOrder(callCtx, req)
}
