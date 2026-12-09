package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pfnet"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

// inboundMessageInput is the normalized internal payload for ingesting any inbound/synced message.
type inboundMessageInput struct {
	ConvNo           string
	ExternalPeer     string
	ExternalThreadID string
	PeerName         string
	PeerAvatar       string
	ExternalMsgID    string
	Direction        string
	SenderType       string
	SenderID         string
	SenderName       string
	MsgType          string
	Text             string
	Media            map[string]any
	Raw              any
	Metadata         map[string]any
	SkipForward      bool
}

type outboundSendInput struct {
	MsgType    string         `json:"msgType"`
	Text       string         `json:"text"`
	Media      map[string]any `json:"media"`
	Card       map[string]any `json:"card"`
	SenderID   string         `json:"senderId"`
	SenderName string         `json:"senderName"`
	SenderType string         `json:"senderType"`
}

// normalizedForwardPayload is the canonical event pushed to RelayForwardRule targets (e.g. svc-desk).
type normalizedForwardPayload struct {
	EventType      string                 `json:"eventType"`
	TenantID       int                    `json:"tenantId"`
	ConvNo         string                 `json:"convNo"`
	ChannelCode    string                 `json:"channelCode"`
	ChannelKind    string                 `json:"channelKind"`
	ExternalPeerID string                 `json:"externalPeerId"`
	PeerName       string                 `json:"peerName"`
	Message        normalizedForwardMsg   `json:"message"`
}

type normalizedForwardMsg struct {
	ID            int64         `json:"id"`
	ExternalMsgID string        `json:"externalMsgId"`
	Direction     string        `json:"direction"`
	SenderType    string        `json:"senderType"`
	SenderName    string        `json:"senderName"`
	MsgType       string        `json:"msgType"`
	Text          string        `json:"text"`
	Media         pform.RawJSON `json:"media"`
	CreatedAt     time.Time     `json:"createdAt"`
}

type connectorEventEnvelope struct {
	EventID         any            `json:"eventId"`
	ID              any            `json:"id"`
	ExternalEventID string         `json:"externalEventId"`
	TenantID        int            `json:"tenantId"`
	AppKey          string         `json:"appKey"`
	Provider        string         `json:"provider"`
	EventType       string         `json:"eventType"`
	Payload         map[string]any `json:"payload"`
	Data            map[string]any `json:"data"`
	Raw             any            `json:"raw"`
}

func (e *connectorEventEnvelope) resolvedPayload() map[string]any {
	if len(e.Payload) > 0 {
		return e.Payload
	}
	if len(e.Data) > 0 {
		return e.Data
	}
	return map[string]any{}
}

func (e *connectorEventEnvelope) resolvedEventID() string {
	if s := strings.TrimSpace(e.ExternalEventID); s != "" {
		return s
	}
	if s := stringifyAny(e.EventID); s != "" {
		return s
	}
	return stringifyAny(e.ID)
}

type syncKFResult struct {
	ChannelCode    string `json:"channelCode"`
	ConnectAppKey  string `json:"connectAppKey"`
	Fetched        int    `json:"fetched"`
	Ingested       int    `json:"ingested"`
	Duplicates     int    `json:"duplicates"`
	Forwarded      int    `json:"forwarded"`
	PreviousCursor string `json:"previousCursor"`
	NextCursor     string `json:"nextCursor"`
	Pages          int    `json:"pages"`
}

// ── Conversation & Message Persistence ──────────────────────────────

