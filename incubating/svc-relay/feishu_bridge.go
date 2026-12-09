package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
)

// feishuBridge manages direct Feishu OpenAPI token caching, event deduplication,
// and bidirectional Web LiveChat <-> Feishu Group Thread messaging.
type feishuBridge struct {
	mu           sync.Mutex
	httpClient   *http.Client
	tokenKey     string // appID + "|" + apiBase
	tenantToken  string
	tokenExpiry  time.Time
	botOpenID    string
	botName      string
	userNames    map[string]feishuCachedName
	seenEvents   map[string]time.Time
}

type feishuCachedName struct {
	name string
	exp  time.Time
}

func newFeishuBridge() *feishuBridge {
	// Feishu OpenAPI (open.feishu.cn) is domestic — always direct without overseas proxy.
	tr := &http.Transport{
		Proxy:               nil,
		MaxIdleConns:        16,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 8 * time.Second,
	}
	return &feishuBridge{
		httpClient: &http.Client{Timeout: 12 * time.Second, Transport: tr},
		userNames:  map[string]feishuCachedName{},
		seenEvents: map[string]time.Time{},
	}
}

func (fb *feishuBridge) markEventSeen(key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	now := time.Now()
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if exp, ok := fb.seenEvents[key]; ok && now.Before(exp) {
		return true
	}
	// Periodic cleanup when map grows.
	if len(fb.seenEvents) > 2000 {
		for k, v := range fb.seenEvents {
			if now.After(v) {
				delete(fb.seenEvents, k)
			}
		}
	}
	fb.seenEvents[key] = now.Add(15 * time.Minute)
	return false
}

