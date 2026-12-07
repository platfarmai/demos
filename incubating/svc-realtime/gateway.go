package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pfauth"
	"gorm.io/gorm"
)

// Gateway coordinates DB persistence, in-memory multi-protocol Hub, RedisBus, and upstream RPC Dispatch.
type Gateway struct {
	DB             *gorm.DB
	Hub            *Hub
	Bus            *RedisBus
	Dispatcher     *Dispatcher
	ProtocolSecret string
}

// NewGateway constructs a multi-protocol Gateway instance.
func NewGateway(db *gorm.DB, hub *Hub, bus *RedisBus) *Gateway {
	if hub == nil {
		hub = NewHub()
	}
	return &Gateway{
		DB:         db,
		Hub:        hub,
		Bus:        bus,
		Dispatcher: NewDispatcher(db),
	}
}

func (g *Gateway) protocolSecret() string {
	if strings.TrimSpace(g.ProtocolSecret) != "" {
		return strings.TrimSpace(g.ProtocolSecret)
	}
	return strings.TrimSpace(os.Getenv("REALTIME_PROTOCOL_SECRET"))
}

func (g *Gateway) checkProtocolSecret(candidate string) bool {
	expected := g.protocolSecret()
	candidate = strings.TrimSpace(candidate)
	if expected == "" || candidate == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(candidate)) == 1
}

// ProtocolAuthIdentity is the authenticated identity for TCP, gRPC, and QUIC sessions.
type ProtocolAuthIdentity struct {
	TenantID  int
	UserID    int
	Username  string
	Role      string
	IsService bool
	Svc       string
	Scopes    []string
	ViaSecret bool
}

// VerifyProtocolAuth validates either an RS256 PlatFarm JWT (via pfauth) or the shared REALTIME_PROTOCOL_SECRET.
func (g *Gateway) VerifyProtocolAuth(token, secret string, tenantID, userID int, username, role string) (*ProtocolAuthIdentity, error) {
	rawToken := strings.TrimSpace(token)
	rawSecret := strings.TrimSpace(secret)

	if rawToken != "" {
		bearer := rawToken
		if !strings.HasPrefix(bearer, "Bearer ") && !strings.HasPrefix(bearer, "bearer ") {
			bearer = "Bearer " + rawToken
		} else if strings.HasPrefix(bearer, "bearer ") {
			bearer = "Bearer " + strings.TrimSpace(bearer[len("bearer "):])
		}
		if claims, err := pfauth.Identity(bearer, ""); err == nil && claims != nil {
			name := claims.Username
			if claims.TokenType == "service" && claims.Svc != "" {
				name = "svc:" + claims.Svc
			}
			return &ProtocolAuthIdentity{
				TenantID:  claims.TenantId,
				UserID:    claims.UserId,
				Username:  name,
				Role:      claims.Role,
				IsService: claims.TokenType == "service",
				Svc:       claims.Svc,
				Scopes:    claims.Scopes,
			}, nil
		}
	}

	// Shared protocol secret fallback (accepts either explicit secret field or token field).
	secretCandidate := rawSecret
	if secretCandidate == "" {
		secretCandidate = rawToken
	}
	if g.checkProtocolSecret(secretCandidate) {
		if tenantID < 0 {
			return nil, errors.New("tenantId must be >= 0")
		}
		if userID < 0 {
			return nil, errors.New("userId must be >= 0")
		}
		uname := strings.TrimSpace(username)
		if uname == "" {
			if userID > 0 {
				uname = fmt.Sprintf("user:%d", userID)
			} else {
				uname = "protocol-client"
			}
		}
		return &ProtocolAuthIdentity{
			TenantID:  tenantID,
			UserID:    userID,
			Username:  uname,
			Role:      strings.TrimSpace(role),
			ViaSecret: true,
		}, nil
	}

	return nil, errors.New("authentication failed: valid JWT or protocol secret required")
}

// PublishInput is the unified internal input for publishing an event across any protocol.
type PublishInput struct {
	TenantID int
	UserID   int
	Topic    string
	Event    string
	Data     json.RawMessage
	Payload  json.RawMessage
	Sender   string
}

// PublishResult summarizes a published event.
type PublishResult struct {
	OK             bool   `json:"ok"`
	ID             int64  `json:"id"`
	DeliveredLocal int    `json:"deliveredLocal"`
	TenantID       int    `json:"tenantId"`
	UserID         int    `json:"userId"`
	Topic          string `json:"topic"`
	Event          string `json:"event"`
}