func (s *server) findOrCreateConversation(
	tctx context.Context,
	ch *RelayChannel,
	externalPeerID, externalThreadID, peerName, peerAvatar string,
	metadata map[string]any,
) (*RelayConversation, error) {
	peerID := strings.TrimSpace(externalPeerID)
	if peerID == "" {
		return nil, errors.New("externalPeerId is required")
	}
	threadID := strings.TrimSpace(externalThreadID)

	existing, err := s.conversations.FirstWhere(
		tctx,
		"channel_code = ? AND external_peer_id = ? AND external_thread_id = ?",
		ch.ChannelCode, peerID, threadID,
	)
	if err == nil && existing != nil {
		updates := map[string]any{}
		if pn := strings.TrimSpace(peerName); pn != "" && pn != existing.PeerName {
			updates["peer_name"] = pn
			existing.PeerName = pn
		}
		if pa := strings.TrimSpace(peerAvatar); pa != "" && pa != existing.PeerAvatar {
			updates["peer_avatar"] = pa
			existing.PeerAvatar = pa
		}
		if len(metadata) > 0 {
			merged := parseJSONMap(existing.MetadataJSON)
			for k, v := range metadata {
				merged[k] = v
			}
			raw := marshalJSONObj(merged)
			updates["metadata_json"] = raw
			existing.MetadataJSON = raw
		}
		if len(updates) > 0 {
			updates["updated_at"] = time.Now().UTC()
			_ = s.conversations.Updates(tctx, existing.ID, updates)
		}
		return existing, nil
	}
	if err != nil && !pform.IsNotFound(err) {
		return nil, err
	}

	now := time.Now().UTC()
	conv := &RelayConversation{
		TenantID:         ch.TenantID,
		ConvNo:           generateConvNo(),
		ChannelCode:      ch.ChannelCode,
		Kind:             ch.Kind,
		ExternalPeerID:   peerID,
		ExternalThreadID: threadID,
		PeerName:         strings.TrimSpace(peerName),
		PeerAvatar:       strings.TrimSpace(peerAvatar),
		Status:           ConvStatusOpen,
		MetadataJSON:     marshalJSONObj(metadata),
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if conv.PeerName == "" {
		conv.PeerName = peerID
	}
	if err := s.conversations.Create(tctx, conv); err != nil {
		return nil, err
	}
	return conv, nil
}

func (s *server) ingestMessage(
	tctx context.Context,
	ch *RelayChannel,
	in inboundMessageInput,
) (*RelayMessage, bool, []RelayForwardLog, error) {
	if ch == nil {
		return nil, false, nil, errors.New("channel is required")
	}
	extMsgID := strings.TrimSpace(in.ExternalMsgID)
	if extMsgID != "" {
		existing, err := s.messages.FirstWhere(tctx, "channel_code = ? AND external_msg_id = ?", ch.ChannelCode, extMsgID)
		if err == nil && existing != nil {
			return existing, true, nil, nil
		}
		if err != nil && !pform.IsNotFound(err) {
			return nil, false, nil, err
		}
	}

	var (
		conv *RelayConversation
		err  error
	)
	if strings.TrimSpace(in.ConvNo) != "" {
		conv, err = s.conversations.FirstWhere(tctx, "conv_no = ?", strings.TrimSpace(in.ConvNo))
		if err != nil {
			return nil, false, nil, err
		}
	} else {
		conv, err = s.findOrCreateConversation(tctx, ch, in.ExternalPeer, in.ExternalThreadID, in.PeerName, in.PeerAvatar, in.Metadata)
		if err != nil {
			return nil, false, nil, err
		}
	}

	direction := in.Direction
	if direction == "" {
		direction = DirectionInbound
	}
	senderType := in.SenderType
	if senderType == "" {
		if direction == DirectionOutbound {
			senderType = SenderAgent
		} else if direction == DirectionSystem {
			senderType = SenderSystem
		} else {
			senderType = SenderCustomer
		}
	}
	msgType := NormalizeMsgType(in.MsgType)

	// Optional media archival via svc-file when configured and inline base64 payload is provided.
	mediaMap := in.Media
	if len(mediaMap) > 0 {
		mediaMap = s.maybeArchiveMedia(tctx, mediaMap)
	}

	now := time.Now().UTC()
	deliveryStatus := DeliveryReceived
	if direction == DirectionOutbound {
		deliveryStatus = DeliverySent
	}
	msg := &RelayMessage{
		TenantID:       ch.TenantID,
		ConvNo:         conv.ConvNo,
		ChannelCode:    ch.ChannelCode,
		Direction:      direction,
		ExternalMsgID:  extMsgID,
		SenderType:     senderType,
		SenderID:       strings.TrimSpace(in.SenderID),
		SenderName:     strings.TrimSpace(in.SenderName),
		MsgType:        msgType,
		TextContent:    in.Text,
		MediaJSON:      marshalJSONObj(mediaMap),
		RawJSON:        marshalJSONObj(in.Raw),
		DeliveryStatus: deliveryStatus,
		CreatedAt:      now,
	}
	if msg.SenderName == "" {
		msg.SenderName = conv.PeerName
	}

	if err := s.messages.Create(tctx, msg); err != nil {
		if extMsgID != "" && pform.IsUniqueViolation(err) {
			existing, fErr := s.messages.FirstWhere(tctx, "channel_code = ? AND external_msg_id = ?", ch.ChannelCode, extMsgID)
			if fErr == nil && existing != nil {
				return existing, true, nil, nil
			}
			return msg, true, nil, nil
		}
		return nil, false, nil, err
	}

	preview := in.Text
	if strings.TrimSpace(preview) == "" {
		preview = "[" + msgType + "]"
	}
	unread := conv.UnreadCount
	if direction == DirectionInbound {
		unread++
	}
	convUpdates := map[string]any{
		"last_msg_preview": truncatePreview(preview, 120),
		"last_msg_at":      now,
		"unread_count":     unread,
		"updated_at":       now,
	}
	if conv.Status == ConvStatusClosed && direction == DirectionInbound {
		convUpdates["status"] = ConvStatusOpen
		conv.Status = ConvStatusOpen
	}
	_ = s.conversations.Updates(tctx, conv.ID, convUpdates)
	conv.LastMsgPreview = truncatePreview(preview, 120)
	conv.LastMsgAt = &now
	conv.UnreadCount = unread

	// Publish to svc-realtime (best-effort).
	eventName := "message." + direction
	s.publishRealtimeMessage(tctx, ch, conv, msg, eventName)

	// Trigger forward rules for inbound messages (or non-skipped events).
	var fwdLogs []RelayForwardLog
	if !in.SkipForward && direction == DirectionInbound {
		fwdLogs = s.forwardMessage(tctx, ch, conv, msg, "message.inbound")
		if ch.Kind == KindLiveChat || ch.Kind == KindSandbox {
			go s.bridgeInboundToFeishu(ch.TenantID, ch, conv, msg)
		}
	}

	return msg, false, fwdLogs, nil
}

// ── Connector Event Dispatch ────────────────────────────────────────

func (s *server) processConnectorEvent(tctx context.Context, tenantID int, ev connectorEventEnvelope) (map[string]any, error) {
	provider := strings.ToLower(strings.TrimSpace(ev.Provider))
	appKey := strings.TrimSpace(ev.AppKey)
	eventType := strings.TrimSpace(ev.EventType)
	payload := ev.resolvedPayload()

	switch provider {
	case "wecom", KindWeChatKF:
		evLower := strings.ToLower(eventType)
		payloadEvent := strings.ToLower(strFromMap(payload, "Event", "event", "eventType"))
		if strings.Contains(evLower, "kf_msg_or_event") || strings.Contains(payloadEvent, "kf_msg_or_event") {
			openKfID := strFromMap(payload, "OpenKfId", "open_kfid", "openKfId")
			syncTok := strFromMap(payload, "Token", "token")
			channels, err := s.findChannelsForConnectApp(tctx, KindWeChatKF, appKey, openKfID)
			if err != nil {
				return nil, err
			}
			results := make([]syncKFResult, 0, len(channels))
			for i := range channels {
				res, sErr := s.syncWechatKF(tctx, &channels[i], syncTok)
				if sErr != nil {
					return nil, sErr
				}
				results = append(results, *res)
			}
			return map[string]any{
				"ok":       true,
				"provider": provider,
				"action":   "sync_wechat_kf",
				"synced":   len(results),
				"results":  results,
			}, nil
		}
		return map[string]any{
			"ok":       true,
			"provider": provider,
			"ignored":  true,
			"reason":   "non-kf wecom event: " + eventType,
		}, nil

	case KindFeishu:
		in, ok := normalizeFeishuEvent(ev, payload)
		if !ok {
			return map[string]any{"ok": true, "provider": provider, "ignored": true, "reason": "non-message feishu event"}, nil
		}
		ch, err := s.findSingleChannelForEvent(tctx, KindFeishu, appKey, "")
		if err != nil {
			return nil, err
		}
		msg, dup, fwdLogs, err := s.ingestMessage(tctx, ch, in)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"ok":          true,
			"provider":    provider,
			"channelCode": ch.ChannelCode,
			"convNo":      msg.ConvNo,
			"duplicate":   dup,
			"message":     msg,
			"forwardLogs": fwdLogs,
		}, nil

	case KindDiscord:
		in, ok := normalizeDiscordEvent(ev, payload)
		if !ok {
			return map[string]any{"ok": true, "provider": provider, "ignored": true, "reason": "non-message discord event"}, nil
		}
		ch, err := s.findSingleChannelForEvent(tctx, KindDiscord, appKey, "")
		if err != nil {
			return nil, err
		}
		msg, dup, fwdLogs, err := s.ingestMessage(tctx, ch, in)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"ok":          true,
			"provider":    provider,
			"channelCode": ch.ChannelCode,
			"convNo":      msg.ConvNo,
			"duplicate":   dup,
			"message":     msg,
			"forwardLogs": fwdLogs,
		}, nil

	case KindSandbox, KindWebhook, "":
		channelCodeHint := strFromMap(payload, "channelCode", "channel_code")
		kindHint := provider
		if kindHint == "" {
			kindHint = KindSandbox
		}
		ch, err := s.findSingleChannelForEvent(tctx, kindHint, appKey, channelCodeHint)
		if err != nil {
			return nil, err
		}
		in := normalizeGenericEvent(ev, payload)
		msg, dup, fwdLogs, err := s.ingestMessage(tctx, ch, in)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"ok":          true,
			"provider":    provider,
			"channelCode": ch.ChannelCode,
			"convNo":      msg.ConvNo,
			"duplicate":   dup,
			"message":     msg,
			"forwardLogs": fwdLogs,
		}, nil

	default:
		return nil, fmt.Errorf("unsupported connector provider %q", provider)
	}
}

