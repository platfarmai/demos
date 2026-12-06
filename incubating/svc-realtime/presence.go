package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

const roomTopicPrefix = "room:"

func isRoomTopic(topic string) bool {
	return strings.HasPrefix(strings.TrimSpace(topic), roomTopicPrefix)
}

// PresenceUser summarizes an online user across one or more active protocol connections.
type PresenceUser struct {
	UserID      int      `json:"userId"`
	Username    string   `json:"username"`
	Connections int      `json:"connections"`
	Protocols   []string `json:"protocols"`
}

// PresenceSnapshot represents live room or tenant presence across all protocols.
type PresenceSnapshot struct {
	TenantID        int                  `json:"tenantId"`
	Topic           string               `json:"topic"`
	OnlineUsers     int                  `json:"onlineUsers"`
	ConnectionCount int                  `json:"connectionCount"`
	Protocols       map[string]int       `json:"protocols"`
	Users           []PresenceUser       `json:"users"`
	Subscribers     []SubscriberSnapshot `json:"subscribers"`
}

func (h *Hub) emitPresenceEvent(eventName string, actor *Subscriber, room string) {
	if actor == nil || !isRoomTopic(room) {
		return
	}
	snap := h.PresenceSnapshot(actor.TenantID, room)
	payload, err := json.Marshal(map[string]any{
		"subId":       actor.ID,
		"tenantId":    actor.TenantID,
		"userId":      actor.UserID,
		"username":    actor.Username,
		"protocol":    actor.Protocol,
		"topic":       room,
		"onlineUsers": snap.OnlineUsers,
		"onlineCount": snap.ConnectionCount,
	})
	if err != nil {
		return
	}
	h.DeliverLocal(OutboundEvent{
		ID:        0,
		TenantID:  actor.TenantID,
		UserID:    0,
		Topic:     room,
		Event:     eventName,
		Data:      payload,
		Sender:    "system:presence",
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	})
}

// PresenceSnapshot returns online users, connection count, protocol breakdown, and subscribers
// for the given tenant and optional topic (empty or "*" returns all connections in the tenant).
func (h *Hub) PresenceSnapshot(tenantID int, topic string) PresenceSnapshot {
	topic = strings.TrimSpace(topic)

	h.mu.RLock()
	matched := make([]*Subscriber, 0, len(h.subs))
	for _, s := range h.subs {
		if s.TenantID != tenantID {
			continue
		}
		if topic != "" && topic != "*" && !s.HasTopic(topic) {
			continue
		}
		matched = append(matched, s)
	}
	h.mu.RUnlock()

	protocols := make(map[string]int)
	type userAgg struct {
		userID   int
		username string
		conns    int
		protos   map[string]bool
	}
	byUser := make(map[string]*userAgg)
	subs := make([]SubscriberSnapshot, 0, len(matched))

	for _, s := range matched {
		proto := normalizeProtocol(s.Protocol)
		protocols[proto]++
		subs = append(subs, s.snapshot())

		key := fmt.Sprintf("u:%d", s.UserID)
		if s.UserID == 0 {
			key = "n:" + s.Username + ":" + s.ID
		}
		agg := byUser[key]
		if agg == nil {
			agg = &userAgg{
				userID:   s.UserID,
				username: s.Username,
				protos:   make(map[string]bool),
			}
			byUser[key] = agg
		}
		if agg.username == "" && s.Username != "" {
			agg.username = s.Username
		}
		agg.conns++
		agg.protos[proto] = true
	}

	sort.Slice(subs, func(i, j int) bool { return subs[i].ID < subs[j].ID })

	users := make([]PresenceUser, 0, len(byUser))
	for _, agg := range byUser {
		plist := make([]string, 0, len(agg.protos))
		for p := range agg.protos {
			plist = append(plist, p)
		}
		sort.Strings(plist)
		users = append(users, PresenceUser{
			UserID:      agg.userID,
			Username:    agg.username,
			Connections: agg.conns,
			Protocols:   plist,
		})
	}
	sort.Slice(users, func(i, j int) bool {
		if users[i].UserID != users[j].UserID {
			return users[i].UserID < users[j].UserID
		}
		return users[i].Username < users[j].Username
	})

	return PresenceSnapshot{
		TenantID:        tenantID,
		Topic:           topic,
		OnlineUsers:     len(users),
		ConnectionCount: len(subs),
		Protocols:       protocols,
		Users:           users,
		Subscribers:     subs,
	}
}

// Kick forcefully disconnects matching subscribers (by clientID and/or userID within tenantID;
// pass tenantID < 0 with a non-empty clientID to match across tenants for admin actions).
func (h *Hub) Kick(tenantID, userID int, clientID string) int {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" && userID <= 0 {
		return 0
	}

	type kickedEntry struct {
		sub   *Subscriber
		rooms []string
	}
	var kicked []kickedEntry

	h.mu.Lock()
	for id, sub := range h.subs {
		if tenantID >= 0 && sub.TenantID != tenantID {
			continue
		}
		if clientID != "" && sub.ID != clientID {
			continue
		}
		if userID > 0 && sub.UserID != userID {
			continue
		}
		delete(h.subs, id)
		kicked = append(kicked, kickedEntry{sub: sub, rooms: sub.roomTopics()})
	}
	h.mu.Unlock()

	for _, entry := range kicked {
		entry.sub.Close()
		for _, room := range entry.rooms {
			h.emitPresenceEvent("presence.leave", entry.sub, room)
		}
	}
	return len(kicked)
}
