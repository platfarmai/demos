package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// seedDefaultLiveChatChannels ensures comma-separated livechat channels from
// RELAY_DEFAULT_LIVECHAT_CHANNEL (default: "fc-livechat") exist on startup so
// embedded storefront widgets work out-of-the-box with zero manual DB setup.
func seedDefaultLiveChatChannels(db *gorm.DB) {
	raw := strings.TrimSpace(os.Getenv("RELAY_DEFAULT_LIVECHAT_CHANNEL"))
	if raw == "" {
		raw = "fc-livechat"
	}
	for _, part := range strings.Split(raw, ",") {
		code, err := NormalizeChannelCode(part)
		if err != nil || code == "" {
			continue
		}
		row := RelayChannel{
			TenantID:    1,
			ChannelCode: code,
			Name:        "Web LiveChat (" + code + ")",
			Kind:        KindLiveChat,
			Enabled:     true,
		}
		_ = db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "channel_code"}},
			DoNothing: true,
		}).Create(&row).Error
	}
}

const liveChatTokenTTL = 7 * 24 * time.Hour

type liveChatTokenClaims struct {
	TenantID    int    `json:"tid"`
	ConvNo      string `json:"cno"`
	ChannelCode string `json:"ch"`
	VisitorID   string `json:"vid"`
	Exp         int64  `json:"exp"`
}

func signLiveChatToken(secret string, claims liveChatTokenClaims) (string, error) {
	if strings.TrimSpace(secret) == "" {
		return "", errors.New("livechat hmac secret is empty")
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	encodedPayload := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(encodedPayload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encodedPayload + "." + sig, nil
}

func verifyLiveChatToken(secret, token, expectedConvNo string) (*liveChatTokenClaims, error) {
	tok := strings.TrimSpace(token)
	if tok == "" {
		return nil, errors.New("missing livechat session token")
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, errors.New("malformed livechat session token")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(parts[0]))
	expectedSig := mac.Sum(nil)
	gotSig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !hmac.Equal(expectedSig, gotSig) {
		return nil, errors.New("invalid livechat session token signature")
	}
	rawPayload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("invalid livechat session token payload")
	}
	var claims liveChatTokenClaims
	if err := json.Unmarshal(rawPayload, &claims); err != nil {
		return nil, errors.New("corrupt livechat session token claims")
	}
	if claims.Exp > 0 && time.Now().Unix() > claims.Exp {
		return nil, errors.New("livechat session token expired")
	}
	if claims.TenantID <= 0 || claims.ConvNo == "" {
		return nil, errors.New("incomplete livechat session token claims")
	}
	if expectedConvNo != "" && claims.ConvNo != expectedConvNo {
		return nil, errors.New("livechat session token does not match conversation")
	}
	return &claims, nil
}

func generateVisitorID() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	return "visitor_" + hex.EncodeToString(buf[:])
}

func publicCORSMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Access-Control-Allow-Origin", "*")
		c.Header("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		c.Header("Access-Control-Allow-Headers", "Content-Type, X-LiveChat-Token, Authorization, If-None-Match")
		c.Header("Access-Control-Max-Age", "86400")
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

func (s *server) findPublicLiveChatChannel(ctx context.Context, channelCode string, tenantHint int) (*RelayChannel, error) {
	code, err := NormalizeChannelCode(channelCode)
	if err != nil {
		return nil, err
	}
	q := s.db.WithContext(ctx).Where("channel_code = ? AND kind = ?", code, KindLiveChat)
	if tenantHint > 0 {
		q = q.Where("tenant_id = ?", tenantHint)
	}
	var list []RelayChannel
	if err := q.Order("enabled DESC, id ASC").Limit(2).Find(&list).Error; err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, pform.ErrNotFound
	}
	if len(list) > 1 && tenantHint == 0 {
		return nil, fmt.Errorf("ambiguous livechat channelCode %q across multiple tenants; specify tenantId", code)
	}
	ch := &list[0]
	ch.Hydrate()
	if !ch.Enabled {
		return nil, fmt.Errorf("livechat channel %q is disabled", code)
	}
	return ch, nil
}

