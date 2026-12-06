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

// OutboundEvent is the canonical wire payload delivered to SSE, WebSocket, TCP, gRPC, and QUIC subscribers.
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

// Subscriber represents an active multi-protocol client connection ("sse" | "ws" | "tcp" | "grpc" | "quic").
type Subscriber struct {
	ID        string
	TenantID  int
	UserID    int
	Username  string
	Role      string
	IsService bool
	Protocol  string // "sse" | "ws" | "tcp" | "grpc" | "quic"

	mu       sync.RWMutex
	Topics   map[string]bool
	Wildcard bool

	Ch          chan OutboundEvent
	ConnectedAt time.Time
	Delivered   atomic.Int64
	Dropped     atomic.Int64

	done      chan struct{}
	closeOnce sync.Once
	closeMu   sync.Mutex
	closed    bool
	onClose   func()
}

// SubscriberSnapshot is a JSON-safe view of a live subscriber for admin diagnostics and presence.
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

// HubStats summarizes real-time hub metrics across all supported protocols.
type HubStats struct {
	NodeID            string               `json:"nodeId"`
	ActiveConnections int                  `json:"activeConnections"`
	SSEConnections    int                  `json:"sseConnections"`
	WSConnections     int                  `json:"wsConnections"`
	TCPConnections    int                  `json:"tcpConnections"`
	GRPCConnections   int                  `json:"grpcConnections"`
	QUICConnections   int                  `json:"quicConnections"`
	ByProtocol        map[string]int       `json:"byProtocol"`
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

func normalizeProtocol(protocol string) string {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "ws", "websocket":
		return "ws"
	case "tcp":
		return "tcp"
	case "grpc":
		return "grpc"
	case "quic":
		return "quic"
	default:
		return "sse"
	}
}

// Register creates and registers a new Subscriber in the Hub.
func (h *Hub) Register(tenantID, userID int, username, protocol, rawTopics string) *Subscriber {
	return h.RegisterWithRole(tenantID, userID, username, "", false, protocol, rawTopics)
}

// RegisterWithRole creates and registers a new Subscriber with role metadata.
func (h *Hub) RegisterWithRole(tenantID, userID int, username, role string, isService bool, protocol, rawTopics string) *Subscriber {
	topics, _, wildcard := ParseTopics(rawTopics)
	id := fmt.Sprintf("sub-%d", h.seq.Add(1))
	sub := &Subscriber{
		ID:          id,
		TenantID:    tenantID,
		UserID:      userID,
		Username:    username,
		Role:        role,
		IsService:   isService,
		Protocol:    normalizeProtocol(protocol),
		Topics:      topics,
		Wildcard:    wildcard,
		Ch:          make(chan OutboundEvent, defaultSubscriberBuffer),
		ConnectedAt: time.Now().UTC(),
		done:        make(chan struct{}),
	}
	h.mu.Lock()
	h.subs[id] = sub
	h.mu.Unlock()

	for _, room := range sub.roomTopics() {
		h.emitPresenceEvent("presence.join", sub, room)
	}
	return sub
}

// Unregister removes a Subscriber from the Hub and emits presence.leave on any room:* topics.
func (h *Hub) Unregister(id string) {
	h.mu.Lock()
	sub, exists := h.subs[id]
	if exists {
		delete(h.subs, id)
	}
	h.mu.Unlock()

	if !exists || sub == nil {
		return
	}
	rooms := sub.roomTopics()
	sub.Close()
	for _, room := range rooms {
		h.emitPresenceEvent("presence.leave", sub, room)
	}
}

// UpdateTopics mutates a live subscriber's subscribed topics atomically and emits
// presence.join / presence.leave for any room:* topics added or removed.
func (h *Hub) UpdateTopics(subID string, add, remove []string) []string {
	h.mu.RLock()
	sub := h.subs[subID]
	h.mu.RUnlock()
	if sub == nil {
		return nil
	}

	var addedRooms, removedRooms []string

	sub.mu.Lock()
	if sub.Topics == nil {
		sub.Topics = make(map[string]bool)
	}
	for _, raw := range add {
		for _, part := range strings.Split(raw, ",") {
			t := strings.TrimSpace(part)
			if t == "" {
				continue
			}
			if t == "*" {
				sub.Wildcard = true
			}
			if !sub.Topics[t] {
				sub.Topics[t] = true
				if isRoomTopic(t) {
					addedRooms = append(addedRooms, t)
				}
			}
		}
	}
	for _, raw := range remove {
		for _, part := range strings.Split(raw, ",") {
			t := strings.TrimSpace(part)
			if t == "" {
				continue
			}
			if t == "*" {
				sub.Wildcard = false
			}
			if sub.Topics[t] {
				delete(sub.Topics, t)
				if isRoomTopic(t) {
					removedRooms = append(removedRooms, t)
				}
			}
		}
	}
	current := make([]string, 0, len(sub.Topics))
	for t := range sub.Topics {
		current = append(current, t)
	}
	sort.Strings(current)
	sub.mu.Unlock()

	for _, room := range addedRooms {
		h.emitPresenceEvent("presence.join", sub, room)
	}
	for _, room := range removedRooms {
		h.emitPresenceEvent("presence.leave", sub, room)
	}
	return current
}