func (s *server) findChannelsForConnectApp(tctx context.Context, kind, appKey, extAccountID string) ([]RelayChannel, error) {
	channels, err := s.channels.All(tctx, func(q *gorm.DB) *gorm.DB {
		q = q.Where("kind = ? AND enabled = ?", kind, true)
		if appKey != "" {
			q = q.Where("connect_app_key = ?", appKey)
		}
		return q.Order("id ASC")
	})
	if err != nil {
		return nil, err
	}
	if extAccountID != "" {
		filtered := make([]RelayChannel, 0, len(channels))
		for _, ch := range channels {
			if ch.ExternalAccountID == "" || ch.ExternalAccountID == extAccountID {
				filtered = append(filtered, ch)
			}
		}
		if len(filtered) > 0 {
			return filtered, nil
		}
	}
	if len(channels) == 0 {
		return nil, fmt.Errorf("no enabled %s channel bound to connect app %q", kind, appKey)
	}
	return channels, nil
}

func (s *server) findSingleChannelForEvent(tctx context.Context, kind, appKey, channelCodeHint string) (*RelayChannel, error) {
	if channelCodeHint != "" {
		if ch, err := s.channels.FirstWhere(tctx, "channel_code = ? AND enabled = ?", strings.ToLower(channelCodeHint), true); err == nil && ch != nil {
			return ch, nil
		}
	}
	if appKey != "" {
		if ch, err := s.channels.FirstWhere(tctx, "kind = ? AND connect_app_key = ? AND enabled = ?", kind, appKey, true); err == nil && ch != nil {
			return ch, nil
		}
		if ch, err := s.channels.FirstWhere(tctx, "connect_app_key = ? AND enabled = ?", appKey, true); err == nil && ch != nil {
			return ch, nil
		}
	}
	ch, err := s.channels.FirstWhere(tctx, "kind = ? AND enabled = ?", kind, true)
	if err != nil {
		return nil, fmt.Errorf("no enabled %s channel found (appKey=%q)", kind, appKey)
	}
	return ch, nil
}

// ── WeChat KF Sync (/cgi-bin/kf/sync_msg via svc-connect proxy) ─────