var liveChatWidgetETag = func() string {
	sum := sha256.Sum256([]byte(liveChatWidgetJS))
	return `"pf-lc-` + hex.EncodeToString(sum[:6]) + `"`
}()

func widgetETagMatches(ifNoneMatch, etag string) bool {
	raw := strings.TrimSpace(ifNoneMatch)
	if raw == "" || etag == "" {
		return false
	}
	if raw == "*" {
		return true
	}
	target := strings.Trim(strings.TrimPrefix(etag, "W/"), `"`)
	for _, part := range strings.Split(raw, ",") {
		cand := strings.Trim(strings.TrimPrefix(strings.TrimSpace(part), "W/"), `"`)
		if cand == target {
			return true
		}
	}
	return false
}

func isValidVisitorEmail(email string) bool {
	if email == "" || len(email) > 254 || strings.ContainsAny(email, " \t\r\n<>") {
		return false
	}
	parsed, err := mail.ParseAddress(email)
	if err != nil || parsed == nil || !strings.EqualFold(parsed.Address, email) {
		return false
	}
	at := strings.LastIndexByte(email, '@')
	if at <= 0 || at >= len(email)-3 {
		return false
	}
	domain := email[at+1:]
	dot := strings.LastIndexByte(domain, '.')
	if dot <= 0 || dot >= len(domain)-1 || strings.HasPrefix(domain, ".") || strings.Contains(domain, "..") {
		return false
	}
	return true
}

func (s *server) handlePublicWidgetJS(c *gin.Context) {
	c.Header("Content-Type", "application/javascript; charset=utf-8")
	c.Header("Cache-Control", "public, max-age=300")
	c.Header("ETag", liveChatWidgetETag)
	if widgetETagMatches(c.GetHeader("If-None-Match"), liveChatWidgetETag) {
		c.Status(http.StatusNotModified)
		return
	}
	c.String(http.StatusOK, liveChatWidgetJS)
}