// Done returns a channel closed when the subscriber is unregistered or kicked.
func (s *Subscriber) Done() <-chan struct{} {
	return s.done
}

// SetCloser registers an optional connection closer invoked when the subscriber is kicked or closed.
func (s *Subscriber) SetCloser(fn func()) {
	s.closeMu.Lock()
	alreadyClosed := s.closed
	s.onClose = fn
	s.closeMu.Unlock()
	if alreadyClosed && fn != nil {
		fn()
	}
}

// Close marks the subscriber closed, closes Done(), and invokes any registered closer once.
func (s *Subscriber) Close() {
	s.closeOnce.Do(func() {
		s.closeMu.Lock()
		s.closed = true
		fn := s.onClose
		s.closeMu.Unlock()
		close(s.done)
		if fn != nil {
			fn()
		}
	})
}

// TopicsList returns a sorted snapshot of the subscriber's current topics.
func (s *Subscriber) TopicsList() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	topics := make([]string, 0, len(s.Topics))
	for t := range s.Topics {
		topics = append(topics, t)
	}
	sort.Strings(topics)
	return topics
}

// IsWildcard reports whether the subscriber currently matches all topics.
func (s *Subscriber) IsWildcard() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Wildcard
}

// HasTopic reports whether the subscriber matches topic (either directly or via wildcard).
func (s *Subscriber) HasTopic(topic string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.Wildcard {
		return true
	}
	if topic == "" {
		topic = "default"
	}
	return s.Topics[topic]
}

func (s *Subscriber) roomTopics() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var rooms []string
	for t := range s.Topics {
		if isRoomTopic(t) {
			rooms = append(rooms, t)
		}
	}
	sort.Strings(rooms)
	return rooms
}

func (s *Subscriber) snapshot() SubscriberSnapshot {
	return SubscriberSnapshot{
		ID:          s.ID,
		TenantID:    s.TenantID,
		UserID:      s.UserID,
		Username:    s.Username,
		Protocol:    s.Protocol,
		Topics:      s.TopicsList(),
		ConnectedAt: s.ConnectedAt.Format(time.RFC3339),
		Delivered:   s.Delivered.Load(),
		Dropped:     s.Dropped.Load(),
	}
}

// Matches reports whether sub should receive ev under strict tenant, user, and topic rules.
func (s *Subscriber) Matches(ev OutboundEvent) bool {
	if s.TenantID != ev.TenantID {
		return false
	}
	if ev.UserID != 0 && ev.UserID != s.UserID {
		return false
	}
	return s.HasTopic(ev.Topic)
}

// Enqueue performs non-blocking delivery to s.Ch, dropping the oldest buffered item
// if the subscriber is slow so a stalled client NEVER blocks publishers.
func (s *Subscriber) Enqueue(ev OutboundEvent) (delivered bool, droppedOldest bool) {
	select {
	case <-s.done:
		return false, false
	default:
	}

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

	byProto := map[string]int{
		"sse":  0,
		"ws":   0,
		"tcp":  0,
		"grpc": 0,
		"quic": 0,
	}
	tenantCount := 0
	snaps := make([]SubscriberSnapshot, 0, len(all))

	for _, s := range all {
		if !isAdmin && s.TenantID != callerTenantID {
			continue
		}
		proto := normalizeProtocol(s.Protocol)
		byProto[proto]++
		if s.TenantID == callerTenantID {
			tenantCount++
		}
		snaps = append(snaps, s.snapshot())
	}
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].ID < snaps[j].ID })

	return HubStats{
		NodeID:            h.nodeID,
		ActiveConnections: len(snaps),
		SSEConnections:    byProto["sse"],
		WSConnections:     byProto["ws"],
		TCPConnections:    byProto["tcp"],
		GRPCConnections:   byProto["grpc"],
		QUICConnections:   byProto["quic"],
		ByProtocol:        byProto,
		TenantConnections: tenantCount,
		PublishedTotal:    h.publishedTotal.Load(),
		DeliveredTotal:    h.deliveredTotal.Load(),
		DroppedTotal:      h.droppedTotal.Load(),
		RedisConfigured:   redisConfigured,
		RedisConnected:    redisConnected,
		Subscribers:       snaps,
	}
}