func (s *server) syncWechatKF(tctx context.Context, ch *RelayChannel, eventToken string) (*syncKFResult, error) {
	if ch == nil {
		return nil, errors.New("channel not found")
	}
	if ch.Kind != KindWeChatKF {
		return nil, fmt.Errorf("channel %q has kind %q, expected wechat_kf", ch.ChannelCode, ch.Kind)
	}
	if strings.TrimSpace(ch.ConnectAppKey) == "" {
		return nil, fmt.Errorf("wechat_kf channel %q has no connectAppKey configured", ch.ChannelCode)
	}

	res := &syncKFResult{
		ChannelCode:    ch.ChannelCode,
		ConnectAppKey:  ch.ConnectAppKey,
		PreviousCursor: ch.CursorToken,
		NextCursor:     ch.CursorToken,
	}

	cursor := ch.CursorToken
	for page := 0; page < 10; page++ {
		body := map[string]any{
			"limit": 100,
		}
		if cursor != "" {
			body["cursor"] = cursor
		}
		if ch.ExternalAccountID != "" {
			body["open_kfid"] = ch.ExternalAccountID
		}
		if page == 0 && strings.TrimSpace(eventToken) != "" {
			body["token"] = strings.TrimSpace(eventToken)
		}

		rawBody, err := s.callConnectProxy(tctx, ch.ConnectAppKey, map[string]any{
			"method":   http.MethodPost,
			"path":     "/cgi-bin/kf/sync_msg",
			"body":     body,
			"authMode": "query:access_token",
		})
		if err != nil {
			return nil, fmt.Errorf("sync_msg via svc-connect failed: %w", err)
		}

		var syncResp struct {
			ErrCode    int              `json:"errcode"`
			ErrMsg     string           `json:"errmsg"`
			NextCursor string           `json:"next_cursor"`
			HasMore    int              `json:"has_more"`
			MsgList    []map[string]any `json:"msg_list"`
		}
		if err := json.Unmarshal(rawBody, &syncResp); err != nil {
			return nil, fmt.Errorf("decode kf sync_msg body: %w", err)
		}
		if syncResp.ErrCode != 0 {
			return nil, fmt.Errorf("wechat kf sync_msg errcode=%d errmsg=%s", syncResp.ErrCode, syncResp.ErrMsg)
		}

		res.Pages++
		res.Fetched += len(syncResp.MsgList)

		for _, item := range syncResp.MsgList {
			in := parseWeChatKFMessage(item)
			if in.ExternalPeer == "" && in.ExternalMsgID == "" {
				continue
			}
			_, dup, fwdLogs, iErr := s.ingestMessage(tctx, ch, in)
			if iErr != nil {
				return nil, iErr
			}
			if dup {
				res.Duplicates++
			} else {
				res.Ingested++
				res.Forwarded += len(fwdLogs)
			}
		}

		nextCur := strings.TrimSpace(syncResp.NextCursor)
		if nextCur != "" {
			res.NextCursor = nextCur
		}
		if syncResp.HasMore != 1 || nextCur == "" || nextCur == cursor {
			cursor = nextCur
			break
		}
		cursor = nextCur
	}

	now := time.Now().UTC()
	updates := map[string]any{
		"last_sync_at": now,
		"updated_at":   now,
	}
	if res.NextCursor != "" && res.NextCursor != ch.CursorToken {
		updates["cursor_token"] = res.NextCursor
		ch.CursorToken = res.NextCursor
	}
	ch.LastSyncAt = &now
	_ = s.channels.Updates(tctx, ch.ID, updates)

	return res, nil
}

func parseWeChatKFMessage(item map[string]any) inboundMessageInput {
	msgID := strFromMap(item, "msgid", "msg_id")
	extUser := strFromMap(item, "external_userid", "externalUserId")
	servicer := strFromMap(item, "servicer_userid")
	openKfID := strFromMap(item, "open_kfid")
	rawType := strings.ToLower(strFromMap(item, "msgtype"))

	origin := intFromAny(item["origin"])
	direction := DirectionInbound
	senderType := SenderCustomer
	senderID := extUser
	switch origin {
	case 4:
		direction = DirectionSystem
		senderType = SenderSystem
	case 5:
		direction = DirectionOutbound
		senderType = SenderAgent
		if servicer != "" {
			senderID = servicer
		}
	}

	text := ""
	media := map[string]any{}
	msgType := NormalizeMsgType(rawType)
	switch rawType {
	case "text":
		if m, ok := item["text"].(map[string]any); ok {
			text = strFromMap(m, "content")
		}
	case "image":
		msgType = MsgTypeImage
		if m, ok := item["image"].(map[string]any); ok {
			media = m
			text = "[图片]"
		}
	case "file":
		msgType = MsgTypeFile
		if m, ok := item["file"].(map[string]any); ok {
			media = m
			text = "[文件]"
		}
	case "voice":
		msgType = MsgTypeFile
		if m, ok := item["voice"].(map[string]any); ok {
			media = m
			text = "[语音]"
		}
	case "video":
		msgType = MsgTypeFile
		if m, ok := item["video"].(map[string]any); ok {
			media = m
			text = "[视频]"
		}
	case "link":
		msgType = MsgTypeCard
		if m, ok := item["link"].(map[string]any); ok {
			media = m
			text = strFromMap(m, "title", "url")
		}
	case "event":
		msgType = MsgTypeEvent
		if m, ok := item["event"].(map[string]any); ok {
			media = m
			evType := strFromMap(m, "event_type")
			text = "[事件:" + evType + "]"
			if extUser == "" {
				extUser = strFromMap(m, "external_userid")
			}
		}
	default:
		text = strFromMap(item, "content", "text")
	}

	if extUser == "" {
		extUser = openKfID
	}
	if senderID == "" {
		senderID = extUser
	}

	return inboundMessageInput{
		ExternalPeer:  extUser,
		PeerName:      extUser,
		ExternalMsgID: msgID,
		Direction:     direction,
		SenderType:    senderType,
		SenderID:      senderID,
		SenderName:    senderID,
		MsgType:       msgType,
		Text:          text,
		Media:         media,
		Raw:           item,
		Metadata: map[string]any{
			"openKfId": openKfID,
			"origin":   origin,
		},
	}
}

// ── Feishu / Discord / Generic Normalizers ──────────────────────────

func normalizeFeishuEvent(ev connectorEventEnvelope, payload map[string]any) (inboundMessageInput, bool) {
	evMap := payload
	if nested, ok := payload["event"].(map[string]any); ok && len(nested) > 0 {
		evMap = nested
	}
	msgMap, _ := evMap["message"].(map[string]any)
	if len(msgMap) == 0 && !strings.Contains(strings.ToLower(ev.EventType), "message") {
		return inboundMessageInput{}, false
	}

	senderID := ""
	senderName := ""
	if sender, ok := evMap["sender"].(map[string]any); ok {
		if sid, ok := sender["sender_id"].(map[string]any); ok {
			senderID = strFromMap(sid, "open_id", "user_id", "union_id")
		}
		if senderID == "" {
			senderID = strFromMap(sender, "open_id", "user_id", "id")
		}
		senderName = strFromMap(sender, "name", "sender_name")
	}
	if senderID == "" {
		senderID = strFromMap(evMap, "open_id", "user_id", "sender_id")
	}

	chatID := strFromMap(msgMap, "chat_id", "chatId")
	if chatID == "" {
		chatID = strFromMap(evMap, "chat_id", "chatId")
	}
	messageID := strFromMap(msgMap, "message_id", "messageId")
	if messageID == "" {
		messageID = ev.resolvedEventID()
	}
	rawMsgType := strFromMap(msgMap, "message_type", "msg_type")
	rawContent := strFromMap(msgMap, "content")

	text := rawContent
	media := map[string]any{}
	if strings.HasPrefix(strings.TrimSpace(rawContent), "{") {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(rawContent), &parsed); err == nil {
			if t := strFromMap(parsed, "text"); t != "" {
				text = t
			} else if img := strFromMap(parsed, "image_key"); img != "" {
				media["imageKey"] = img
				text = "[图片]"
			} else if fk := strFromMap(parsed, "file_key"); fk != "" {
				media["fileKey"] = fk
				media["fileName"] = strFromMap(parsed, "file_name")
				text = "[文件:" + strFromMap(parsed, "file_name") + "]"
			} else {
				media = parsed
			}
		}
	}

	peerID := senderID
	if peerID == "" {
		peerID = chatID
	}
	if senderName == "" {
		senderName = peerID
	}

	return inboundMessageInput{
		ExternalPeer:     peerID,
		ExternalThreadID: chatID,
		PeerName:         senderName,
		ExternalMsgID:    messageID,
		Direction:        DirectionInbound,
		SenderType:       SenderCustomer,
		SenderID:         peerID,
		SenderName:       senderName,
		MsgType:          NormalizeMsgType(rawMsgType),
		Text:             strings.TrimSpace(text),
		Media:            media,
		Raw:              payload,
		Metadata: map[string]any{
			"chatId":   chatID,
			"chatType": strFromMap(msgMap, "chat_type"),
		},
	}, true
}