// PublishEvent persists the event to rt_messages, fans out locally across all protocols,
// and forwards over RedisBus when enabled.
func (g *Gateway) PublishEvent(ctx context.Context, in PublishInput) (*PublishResult, error) {
	evName := sanitizeSSEField(in.Event)
	if evName == "" {
		return nil, errors.New("event name is required")
	}
	topic := sanitizeSSEField(in.Topic)
	if topic == "" || topic == "*" {
		topic = "default"
	}
	if in.TenantID < 0 {
		return nil, errors.New("tenantId must be >= 0")
	}
	if in.UserID < 0 {
		return nil, errors.New("userId must be >= 0")
	}

	payloadJSON := normalizePayloadJSON(in.Data, in.Payload)
	row := RealtimeMessageRow{
		TenantID:    in.TenantID,
		UserID:      in.UserID,
		Topic:       topic,
		Event:       evName,
		PayloadJSON: payloadJSON,
		Sender:      in.Sender,
		CreatedAt:   time.Now().UTC(),
	}
	if g.DB != nil {
		if err := g.DB.WithContext(ctx).Create(&row).Error; err != nil {
			return nil, err
		}
	}

	g.Hub.RecordPublished()
	outEv := rowToOutboundEvent(row)
	deliveredLocal := g.Hub.DeliverLocal(outEv)
	if deliveredLocal > 0 && g.DB != nil && row.ID > 0 {
		_ = g.DB.WithContext(ctx).Model(&RealtimeMessageRow{}).
			Where("id = ?", row.ID).
			UpdateColumn("delivered_count", gorm.Expr("delivered_count + ?", deliveredLocal)).Error
	}
	if g.Bus != nil && g.Bus.Enabled() {
		_ = g.Bus.Publish(outEv)
	}

	return &PublishResult{
		OK:             true,
		ID:             row.ID,
		DeliveredLocal: deliveredLocal,
		TenantID:       row.TenantID,
		UserID:         row.UserID,
		Topic:          row.Topic,
		Event:          row.Event,
	}, nil
}

