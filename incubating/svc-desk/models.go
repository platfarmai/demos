package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pform"
)

// ── GORM Domain Models (100% Domain-Agnostic) ───────────────────────

type DeskAgent struct {
	ID             int64         `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID       int           `gorm:"column:tenant_id" json:"tenantId"`
	UserID         int           `gorm:"column:user_id" json:"userId"`
	DisplayName    string        `gorm:"column:display_name" json:"displayName"`
	Status         string        `gorm:"column:status" json:"status"` // online | busy | away | offline
	SkillsJSON     pform.RawJSON `gorm:"column:skills_json" json:"-"`
	Skills         []string      `gorm:"-" json:"skills"`
	MaxConcurrent  int           `gorm:"column:max_concurrent" json:"maxConcurrent"`
	ActiveCount    int           `gorm:"column:active_count" json:"activeCount"`
	LastAssignedAt *time.Time    `gorm:"column:last_assigned_at" json:"lastAssignedAt,omitempty"`
	CreatedAt      time.Time     `gorm:"column:created_at" json:"createdAt"`
	UpdatedAt      time.Time     `gorm:"column:updated_at" json:"updatedAt"`
}

func (DeskAgent) TableName() string {
	return pform.TableName("desk_agents")
}

func (a *DeskAgent) Hydrate() {
	if a == nil {
		return
	}
	a.Skills = parseStringSlice(a.SkillsJSON)
}

type DeskQueue struct {
	ID                  int64         `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID            int           `gorm:"column:tenant_id" json:"tenantId"`
	QueueKey            string        `gorm:"column:queue_key" json:"queueKey"`
	Name                string        `gorm:"column:name" json:"name"`
	RoutingStrategy     string        `gorm:"column:routing_strategy" json:"routingStrategy"` // least_loaded | round_robin | manual
	RequiredSkillsJSON  pform.RawJSON `gorm:"column:required_skills_json" json:"-"`
	RequiredSkills      []string      `gorm:"-" json:"requiredSkills"`
	SLAFirstResponseSec int           `gorm:"column:sla_first_response_sec" json:"slaFirstResponseSec"`
	SLAFulfillSec       int           `gorm:"column:sla_fulfill_sec" json:"slaFulfillSec"`
	AIAutoDraft         bool          `gorm:"column:ai_auto_draft" json:"aiAutoDraft"`
	Enabled             bool          `gorm:"column:enabled" json:"enabled"`
	CreatedAt           time.Time     `gorm:"column:created_at" json:"createdAt"`
	UpdatedAt           time.Time     `gorm:"column:updated_at" json:"updatedAt"`
}

func (DeskQueue) TableName() string {
	return pform.TableName("desk_queues")
}

func (q *DeskQueue) Hydrate() {
	if q == nil {
		return
	}
	q.RequiredSkills = parseStringSlice(q.RequiredSkillsJSON)
}

type DeskConversation struct {
	ID              int64         `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID        int           `gorm:"column:tenant_id" json:"tenantId"`
	ConvNo          string        `gorm:"column:conv_no" json:"convNo"`
	ChannelCode     string        `gorm:"column:channel_code" json:"channelCode"`
	ChannelKind     string        `gorm:"column:channel_kind" json:"channelKind"`
	ExternalPeerID  string        `gorm:"column:external_peer_id" json:"externalPeerId"`
	PeerName        string        `gorm:"column:peer_name" json:"peerName"`
	QueueKey        string        `gorm:"column:queue_key" json:"queueKey"`
	AssignedAgentID int64         `gorm:"column:assigned_agent_id" json:"assignedAgentId"`
	Status          string        `gorm:"column:status" json:"status"` // open | assigned | in_progress | resolved
	Priority        string        `gorm:"column:priority" json:"priority"`
	TagsJSON        pform.RawJSON `gorm:"column:tags_json" json:"-"`
	Tags            []string      `gorm:"-" json:"tags"`
	LinkedTicketNo  string        `gorm:"column:linked_ticket_no" json:"linkedTicketNo"`
	FirstResponseAt *time.Time    `gorm:"column:first_response_at" json:"firstResponseAt,omitempty"`
	SLADeadline     *time.Time    `gorm:"column:sla_deadline" json:"slaDeadline,omitempty"`
	UnreadCount     int           `gorm:"column:unread_count" json:"unreadCount"`
	LastMsgPreview  string        `gorm:"column:last_msg_preview" json:"lastMsgPreview"`
	LastMsgAt       *time.Time    `gorm:"column:last_msg_at" json:"lastMsgAt,omitempty"`
	CreatedAt       time.Time     `gorm:"column:created_at" json:"createdAt"`
	UpdatedAt       time.Time     `gorm:"column:updated_at" json:"updatedAt"`
}

func (DeskConversation) TableName() string {
	return pform.TableName("desk_conversations")
}

func (c *DeskConversation) Hydrate() {
	if c == nil {
		return
	}
	c.Tags = parseStringSlice(c.TagsJSON)
}

type DeskMessage struct {
	ID             int64         `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID       int           `gorm:"column:tenant_id" json:"tenantId"`
	ConvNo         string        `gorm:"column:conv_no" json:"convNo"`
	Direction      string        `gorm:"column:direction" json:"direction"`     // inbound | outbound | internal
	SenderType     string        `gorm:"column:sender_type" json:"senderType"`  // customer | agent | system
	SenderID       string        `gorm:"column:sender_id" json:"senderId"`
	SenderName     string        `gorm:"column:sender_name" json:"senderName"`
	MsgType        string        `gorm:"column:msg_type" json:"msgType"`        // text | image | file | note
	TextContent    string        `gorm:"column:text_content" json:"text"`
	MediaJSON      pform.RawJSON `gorm:"column:media_json" json:"media"`
	ExternalMsgID  string        `gorm:"column:external_msg_id" json:"externalMsgId"`
	IsInternalNote bool          `gorm:"column:is_internal_note" json:"isInternalNote"`
	CreatedAt      time.Time     `gorm:"column:created_at" json:"createdAt"`
}