func normalizeDiscordEvent(ev connectorEventEnvelope, payload map[string]any) (inboundMessageInput, bool) {
	dMap := payload
	if nested, ok := payload["d"].(map[string]any); ok && len(nested) > 0 {
		dMap = nested
	}
	evLower := strings.ToLower(ev.EventType)
	isMessage := evLower == "message_create" || strings.Contains(evLower, "message") || strings.Contains(evLower, "interaction")
	if !isMessage && strFromMap(dMap, "content") == "" && dMap["author"] == nil {
		return inboundMessageInput{}, false
	}

	var authorMap map[string]any
	if a, ok := dMap["author"].(map[string]any); ok {
		authorMap = a
	} else if m, ok := dMap["member"].(map[string]any); ok {
		if u, ok := m["user"].(map[string]any); ok {
			authorMap = u
		}
	} else if u, ok := dMap["user"].(map[string]any); ok {
		authorMap = u
	}

	authorID := strFromMap(authorMap, "id")
	authorName := strFromMap(authorMap, "global_name", "username")
	channelID := strFromMap(dMap, "channel_id", "channelId")
	msgID := strFromMap(dMap, "id")
	if msgID == "" {
		msgID = ev.resolvedEventID()
	}
	content := strFromMap(dMap, "content")
	if content == "" {
		if dataMap, ok := dMap["data"].(map[string]any); ok {
			cmdName := strFromMap(dataMap, "name")
			if cmdName != "" {
				content = "/" + cmdName
			}
		}
	}

	media := map[string]any{}
	msgType := MsgTypeText
	if atts, ok := dMap["attachments"].([]any); ok && len(atts) > 0 {
		media["attachments"] = atts
		if content == "" {
			msgType = MsgTypeFile
			content = "[附件]"
		}
	}

	peerID := authorID
	if peerID == "" {
		peerID = channelID
	}
	if authorName == "" {
		authorName = peerID
	}

	return inboundMessageInput{
		ExternalPeer:     peerID,
		ExternalThreadID: channelID,
		PeerName:         authorName,
		ExternalMsgID:    msgID,
		Direction:        DirectionInbound,
		SenderType:       SenderCustomer,
		SenderID:         peerID,
		SenderName:       authorName,
		MsgType:          msgType,
		Text:             content,
		Media:            media,
		Raw:              payload,
		Metadata: map[string]any{
			"channelId": channelID,
			"guildId":   strFromMap(dMap, "guild_id", "guildId"),
		},
	}, true
}

func normalizeGenericEvent(ev connectorEventEnvelope, payload map[string]any) inboundMessageInput {
	peerID := strFromMap(payload, "externalPeerId", "external_peer_id", "peerId", "visitorId", "senderId", "from")
	if peerID == "" {
		peerID = "anonymous"
	}
	threadID := strFromMap(payload, "externalThreadId", "external_thread_id", "threadId", "chatId", "channelId")
	peerName := strFromMap(payload, "peerName", "peer_name", "senderName", "visitorName")
	if peerName == "" {
		peerName = peerID
	}
	extMsgID := strFromMap(payload, "externalMsgId", "external_msg_id", "msgId", "messageId")
	if extMsgID == "" {
		extMsgID = ev.resolvedEventID()
	}
	text := strFromMap(payload, "text", "content", "message", "body")
	msgType := NormalizeMsgType(strFromMap(payload, "msgType", "msg_type", "type"))
	media, _ := payload["media"].(map[string]any)
	metadata, _ := payload["metadata"].(map[string]any)

	return inboundMessageInput{
		ExternalPeer:     peerID,
		ExternalThreadID: threadID,
		PeerName:         peerName,
		ExternalMsgID:    extMsgID,
		Direction:        DirectionInbound,
		SenderType:       SenderCustomer,
		SenderID:         peerID,
		SenderName:       peerName,
		MsgType:          msgType,
		Text:             text,
		Media:            media,
		Raw:              payload,
		Metadata:         metadata,
	}
}

// ── Outbound Dispatch ───────────────────────────────────────────────