// ClientFrame is the unified inbound JSON frame accepted over WS, TCP, gRPC Stream, and QUIC.
type ClientFrame struct {
	Op       string          `json:"op,omitempty"`
	Event    string          `json:"event,omitempty"`
	AckID    string          `json:"ackId,omitempty"`
	Topic    string          `json:"topic,omitempty"`
	Topics   []string        `json:"topics,omitempty"`
	TenantID *int            `json:"tenantId,omitempty"`
	UserID   int             `json:"userId,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
	Payload  json.RawMessage `json:"payload,omitempty"`
	// Auth fields used by TCP and QUIC initial auth frames.
	Token    string `json:"token,omitempty"`
	Secret   string `json:"secret,omitempty"`
	Username string `json:"username,omitempty"`
	Role     string `json:"role,omitempty"`
}

// ServerAck is the canonical __ack envelope returned to WS/TCP/gRPC/QUIC clients.
type ServerAck struct {
	Event string          `json:"event"`
	AckID string          `json:"ackId,omitempty"`
	Data  json.RawMessage `json:"data"`
}

// ServerPong is returned in response to client ping frames.
type ServerPong struct {
	Event string `json:"event"`
	AckID string `json:"ackId,omitempty"`
	TS    int64  `json:"ts"`
}

func marshalAck(ackID string, payload any) []byte {
	var raw json.RawMessage
	switch v := payload.(type) {
	case json.RawMessage:
		if len(v) > 0 && json.Valid(v) {
			raw = v
		} else {
			raw = json.RawMessage(`{"ok":true}`)
		}
	default:
		b, err := json.Marshal(v)
		if err != nil {
			b = []byte(`{"ok":false,"error":"marshal error"}`)
		}
		raw = b
	}
	out, _ := json.Marshal(ServerAck{
		Event: "__ack",
		AckID: ackID,
		Data:  raw,
	})
	return out
}

func marshalAckError(ackID string, errMsg string) []byte {
	return marshalAck(ackID, map[string]any{
		"ok":    false,
		"error": errMsg,
	})
}

func enforceVerifiedClientSender(raw json.RawMessage, userID int, sender string) json.RawMessage {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		b, _ := json.Marshal(map[string]any{
			"userId": userID,
			"sender": sender,
		})
		return b
	}
	if trimmed[0] == '{' {
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err == nil && obj != nil {
			obj["userId"] = userID
			obj["sender"] = sender
			if b, mErr := json.Marshal(obj); mErr == nil {
				return b
			}
		}
	}
	return raw
}

func collectTopics(topic string, topics []string) []string {
	out := make([]string, 0, len(topics)+1)
	if strings.TrimSpace(topic) != "" {
		out = append(out, topic)
	}
	for _, t := range topics {
		if strings.TrimSpace(t) != "" {
			out = append(out, t)
		}
	}
	return out
}

// HandleClientFrame executes a client control/publish/rpc frame on behalf of an authenticated subscriber
// and returns the JSON reply payload (if any).
func (g *Gateway) HandleClientFrame(ctx context.Context, sub *Subscriber, frame ClientFrame) (reply []byte, shouldReply bool) {
	op := strings.ToLower(strings.TrimSpace(frame.Op))
	ev := strings.TrimSpace(frame.Event)

	if op == "ping" || (op == "" && strings.EqualFold(ev, "ping")) {
		b, _ := json.Marshal(ServerPong{
			Event: "pong",
			AckID: frame.AckID,
			TS:    time.Now().UnixMilli(),
		})
		return b, true
	}

	switch op {
	case "subscribe":
		topics := collectTopics(frame.Topic, frame.Topics)
		if len(topics) == 0 {
			return marshalAckError(frame.AckID, "topics required"), true
		}
		updated := g.Hub.UpdateTopics(sub.ID, topics, nil)
		return marshalAck(frame.AckID, map[string]any{
			"ok":     true,
			"topics": updated,
		}), true

	case "unsubscribe":
		topics := collectTopics(frame.Topic, frame.Topics)
		if len(topics) == 0 {
			return marshalAckError(frame.AckID, "topics required"), true
		}
		updated := g.Hub.UpdateTopics(sub.ID, nil, topics)
		return marshalAck(frame.AckID, map[string]any{
			"ok":     true,
			"topics": updated,
		}), true

	case "publish":
		isPrivileged := sub.Role == "admin" || sub.IsService
		canCross := (sub.Role == "admin" && sub.TenantID == 0) || sub.IsService
		targetTenant := sub.TenantID
		if frame.TenantID != nil {
			if *frame.TenantID != sub.TenantID && !canCross {
				return marshalAckError(frame.AckID, "cross-tenant publish forbidden"), true
			}
			targetTenant = *frame.TenantID
		}

		cleanTopic := sanitizeSSEField(frame.Topic)
		targetUserID := frame.UserID
		sender := sub.Username
		if sender == "" && sub.UserID > 0 {
			sender = fmt.Sprintf("user:%d", sub.UserID)
		}

		dataPayload := frame.Data
		payloadAlias := frame.Payload
		if !isPrivileged {
			if !strings.HasPrefix(cleanTopic, "presence.") && !strings.HasPrefix(cleanTopic, "client.") {
				return marshalAckError(frame.AckID, "publish forbidden: unprivileged clients may only publish to presence.* or client.* topics"), true
			}
			targetTenant = sub.TenantID
			targetUserID = 0
			if len(bytes.TrimSpace(dataPayload)) > 0 || len(bytes.TrimSpace(payloadAlias)) == 0 {
				dataPayload = enforceVerifiedClientSender(dataPayload, sub.UserID, sender)
			} else {
				payloadAlias = enforceVerifiedClientSender(payloadAlias, sub.UserID, sender)
			}
		}

		res, err := g.PublishEvent(ctx, PublishInput{
			TenantID: targetTenant,
			UserID:   targetUserID,
			Topic:    cleanTopic,
			Event:    ev,
			Data:     dataPayload,
			Payload:  payloadAlias,
			Sender:   sender,
		})
		if err != nil {
			return marshalAckError(frame.AckID, err.Error()), true
		}
		return marshalAck(frame.AckID, res), true

	case "rpc":
		respJSON, err := g.Dispatcher.DispatchRPC(ctx, sub, ev, frame.Data)
		if err != nil {
			return marshalAckError(frame.AckID, err.Error()), true
		}
		return marshalAck(frame.AckID, respJSON), true

	case "":
		if ev != "" {
			respJSON, err := g.Dispatcher.DispatchRPC(ctx, sub, ev, frame.Data)
			if err != nil {
				return marshalAckError(frame.AckID, err.Error()), true
			}
			return marshalAck(frame.AckID, respJSON), true
		}
		return marshalAckError(frame.AckID, "missing op or event"), true

	default:
		return marshalAckError(frame.AckID, fmt.Sprintf("unsupported op %q", frame.Op)), true
	}
}