func (DeskMessage) TableName() string {
	return pform.TableName("desk_messages")
}

type DeskTicket struct {
	ID              int64         `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID        int           `gorm:"column:tenant_id" json:"tenantId"`
	TicketNo        string        `gorm:"column:ticket_no" json:"ticketNo"`
	ConvNo          string        `gorm:"column:conv_no" json:"convNo"`
	OrderNo         string        `gorm:"column:order_no" json:"orderNo"`
	Title           string        `gorm:"column:title" json:"title"`
	Category        string        `gorm:"column:category" json:"category"`
	CustomerName    string        `gorm:"column:customer_name" json:"customerName"`
	CustomerContact string        `gorm:"column:customer_contact" json:"customerContact"`
	QueueKey        string        `gorm:"column:queue_key" json:"queueKey"`
	AssignedAgentID int64         `gorm:"column:assigned_agent_id" json:"assignedAgentId"`
	Status          string        `gorm:"column:status" json:"status"` // open | claimed | in_progress | delivered | closed | refunding | refunded | cancelled
	Priority        string        `gorm:"column:priority" json:"priority"`
	TotalUnits      int64         `gorm:"column:total_units" json:"totalUnits"`
	DeliveredUnits  int64         `gorm:"column:delivered_units" json:"deliveredUnits"`
	TotalCents      int64         `gorm:"column:total_cents" json:"totalCents"`
	RefundedCents   int64         `gorm:"column:refunded_cents" json:"refundedCents"`
	Currency        string        `gorm:"column:currency" json:"currency"`
	PayOrderNo      string        `gorm:"column:pay_order_no" json:"payOrderNo"`
	SLADeadline     *time.Time    `gorm:"column:sla_deadline" json:"slaDeadline,omitempty"`
	AccessTokenHash string        `gorm:"column:access_token_hash" json:"-"`
	MetadataJSON    pform.RawJSON `gorm:"column:metadata_json" json:"metadata"`
	DeliveredAt     *time.Time    `gorm:"column:delivered_at" json:"deliveredAt,omitempty"`
	ClosedAt        *time.Time    `gorm:"column:closed_at" json:"closedAt,omitempty"`
	CreatedAt       time.Time     `gorm:"column:created_at" json:"createdAt"`
	UpdatedAt       time.Time     `gorm:"column:updated_at" json:"updatedAt"`
}

func (DeskTicket) TableName() string {
	return pform.TableName("desk_tickets")
}

type DeskProof struct {
	ID         int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID   int       `gorm:"column:tenant_id" json:"tenantId"`
	TicketNo   string    `gorm:"column:ticket_no" json:"ticketNo"`
	FileID     int64     `gorm:"column:file_id" json:"fileId"`
	FileURL    string    `gorm:"column:file_url" json:"fileUrl"`
	Caption    string    `gorm:"column:caption" json:"caption"`
	UploadedBy string    `gorm:"column:uploaded_by" json:"uploadedBy"`
	Verified   bool      `gorm:"column:verified" json:"verified"`
	CreatedAt  time.Time `gorm:"column:created_at" json:"createdAt"`
}

func (DeskProof) TableName() string {
	return pform.TableName("desk_proofs")
}

type DeskTicketEvent struct {
	ID         int64         `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID   int           `gorm:"column:tenant_id" json:"tenantId"`
	TicketNo   string        `gorm:"column:ticket_no" json:"ticketNo"`
	EventType  string        `gorm:"column:event_type" json:"eventType"`
	ActorID    string        `gorm:"column:actor_id" json:"actorId"`
	ActorName  string        `gorm:"column:actor_name" json:"actorName"`
	DetailJSON pform.RawJSON `gorm:"column:detail_json" json:"detail"`
	CreatedAt  time.Time     `gorm:"column:created_at" json:"createdAt"`
}

