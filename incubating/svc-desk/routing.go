package main

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

var (
	errConversationNotFound = errors.New("conversation not found")
	errAlreadyClaimed       = errors.New("conversation is already claimed by another agent")
	errAgentNotFound        = errors.New("agent not found")
	errTicketNotFound       = errors.New("ticket not found")
	errTicketAlreadyClaimed = errors.New("ticket is already claimed by another agent")
)

func normalizeAgentStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "online", "busy", "away", "offline":
		return strings.ToLower(strings.TrimSpace(s))
	default:
		return "offline"
	}
}

func normalizeRoutingStrategy(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "least_loaded", "round_robin", "manual":
		return strings.ToLower(strings.TrimSpace(s))
	default:
		return "least_loaded"
	}
}

func normalizePriority(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "low", "normal", "high", "urgent":
		return strings.ToLower(strings.TrimSpace(s))
	default:
		return "normal"
	}
}

func normalizeSkillList(skills []string) []string {
	seen := make(map[string]struct{}, len(skills))
	out := make([]string, 0, len(skills))
	for _, raw := range skills {
		s := strings.ToLower(strings.TrimSpace(raw))
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func agentHasAllSkills(agentSkills, required []string) bool {
	if len(required) == 0 {
		return true
	}
	set := make(map[string]struct{}, len(agentSkills))
	for _, s := range agentSkills {
		set[strings.ToLower(strings.TrimSpace(s))] = struct{}{}
	}
	for _, req := range required {
		r := strings.ToLower(strings.TrimSpace(req))
		if r == "" {
			continue
		}
		if _, ok := set[r]; !ok {
			return false
		}
	}
	return true
}

func lookupQueue(ctx context.Context, db *gorm.DB, tenantID int, queueKey string) (*DeskQueue, error) {
	key := strings.ToLower(strings.TrimSpace(queueKey))
	if key == "" {
		key = "default"
	}
	tctx := pform.WithTenantID(ctx, tenantID)
	qRepo := pform.NewTenantRepo[DeskQueue](db)
	q, err := qRepo.FirstWhere(tctx, "queue_key = ?", key)
	if err != nil {
		if pform.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	q.Hydrate()
	return q, nil
}

// selectAndAssignAgent finds the best eligible online agent for the queue and atomically increments active_count.
// Returns (nil, nil) if manual strategy or no skilled agent has remaining capacity (conversation goes to Claim Pool).
func selectAndAssignAgent(ctx context.Context, tx *gorm.DB, tenantID int, queue *DeskQueue, now time.Time) (*DeskAgent, error) {
	strategy := "least_loaded"
	var requiredSkills []string
	if queue != nil {
		if !queue.Enabled {
			return nil, nil
		}
		strategy = normalizeRoutingStrategy(queue.RoutingStrategy)
		requiredSkills = queue.RequiredSkills
	}
	if strategy == "manual" {
		return nil, nil
	}

	tctx := pform.WithTenantID(ctx, tenantID)
	agentRepo := pform.NewTenantRepo[DeskAgent](tx)
	candidates, err := agentRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("status = ? AND active_count < max_concurrent", "online")
	})
	if err != nil {
		return nil, err
	}

	eligible := make([]DeskAgent, 0, len(candidates))
	for i := range candidates {
		candidates[i].Hydrate()
		if candidates[i].MaxConcurrent <= 0 {
			continue
		}
		if agentHasAllSkills(candidates[i].Skills, requiredSkills) {
			eligible = append(eligible, candidates[i])
		}
	}
	if len(eligible) == 0 {
		return nil, nil
	}

	compareLastAssigned := func(a, b *time.Time) int {
		if a == nil && b == nil {
			return 0
		}
		if a == nil {
			return -1
		}
		if b == nil {
			return 1
		}
		if a.Before(*b) {
			return -1
		}
		if a.After(*b) {
			return 1
		}
		return 0
	}

	sort.SliceStable(eligible, func(i, j int) bool {
		a, b := eligible[i], eligible[j]
		if strategy == "round_robin" {
			if cmp := compareLastAssigned(a.LastAssignedAt, b.LastAssignedAt); cmp != 0 {
				return cmp < 0
			}
			if a.ActiveCount != b.ActiveCount {
				return a.ActiveCount < b.ActiveCount
			}
			return a.ID < b.ID
		}
		// least_loaded (default)
		if a.ActiveCount != b.ActiveCount {
			return a.ActiveCount < b.ActiveCount
		}
		if cmp := compareLastAssigned(a.LastAssignedAt, b.LastAssignedAt); cmp != 0 {
			return cmp < 0
		}
		return a.ID < b.ID
	})

	for i := range eligible {
		cand := eligible[i]
		res := tx.WithContext(tctx).Model(&DeskAgent{}).
			Where("id = ? AND tenant_id = ? AND status = ? AND active_count < max_concurrent",
				cand.ID, tenantID, "online").
			Updates(map[string]any{
				"active_count":     gorm.Expr("active_count + 1"),
				"last_assigned_at": now,
				"updated_at":       now,
			})
		if res.Error != nil {
			return nil, res.Error
		}
		if res.RowsAffected > 0 {
			cand.ActiveCount++
			t := now
			cand.LastAssignedAt = &t
			return &cand, nil
		}
	}

	return nil, nil
}

// claimConversationAtomic atomically claims an unassigned conversation for agentID and accounts active_count.
func claimConversationAtomic(ctx context.Context, db *gorm.DB, tenantID int, convNo string, agentID int64, now time.Time) (*DeskConversation, *DeskAgent, error) {
	tctx := pform.WithTenantID(ctx, tenantID)
	var outConv DeskConversation
	var outAgent DeskAgent

	err := pform.Transaction(tctx, db, func(tx *gorm.DB) error {
		convRepo := pform.NewTenantRepo[DeskConversation](tx)
		agentRepo := pform.NewTenantRepo[DeskAgent](tx)

		agent, err := agentRepo.Find(tctx, agentID)
		if err != nil {
			if pform.IsNotFound(err) {
				return errAgentNotFound
			}
			return err
		}

		conv, err := convRepo.FirstWhere(tctx, "conv_no = ?", convNo)
		if err != nil {
			if pform.IsNotFound(err) {
				return errConversationNotFound
			}
			return err
		}

		if conv.AssignedAgentID == agent.ID && conv.Status != "resolved" {
			agent.Hydrate()
			conv.Hydrate()
			outConv = *conv
			outAgent = *agent
			return nil
		}
		if conv.AssignedAgentID > 0 && conv.AssignedAgentID != agent.ID && conv.Status != "resolved" {
			return errAlreadyClaimed
		}

		res := tx.WithContext(tctx).Model(&DeskConversation{}).
			Where("id = ? AND tenant_id = ? AND (assigned_agent_id = 0 OR status = ?)", conv.ID, tenantID, "resolved").
			Updates(map[string]any{
				"assigned_agent_id": agent.ID,
				"status":            "assigned",
				"updated_at":        now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return errAlreadyClaimed
		}

		if err := tx.WithContext(tctx).Model(&DeskAgent{}).
			Where("id = ? AND tenant_id = ?", agent.ID, tenantID).
			Updates(map[string]any{
				"active_count":     gorm.Expr("active_count + 1"),
				"last_assigned_at": now,
				"updated_at":       now,
			}).Error; err != nil {
			return err
		}

		conv.AssignedAgentID = agent.ID
		conv.Status = "assigned"
		conv.UpdatedAt = now
		conv.Hydrate()

		agent.ActiveCount++
		t := now
		agent.LastAssignedAt = &t
		agent.UpdatedAt = now
		agent.Hydrate()

		outConv = *conv
		outAgent = *agent
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return &outConv, &outAgent, nil
}

// transferConversationAtomic moves a conversation to targetAgentID, balancing active_count across both agents.
func transferConversationAtomic(
	ctx context.Context,
	db *gorm.DB,
	tenantID int,
	convNo string,
	targetAgentID int64,
	actorID, actorName, note string,
	now time.Time,
) (*DeskConversation, *DeskAgent, *DeskMessage, error) {
	tctx := pform.WithTenantID(ctx, tenantID)
	var outConv DeskConversation
	var outTarget DeskAgent
	var noteMsg *DeskMessage

	err := pform.Transaction(tctx, db, func(tx *gorm.DB) error {
		convRepo := pform.NewTenantRepo[DeskConversation](tx)
		agentRepo := pform.NewTenantRepo[DeskAgent](tx)
		msgRepo := pform.NewTenantRepo[DeskMessage](tx)

		target, err := agentRepo.Find(tctx, targetAgentID)
		if err != nil {
			if pform.IsNotFound(err) {
				return errAgentNotFound
			}
			return err
		}

		conv, err := convRepo.FirstWhere(tctx, "conv_no = ?", convNo)
		if err != nil {
			if pform.IsNotFound(err) {
				return errConversationNotFound
			}
			return err
		}

		prevAgentID := conv.AssignedAgentID
		wasActive := conv.Status != "resolved"

		if prevAgentID != target.ID || !wasActive {
			if prevAgentID > 0 && wasActive {
				if err := tx.WithContext(tctx).Model(&DeskAgent{}).
					Where("id = ? AND tenant_id = ?", prevAgentID, tenantID).
					Updates(map[string]any{
						"active_count": gorm.Expr("CASE WHEN active_count > 0 THEN active_count - 1 ELSE 0 END"),
						"updated_at":   now,
					}).Error; err != nil {
					return err
				}
			}

			if err := tx.WithContext(tctx).Model(&DeskAgent{}).
				Where("id = ? AND tenant_id = ?", target.ID, tenantID).
				Updates(map[string]any{
					"active_count":     gorm.Expr("active_count + 1"),
					"last_assigned_at": now,
					"updated_at":       now,
				}).Error; err != nil {
				return err
			}

			nextStatus := conv.Status
			if nextStatus == "open" || nextStatus == "resolved" {
				nextStatus = "assigned"
			}
			if err := tx.WithContext(tctx).Model(&DeskConversation{}).
				Where("id = ? AND tenant_id = ?", conv.ID, tenantID).
				Updates(map[string]any{
					"assigned_agent_id": target.ID,
					"status":            nextStatus,
					"updated_at":        now,
				}).Error; err != nil {
				return err
			}

			conv.AssignedAgentID = target.ID
			conv.Status = nextStatus
			conv.UpdatedAt = now
			target.ActiveCount++
			t := now
			target.LastAssignedAt = &t
			target.UpdatedAt = now
		}

		if trimmedNote := strings.TrimSpace(note); trimmedNote != "" {
			msg := DeskMessage{
				TenantID:       tenantID,
				ConvNo:         conv.ConvNo,
				Direction:      "internal",
				SenderType:     "agent",
				SenderID:       actorID,
				SenderName:     actorName,
				MsgType:        "note",
				TextContent:    "[Transfer Note] " + trimmedNote,
				MediaJSON:      pform.RawJSON(`{}`),
				IsInternalNote: true,
				CreatedAt:      now,
			}
			if err := msgRepo.Create(tctx, &msg); err != nil {
				return err
			}
			noteMsg = &msg
		}

		conv.Hydrate()
		target.Hydrate()
		outConv = *conv
		outTarget = *target
		return nil
	})
	if err != nil {
		return nil, nil, nil, err
	}
	return &outConv, &outTarget, noteMsg, nil
}

// resolveConversationAtomic marks a conversation resolved and decrements the assigned agent's active_count once.
func resolveConversationAtomic(ctx context.Context, db *gorm.DB, tenantID int, convNo string, now time.Time) (*DeskConversation, error) {
	tctx := pform.WithTenantID(ctx, tenantID)
	var outConv DeskConversation

	err := pform.Transaction(tctx, db, func(tx *gorm.DB) error {
		convRepo := pform.NewTenantRepo[DeskConversation](tx)
		conv, err := convRepo.FirstWhere(tctx, "conv_no = ?", convNo)
		if err != nil {
			if pform.IsNotFound(err) {
				return errConversationNotFound
			}
			return err
		}

		if conv.Status == "resolved" {
			conv.Hydrate()
			outConv = *conv
			return nil
		}

		res := tx.WithContext(tctx).Model(&DeskConversation{}).
			Where("id = ? AND tenant_id = ? AND status != ?", conv.ID, tenantID, "resolved").
			Updates(map[string]any{
				"status":       "resolved",
				"unread_count": 0,
				"updated_at":   now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected > 0 && conv.AssignedAgentID > 0 {
			if err := tx.WithContext(tctx).Model(&DeskAgent{}).
				Where("id = ? AND tenant_id = ?", conv.AssignedAgentID, tenantID).
				Updates(map[string]any{
					"active_count": gorm.Expr("CASE WHEN active_count > 0 THEN active_count - 1 ELSE 0 END"),
					"updated_at":   now,
				}).Error; err != nil {
				return err
			}
		}

		conv.Status = "resolved"
		conv.UnreadCount = 0
		conv.UpdatedAt = now
		conv.Hydrate()
		outConv = *conv
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &outConv, nil
}