func (s *server) handlePublicLiveChatSession(c *gin.Context) {
	var in struct {
		ChannelCode  string         `json:"channelCode"`
		SessionToken string         `json:"sessionToken"`
		VisitorID    string         `json:"visitorId"`
		VisitorName  string         `json:"visitorName"`
		VisitorEmail string         `json:"visitorEmail"`
		OrderNo      string         `json:"orderNo"`
		Metadata     map[string]any `json:"metadata"`
		TenantID     int            `json:"tenantId"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid session payload"})
		return
	}
	visitorEmail := strings.ToLower(strings.TrimSpace(in.VisitorEmail))
	if len(visitorEmail) > 254 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "visitorEmail must not exceed 254 characters"})
		return
	}
	if visitorEmail != "" && !isValidVisitorEmail(visitorEmail) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "valid email address is required"})
		return
	}
	visitorName := strings.TrimSpace(in.VisitorName)
	if len(visitorName) > 120 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "visitorName must not exceed 120 characters"})
		return
	}
	tenantHint := in.TenantID
	if tenantHint == 0 {
		if raw := strings.TrimSpace(c.Query("tenantId")); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				tenantHint = n
			}
		}
	}

	ch, err := s.findPublicLiveChatChannel(c.Request.Context(), in.ChannelCode, tenantHint)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "livechat channel not found"})
			return
		}
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	if reqEmail, ok := ch.ConfigMap()["requireEmail"].(bool); ok && reqEmail && visitorEmail == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "valid email address is required"})
		return
	}

	cfg := s.cfg.Resolve(c.Request.Context())
	// Security invariant: NEVER allow an unauthenticated caller supplying a bare visitorId
	// to resume/read an existing conversation! Only a valid HMAC sessionToken may resume its bound visitorId.
	var visitorID string
	rawSessTok := strings.TrimSpace(in.SessionToken)
	if rawSessTok == "" {
		rawSessTok = extractLiveChatToken(c)
	}
	if rawSessTok != "" {
		if claims, vErr := verifyLiveChatToken(cfg.LiveChatSecret, rawSessTok, ""); vErr == nil &&
			claims != nil &&
			claims.TenantID == ch.TenantID &&
			strings.EqualFold(claims.ChannelCode, ch.ChannelCode) &&
			strings.TrimSpace(claims.VisitorID) != "" {
			visitorID = strings.TrimSpace(claims.VisitorID)
		}
	}
	if visitorID == "" {
		visitorID = generateVisitorID()
	}
	if visitorEmail != "" {
		if in.Metadata == nil {
			in.Metadata = map[string]any{}
		}
		in.Metadata["email"] = visitorEmail
		if ord := strings.TrimSpace(in.OrderNo); ord != "" {
			in.Metadata["orderNo"] = ord
		}
		if visitorName != "" && !strings.Contains(strings.ToLower(visitorName), visitorEmail) {
			visitorName = visitorName + " <" + visitorEmail + ">"
		} else if visitorName == "" {
			visitorName = visitorEmail
		}
	}
	if visitorName == "" {
		short := visitorID
		if len(short) > 10 {
			short = short[len(short)-6:]
		}
		visitorName = "访客 " + short
	}

	tctx := pform.WithTenantID(c.Request.Context(), ch.TenantID)
	conv, err := s.findOrCreateConversation(tctx, ch, visitorID, "", visitorName, "", in.Metadata)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	token, err := signLiveChatToken(cfg.LiveChatSecret, liveChatTokenClaims{
		TenantID:    ch.TenantID,
		ConvNo:      conv.ConvNo,
		ChannelCode: ch.ChannelCode,
		VisitorID:   visitorID,
		Exp:         time.Now().Add(liveChatTokenTTL).Unix(),
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to issue session token"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"convNo":        conv.ConvNo,
		"sessionToken":  token,
		"realtimeTopic": "livechat:" + conv.ConvNo,
		"channelCode":   ch.ChannelCode,
		"visitorId":     visitorID,
		"visitorEmail":  visitorEmail,
		"peerName":      conv.PeerName,
	})
}

func extractLiveChatToken(c *gin.Context) string {
	if tok := strings.TrimSpace(c.GetHeader("X-LiveChat-Token")); tok != "" {
		return tok
	}
	return strings.TrimSpace(c.Query("token"))
}

func (s *server) handlePublicLiveChatGetMessages(c *gin.Context) {
	convNo := strings.TrimSpace(c.Query("convNo"))
	if convNo == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "convNo query parameter is required"})
		return
	}
	cfg := s.cfg.Resolve(c.Request.Context())
	claims, err := verifyLiveChatToken(cfg.LiveChatSecret, extractLiveChatToken(c), convNo)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return
	}

	tctx := pform.WithTenantID(c.Request.Context(), claims.TenantID)
	afterID := int64(0)
	if rawAfter := strings.TrimSpace(c.Query("afterId")); rawAfter != "" {
		if n, parseErr := strconv.ParseInt(rawAfter, 10, 64); parseErr == nil && n > 0 {
			afterID = n
		}
	}
	msgs, err := s.messages.All(tctx, func(q *gorm.DB) *gorm.DB {
		q = q.Where("conv_no = ?", convNo)
		if afterID > 0 {
			q = q.Where("id > ?", afterID)
		}
		return q.Order("id ASC").Limit(200)
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"convNo":        convNo,
		"realtimeTopic": "livechat:" + convNo,
		"messages":      msgs,
	})
}

func (s *server) handlePublicLiveChatPostMessage(c *gin.Context) {
	var in struct {
		ConvNo      string         `json:"convNo"`
		Text        string         `json:"text"`
		MsgType     string         `json:"msgType"`
		Media       map[string]any `json:"media"`
		ClientMsgID string         `json:"clientMsgId"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid message payload"})
		return
	}
	convNo := strings.TrimSpace(in.ConvNo)
	if convNo == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "convNo is required"})
		return
	}
	cfg := s.cfg.Resolve(c.Request.Context())
	claims, err := verifyLiveChatToken(cfg.LiveChatSecret, extractLiveChatToken(c), convNo)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return
	}
	if len(in.Text) > 4000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "message text must not exceed 4000 bytes"})
		return
	}
	text := strings.TrimSpace(in.Text)
	if text == "" && len(in.Media) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "text or media is required"})
		return
	}

	tctx := pform.WithTenantID(c.Request.Context(), claims.TenantID)
	conv, err := s.conversations.FirstWhere(tctx, "conv_no = ?", convNo)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "conversation not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	ch, err := s.channels.FirstWhere(tctx, "channel_code = ?", conv.ChannelCode)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "channel not found"})
		return
	}

	msg, dup, _, err := s.ingestMessage(tctx, ch, inboundMessageInput{
		ConvNo:        conv.ConvNo,
		ExternalPeer:  conv.ExternalPeerID,
		PeerName:      conv.PeerName,
		ExternalMsgID: strings.TrimSpace(in.ClientMsgID),
		Direction:     DirectionInbound,
		SenderType:    SenderCustomer,
		SenderID:      claims.VisitorID,
		SenderName:    conv.PeerName,
		MsgType:       NormalizeMsgType(in.MsgType),
		Text:          text,
		Media:         in.Media,
		Raw: map[string]any{
			"source":      "livechat",
			"clientMsgId": strings.TrimSpace(in.ClientMsgID),
		},
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"ok":        true,
		"duplicate": dup,
		"convNo":    conv.ConvNo,
		"message":   msg,
	})
}