func (DeskTicketEvent) TableName() string {
	return pform.TableName("desk_ticket_events")
}

// ── Public Guest Tracking Sanitized DTOs ────────────────────────────

type PublicTicketView struct {
	TicketNo       string     `json:"ticketNo"`
	OrderNo        string     `json:"orderNo"`
	Title          string     `json:"title"`
	Category       string     `json:"category"`
	CustomerName   string     `json:"customerName"`
	Status         string     `json:"status"`
	Priority       string     `json:"priority"`
	TotalUnits     int64      `json:"totalUnits"`
	DeliveredUnits int64      `json:"deliveredUnits"`
	ProgressPct    int        `json:"progressPct"`
	TotalCents     int64      `json:"totalCents"`
	RefundedCents  int64      `json:"refundedCents"`
	Currency       string     `json:"currency"`
	SLADeadline    *time.Time `json:"slaDeadline,omitempty"`
	DeliveredAt    *time.Time `json:"deliveredAt,omitempty"`
	ClosedAt       *time.Time `json:"closedAt,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
	UpdatedAt      time.Time  `json:"updatedAt"`
}

type PublicProofView struct {
	ID        int64     `json:"id"`
	FileID    int64     `json:"fileId"`
	FileURL   string    `json:"fileUrl"`
	Caption   string    `json:"caption"`
	Verified  bool      `json:"verified"`
	CreatedAt time.Time `json:"createdAt"`
}

type PublicEventView struct {
	EventType string        `json:"eventType"`
	Detail    pform.RawJSON `json:"detail"`
	CreatedAt time.Time     `json:"createdAt"`
}

func toPublicTicketView(t *DeskTicket) PublicTicketView {
	pct := 0
	if t.TotalUnits > 0 {
		pct = int((t.DeliveredUnits * 100) / t.TotalUnits)
		if pct > 100 {
			pct = 100
		}
		if pct < 0 {
			pct = 0
		}
	}
	return PublicTicketView{
		TicketNo:       t.TicketNo,
		OrderNo:        t.OrderNo,
		Title:          t.Title,
		Category:       t.Category,
		CustomerName:   t.CustomerName,
		Status:         t.Status,
		Priority:       t.Priority,
		TotalUnits:     t.TotalUnits,
		DeliveredUnits: t.DeliveredUnits,
		ProgressPct:    pct,
		TotalCents:     t.TotalCents,
		RefundedCents:  t.RefundedCents,
		Currency:       t.Currency,
		SLADeadline:    t.SLADeadline,
		DeliveredAt:    t.DeliveredAt,
		ClosedAt:       t.ClosedAt,
		CreatedAt:      t.CreatedAt,
		UpdatedAt:      t.UpdatedAt,
	}
}

// ── JSON, Crypto & Helper Utilities ─────────────────────────────────

func ensureJSONObject(raw pform.RawJSON) pform.RawJSON {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return pform.RawJSON(`{}`)
	}
	return raw
}

func parseStringSlice(raw pform.RawJSON) []string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		return []string{}
	}
	return out
}

func marshalStringSlice(items []string) pform.RawJSON {
	clean := normalizeSkillList(items)
	b, err := json.Marshal(clean)
	if err != nil {
		return pform.RawJSON(`[]`)
	}
	return pform.RawJSON(b)
}

func marshalJSONObject(v any) pform.RawJSON {
	if v == nil {
		return pform.RawJSON(`{}`)
	}
	b, err := json.Marshal(v)
	if err != nil || len(b) == 0 || string(b) == "null" {
		return pform.RawJSON(`{}`)
	}
	return pform.RawJSON(b)
}

func generateRandomHex(numBytes int) string {
	b := make([]byte, numBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func generateNo(prefix string, now time.Time) string {
	return fmt.Sprintf("%s-%s-%s", prefix, now.UTC().Format("20060102"), strings.ToUpper(generateRandomHex(4)))
}

func truncatePreview(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "…"
}