func (s *server) sendOutboundMessage(
	tctx context.Context,
	ch *RelayChannel,
	conv *RelayConversation,
	in outboundSendInput,
) (*RelayMessage, map[string]any, error) {
	msgType := NormalizeMsgType(in.MsgType)
	senderType := strings.TrimSpace(in.SenderType)
	if senderType == "" {
		senderType = SenderAgent
	}
	senderName := strings.TrimSpace(in.SenderName)
	if senderName == "" {
		senderName = "客服"
	}
	mediaPayload := in.Media
	if len(in.Card) > 0 {
		if mediaPayload == nil {
			mediaPayload = map[string]any{}
		}
		mediaPayload["card"] = in.Card
		if in.MsgType == "" {
			msgType = MsgTypeCard
		}
	}

	now := time.Now().UTC()
	msg := &RelayMessage{
		TenantID:       ch.TenantID,
		ConvNo:         conv.ConvNo,
		ChannelCode:    ch.ChannelCode,
		Direction:      DirectionOutbound,
		SenderType:     senderType,
		SenderID:       strings.TrimSpace(in.SenderID),
		SenderName:     senderName,
		MsgType:        msgType,
		TextContent:    in.Text,
		MediaJSON:      marshalJSONObj(mediaPayload),
		RawJSON:        pform.RawJSON(`{}`),
		DeliveryStatus: DeliverySent,
		CreatedAt:      now,
	}
	if err := s.messages.Create(tctx, msg); err != nil {
		return nil, nil, err
	}

	var (
		dispatchMeta map[string]any
		dispatchErr  error
	)

	switch ch.Kind {
	case KindWeChatKF:
		dispatchMeta, dispatchErr = s.dispatchWeChatKF(tctx, ch, conv, msgType, in)
	case KindFeishu:
		dispatchMeta, dispatchErr = s.dispatchFeishu(tctx, ch, conv, msgType, in)
	case KindDiscord:
		dispatchMeta, dispatchErr = s.dispatchDiscord(tctx, ch, conv, msgType, in)
	case KindLiveChat:
		s.publishRealtimeMessage(tctx, ch, conv, msg, "message.outbound")
		dispatchMeta = map[string]any{"realtimeTopic": "livechat:" + conv.ConvNo}
	case KindWebhook:
		dispatchMeta, dispatchErr = s.dispatchOutboundWebhook(tctx, ch, conv, msg)
	case KindSandbox:
		s.publishRealtimeMessage(tctx, ch, conv, msg, "message.outbound")
		dispatchMeta = map[string]any{"sandbox": true, "realtimeTopic": "livechat:" + conv.ConvNo}
	default:
		dispatchErr = fmt.Errorf("unsupported channel kind %q", ch.Kind)
	}

	if dispatchErr != nil {
		msg.DeliveryStatus = DeliveryFailed
		msg.ErrorMsg = dispatchErr.Error()
		_ = s.messages.Updates(tctx, msg.ID, map[string]any{
			"delivery_status": DeliveryFailed,
			"error_msg":       dispatchErr.Error(),
		})
	} else if len(dispatchMeta) > 0 {
		msg.RawJSON = marshalJSONObj(dispatchMeta)
		_ = s.messages.Updates(tctx, msg.ID, map[string]any{
			"raw_json": msg.RawJSON,
		})
	}

	preview := in.Text
	if strings.TrimSpace(preview) == "" {
		preview = "[" + msgType + "]"
	}
	_ = s.conversations.Updates(tctx, conv.ID, map[string]any{
		"last_msg_preview": truncatePreview(preview, 120),
		"last_msg_at":      now,
		"unread_count":     0,
		"updated_at":       now,
	})

	if ch.Kind != KindLiveChat && ch.Kind != KindSandbox {
		s.publishRealtimeMessage(tctx, ch, conv, msg, "message.outbound")
	} else if strFromMap(in.Media, "source") != "feishu" {
		go s.mirrorOutboundToFeishu(ch.TenantID, conv, senderName, in.Text)
	}

	return msg, dispatchMeta, dispatchErr
}

