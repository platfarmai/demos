package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/platfarmai/sdk/go/pform"
)

func encryptFeishuTestPayload(plain []byte, key string) string {
	h := sha256.Sum256([]byte(key))
	block, _ := aes.NewCipher(h[:])
	pad := aes.BlockSize - (len(plain) % aes.BlockSize)
	padded := append(append([]byte{}, plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	iv := bytes.Repeat([]byte{0x11}, aes.BlockSize)
	out := make([]byte, aes.BlockSize+len(padded))
	copy(out[:aes.BlockSize], iv)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out[aes.BlockSize:], padded)
	return base64.StdEncoding.EncodeToString(out)
}

func TestFeishuThreadBidirectionalBridge(t *testing.T) {
	var mu sync.Mutex
	var createdCards []map[string]any
	var threadReplies []map[string]any
	var reactions []string

	mockFeishu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "ok", "tenant_access_token": "t-mock-token", "expire": 7200,
			})
		case r.URL.Path == "/open-apis/bot/v3/info":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "bot": map[string]any{"app_name": "客服中台", "open_id": "ou_bot_self"},
			})
		case strings.HasPrefix(r.URL.Path, "/open-apis/contact/v3/users/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "data": map[string]any{"user": map[string]any{"name": "客服小王"}},
			})
		case r.URL.Path == "/open-apis/im/v1/messages" && r.Method == http.MethodPost:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			createdCards = append(createdCards, body)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "data": map[string]any{"message_id": "om_root_card_1001"},
			})
		case strings.HasSuffix(r.URL.Path, "/reply") && r.Method == http.MethodPost:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			threadReplies = append(threadReplies, body)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "data": map[string]any{"message_id": "om_reply_2002"},
			})
		case strings.HasSuffix(r.URL.Path, "/reactions") && r.Method == http.MethodPost:
			mu.Lock()
			reactions = append(reactions, r.URL.Path)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockFeishu.Close()

	t.Setenv("RELAY_FEISHU_ENABLED", "true")
	t.Setenv("RELAY_FEISHU_APP_ID", "cli_test_app")
	t.Setenv("RELAY_FEISHU_APP_SECRET", "sec_test_secret")
	t.Setenv("RELAY_FEISHU_CHAT_ID", "oc_support_group_1")
	t.Setenv("RELAY_FEISHU_VERIFICATION_TOKEN", "vtok_secret_123")
	t.Setenv("RELAY_FEISHU_ENCRYPT_KEY", "enckey_secret_456")
	t.Setenv("RELAY_FEISHU_API_BASE", mockFeishu.URL)

	srv := newTestServer(t, nil)
	router := srv.router()
	tctx := pform.WithTenantID(context.Background(), 1)

	ch := &RelayChannel{
		TenantID: 1, ChannelCode: "fc-livechat", Name: "Web LiveChat", Kind: KindLiveChat, Enabled: true,
	}
	if err := srv.channels.Create(tctx, ch); err != nil {
		t.Fatalf("create channel: %v", err)
	}
	conv, err := srv.findOrCreateConversation(tctx, ch, "visitor_01", "", "Alex", "", map[string]any{
		"visitorEmail": "alex@example.com",
		"orderNo":      "LW-20261209-AAA",
		"site":         "fc.demo.mmom.com",
	})
	if err != nil {
		t.Fatalf("create conv: %v", err)
	}

	// 1. First inbound customer message -> creates Feishu Interactive Card.
	msg1 := &RelayMessage{TenantID: 1, ConvNo: conv.ConvNo, ChannelCode: ch.ChannelCode, Direction: DirectionInbound, MsgType: MsgTypeText, TextContent: "Where is my FC27 coins order?"}
	srv.bridgeInboundToFeishu(1, ch, conv, msg1)

	mu.Lock()
	if len(createdCards) != 1 {
		t.Fatalf("expected 1 Feishu card created, got %d", len(createdCards))
	}
	mu.Unlock()

	// 2. Second inbound customer message -> replies inside the SAME Feishu Thread.
	msg2 := &RelayMessage{TenantID: 1, ConvNo: conv.ConvNo, ChannelCode: ch.ChannelCode, Direction: DirectionInbound, MsgType: MsgTypeText, TextContent: "Order #LW-20261209-AAA"}
	srv.bridgeInboundToFeishu(1, ch, conv, msg2)

	mu.Lock()
	if len(threadReplies) != 1 || threadReplies[0]["reply_in_thread"] != true {
		t.Fatalf("expected 1 thread reply with reply_in_thread=true, got %+v", threadReplies)
	}
	mu.Unlock()

	// 3. Encrypted url_verification challenge succeeds.
	plainChallenge, _ := json.Marshal(map[string]any{
		"type":      "url_verification",
		"token":     "vtok_secret_123",
		"challenge": "ch_xyz_999",
	})
	encBody, _ := json.Marshal(map[string]string{
		"encrypt": encryptFeishuTestPayload(plainChallenge, "enckey_secret_456"),
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/relay/public/feishu/events", bytes.NewReader(encBody))
	router.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "ch_xyz_999") {
		t.Fatalf("expected encrypted challenge response, got %d %s", rec.Code, rec.Body.String())
	}

	// 4. Feishu agent replies in thread -> routed to buyer's LiveChat conversation.
	evPayload, _ := json.Marshal(map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"event_id":   "ev_001",
			"event_type": "im.message.receive_v1",
			"token":      "vtok_secret_123",
		},
		"event": map[string]any{
			"sender": map[string]any{
				"sender_type": "user",
				"sender_id":   map[string]any{"open_id": "ou_agent_01"},
			},
			"message": map[string]any{
				"message_id":   "om_agent_reply_1",
				"root_id":      "om_root_card_1001",
				"message_type": "text",
				"content":      `{"text":"@_user_1 Hi Alex, delivering your coins right now!"}`,
			},
		},
	})
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/api/relay/public/feishu/events", bytes.NewReader(evPayload))
	router.ServeHTTP(rec2, req2)
	if rec2.Code != 200 || !strings.Contains(rec2.Body.String(), conv.ConvNo) {
		t.Fatalf("expected thread reply routed to %s, got %d %s", conv.ConvNo, rec2.Code, rec2.Body.String())
	}

	// Verify outbound message persisted for buyer LiveChat widget with stripped mention and resolved agent name.
	var msgs []RelayMessage
	if err := srv.db.Where("conv_no = ? AND direction = ?", conv.ConvNo, DirectionOutbound).Find(&msgs).Error; err != nil || len(msgs) != 1 {
		t.Fatalf("expected 1 outbound message for buyer, got %d err=%v", len(msgs), err)
	}
	if msgs[0].TextContent != "Hi Alex, delivering your coins right now!" || msgs[0].SenderName != "客服小王" {
		t.Fatalf("unexpected outbound msg: text=%q sender=%q", msgs[0].TextContent, msgs[0].SenderName)
	}

	// 5. Duplicate event_id is ignored safely.
	recDup := httptest.NewRecorder()
	router.ServeHTTP(recDup, httptest.NewRequest(http.MethodPost, "/api/relay/public/feishu/events", bytes.NewReader(evPayload)))
	if !strings.Contains(recDup.Body.String(), `"duplicate":true`) {
		t.Fatalf("expected duplicate ignored, got %s", recDup.Body.String())
	}

	// 6. Card action callback (claim) updates conversation metadata & returns updated card.
	cardPayload, _ := json.Marshal(map[string]any{
		"header": map[string]any{"token": "vtok_secret_123"},
		"event": map[string]any{
			"operator": map[string]any{"open_id": "ou_agent_01"},
			"action": map[string]any{
				"value": map[string]any{"action": "claim", "convNo": conv.ConvNo},
			},
		},
	})
	recCard := httptest.NewRecorder()
	router.ServeHTTP(recCard, httptest.NewRequest(http.MethodPost, "/api/relay/public/feishu/card", bytes.NewReader(cardPayload)))
	if recCard.Code != 200 || !strings.Contains(recCard.Body.String(), "客服小王") {
		t.Fatalf("expected updated card with claimed agent name, got %d %s", recCard.Code, recCard.Body.String())
	}
}
