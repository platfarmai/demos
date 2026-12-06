package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const defaultSubscriberBuffer = 64

// OutboundEvent is the canonical wire payload delivered to SSE and WebSocket subscribers.
type OutboundEvent struct {
	ID        int64           `json:"id"`
	TenantID  int             `json:"tenantId"`
	UserID    int             `json:"userId"`
	Topic     string          `json:"topic"`
	Event     string          `json:"event"`
	Data      json.RawMessage `json:"data"`
	Sender    string          `json:"sender,omitempty"`
	CreatedAt string          `json:"createdAt"`
}

// Subscriber represents an active SSE or WebSocket client connection.
type Subscriber struct {
	ID          string
	TenantID    int
	UserID      int
	Username    string
	Protocol    string // "sse" | "ws"
	Topics      map[string]bool
	Wildcard    bool
	Ch          chan OutboundEvent
	ConnectedAt time.Time
	Delivered   atomic.Int64
	Dropped     atomic.Int64
}

// SubscriberSnapshot is a JSON-safe view of a live subscriber for admin diagnostics.
type SubscriberSnapshot struct {
	ID          string   `json:"id"`
	TenantID    int      `json:"tenantId"`
	UserID      int      `json:"userId"`
	Username    string   `json:"username"`
	Protocol    string   `json:"protocol"`
	Topics      []string `json:"topics"`
	ConnectedAt string   `json:"connectedAt"`
	Delivered   int64    `json:"delivered"`
	Dropped     int64    `json:"dropped"`
}

// HubStats summarizes real-time hub metrics.
type HubStats struct {
	NodeID            string               `json:"nodeId"`
	ActiveConnections int                  `json:"activeConnections"`
	SSEConnections    int                  `json:"sseConnections"`
	WSConnections     int                  `json:"wsConnections"`
	TenantConnections int                  `json:"tenantConnections"`
	PublishedTotal    int64                `json:"publishedTotal"`
	DeliveredTotal    int64                `json:"deliveredTotal"`
	DroppedTotal      int64                `json:"droppedTotal"`
	RedisConfigured   bool                 `json:"redisConfigured"`
	RedisConnected    bool                 `json:"redisConnected"`
	Subscribers       []SubscriberSnapshot `json:"subscribers"`
}

// Hub manages active in-memory real-time subscribers with non-blocking fanout.
type Hub struct {
	nodeID string

	mu   sync.RWMutex
	subs map[string]*Subscriber

	seq            atomic.Uint64
	publishedTotal atomic.Int64
	deliveredTotal atomic.Int64
	droppedTotal   atomic.Int64
}

func newNodeID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("node-%d", time.Now().UnixNano())
	}
	return "node-" + hex.EncodeToString(b[:])
}

// NewHub constructs an isolated in-memory real-time subscriber Hub.
func NewHub() *Hub {
	return &Hub{
		nodeID: newNodeID(),
		subs:   make(map[string]*Subscriber),
	}
}

// NodeID returns this replica's unique origin identifier.
func (h *Hub) NodeID() string {
	return h.nodeID
}

// ParseTopics normalizes a comma-separated topic query string.
// Empty input defaults to ["default"]. Presence of "*" sets wildcard=true.
func ParseTopics(raw string) (topics map[string]bool, ordered []string, wildcard bool) {
	topics = make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		t := strings.TrimSpace(part)
		if t == "" {
			continue
		}
		if t == "*" {
			wildcard = true
		}
		if !topics[t] {
			topics[t] = true
			ordered = append(ordered, t)
		}
	}
	if len(topics) == 0 {
		topics["default"] = true
		ordered = []string{"default"}
	}
	return topics, ordered, wildcard
}

// Register creates and registers a new Subscriber in the Hub.
func (h *Hub) Register(tenantID, userID int, username, protocol, rawTopics string) *Subscriber {
	topics, _, wildcard := ParseTopics(rawTopics)
	id := fmt.Sprintf("sub-%d", h.seq.Add(1))
	sub := &Subscriber{
		ID:          id,
		TenantID:    tenantID,
		UserID:      userID,
		Username:    username,
		Protocol:    protocol,
		Topics:      topics,
		Wildcard:    wildcard,
		Ch:          make(chan OutboundEvent, defaultSubscriberBuffer),
		ConnectedAt: time.Now().UTC(),
	}
	h.mu.Lock()
	h.subs[id] = sub
	h.mu.Unlock()
	return sub
}