func (s *server) dispatchWeChatKF(ctx context.Context, ch *RelayChannel, conv *RelayConversation, msgType string, in outboundSendInput) (map[string]any, error) {
	if strings.TrimSpace(ch.ConnectAppKey) == "" {
		return nil, errors.New("wechat_kf channel missing connectAppKey")
	}
	kfBody := map[string]any{
		"touser":    conv.ExternalPeerID,
		"open_kfid": ch.ExternalAccountID,
		"msgtype":   "text",
		"text":      map[string]any{"content": in.Text},
	}
	switch msgType {
	case MsgTypeImage:
		if mid := strFromMap(in.Media, "media_id", "mediaId"); mid != "" {
			delete(kfBody, "text")
			kfBody["msgtype"] = "image"
			kfBody["image"] = map[string]any{"media_id": mid}
		}
	case MsgTypeFile:
		if mid := strFromMap(in.Media, "media_id", "mediaId"); mid != "" {
			delete(kfBody, "text")
			kfBody["msgtype"] = "file"
			kfBody["file"] = map[string]any{"media_id": mid}
		}
	case MsgTypeCard:
		if len(in.Card) > 0 {
			delete(kfBody, "text")
			kfBody["msgtype"] = "link"
			kfBody["link"] = in.Card
		}
	}

	raw, err := s.callConnectProxy(ctx, ch.ConnectAppKey, map[string]any{
		"method":   http.MethodPost,
		"path":     "/cgi-bin/kf/send_msg",
		"body":     kfBody,
		"authMode": "query:access_token",
	})
	if err != nil {
		return nil, err
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	if ec := intFromAny(out["errcode"]); ec != 0 {
		return out, fmt.Errorf("wechat kf send_msg errcode=%d errmsg=%s", ec, strFromMap(out, "errmsg"))
	}
	return out, nil
}

func (s *server) dispatchFeishu(ctx context.Context, ch *RelayChannel, conv *RelayConversation, msgType string, in outboundSendInput) (map[string]any, error) {
	if strings.TrimSpace(ch.ConnectAppKey) == "" {
		return nil, errors.New("feishu channel missing connectAppKey")
	}
	recvType := "open_id"
	recvID := conv.ExternalPeerID
	if strings.TrimSpace(conv.ExternalThreadID) != "" {
		recvType = "chat_id"
		recvID = conv.ExternalThreadID
	}

	feishuMsgType := "text"
	var content any = map[string]any{"text": in.Text}
	if msgType == MsgTypeCard && len(in.Card) > 0 {
		feishuMsgType = "interactive"
		content = in.Card
	} else if msgType == MsgTypeImage && strFromMap(in.Media, "image_key", "imageKey") != "" {
		feishuMsgType = "image"
		content = map[string]any{"image_key": strFromMap(in.Media, "image_key", "imageKey")}
	}
	contentBytes, _ := json.Marshal(content)

	actionPath := s.connectEndpoint(ctx, "/api/connect/apps/"+url.PathEscape(ch.ConnectAppKey)+"/actions/feishu-message")
	var resp map[string]any
	err := s.pfc.DoJSON(ctx, http.MethodPost, actionPath, map[string]any{
		"receive_id_type": recvType,
		"receive_id":      recvID,
		"msg_type":        feishuMsgType,
		"content":         string(contentBytes),
	}, &resp)
	return resp, err
}

func (s *server) dispatchDiscord(ctx context.Context, ch *RelayChannel, conv *RelayConversation, msgType string, in outboundSendInput) (map[string]any, error) {
	if strings.TrimSpace(ch.ConnectAppKey) == "" {
		return nil, errors.New("discord channel missing connectAppKey")
	}
	channelID := conv.ExternalThreadID
	if strings.TrimSpace(channelID) == "" {
		channelID = conv.ExternalPeerID
	}
	body := map[string]any{
		"channel_id": channelID,
		"content":    in.Text,
	}
	if msgType == MsgTypeCard && len(in.Card) > 0 {
		body["embeds"] = []any{in.Card}
	}

	actionPath := s.connectEndpoint(ctx, "/api/connect/apps/"+url.PathEscape(ch.ConnectAppKey)+"/actions/discord-message")
	var resp map[string]any
	err := s.pfc.DoJSON(ctx, http.MethodPost, actionPath, body, &resp)
	return resp, err
}

func (s *server) dispatchOutboundWebhook(ctx context.Context, ch *RelayChannel, conv *RelayConversation, msg *RelayMessage) (map[string]any, error) {
	cfgMap := ch.ConfigMap()
	outboundURL := strFromMap(cfgMap, "outboundUrl", "outbound_url", "webhookUrl")
	if outboundURL == "" {
		return nil, errors.New("webhook channel missing config.outboundUrl")
	}
	if err := pfnet.ValidateExternalURL(outboundURL); err != nil {
		return nil, fmt.Errorf("invalid outbound webhook URL: %w", err)
	}
	payload := map[string]any{
		"eventType":      "message.outbound",
		"tenantId":       ch.TenantID,
		"convNo":         conv.ConvNo,
		"channelCode":    ch.ChannelCode,
		"channelKind":    ch.Kind,
		"externalPeerId": conv.ExternalPeerID,
		"message":        msg,
	}
	raw, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, outboundURL, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	if sec := strFromMap(cfgMap, "outboundSecret", "secret"); sec != "" {
		req.Header.Set("X-Relay-Signature", "sha256="+computeHMACSHA256Hex(sec, raw))
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("outbound webhook HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return map[string]any{"httpStatus": resp.StatusCode}, nil
}

// ── svc-connect / svc-realtime / svc-file Helpers ───────────────────

func (s *server) connectEndpoint(ctx context.Context, relPath string) string {
	cfg := s.cfg.Resolve(ctx)
	if cfg.ConnectURL != "" {
		return cfg.ConnectURL + relPath
	}
	return relPath
}

func (s *server) callConnectProxy(ctx context.Context, appKey string, proxyReq map[string]any) (json.RawMessage, error) {
	if s.pfc == nil {
		return nil, errors.New("pfclient not configured")
	}
	endpoint := s.connectEndpoint(ctx, "/api/connect/apps/"+url.PathEscape(appKey)+"/proxy")
	var wrapper struct {
		Status int             `json:"status"`
		Body   json.RawMessage `json:"body"`
	}
	var raw json.RawMessage
	if err := s.pfc.DoJSON(ctx, http.MethodPost, endpoint, proxyReq, &raw); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &wrapper); err == nil && len(wrapper.Body) > 0 {
		if wrapper.Status >= 400 {
			return wrapper.Body, fmt.Errorf("upstream proxy HTTP %d: %s", wrapper.Status, string(wrapper.Body))
		}
		return wrapper.Body, nil
	}
	return raw, nil
}

func (s *server) publishRealtimeMessage(ctx context.Context, ch *RelayChannel, conv *RelayConversation, msg *RelayMessage, event string) {
	if s.pfc == nil {
		return
	}
	cfg := s.cfg.Resolve(ctx)
	data := map[string]any{
		"convNo":      conv.ConvNo,
		"channelCode": ch.ChannelCode,
		"channelKind": ch.Kind,
		"message":     msg,
	}
	publishOne := func(topic string) {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		req := pfclient.RealtimePushRequest{
			TenantID: ch.TenantID,
			Topic:    topic,
			Event:    event,
			Data:     data,
		}
		if cfg.RealtimeURL != "" {
			_ = s.pfc.DoJSON(pctx, http.MethodPost, cfg.RealtimeURL+"/api/realtime/publish", req, nil)
		} else {
			_ = s.pfc.RealtimePush(pctx, req)
		}
	}

	if ch.Kind == KindLiveChat || ch.Kind == KindSandbox {
		publishOne("livechat:" + conv.ConvNo)
	}
	publishOne(fmt.Sprintf("relay:tenant:%d", ch.TenantID))
}

func (s *server) maybeArchiveMedia(ctx context.Context, media map[string]any) map[string]any {
	if s.pfc == nil || len(media) == 0 {
		return media
	}
	cfg := s.cfg.Resolve(ctx)
	if !cfg.ArchiveMedia {
		return media
	}
	b64 := strFromMap(media, "base64", "dataBase64")
	if b64 == "" {
		return media
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(raw) == 0 {
		return media
	}
	filename := strFromMap(media, "filename", "name")
	if filename == "" {
		filename = fmt.Sprintf("relay_%d.bin", time.Now().UnixNano())
	}
	mime := strFromMap(media, "mime", "contentType")
	ticket, err := s.pfc.FileUploadBytes(ctx, filename, mime, raw, "private")
	if err != nil || ticket == nil {
		return media
	}
	cloned := make(map[string]any, len(media)+1)
	for k, v := range media {
		if k == "base64" || k == "dataBase64" {
			continue
		}
		cloned[k] = v
	}
	cloned["archivedFileId"] = ticket.FileID
	return cloned
}

// ── Forward Rule Engine ─────────────────────────────────────────────

func isRelativeRelayGatewayPath(raw string) bool {
	s := strings.TrimSpace(raw)
	return strings.HasPrefix(s, "/api/") && !strings.HasPrefix(s, "//") && !strings.HasPrefix(s, `/\`) && !strings.ContainsAny(s, "\r\n\t\\")
}

func (s *server) forwardMessage(
	tctx context.Context,
	ch *RelayChannel,
	conv *RelayConversation,
	msg *RelayMessage,
	eventType string,
) []RelayForwardLog {
	rules, err := s.rules.All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("enabled = ?", true).Order("priority ASC, id ASC")
	})
	if err != nil || len(rules) == 0 {
		return nil
	}

	payload := normalizedForwardPayload{
		EventType:      eventType,
		TenantID:       ch.TenantID,
		ConvNo:         conv.ConvNo,
		ChannelCode:    ch.ChannelCode,
		ChannelKind:    ch.Kind,
		ExternalPeerID: conv.ExternalPeerID,
		PeerName:       conv.PeerName,
		Message: normalizedForwardMsg{
			ID:            msg.ID,
			ExternalMsgID: msg.ExternalMsgID,
			Direction:     msg.Direction,
			SenderType:    msg.SenderType,
			SenderName:    msg.SenderName,
			MsgType:       msg.MsgType,
			Text:          msg.TextContent,
			Media:         ensureJSONObj(msg.MediaJSON),
			CreatedAt:     msg.CreatedAt,
		},
	}
	rawBody, _ := json.Marshal(payload)
	cfg := s.cfg.Resolve(tctx)

	logs := make([]RelayForwardLog, 0, len(rules))
	for i := range rules {
		rule := &rules[i]
		if !matchChannelPattern(rule.ChannelPattern, ch.ChannelCode, ch.Kind) {
			continue
		}
		if !matchEventType(rule.EventType, eventType) {
			continue
		}

		fl := RelayForwardLog{
			TenantID:  ch.TenantID,
			RuleID:    rule.ID,
			ConvNo:    conv.ConvNo,
			MsgID:     msg.ID,
			TargetURL: rule.TargetURL,
			Status:    "failed",
			CreatedAt: time.Now().UTC(),
		}

		targetURL := strings.TrimSpace(rule.TargetURL)
		if isRelativeRelayGatewayPath(targetURL) {
			if s.pfc == nil {
				fl.ErrorMsg = "pfclient not configured for internal gateway forward"
				_ = s.forwardLogs.Create(tctx, &fl)
				logs = append(logs, fl)
				continue
			}
			doErr := s.pfc.DoJSON(tctx, http.MethodPost, targetURL, payload, nil)
			if doErr == nil {
				fl.HTTPStatus = http.StatusOK
				fl.Status = "ok"
			} else {
				var apiErr *pfclient.APIError
				if errors.As(doErr, &apiErr) {
					fl.HTTPStatus = apiErr.StatusCode
				}
				fl.ErrorMsg = truncatePreview(doErr.Error(), 300)
			}
			_ = s.forwardLogs.Create(tctx, &fl)
			logs = append(logs, fl)
			continue
		}

		if err := pfnet.ValidateExternalURL(targetURL); err != nil {
			fl.ErrorMsg = truncatePreview(err.Error(), 300)
			_ = s.forwardLogs.Create(tctx, &fl)
			logs = append(logs, fl)
			continue
		}
		if strings.EqualFold(strings.TrimSpace(rule.AuthMode), AuthModeServiceToken) {
			fl.ErrorMsg = "refusing to send service_token to external URL"
			_ = s.forwardLogs.Create(tctx, &fl)
			logs = append(logs, fl)
			continue
		}

		req, rErr := http.NewRequestWithContext(tctx, http.MethodPost, targetURL, bytes.NewReader(rawBody))
		if rErr != nil {
			fl.ErrorMsg = rErr.Error()
			_ = s.forwardLogs.Create(tctx, &fl)
			logs = append(logs, fl)
			continue
		}
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		req.Header.Set("X-Relay-Event-Type", eventType)
		req.Header.Set("X-Relay-Channel-Code", ch.ChannelCode)
		req.Header.Set("X-Relay-Channel-Kind", ch.Kind)
		req.Header.Set("X-Relay-Conv-No", conv.ConvNo)

		if strings.EqualFold(strings.TrimSpace(rule.AuthMode), AuthModeHMAC) {
			ts := strconv.FormatInt(time.Now().Unix(), 10)
			req.Header.Set("X-Relay-Timestamp", ts)
			req.Header.Set("X-Relay-Signature", "sha256="+computeHMACSHA256Hex(cfg.ForwardHMACSecret, rawBody))
		}

		resp, doErr := s.httpClient.Do(req)
		if doErr != nil {
			fl.ErrorMsg = doErr.Error()
			_ = s.forwardLogs.Create(tctx, &fl)
			logs = append(logs, fl)
			continue
		}
		respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		resp.Body.Close()
		fl.HTTPStatus = resp.StatusCode
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			fl.Status = "ok"
		} else {
			fl.Status = "failed"
			fl.ErrorMsg = truncatePreview(string(respBytes), 300)
		}
		_ = s.forwardLogs.Create(tctx, &fl)
		logs = append(logs, fl)
	}
	return logs
}

// ── Small Pure Helpers ──────────────────────────────────────────────

func computeHMACSHA256Hex(secret string, data []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil))
}

func strFromMap(m map[string]any, keys ...string) string {
	if m == nil {
		return ""
	}
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			s := strings.TrimSpace(stringifyAny(v))
			if s != "" {
				return s
			}
		}
	}
	return ""
}

func stringifyAny(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case json.Number:
		return t.String()
	default:
		return fmt.Sprintf("%v", t)
	}
}

func intFromAny(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case int64:
		return int(t)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(t))
		return n
	default:
		return 0
	}
}