func (fb *feishuBridge) getTenantAccessToken(ctx context.Context, cfg relayConfig) (string, error) {
	if cfg.FeishuAppID == "" || cfg.FeishuAppSecret == "" {
		return "", errors.New("feishu app_id or app_secret not configured")
	}
	cacheKey := cfg.FeishuAppID + "|" + cfg.FeishuAPIBase
	fb.mu.Lock()
	if fb.tokenKey == cacheKey && fb.tenantToken != "" && time.Now().Add(5*time.Minute).Before(fb.tokenExpiry) {
		tok := fb.tenantToken
		fb.mu.Unlock()
		return tok, nil
	}
	fb.mu.Unlock()

	body, _ := json.Marshal(map[string]string{
		"app_id":     cfg.FeishuAppID,
		"app_secret": cfg.FeishuAppSecret,
	})
	endpoint := cfg.FeishuAPIBase + "/open-apis/auth/v3/tenant_access_token/internal"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := fb.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("feishu token request: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var parsed struct {
		Code              int    `json:"code"`
		Msg               string `json:"msg"`
		TenantAccessToken string `json:"tenant_access_token"`
		Expire            int    `json:"expire"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("feishu token decode: %w", err)
	}
	if parsed.Code != 0 || parsed.TenantAccessToken == "" {
		return "", fmt.Errorf("feishu token error code=%d msg=%s", parsed.Code, parsed.Msg)
	}
	ttl := time.Duration(parsed.Expire) * time.Second
	if ttl <= 0 {
		ttl = 2 * time.Hour
	}

	fb.mu.Lock()
	fb.tokenKey = cacheKey
	fb.tenantToken = parsed.TenantAccessToken
	fb.tokenExpiry = time.Now().Add(ttl)
	fb.mu.Unlock()
	return parsed.TenantAccessToken, nil
}

func (fb *feishuBridge) apiCall(ctx context.Context, cfg relayConfig, method, path string, payload any) (map[string]any, error) {
	tok, err := fb.getTenantAccessToken(ctx, cfg)
	if err != nil {
		return nil, err
	}
	var bodyReader io.Reader
	if payload != nil {
		b, mErr := json.Marshal(payload)
		if mErr != nil {
			return nil, mErr
		}
		bodyReader = bytes.NewReader(b)
	}
	endpoint := cfg.FeishuAPIBase + path
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	resp, err := fb.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("feishu api %s decode (HTTP %d): %w", path, resp.StatusCode, err)
	}
	if code := intFromAny(out["code"]); code != 0 {
		return out, fmt.Errorf("feishu api %s code=%d msg=%s", path, code, strFromMap(out, "msg"))
	}
	return out, nil
}

func (fb *feishuBridge) getBotInfo(ctx context.Context, cfg relayConfig) (openID, name string, err error) {
	fb.mu.Lock()
	if fb.botOpenID != "" && fb.tokenKey == cfg.FeishuAppID+"|"+cfg.FeishuAPIBase {
		oid, nm := fb.botOpenID, fb.botName
		fb.mu.Unlock()
		return oid, nm, nil
	}
	fb.mu.Unlock()

	out, err := fb.apiCall(ctx, cfg, http.MethodGet, "/open-apis/bot/v3/info", nil)
	if err != nil {
		return "", "", err
	}
	botMap, _ := out["bot"].(map[string]any)
	openID = strFromMap(botMap, "open_id")
	name = strFromMap(botMap, "app_name")
	if openID != "" {
		fb.mu.Lock()
		fb.botOpenID = openID
		fb.botName = name
		fb.mu.Unlock()
	}
	return openID, name, nil
}

func (fb *feishuBridge) resolveUserName(ctx context.Context, cfg relayConfig, openID string) string {
	openID = strings.TrimSpace(openID)
	if openID == "" {
		return "飞书客服"
	}
	now := time.Now()
	fb.mu.Lock()
	if c, ok := fb.userNames[openID]; ok && now.Before(c.exp) {
		fb.mu.Unlock()
		return c.name
	}
	fb.mu.Unlock()

	out, err := fb.apiCall(ctx, cfg, http.MethodGet, "/open-apis/contact/v3/users/"+url.PathEscape(openID)+"?user_id_type=open_id", nil)
	name := "飞书客服"
	if err == nil {
		if data, ok := out["data"].(map[string]any); ok {
			if u, ok := data["user"].(map[string]any); ok {
				if n := strFromMap(u, "name", "en_name", "nickname"); n != "" {
					name = n
				}
			}
		}
	}
	fb.mu.Lock()
	fb.userNames[openID] = feishuCachedName{name: name, exp: now.Add(30 * time.Minute)}
	fb.mu.Unlock()
	return name
}

// buildLiveChatFeishuCard constructs a clean Feishu Interactive Card for a customer inquiry.
func buildLiveChatFeishuCard(conv *RelayConversation, firstText, deskURL, statusBadge, claimedBy string) map[string]any {
	meta := parseJSONMap(conv.MetadataJSON)
	email := strFromMap(meta, "visitorEmail", "email")
	orderNo := strFromMap(meta, "orderNo", "order_no")
	site := strFromMap(meta, "site", "pageUrl", "origin")
	if email == "" {
		email = "未填写"
	}
	if orderNo == "" {
		orderNo = "未关联"
	}
	if site == "" {
		site = conv.ChannelCode
	}

	template := "blue"
	title := fmt.Sprintf("💬 新客户咨询 · %s", conv.ChannelCode)
	if statusBadge == "closed" || conv.Status == ConvStatusClosed {
		template = "green"
		title = fmt.Sprintf("✅ 已结单 · %s", conv.ChannelCode)
	} else if claimedBy != "" {
		template = "turquoise"
		title = fmt.Sprintf("🟢 已由 %s 认领 · %s", claimedBy, conv.ChannelCode)
	}

	infoLines := []string{
		fmt.Sprintf("**访客**：%s　|　**邮箱**：%s", safeCardText(conv.PeerName, 60), safeCardText(email, 80)),
		fmt.Sprintf("**站点/渠道**：%s　|　**订单号**：%s", safeCardText(site, 120), safeCardText(orderNo, 60)),
		fmt.Sprintf("**会话编号**：`%s`", conv.ConvNo),
	}
	if claimedBy != "" {
		infoLines = append(infoLines, fmt.Sprintf("**当前负责人**：%s", safeCardText(claimedBy, 60)))
	}

	elements := []any{
		map[string]any{
			"tag": "div",
			"text": map[string]any{
				"tag":     "lark_md",
				"content": strings.Join(infoLines, "\n"),
			},
		},
		map[string]any{"tag": "hr"},
		map[string]any{
			"tag": "div",
			"text": map[string]any{
				"tag":     "lark_md",
				"content": fmt.Sprintf("**客户消息：**\n%s", safeCardText(firstText, 1200)),
			},
		},
	}

	actions := []any{}
	if conv.Status != ConvStatusClosed {
		if claimedBy == "" {
			actions = append(actions, map[string]any{
				"tag":  "button",
				"text": map[string]any{"tag": "plain_text", "content": "认领会话"},
				"type": "primary",
				"value": map[string]any{
					"action": "claim",
					"convNo": conv.ConvNo,
				},
			})
		}
		actions = append(actions, map[string]any{
			"tag":  "button",
			"text": map[string]any{"tag": "plain_text", "content": "标记已解决"},
			"type": "default",
			"value": map[string]any{
				"action": "close",
				"convNo": conv.ConvNo,
			},
		})
	}
	if strings.TrimSpace(deskURL) != "" {
		actions = append(actions, map[string]any{
			"tag":  "button",
			"text": map[string]any{"tag": "plain_text", "content": "打开工单台 ↗"},
			"type": "default",
			"url":  deskURL,
		})
	}
	if len(actions) > 0 {
		elements = append(elements, map[string]any{
			"tag":     "action",
			"actions": actions,
		})
	}
	elements = append(elements, map[string]any{
		"tag": "note",
		"elements": []any{
			map[string]any{
				"tag":     "plain_text",
				"content": "👇 请直接「回复本条消息」(话题 Thread)，回复内容将实时推回买家网页聊天框。",
			},
		},
	})

	return map[string]any{
		"config": map[string]any{
			"wide_screen_mode": true,
			"update_multi":     true,
		},
		"header": map[string]any{
			"template": template,
			"title": map[string]any{
				"tag":     "plain_text",
				"content": title,
			},
		},
		"elements": elements,
	}
}

func safeCardText(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "—"
	}
	r := []rune(s)
	if len(r) > maxRunes {
		return string(r[:maxRunes]) + "…"
	}
	return s
}

// bridgeInboundToFeishu forwards an inbound LiveChat/Sandbox customer message into the configured Feishu group thread.
// First message creates a root Interactive Card; follow-up messages reply inside the same thread.
func (s *server) bridgeInboundToFeishu(tenantID int, ch *RelayChannel, conv *RelayConversation, msg *RelayMessage) {
	if s.feishu == nil || ch == nil || conv == nil || msg == nil {
		return
	}
	if ch.Kind != KindLiveChat && ch.Kind != KindSandbox {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	cfg := s.cfg.Resolve(ctx)
	if !cfg.FeishuEnabled || cfg.FeishuAppID == "" || cfg.FeishuAppSecret == "" || cfg.FeishuChatID == "" {
		return
	}

	// Reload fresh conversation metadata to avoid racing with concurrent messages on the same conv.
	tctx := pform.WithTenantID(ctx, tenantID)
	freshConv, err := s.conversations.Find(tctx, conv.ID)
	if err == nil && freshConv != nil {
		conv = freshConv
	}
	meta := parseJSONMap(conv.MetadataJSON)
	rootMsgID := strFromMap(meta, "feishuRootMsgId")
	text := strings.TrimSpace(msg.TextContent)
	if text == "" {
		text = "[" + msg.MsgType + "]"
	}

	if rootMsgID == "" {
		card := buildLiveChatFeishuCard(conv, text, cfg.FeishuDeskURL, conv.Status, strFromMap(meta, "claimedBy"))
		cardJSON, _ := json.Marshal(card)
		out, err := s.feishu.apiCall(ctx, cfg, http.MethodPost, "/open-apis/im/v1/messages?receive_id_type=chat_id", map[string]any{
			"receive_id": cfg.FeishuChatID,
			"msg_type":   "interactive",
			"content":    string(cardJSON),
		})
		if err != nil {
			log.Printf("[svc-relay] feishu bridge create card conv=%s err=%v", conv.ConvNo, err)
			return
		}
		if data, ok := out["data"].(map[string]any); ok {
			if mid := strFromMap(data, "message_id"); mid != "" {
				meta["feishuRootMsgId"] = mid
				meta["feishuChatId"] = cfg.FeishuChatID
				meta["feishuFirstMsg"] = safeCardText(text, 600)
				_ = s.conversations.Updates(tctx, conv.ID, map[string]any{
					"metadata_json": marshalJSONObj(meta),
					"updated_at":    time.Now().UTC(),
				})
			}
		}
		return
	}

	// Reply in existing Feishu thread so the support group stays clean.
	contentJSON, _ := json.Marshal(map[string]string{
		"text": fmt.Sprintf("👤 %s：%s", safeCardText(conv.PeerName, 40), text),
	})
	_, err = s.feishu.apiCall(ctx, cfg, http.MethodPost, "/open-apis/im/v1/messages/"+url.PathEscape(rootMsgID)+"/reply", map[string]any{
		"msg_type":        "text",
		"content":         string(contentJSON),
		"reply_in_thread": true,
	})
	if err != nil {
		log.Printf("[svc-relay] feishu bridge thread reply conv=%s root=%s err=%v", conv.ConvNo, rootMsgID, err)
	}
}

// mirrorOutboundToFeishu mirrors an agent reply sent from svc-desk / console into the Feishu thread.
func (s *server) mirrorOutboundToFeishu(tenantID int, conv *RelayConversation, senderName, text string) {
	if s.feishu == nil || conv == nil || strings.TrimSpace(text) == "" {
		return
	}
	meta := parseJSONMap(conv.MetadataJSON)
	rootMsgID := strFromMap(meta, "feishuRootMsgId")
	if rootMsgID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := s.cfg.Resolve(ctx)
	if !cfg.FeishuEnabled || cfg.FeishuAppID == "" || cfg.FeishuAppSecret == "" {
		return
	}
	contentJSON, _ := json.Marshal(map[string]string{
		"text": fmt.Sprintf("🖥️ [工作台 %s]：%s", safeCardText(senderName, 40), strings.TrimSpace(text)),
	})
	_, err := s.feishu.apiCall(ctx, cfg, http.MethodPost, "/open-apis/im/v1/messages/"+url.PathEscape(rootMsgID)+"/reply", map[string]any{
		"msg_type":        "text",
		"content":         string(contentJSON),
		"reply_in_thread": true,
	})
	if err != nil {
		log.Printf("[svc-relay] feishu mirror outbound conv=%s err=%v", conv.ConvNo, err)
	}
}

// decryptFeishuEvent decrypts Feishu's AES-256-CBC encrypted webhook body when Encrypt Key is enabled.
func decryptFeishuEvent(encryptB64, encryptKey string) ([]byte, error) {
	if strings.TrimSpace(encryptKey) == "" {
		return nil, errors.New("feishu encrypt_key not configured")
	}
	ciphertext, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encryptB64))
	if err != nil {
		return nil, fmt.Errorf("base64 decode: %w", err)
	}
	if len(ciphertext) < aes.BlockSize || len(ciphertext)%aes.BlockSize != 0 {
		return nil, errors.New("invalid encrypted payload length")
	}
	keyHash := sha256.Sum256([]byte(encryptKey))
	block, err := aes.NewCipher(keyHash[:])
	if err != nil {
		return nil, err
	}
	iv := ciphertext[:aes.BlockSize]
	body := make([]byte, len(ciphertext)-aes.BlockSize)
	copy(body, ciphertext[aes.BlockSize:])
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(body, body)

	// Remove PKCS#7 padding.
	if len(body) == 0 {
		return nil, errors.New("empty plaintext")
	}
	pad := int(body[len(body)-1])
	if pad <= 0 || pad > aes.BlockSize || pad > len(body) {
		return nil, errors.New("invalid pkcs7 padding")
	}
	for i := len(body) - pad; i < len(body); i++ {
		if int(body[i]) != pad {
			return nil, errors.New("corrupt pkcs7 padding")
		}
	}
	return body[:len(body)-pad], nil
}

func verifyFeishuToken(expected, got string) bool {
	expected = strings.TrimSpace(expected)
	if expected == "" {
		return true
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(strings.TrimSpace(got))) == 1
}

var feishuMentionPlaceholderRe = regexp.MustCompile(`@_user_\d+\s*`)

func extractFeishuReplyText(msgType, rawContent string) string {
	rawContent = strings.TrimSpace(rawContent)
	if rawContent == "" {
		return ""
	}
	if strings.HasPrefix(rawContent, "{") {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(rawContent), &parsed); err == nil {
			if t := strFromMap(parsed, "text"); t != "" {
				return strings.TrimSpace(feishuMentionPlaceholderRe.ReplaceAllString(t, ""))
			}
			if msgType == "post" {
				// Extract plain text fragments from Feishu rich-text post.
				var buf []string
				collectPostTexts(parsed, &buf)
				return strings.TrimSpace(strings.Join(buf, " "))
			}
		}
	}
	return strings.TrimSpace(feishuMentionPlaceholderRe.ReplaceAllString(rawContent, ""))
}

func collectPostTexts(v any, out *[]string) {
	switch x := v.(type) {
	case map[string]any:
		if t, ok := x["text"].(string); ok && strings.TrimSpace(t) != "" {
			*out = append(*out, strings.TrimSpace(t))
		}
		for _, child := range x {
			collectPostTexts(child, out)
		}
	case []any:
		for _, item := range x {
			collectPostTexts(item, out)
		}
	}
}

func (s *server) findConversationByFeishuRootID(ctx context.Context, rootMsgID string) (*RelayConversation, *RelayChannel, error) {
	rootMsgID = strings.TrimSpace(rootMsgID)
	if rootMsgID == "" {
		return nil, nil, pform.ErrNotFound
	}
	var candidates []RelayConversation
	pattern := `%"feishuRootMsgId":"` + rootMsgID + `"%`
	if err := s.db.WithContext(ctx).
		Where("metadata_json LIKE ?", pattern).
		Order("id DESC").
		Limit(5).
		Find(&candidates).Error; err != nil {
		return nil, nil, err
	}
	for i := range candidates {
		c := &candidates[i]
		meta := parseJSONMap(c.MetadataJSON)
		if strFromMap(meta, "feishuRootMsgId") == rootMsgID {
			var ch RelayChannel
			if err := s.db.WithContext(ctx).
				Where("tenant_id = ? AND channel_code = ?", c.TenantID, c.ChannelCode).
				First(&ch).Error; err != nil {
				return c, nil, err
			}
			ch.Hydrate()
			return c, &ch, nil
		}
	}
	return nil, nil, pform.ErrNotFound
}

// POST /api/relay/public/feishu/events — Feishu Event Subscription v2 / v1 public webhook.
func (s *server) handlePublicFeishuEvents(c *gin.Context) {
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 2<<20))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to read request body"})
		return
	}
	cfg := s.cfg.Resolve(c.Request.Context())

	var envelope map[string]any
	if err := json.Unmarshal(raw, &envelope); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid json"})
		return
	}
	if enc := strFromMap(envelope, "encrypt"); enc != "" {
		dec, dErr := decryptFeishuEvent(enc, cfg.FeishuEncryptKey)
		if dErr != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "decrypt failed: " + dErr.Error()})
			return
		}
		envelope = map[string]any{}
		if err := json.Unmarshal(dec, &envelope); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid decrypted json"})
			return
		}
	}

	// 1. URL verification challenge (required when configuring Webhook in Feishu Open Platform).
	if strFromMap(envelope, "type") == "url_verification" {
		if !verifyFeishuToken(cfg.FeishuVerificationToken, strFromMap(envelope, "token")) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid verification token"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"challenge": strFromMap(envelope, "challenge")})
		return
	}

	header, _ := envelope["header"].(map[string]any)
	tok := strFromMap(header, "token")
	if tok == "" {
		tok = strFromMap(envelope, "token")
	}
	if !verifyFeishuToken(cfg.FeishuVerificationToken, tok) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid feishu token"})
		return
	}

	eventID := strFromMap(header, "event_id")
	eventType := strFromMap(header, "event_type")
	if eventType != "im.message.receive_v1" {
		c.JSON(http.StatusOK, gin.H{"ok": true, "ignored": eventType})
		return
	}
	if eventID != "" && s.feishu.markEventSeen("ev:"+eventID) {
		c.JSON(http.StatusOK, gin.H{"ok": true, "duplicate": true})
		return
	}

	ev, _ := envelope["event"].(map[string]any)
	sender, _ := ev["sender"].(map[string]any)
	senderType := strings.ToLower(strFromMap(sender, "sender_type"))
	if senderType == "app" || senderType == "bot" {
		c.JSON(http.StatusOK, gin.H{"ok": true, "ignored": "bot_self"})
		return
	}
	var senderOpenID string
	if sid, ok := sender["sender_id"].(map[string]any); ok {
		senderOpenID = strFromMap(sid, "open_id", "user_id")
	}
	if botOID, _, _ := s.feishu.getBotInfo(c.Request.Context(), cfg); botOID != "" && senderOpenID == botOID {
		c.JSON(http.StatusOK, gin.H{"ok": true, "ignored": "bot_self"})
		return
	}

	msgMap, _ := ev["message"].(map[string]any)
	msgID := strFromMap(msgMap, "message_id")
	if msgID != "" && s.feishu.markEventSeen("msg:"+msgID) {
		c.JSON(http.StatusOK, gin.H{"ok": true, "duplicate": true})
		return
	}

	rootID := strFromMap(msgMap, "root_id")
	if rootID == "" {
		rootID = strFromMap(msgMap, "parent_id")
	}
	if rootID == "" {
		// Normal group chatter (not replying to any customer inquiry card) — ignore safely.
		c.JSON(http.StatusOK, gin.H{"ok": true, "ignored": "not_thread_reply"})
		return
	}

	conv, ch, err := s.findConversationByFeishuRootID(c.Request.Context(), rootID)
	if err != nil || conv == nil || ch == nil {
		c.JSON(http.StatusOK, gin.H{"ok": true, "ignored": "unknown_thread"})
		return
	}

	replyText := extractFeishuReplyText(strFromMap(msgMap, "message_type"), strFromMap(msgMap, "content"))
	if replyText == "" {
		c.JSON(http.StatusOK, gin.H{"ok": true, "ignored": "empty_text"})
		return
	}

	agentName := s.feishu.resolveUserName(c.Request.Context(), cfg, senderOpenID)
	tctx := pform.WithTenantID(c.Request.Context(), conv.TenantID)
	outMsg, _, sendErr := s.sendOutboundMessage(tctx, ch, conv, outboundSendInput{
		SenderType: SenderAgent,
		SenderID:   senderOpenID,
		SenderName: agentName,
		MsgType:    MsgTypeText,
		Text:       replyText,
		Media: map[string]any{
			"source":      "feishu",
			"feishuMsgId": msgID,
			"agentOpenId": senderOpenID,
		},
	})
	if sendErr != nil {
		log.Printf("[svc-relay] feishu reply dispatch conv=%s err=%v", conv.ConvNo, sendErr)
		c.JSON(http.StatusOK, gin.H{"ok": false, "error": sendErr.Error()})
		return
	}

	// Best-effort ✅ reaction on the Feishu message so the agent sees instant delivery confirmation.
	if msgID != "" {
		go func(mid string, cCopy relayConfig) {
			rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = s.feishu.apiCall(rctx, cCopy, http.MethodPost, "/open-apis/im/v1/messages/"+url.PathEscape(mid)+"/reactions", map[string]any{
				"reaction_type": map[string]string{"emoji_type": "DONE"},
			})
		}(msgID, cfg)
	}

	c.JSON(http.StatusOK, gin.H{"ok": true, "convNo": conv.ConvNo, "msgId": outMsg.ID})
}

// POST /api/relay/public/feishu/card — Feishu Interactive Card button callback (Claim / Close).
func (s *server) handlePublicFeishuCard(c *gin.Context) {
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 2<<20))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to read body"})
		return
	}
	cfg := s.cfg.Resolve(c.Request.Context())

	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid json"})
		return
	}
	if enc := strFromMap(payload, "encrypt"); enc != "" {
		dec, dErr := decryptFeishuEvent(enc, cfg.FeishuEncryptKey)
		if dErr != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "decrypt failed"})
			return
		}
		payload = map[string]any{}
		if err := json.Unmarshal(dec, &payload); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid decrypted json"})
			return
		}
	}

	if strFromMap(payload, "type") == "url_verification" {
		if !verifyFeishuToken(cfg.FeishuVerificationToken, strFromMap(payload, "token")) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"challenge": strFromMap(payload, "challenge")})
		return
	}

	// Support both Card Callback v1 (root action/open_id/token) and v2 (header + event.action/operator).
	header, _ := payload["header"].(map[string]any)
	tok := strFromMap(header, "token")
	if tok == "" {
		tok = strFromMap(payload, "token")
	}
	if !verifyFeishuToken(cfg.FeishuVerificationToken, tok) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
		return
	}

	var actionVal map[string]any
	var operatorOpenID string
	isV2 := false
	if ev, ok := payload["event"].(map[string]any); ok && len(ev) > 0 {
		isV2 = true
		if act, ok := ev["action"].(map[string]any); ok {
			actionVal, _ = act["value"].(map[string]any)
		}
		if op, ok := ev["operator"].(map[string]any); ok {
			operatorOpenID = strFromMap(op, "open_id", "user_id")
		}
	} else {
		if act, ok := payload["action"].(map[string]any); ok {
			actionVal, _ = act["value"].(map[string]any)
		}
		operatorOpenID = strFromMap(payload, "open_id", "user_id")
	}

	actName := strFromMap(actionVal, "action")
	convNo := strFromMap(actionVal, "convNo")
	if convNo == "" {
		c.JSON(http.StatusOK, gin.H{"toast": gin.H{"type": "info", "content": "未找到对应会话"}})
		return
	}

	var conv RelayConversation
	if err := s.db.WithContext(c.Request.Context()).Where("conv_no = ?", convNo).First(&conv).Error; err != nil {
		c.JSON(http.StatusOK, gin.H{"toast": gin.H{"type": "error", "content": "会话不存在"}})
		return
	}
	agentName := s.feishu.resolveUserName(c.Request.Context(), cfg, operatorOpenID)
	meta := parseJSONMap(conv.MetadataJSON)
	tctx := pform.WithTenantID(c.Request.Context(), conv.TenantID)
	toastMsg := "操作成功"

	switch actName {
	case "claim":
		meta["claimedBy"] = agentName
		meta["claimedByOpenId"] = operatorOpenID
		meta["claimedAt"] = time.Now().UTC().Format(time.RFC3339)
		_ = s.conversations.Updates(tctx, conv.ID, map[string]any{
			"metadata_json": marshalJSONObj(meta),
			"updated_at":    time.Now().UTC(),
		})
		conv.MetadataJSON = marshalJSONObj(meta)
		toastMsg = "已由 " + agentName + " 认领该会话"
	case "close":
		conv.Status = ConvStatusClosed
		meta["closedBy"] = agentName
		_ = s.conversations.Updates(tctx, conv.ID, map[string]any{
			"status":        ConvStatusClosed,
			"metadata_json": marshalJSONObj(meta),
			"updated_at":    time.Now().UTC(),
		})
		conv.MetadataJSON = marshalJSONObj(meta)
		toastMsg = "已标记为已解决"
	}

	firstText := strFromMap(meta, "feishuFirstMsg")
	if firstText == "" {
		firstText = conv.LastMsgPreview
	}
	updatedCard := buildLiveChatFeishuCard(&conv, firstText, cfg.FeishuDeskURL, conv.Status, strFromMap(meta, "claimedBy"))
	if isV2 {
		c.JSON(http.StatusOK, gin.H{
			"toast": gin.H{"type": "success", "content": toastMsg},
			"card":  gin.H{"type": "raw", "data": updatedCard},
		})
		return
	}
	c.JSON(http.StatusOK, updatedCard)
}

// ── Admin APIs for Feishu Bridge Console Tab ────────────────────────

func (s *server) handleFeishuStatus(c *gin.Context) {
	if _, ok := requireScope(c, "relay.read"); !ok {
		return
	}
	cfg := s.cfg.Resolve(c.Request.Context())
	publicBase := cfg.PublicBase
	if publicBase == "" {
		scheme := "https"
		if p := strings.TrimSpace(c.GetHeader("X-Forwarded-Proto")); p != "" {
			scheme = p
		}
		if host := strings.TrimSpace(c.GetHeader("X-Forwarded-Host")); host != "" {
			publicBase = scheme + "://" + host
		} else if c.Request.Host != "" {
			publicBase = scheme + "://" + c.Request.Host
		}
	}
	status := gin.H{
		"enabled":              cfg.FeishuEnabled,
		"appId":                cfg.FeishuAppID,
		"hasSecret":            cfg.FeishuAppSecret != "",
		"chatId":               cfg.FeishuChatID,
		"hasVerificationToken": cfg.FeishuVerificationToken != "",
		"hasEncryptKey":        cfg.FeishuEncryptKey != "",
		"deskUrl":              cfg.FeishuDeskURL,
		"configSource":         cfg.Source,
		"eventWebhookUrl":      strings.TrimRight(publicBase, "/") + mount + "/public/feishu/events",
		"cardWebhookUrl":       strings.TrimRight(publicBase, "/") + mount + "/public/feishu/card",
		"tokenOk":              false,
		"botName":              "",
		"botOpenId":            "",
	}
	if cfg.FeishuAppID != "" && cfg.FeishuAppSecret != "" {
		bctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
		oid, name, err := s.feishu.getBotInfo(bctx, cfg)
		cancel()
		if err == nil {
			status["tokenOk"] = true
			status["botName"] = name
			status["botOpenId"] = oid
		} else {
			status["botError"] = err.Error()
		}
	}
	c.JSON(http.StatusOK, status)
}

func (s *server) handleFeishuListChats(c *gin.Context) {
	if _, ok := requireScope(c, "relay.read"); !ok {
		return
	}
	cfg := s.cfg.Resolve(c.Request.Context())
	if cfg.FeishuAppID == "" || cfg.FeishuAppSecret == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请先配置飞书 App ID 与 App Secret"})
		return
	}
	out, err := s.feishu.apiCall(c.Request.Context(), cfg, http.MethodGet, "/open-apis/im/v1/chats?page_size=50", nil)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	data, _ := out["data"].(map[string]any)
	rawItems, _ := data["items"].([]any)
	items := make([]map[string]any, 0, len(rawItems))
	for _, it := range rawItems {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		items = append(items, map[string]any{
			"chatId":      strFromMap(m, "chat_id"),
			"name":        strFromMap(m, "name"),
			"description": strFromMap(m, "description"),
			"chatMode":    strFromMap(m, "chat_mode"),
		})
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

func (s *server) handleFeishuSaveConfig(c *gin.Context) {
	claims, ok := requireScope(c, "relay.write")
	if !ok {
		return
	}
	if claims.Role != "admin" {
		c.JSON(http.StatusForbidden, gin.H{"error": "admin role required"})
		return
	}
	var in struct {
		Enabled           *bool  `json:"enabled"`
		AppID             string `json:"appId"`
		AppSecret         string `json:"appSecret"`
		ChatID            string `json:"chatId"`
		VerificationToken string `json:"verificationToken"`
		EncryptKey        string `json:"encryptKey"`
		DeskURL           string `json:"deskUrl"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if s.pfc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "svc-config client unavailable"})
		return
	}

	type cfgEntry struct {
		key       string
		val       string
		encrypted bool
	}
	entries := []cfgEntry{}
	if in.Enabled != nil {
		v := "false"
		if *in.Enabled {
			v = "true"
		}
		entries = append(entries, cfgEntry{key: "feishu_enabled", val: v})
	}
	if v := strings.TrimSpace(in.AppID); v != "" {
		entries = append(entries, cfgEntry{key: "feishu_app_id", val: v})
	}
	if v := strings.TrimSpace(in.AppSecret); v != "" && !strings.HasPrefix(v, "••") {
		entries = append(entries, cfgEntry{key: "feishu_app_secret", val: v, encrypted: true})
	}
	if v := strings.TrimSpace(in.ChatID); v != "" {
		entries = append(entries, cfgEntry{key: "feishu_chat_id", val: v})
	}
	if v := strings.TrimSpace(in.VerificationToken); v != "" && !strings.HasPrefix(v, "••") {
		entries = append(entries, cfgEntry{key: "feishu_verification_token", val: v, encrypted: true})
	}
	if v := strings.TrimSpace(in.EncryptKey); v != "" && !strings.HasPrefix(v, "••") {
		entries = append(entries, cfgEntry{key: "feishu_encrypt_key", val: v, encrypted: true})
	}
	if v := strings.TrimSpace(in.DeskURL); v != "" {
		entries = append(entries, cfgEntry{key: "feishu_desk_url", val: v})
	}

	userTok := strings.TrimSpace(strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer "))
	if userTok == "" {
		if ck, err := c.Cookie("pf_access"); err == nil {
			userTok = strings.TrimSpace(ck)
		}
	}

	callCtx := pfclient.WithUserToken(c.Request.Context(), userTok)
	for _, e := range entries {
		valType := "text"
		if e.encrypted {
			valType = "secret"
		}
		var out map[string]any
		err := s.pfc.DoJSON(callCtx, http.MethodPut, "/api/config/items/relay/"+url.PathEscape(e.key), map[string]any{
			"value":     e.val,
			"valType":   valType,
			"encrypted": e.encrypted,
		}, &out)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": fmt.Sprintf("save %s to svc-config failed: %v", e.key, err)})
			return
		}
	}
	s.cfg.Invalidate()
	s.feishu.mu.Lock()
	s.feishu.tenantToken = ""
	s.feishu.botOpenID = ""
	s.feishu.mu.Unlock()
	s.auditBestEffort(c.Request.Context(), claims, effectiveTenantID(claims), "feishu.config.update", "relay", "updated feishu bridge settings via svc-config")
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (s *server) handleFeishuTestCard(c *gin.Context) {
	if _, ok := requireScope(c, "relay.write"); !ok {
		return
	}
	cfg := s.cfg.Resolve(c.Request.Context())
	if cfg.FeishuAppID == "" || cfg.FeishuAppSecret == "" || cfg.FeishuChatID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请先配置飞书 App ID、App Secret 并选择目标客服群"})
		return
	}
	var in struct {
		ChatID string `json:"chatId"`
	}
	_ = c.ShouldBindJSON(&in)
	targetChat := strings.TrimSpace(in.ChatID)
	if targetChat == "" {
		targetChat = cfg.FeishuChatID
	}

	fakeConv := &RelayConversation{
		ConvNo:      "CONV-TEST-FEISHU",
		ChannelCode: "fc-livechat",
		PeerName:    "联调测试访客",
		Status:      ConvStatusOpen,
		MetadataJSON: marshalJSONObj(map[string]any{
			"visitorEmail": "test@mmom.com",
			"orderNo":      "LW-TEST-001",
			"site":         "fc.demo.mmom.com",
		}),
	}
	card := buildLiveChatFeishuCard(fakeConv, "🎉 飞书客服话题桥接连通性测试成功！客户发消息时将自动生成此卡片，直接回复本条消息即可实时推送回网页端。", cfg.FeishuDeskURL, ConvStatusOpen, "")
	cardJSON, _ := json.Marshal(card)
	out, err := s.feishu.apiCall(c.Request.Context(), cfg, http.MethodPost, "/open-apis/im/v1/messages?receive_id_type=chat_id", map[string]any{
		"receive_id": targetChat,
		"msg_type":   "interactive",
		"content":    string(cardJSON),
	})
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	data, _ := out["data"].(map[string]any)
	c.JSON(http.StatusOK, gin.H{"ok": true, "messageId": strFromMap(data, "message_id")})
}