// Unregister removes a Subscriber from the Hub.
func (h *Hub) Unregister(id string) {
	h.mu.Lock()
	delete(h.subs, id)
	h.mu.Unlock()
}

// Matches reports whether sub should receive ev under strict tenant, user, and topic rules.
func (s *Subscriber) Matches(ev OutboundEvent) bool {
	if s.TenantID != ev.TenantID {
		return false
	}
	if ev.UserID != 0 && ev.UserID != s.UserID {
		return false
	}
	if s.Wildcard {
		return true
	}
	topic := ev.Topic
	if topic == "" {
		topic = "default"
	}
	return s.Topics[topic]
}

// Enqueue performs non-blocking delivery to s.Ch, dropping the oldest buffered item
// if the subscriber is slow so a stalled client NEVER blocks publishers.
func (s *Subscriber) Enqueue(ev OutboundEvent) (delivered bool, droppedOldest bool) {
	select {
	case s.Ch <- ev:
		s.Delivered.Add(1)
		return true, false
	default:
		// Channel full: evict oldest unread event to make room for fresh event.
		evicted := false
		select {
		case <-s.Ch:
			s.Dropped.Add(1)
			evicted = true
		default:
		}
		select {
		case s.Ch <- ev:
			s.Delivered.Add(1)
			return true, evicted
		default:
			s.Dropped.Add(1)
			return false, true
		}
	}
}

// RecordPublished increments the node-level published event counter.
func (h *Hub) RecordPublished() {
	h.publishedTotal.Add(1)
}

// DeliverLocal fans out ev to all matching local subscribers without blocking.
func (h *Hub) DeliverLocal(ev OutboundEvent) int {
	h.mu.RLock()
	targets := make([]*Subscriber, 0, len(h.subs))
	for _, sub := range h.subs {
		if sub.Matches(ev) {
			targets = append(targets, sub)
		}
	}
	h.mu.RUnlock()

	delivered := 0
	for _, sub := range targets {
		ok, dropped := sub.Enqueue(ev)
		if dropped {
			h.droppedTotal.Add(1)
		}
		if ok {
			delivered++
		}
	}
	if delivered > 0 {
		h.deliveredTotal.Add(int64(delivered))
	}
	return delivered
}

// Snapshot builds a HubStats view scoped to the caller's permissions.
func (h *Hub) Snapshot(callerTenantID int, isAdmin bool, redisConfigured, redisConnected bool) HubStats {
	h.mu.RLock()
	all := make([]*Subscriber, 0, len(h.subs))
	for _, s := range h.subs {
		all = append(all, s)
	}
	h.mu.RUnlock()

	sseCount := 0
	wsCount := 0
	tenantCount := 0
	snaps := make([]SubscriberSnapshot, 0, len(all))

	for _, s := range all {
		if !isAdmin && s.TenantID != callerTenantID {
			continue
		}
		if s.Protocol == "ws" {
			wsCount++
		} else {
			sseCount++
		}
		if s.TenantID == callerTenantID {
			tenantCount++
		}
		topics := make([]string, 0, len(s.Topics))
		for t := range s.Topics {
			topics = append(topics, t)
		}
		sort.Strings(topics)
		snaps = append(snaps, SubscriberSnapshot{
			ID:          s.ID,
			TenantID:    s.TenantID,
			UserID:      s.UserID,
			Username:    s.Username,
			Protocol:    s.Protocol,
			Topics:      topics,
			ConnectedAt: s.ConnectedAt.Format(time.RFC3339),
			Delivered:   s.Delivered.Load(),
			Dropped:     s.Dropped.Load(),
		})
	}
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].ID < snaps[j].ID })

	return HubStats{
		NodeID:            h.nodeID,
		ActiveConnections: sseCount + wsCount,
		SSEConnections:    sseCount,
		WSConnections:     wsCount,
		TenantConnections: tenantCount,
		PublishedTotal:    h.publishedTotal.Load(),
		DeliveredTotal:    h.deliveredTotal.Load(),
		DroppedTotal:      h.droppedTotal.Load(),
		RedisConfigured:   redisConfigured,
		RedisConnected:    redisConnected,
		Subscribers:       snaps,
	}
}