// liveChatWidgetJS is a lightweight, zero-dependency embeddable LiveChat bubble script.
// Usage:
//   <script src="https://gateway.example.com/api/relay/public/widget.js"
//           data-channel="web_support"
//           data-api-base="https://gateway.example.com/api/relay"
//           data-title="在线客服"></script>
const liveChatWidgetJS = `(function () {
  if (window.__pfRelayLiveChatLoaded) return;
  window.__pfRelayLiveChatLoaded = true;

  var script = document.currentScript || (function () {
    var list = document.getElementsByTagName("script");
    return list[list.length - 1];
  })();

  var channelCode = (script && script.getAttribute("data-channel")) || "livechat";
  var title = (script && script.getAttribute("data-title")) || "Live Support";
  var isZh = ((document.documentElement && document.documentElement.lang) || navigator.language || "").toLowerCase().indexOf("zh") === 0;
  var greeting = (script && script.getAttribute("data-greeting")) || (isZh ? "您好！请问有什么可以帮您？" : "Hi! How can we help you today?");
  var placeholder = (script && script.getAttribute("data-placeholder")) || (isZh ? "输入消息..." : "Type a message...");
  var sendLabel = (script && script.getAttribute("data-send")) || (isZh ? "发送" : "Send");
  var rawAccent = ((script && script.getAttribute("data-color")) || "").trim();
  var accent = /^#[0-9a-fA-F]{3,8}$/.test(rawAccent) ? rawAccent : "#2563eb";
  var visitorName = (script && script.getAttribute("data-visitor-name")) || "";
  var visitorEmail = (script && script.getAttribute("data-visitor-email")) || "";
  var requireEmail = (script && script.getAttribute("data-require-email")) !== "false";
  var tenantId = (script && script.getAttribute("data-tenant-id")) || "";
  var apiBase = (script && script.getAttribute("data-api-base")) || "";
  if (!apiBase && script && script.src) {
    try {
      var u = new URL(script.src, window.location.href);
      apiBase = u.origin + u.pathname.replace(/\/public\/widget\.js.*$/, "");
    } catch (e) {
      apiBase = "/api/relay";
    }
  }
  apiBase = apiBase.replace(/\/+$/, "");

  function pickAccentInk(hex) {
    var m = /^#?([0-9a-f]{6})$/i.exec((hex || "").trim());
    if (!m) return "#ffffff";
    var n = parseInt(m[1], 16);
    var r = (n >> 16) & 255, g = (n >> 8) & 255, b = n & 255;
    var lum = (0.299 * r + 0.587 * g + 0.114 * b) / 255;
    return lum > 0.62 ? "#051b0e" : "#ffffff";
  }
  var accentInk = pickAccentInk(accent);

  var storageKey = "pf_relay_lc_" + channelCode;
  var profileKey = "pf_relay_lc_profile_" + channelCode;
  var state = { open: false, session: null, profile: { email: visitorEmail.trim(), name: visitorName.trim(), orderNo: "" }, messages: [], lastId: 0, pollTimer: null };

  try {
    var savedProf = localStorage.getItem(profileKey);
    if (savedProf) {
      var parsedProf = JSON.parse(savedProf);
      if (parsedProf && parsedProf.email && !state.profile.email) state.profile.email = parsedProf.email;
      if (parsedProf && parsedProf.name && !state.profile.name) state.profile.name = parsedProf.name;
      if (parsedProf && parsedProf.orderNo) state.profile.orderNo = parsedProf.orderNo;
    }
    var saved = localStorage.getItem(storageKey);
    if (saved) {
      var parsedSess = JSON.parse(saved);
      if (parsedSess && parsedSess.convNo && parsedSess.sessionToken) {
        if (!requireEmail || state.profile.email || (parsedSess.visitorEmail) || (parsedSess.peerName && parsedSess.peerName.indexOf("@") !== -1)) {
          state.session = parsedSess;
          if (!state.profile.email && parsedSess.visitorEmail) state.profile.email = parsedSess.visitorEmail;
        }
      }
    }
  } catch (e) {}

  function validEmail(s) {
    return /^[^\s@]+@[^\s@]+\.[^\s@]{2,}$/.test((s || "").trim());
  }

  var host = document.createElement("div");
  host.id = "pf-relay-livechat-host";
  document.body.appendChild(host);
  var root = host.attachShadow ? host.attachShadow({ mode: "open" }) : host;

  var hasBuybar = document.body && document.body.classList && document.body.classList.contains("has-buybar");
  var mobileBottom = hasBuybar ? "86px" : "20px";
  var mobileBoxBottom = hasBuybar ? "150px" : "86px";
  var style = document.createElement("style");
  style.textContent = [
    ".pf-lc-btn{position:fixed;right:20px;bottom:20px;z-index:2147483000;width:54px;height:54px;border-radius:50%;border:none;cursor:pointer;background:" + accent + ";color:" + accentInk + ";font-size:22px;box-shadow:0 8px 24px rgba(15,23,42,.32);display:flex;align-items:center;justify-content:center;font-family:system-ui,-apple-system,sans-serif}",
    ".pf-lc-box{position:fixed;right:20px;bottom:86px;z-index:2147483000;width:350px;max-width:calc(100vw - 32px);height:480px;max-height:calc(100vh - 110px);background:#fff;border-radius:14px;box-shadow:0 16px 40px rgba(15,23,42,.28);border:1px solid #e2e8f0;display:none;flex-direction:column;overflow:hidden;font-family:system-ui,-apple-system,sans-serif;color:#0f172a}",
    "@media(max-width:900px){.pf-lc-btn{right:14px;bottom:" + mobileBottom + ";width:48px;height:48px;font-size:20px}.pf-lc-box{right:14px;bottom:" + mobileBoxBottom + ";max-height:calc(100vh - 180px)}}",
    ".pf-lc-box.open{display:flex}",
    ".pf-lc-hdr{background:" + accent + ";color:" + accentInk + ";padding:12px 14px;display:flex;align-items:center;justify-content:space-between;font-weight:700;font-size:14px}",
    ".pf-lc-sub{font-size:11px;font-weight:500;opacity:.82;margin-top:2px}",
    ".pf-lc-close{background:transparent;border:none;color:" + accentInk + ";font-size:20px;cursor:pointer;line-height:1;padding:0 2px}",
    ".pf-lc-pre{flex:1;padding:18px 16px;background:#f8fafc;display:flex;flex-direction:column;gap:12px;overflow-y:auto}",
    ".pf-lc-pre h4{margin:0;font-size:15px;color:#0f172a}",
    ".pf-lc-pre p{margin:0;font-size:12.5px;color:#475569;line-height:1.5}",
    ".pf-lc-field{display:flex;flex-direction:column;gap:5px;font-size:12px;font-weight:600;color:#334155}",
    ".pf-lc-field input{border:1px solid #cbd5e1;border-radius:8px;padding:9px 11px;font-size:13px;outline:none;background:#fff;color:#0f172a}",
    ".pf-lc-field input:focus{border-color:" + accent + "}",
    ".pf-lc-err{color:#dc2626;font-size:12px;min-height:16px}",
    ".pf-lc-start{border:none;border-radius:9px;background:" + accent + ";color:" + accentInk + ";padding:10px 14px;font-size:13.5px;font-weight:700;cursor:pointer}",
    ".pf-lc-start:disabled{opacity:.6;cursor:wait}",
    ".pf-lc-list{flex:1;overflow-y:auto;padding:12px;background:#f8fafc;display:flex;flex-direction:column;gap:8px}",
    ".pf-lc-msg{max-width:82%;padding:8px 11px;border-radius:10px;font-size:13px;line-height:1.45;word-break:break-word;white-space:pre-wrap}",
    ".pf-lc-msg.in{align-self:flex-end;background:" + accent + ";color:" + accentInk + ";border-bottom-right-radius:3px}",
    ".pf-lc-msg.out{align-self:flex-start;background:#fff;color:#0f172a;border:1px solid #e2e8f0;border-bottom-left-radius:3px}",
    ".pf-lc-meta{font-size:11px;opacity:.68;margin-top:3px}",
    ".pf-lc-form{display:flex;gap:6px;padding:10px;border-top:1px solid #e2e8f0;background:#fff}",
    ".pf-lc-input{flex:1;border:1px solid #cbd5e1;border-radius:8px;padding:8px 10px;font-size:13px;outline:none}",
    ".pf-lc-send{border:none;border-radius:8px;background:" + accent + ";color:" + accentInk + ";padding:0 14px;font-size:13px;font-weight:700;cursor:pointer}",
    ".pf-lc-empty{text-align:center;color:#64748b;font-size:12px;margin-top:24px}",
    ".pf-lc-hidden{display:none!important}"
  ].join("");
  root.appendChild(style);

  var btn = document.createElement("button");
  btn.className = "pf-lc-btn";
  btn.type = "button";
  btn.setAttribute("aria-label", title);
  btn.textContent = "💬";

  var box = document.createElement("div");
  box.className = "pf-lc-box";
  box.innerHTML =
    '<div class="pf-lc-hdr"><div><div class="pf-lc-title"></div><div class="pf-lc-sub"></div></div><button class="pf-lc-close" type="button">&times;</button></div>' +
    '<form class="pf-lc-pre">' +
      '<h4>' + (isZh ? '开始 24/7 在线客服' : 'Start 24/7 Live Support') + '</h4>' +
      '<p>' + (isZh ? '请先填写联系邮箱，以便客服实时跟进或回复您的订单问题。' : 'Enter your email so our 24/7 desk can follow up & locate your order.') + '</p>' +
      '<label class="pf-lc-field">' + (isZh ? '联系邮箱 *' : 'Your Email *') + '<input type="email" name="email" required placeholder="you@example.com" /></label>' +
      '<label class="pf-lc-field">' + (isZh ? '昵称或订单号（选填）' : 'Name or Order No. (optional)') + '<input type="text" name="name" placeholder="' + (isZh ? '如 Alex 或 LW-2026...' : 'e.g. Alex or LW-2026...') + '" /></label>' +
      '<div class="pf-lc-err"></div>' +
      '<button class="pf-lc-start" type="submit">' + (isZh ? '进入在线对话 →' : 'Start Live Chat →') + '</button>' +
    '</form>' +
    '<div class="pf-lc-list"><div class="pf-lc-empty"></div></div>' +
    '<form class="pf-lc-form"><input class="pf-lc-input" /><button class="pf-lc-send" type="submit"></button></form>';
  box.querySelector(".pf-lc-title").textContent = title;
  box.querySelector(".pf-lc-empty").textContent = greeting;
  box.querySelector(".pf-lc-input").setAttribute("placeholder", placeholder);
  box.querySelector(".pf-lc-send").textContent = sendLabel;

  root.appendChild(btn);
  root.appendChild(box);

  var subEl = box.querySelector(".pf-lc-sub");
  var preEl = box.querySelector(".pf-lc-pre");
  var preEmailEl = preEl.querySelector('input[name="email"]');
  var preNameEl = preEl.querySelector('input[name="name"]');
  var preErrEl = preEl.querySelector(".pf-lc-err");
  var preBtnEl = preEl.querySelector(".pf-lc-start");
  var listEl = box.querySelector(".pf-lc-list");
  var formEl = box.querySelector(".pf-lc-form");
  var inputEl = box.querySelector(".pf-lc-input");
  var closeEl = box.querySelector(".pf-lc-close");

  if (state.profile.email) preEmailEl.value = state.profile.email;
  if (state.profile.name) preNameEl.value = state.profile.name;

  function needsPreChat() {
    return requireEmail && !validEmail(state.profile.email);
  }

  function syncModeUI() {
    var gate = needsPreChat();
    preEl.classList.toggle("pf-lc-hidden", !gate);
    listEl.classList.toggle("pf-lc-hidden", gate);
    formEl.classList.toggle("pf-lc-hidden", gate);
    subEl.textContent = state.profile.email ? state.profile.email : (isZh ? "7×24 真人客服" : "24/7 Live Desk");
  }
  syncModeUI();

  function renderMessages() {
    listEl.innerHTML = "";
    if (!state.messages.length) {
      var empty = document.createElement("div");
      empty.className = "pf-lc-empty";
      empty.textContent = greeting;
      listEl.appendChild(empty);
      return;
    }
    state.messages.forEach(function (m) {
      var item = document.createElement("div");
      item.className = "pf-lc-msg " + (m.direction === "inbound" ? "in" : "out");
      item.textContent = m.text || "[" + (m.msgType || "message") + "]";
      if (m.senderName) {
        var meta = document.createElement("div");
        meta.className = "pf-lc-meta";
        meta.textContent = m.senderName;
        item.appendChild(meta);
      }
      listEl.appendChild(item);
    });
    listEl.scrollTop = listEl.scrollHeight;
  }

  function ensureSession() {
    if (state.session && state.session.convNo && state.session.sessionToken) {
      return Promise.resolve(state.session);
    }
    var payload = {
      channelCode: channelCode,
      sessionToken: (state.session && state.session.sessionToken) || "",
      visitorName: state.profile.name || visitorName,
      visitorEmail: state.profile.email || visitorEmail,
      orderNo: state.profile.orderNo || "",
      metadata: { pageUrl: window.location.href, pageTitle: document.title, email: state.profile.email || "" }
    };
    if (tenantId) payload.tenantId = parseInt(tenantId, 10) || 0;
    return fetch(apiBase + "/public/livechat/session", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload)
    }).then(function (r) {
      if (!r.ok) throw new Error("session failed: " + r.status);
      return r.json();
    }).then(function (data) {
      state.session = data;
      try { localStorage.setItem(storageKey, JSON.stringify(data)); } catch (e) {}
      return data;
    });
  }

  function fetchMessages() {
    if (!state.session) return Promise.resolve();
    var url = apiBase + "/public/livechat/messages?convNo=" + encodeURIComponent(state.session.convNo);
    if (state.lastId > 0) url += "&afterId=" + state.lastId;
    return fetch(url, {
      headers: { "X-LiveChat-Token": state.session.sessionToken }
    }).then(function (r) {
      if (r.status === 401) {
        state.session = null;
        try { localStorage.removeItem(storageKey); } catch (e) {}
        return null;
      }
      return r.json();
    }).then(function (data) {
      if (!data || !Array.isArray(data.messages)) return;
      if (data.messages.length) {
        data.messages.forEach(function (m) {
          if (!state.messages.some(function (x) { return x.id === m.id; })) {
            state.messages.push(m);
            if (m.id > state.lastId) state.lastId = m.id;
          }
        });
        renderMessages();
      }
    }).catch(function () {});
  }

  function startPolling() {
    if (state.pollTimer) return;
    state.pollTimer = setInterval(function () {
      if (state.open && state.session) fetchMessages();
    }, 3000);
  }

  function toggleOpen(force) {
    state.open = typeof force === "boolean" ? force : !state.open;
    box.classList.toggle("open", state.open);
    syncModeUI();
    if (state.open) {
      if (needsPreChat()) {
        preEmailEl.focus();
      } else {
        ensureSession().then(fetchMessages).then(startPolling).catch(function () {});
        inputEl.focus();
      }
    }
  }

  preEl.addEventListener("submit", function (e) {
    e.preventDefault();
    preErrEl.textContent = "";
    var em = (preEmailEl.value || "").trim().toLowerCase();
    var nm = (preNameEl.value || "").trim();
    if (!validEmail(em)) {
      preErrEl.textContent = isZh ? "请输入有效的邮箱地址" : "Please enter a valid email address.";
      preEmailEl.focus();
      return;
    }
    state.profile.email = em;
    state.profile.name = nm;
    state.session = null;
    try { localStorage.setItem(profileKey, JSON.stringify(state.profile)); } catch (err) {}
    preBtnEl.disabled = true;
    ensureSession().then(function () {
      syncModeUI();
      return fetchMessages();
    }).then(function () {
      startPolling();
      inputEl.focus();
    }).catch(function () {
      preErrEl.textContent = isZh ? "连接客服失败，请稍后重试" : "Failed to connect. Please try again.";
    }).finally(function () {
      preBtnEl.disabled = false;
    });
  });

  btn.addEventListener("click", function () { toggleOpen(); });
  closeEl.addEventListener("click", function () { toggleOpen(false); });
  window.PFRelayLiveChat = { open: function () { toggleOpen(true); }, close: function () { toggleOpen(false); }, toggle: function () { toggleOpen(); } };
  document.addEventListener("click", function (e) {
    if (e.target && e.target.closest && e.target.closest("[data-open-livechat]")) {
      e.preventDefault();
      toggleOpen(true);
    }
  });
  if (window.location.search.indexOf("fun=LiveChatOpen") !== -1) {
    setTimeout(function () { toggleOpen(true); }, 300);
  }
  formEl.addEventListener("submit", function (e) {
    e.preventDefault();
    if (needsPreChat()) { syncModeUI(); preEmailEl.focus(); return; }
    var txt = (inputEl.value || "").trim();
    if (!txt) return;
    inputEl.value = "";
    ensureSession().then(function (sess) {
      return fetch(apiBase + "/public/livechat/messages", {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          "X-LiveChat-Token": sess.sessionToken
        },
        body: JSON.stringify({
          convNo: sess.convNo,
          text: txt,
          msgType: "text",
          clientMsgId: "lc_" + Date.now() + "_" + Math.random().toString(36).slice(2, 8)
        })
      });
    }).then(function (r) { return r.json(); }).then(function (res) {
      if (res && res.message) {
        if (!state.messages.some(function (x) { return x.id === res.message.id; })) {
          state.messages.push(res.message);
          if (res.message.id > state.lastId) state.lastId = res.message.id;
        }
        renderMessages();
      }
    }).catch(function () {});
  });
})();
`
