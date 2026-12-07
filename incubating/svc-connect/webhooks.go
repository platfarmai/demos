package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pfnet"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

// WebhookHub verifies incoming third-party webhooks, decrypts provider payloads,
// deduplicates events, fans out normalized ConnectorEvent JSON to matching WebhookRoutes,
// and logs deliveries with replay support.
type WebhookHub struct {
	db         *gorm.DB
	pfc        *pfclient.Client
	secrets    SecretResolver
	deliverHC  *http.Client
	eventRepo  *pform.TenantRepo[WebhookEvent]
	routeRepo  *pform.TenantRepo[WebhookRoute]
	logRepo    *pform.TenantRepo[DeliveryLog]
}

func NewWebhookHub(db *gorm.DB, pfc *pfclient.Client, secrets SecretResolver) *WebhookHub {
	return &WebhookHub{
		db:        db,
		pfc:       pfc,
		secrets:   secrets,
		deliverHC: pfnet.NewSafeExternalClient(10 * time.Second),
		eventRepo: pform.NewTenantRepo[WebhookEvent](db),
		routeRepo: pform.NewTenantRepo[WebhookRoute](db),
		logRepo:   pform.NewTenantRepo[DeliveryLog](db),
	}
}

func (h *WebhookHub) findAppForWebhook(ctx context.Context, provider, appKey string, tenantHint int) (*ConnectorApp, error) {
	q := h.db.WithContext(ctx).Where("provider = ? AND app_key = ?", provider, appKey)
	if tenantHint > 0 {
		q = q.Where("tenant_id = ?", tenantHint)
	}
	var apps []ConnectorApp
	if err := q.Order("enabled DESC, id ASC").Limit(2).Find(&apps).Error; err != nil {
		return nil, err
	}
	if len(apps) == 0 {
		return nil, pform.ErrNotFound
	}
	if len(apps) > 1 && tenantHint == 0 {
		return nil, fmt.Errorf("ambiguous appKey %q across multiple tenants; specify ?tenantId=", appKey)
	}
	app := &apps[0]
	app.Hydrate()
	if !app.Enabled {
		return nil, fmt.Errorf("connector app %q is disabled", appKey)
	}
	return app, nil
}

// HandleWebhook handles both GET (handshake/verification) and POST (event delivery)
// on public route /api/connect/webhooks/:provider/:appKey.
func (h *WebhookHub) HandleWebhook(c *gin.Context) {
	provider := strings.ToLower(strings.TrimSpace(c.Param("provider")))
	appKey := strings.TrimSpace(c.Param("appKey"))
	if !ValidProvider(provider) || appKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid provider or appKey"})
		return
	}

	var tenantHint int
	if tidStr := strings.TrimSpace(c.Query("tenantId")); tidStr != "" {
		if v, err := strconv.Atoi(tidStr); err == nil && v > 0 {
			tenantHint = v
		}
	}

	app, err := h.findAppForWebhook(c.Request.Context(), provider, appKey, tenantHint)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "connector app not found"})
			return
		}
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}

	secrets, sErr := h.secrets.Resolve(c.Request.Context(), app)
	if sErr != nil && provider != ProviderSandbox {
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to load connector credentials"})
		return
	}

	switch provider {
	case ProviderWeChatMP:
		h.handleWeChatMP(c, app, secrets)
	case ProviderWeCom:
		h.handleWeCom(c, app, secrets)
	case ProviderFeishu:
		h.handleFeishu(c, app, secrets)
	case ProviderDiscord:
		h.handleDiscord(c, app, secrets)
	case ProviderSandbox:
		h.handleSandbox(c, app, secrets)
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported provider"})
	}
}

// ── WeChat MP (SHA1 + echostr + XML + optional AES) ─────────────────

func (h *WebhookHub) handleWeChatMP(c *gin.Context, app *ConnectorApp, secrets map[string]string) {
	token := strings.TrimSpace(secrets["token"])
	signature := strings.TrimSpace(c.Query("signature"))
	timestamp := strings.TrimSpace(c.Query("timestamp"))
	nonce := strings.TrimSpace(c.Query("nonce"))

	if token == "" {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "wechat_mp token not configured"})
		return
	}
	if !verifyWeChatSHA1(signature, token, timestamp, nonce) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid wechat_mp signature"})
		return
	}

	if c.Request.Method == http.MethodGet {
		c.String(http.StatusOK, c.Query("echostr"))
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(c.Request.Body, 2<<20))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to read body"})
		return
	}

	xmlMap, err := parseFlatXML(rawBody)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid XML payload"})
		return
	}

	// Support optional AES safe-mode encryption if <Encrypt> is present.
	rawText := string(rawBody)
	if encVal := stringFromMap(xmlMap, "Encrypt"); encVal != "" {
		msgSig := strings.TrimSpace(c.Query("msg_signature"))
		aesKey := strings.TrimSpace(secrets["encoding_aes_key"])
		if aesKey == "" || !verifyWeChatSHA1(msgSig, token, timestamp, nonce, encVal) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid wechat_mp encrypted message signature"})
			return
		}
		plain, _, dErr := DecryptWeComMessage(aesKey, encVal, strings.TrimSpace(secrets["app_id"]))
		if dErr != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "decrypt wechat_mp message failed"})
			return
		}
		xmlMap, err = parseFlatXML(plain)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid decrypted XML payload"})
			return
		}
		rawText = string(plain)
	}

	eventType := normalizeWeChatEventType(xmlMap)
	extID := normalizeWeChatExternalID(xmlMap, rawText)
	if _, _, _, err := h.ingestAndFanOut(c.Request.Context(), app, secrets, extID, eventType, xmlMap, rawText); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.String(http.StatusOK, "success")
}

// ── WeCom / WeChat KF (SHA1 + AES-256-CBC PKCS#7 + XML) ─────────────

func (h *WebhookHub) handleWeCom(c *gin.Context, app *ConnectorApp, secrets map[string]string) {
	token := strings.TrimSpace(secrets["token"])
	aesKey := strings.TrimSpace(secrets["encoding_aes_key"])
	expectedCorpID := strings.TrimSpace(secrets["corp_id"])
	msgSig := strings.TrimSpace(c.Query("msg_signature"))
	timestamp := strings.TrimSpace(c.Query("timestamp"))
	nonce := strings.TrimSpace(c.Query("nonce"))

	if token == "" || aesKey == "" {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "wecom token or encoding_aes_key not configured"})
		return
	}

	if c.Request.Method == http.MethodGet {
		echostr := strings.TrimSpace(c.Query("echostr"))
		if echostr == "" || !verifyWeChatSHA1(msgSig, token, timestamp, nonce, echostr) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid wecom echostr signature"})
			return
		}
		plain, _, err := DecryptWeComMessage(aesKey, echostr, expectedCorpID)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "failed to decrypt wecom echostr"})
			return
		}
		c.String(http.StatusOK, string(plain))
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(c.Request.Body, 2<<20))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to read body"})
		return
	}
	outerMap, err := parseFlatXML(rawBody)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid wecom outer XML"})
		return
	}
	encVal := stringFromMap(outerMap, "Encrypt")
	if encVal == "" || !verifyWeChatSHA1(msgSig, token, timestamp, nonce, encVal) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid wecom msg_signature"})
		return
	}
	plain, _, err := DecryptWeComMessage(aesKey, encVal, expectedCorpID)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "failed to decrypt wecom message"})
		return
	}
	innerMap, err := parseFlatXML(plain)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid decrypted wecom XML"})
		return
	}

	eventType := normalizeWeChatEventType(innerMap)
	extID := normalizeWeChatExternalID(innerMap, string(plain))
	if _, _, _, err := h.ingestAndFanOut(c.Request.Context(), app, secrets, extID, eventType, innerMap, string(plain)); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.String(http.StatusOK, "success")
}

// ── Feishu / Lark (url_verification + X-Lark-Signature SHA256) ──────

func (h *WebhookHub) handleFeishu(c *gin.Context, app *ConnectorApp, secrets map[string]string) {
	if c.Request.Method == http.MethodGet {
		c.JSON(http.StatusOK, gin.H{"ok": true, "provider": ProviderFeishu})
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(c.Request.Body, 2<<20))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to read body"})
		return
	}

	encryptKey := strings.TrimSpace(secrets["encrypt_key"])
	verifyToken := strings.TrimSpace(secrets["verification_token"])
	if encryptKey == "" && verifyToken == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "feishu verification_token or encrypt_key not configured"})
		return
	}
	larkSig := strings.TrimSpace(c.GetHeader("X-Lark-Signature"))
	larkTS := strings.TrimSpace(c.GetHeader("X-Lark-Request-Timestamp"))
	larkNonce := strings.TrimSpace(c.GetHeader("X-Lark-Request-Nonce"))

	// If X-Lark-Signature is present, always verify it with encrypt_key.
	if larkSig != "" {
		if encryptKey == "" || !verifyFeishuSignature(larkTS, larkNonce, encryptKey, rawBody, larkSig) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid feishu signature"})
			return
		}
	}

	var payload map[string]any
	if err := json.Unmarshal(rawBody, &payload); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid feishu JSON payload"})
		return
	}

	// Decrypt optional Feishu {"encrypt": "..."} envelope.
	effectiveRaw := string(rawBody)
	wasEncrypted := false
	if encStr, ok := payload["encrypt"].(string); ok && strings.TrimSpace(encStr) != "" {
		if encryptKey == "" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "feishu encrypt_key not configured"})
			return
		}
		plain, dErr := decryptFeishuPayload(encryptKey, encStr)
		if dErr != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "failed to decrypt feishu payload"})
			return
		}
		if err := json.Unmarshal(plain, &payload); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid decrypted feishu JSON"})
			return
		}
		effectiveRaw = string(plain)
		wasEncrypted = true
	}

	// Handle url_verification handshake (Fail-Closed).
	if typ, _ := payload["type"].(string); typ == "url_verification" {
		if verifyToken != "" {
			tok, _ := payload["token"].(string)
			if subtle.ConstantTimeCompare([]byte(tok), []byte(verifyToken)) != 1 {
				c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid feishu verification_token"})
				return
			}
		} else if !wasEncrypted && larkSig == "" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unverified feishu url_verification"})
			return
		}
		challenge, _ := payload["challenge"].(string)
		c.JSON(http.StatusOK, gin.H{"challenge": challenge})
		return
	}

	// Require signature on event callbacks when encrypt_key is configured.
	if encryptKey != "" && larkSig == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "missing X-Lark-Signature"})
		return
	}
	tok := ""
	if hdr, ok := payload["header"].(map[string]any); ok {
		tok, _ = hdr["token"].(string)
	}
	if tok == "" {
		tok, _ = payload["token"].(string)
	}
	// If verification_token is configured: always require match when encryptKey == "", or when token is present in payload.
	if verifyToken != "" && (encryptKey == "" || tok != "") {
		if subtle.ConstantTimeCompare([]byte(tok), []byte(verifyToken)) != 1 {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid feishu token"})
			return
		}
	}

	eventID := ""
	eventType := ""
	if hdr, ok := payload["header"].(map[string]any); ok {
		eventID, _ = hdr["event_id"].(string)
		eventType, _ = hdr["event_type"].(string)
	}
	if eventID == "" {
		eventID, _ = payload["uuid"].(string)
	}
	if eventType == "" {
		if ev, ok := payload["event"].(map[string]any); ok {
			eventType, _ = ev["type"].(string)
		}
	}
	if eventType == "" {
		eventType = "feishu.event"
	}
	if eventID == "" {
		eventID = sha256Hex(effectiveRaw)
	}

	if _, _, _, err := h.ingestAndFanOut(c.Request.Context(), app, secrets, eventID, eventType, payload, effectiveRaw); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": 0})
}

// ── Discord (Ed25519 signature + PING type 1) ───────────────────────

func (h *WebhookHub) handleDiscord(c *gin.Context, app *ConnectorApp, secrets map[string]string) {
	if c.Request.Method == http.MethodGet {
		c.JSON(http.StatusOK, gin.H{"ok": true, "provider": ProviderDiscord})
		return
	}

	pubHex := strings.TrimSpace(secrets["public_key"])
	sigHex := strings.TrimSpace(c.GetHeader("X-Signature-Ed25519"))
	ts := strings.TrimSpace(c.GetHeader("X-Signature-Timestamp"))
	if pubHex == "" || sigHex == "" || ts == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "missing discord signature or public_key"})
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(c.Request.Body, 2<<20))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to read body"})
		return
	}

	if !verifyDiscordEd25519(pubHex, sigHex, ts, rawBody) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid discord Ed25519 signature"})
		return
	}

	var payload map[string]any
	if err := json.Unmarshal(rawBody, &payload); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid discord JSON payload"})
		return
	}

	// Discord Interactions PING handshake (type == 1) -> respond {"type": 1}.
	typNum := 0
	if f, ok := payload["type"].(float64); ok {
		typNum = int(f)
	}
	if typNum == 1 {
		c.JSON(http.StatusOK, gin.H{"type": 1})
		return
	}

	eventID, _ := payload["id"].(string)
	if eventID == "" {
		eventID = sha256Hex(string(rawBody))
	}
	eventType, _ := payload["t"].(string)
	if eventType == "" {
		switch typNum {
		case 2:
			eventType = "interaction.command"
		case 3:
			eventType = "interaction.component"
		case 4:
			eventType = "interaction.autocomplete"
		case 5:
			eventType = "interaction.modal"
		default:
			eventType = fmt.Sprintf("discord.type_%d", typNum)
		}
	}

	ev, dup, logs, err := h.ingestAndFanOut(c.Request.Context(), app, secrets, eventID, eventType, payload, string(rawBody))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":         true,
		"eventId":    ev.ID,
		"duplicate":  dup,
		"deliveries": len(logs),
	})
}

// ── Sandbox (optional HMAC-SHA256 + JSON) ───────────────────────────

func (h *WebhookHub) handleSandbox(c *gin.Context, app *ConnectorApp, secrets map[string]string) {
	if c.Request.Method == http.MethodGet {
		if ch := c.Query("echostr"); ch != "" {
			c.String(http.StatusOK, ch)
			return
		}
		if ch := c.Query("challenge"); ch != "" {
			c.String(http.StatusOK, ch)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "provider": ProviderSandbox, "appKey": app.AppKey})
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(c.Request.Body, 2<<20))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to read body"})
		return
	}

	if secret := strings.TrimSpace(secrets["webhook_secret"]); secret != "" {
		sig := strings.TrimSpace(c.GetHeader("X-Connect-Signature"))
		if !verifyHMACSHA256(secret, rawBody, sig) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid sandbox webhook signature"})
			return
		}
	}

	var payload map[string]any
	if err := json.Unmarshal(rawBody, &payload); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sandbox JSON payload"})
		return
	}

	eventID := firstNonEmptyString(payload, "eventId", "externalEventId", "id")
	if eventID == "" {
		eventID = sha256Hex(string(rawBody))
	}
	eventType := firstNonEmptyString(payload, "eventType", "type", "event")
	if eventType == "" {
		eventType = "sandbox.event"
	}

	ev, dup, logs, err := h.ingestAndFanOut(c.Request.Context(), app, secrets, eventID, eventType, payload, string(rawBody))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":         true,
		"eventId":    ev.ID,
		"duplicate":  dup,
		"deliveries": logs,
	})
}

// ── Ingest, Dedup, Fan-Out & Replay ─────────────────────────────────

func (h *WebhookHub) ingestAndFanOut(
	ctx context.Context,
	app *ConnectorApp,
	secrets map[string]string,
	externalEventID string,
	eventType string,
	data map[string]any,
	rawText string,
) (*WebhookEvent, bool, []DeliveryLog, error) {
	tctx := pform.WithTenantID(ctx, app.TenantID)
	now := time.Now().UTC()

	envelopeBytes, _ := json.Marshal(map[string]any{
		"data": data,
		"raw":  rawText,
	})

	ev := WebhookEvent{
		TenantID:        app.TenantID,
		AppKey:          app.AppKey,
		Provider:        app.Provider,
		ExternalEventID: externalEventID,
		EventType:       eventType,
		PayloadJSON:     pform.RawJSON(envelopeBytes),
		ReceivedAt:      now,
	}
	if err := h.eventRepo.Create(tctx, &ev); err != nil {
		if pform.IsUniqueViolation(err) {
			existing, fErr := h.eventRepo.FirstWhere(tctx, "app_key = ? AND external_event_id = ?", app.AppKey, externalEventID)
			if fErr == nil && existing != nil {
				return existing, true, nil, nil
			}
			return &ev, true, nil, nil
		}
		return nil, false, nil, err
	}

	routes, err := h.routeRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("app_key = ? AND enabled = ?", app.AppKey, true).Order("priority ASC, id ASC")
	})
	if err != nil {
		return &ev, false, nil, err
	}

	wireEvent := ConnectorEvent{
		ID:              ev.ID,
		TenantID:        app.TenantID,
		AppKey:          app.AppKey,
		Provider:        app.Provider,
		ExternalEventID: externalEventID,
		EventType:       eventType,
		ReceivedAt:      now,
		Data:            data,
		Raw:             rawText,
	}

	logs := make([]DeliveryLog, 0, len(routes))
	for i := range routes {
		rt := &routes[i]
		if !matchEventPattern(rt.EventPattern, eventType) {
			continue
		}
		dl := h.deliverToRoute(tctx, app, secrets, rt, wireEvent)
		logs = append(logs, dl)
	}
	return &ev, false, logs, nil
}

func isRelativeConnectGatewayPath(raw string) bool {
	s := strings.TrimSpace(raw)
	return strings.HasPrefix(s, "/api/") && !strings.HasPrefix(s, "//") && !strings.HasPrefix(s, `/\`) && !strings.ContainsAny(s, "\r\n\t\\")
}

func (h *WebhookHub) deliverToRoute(
	tctx context.Context,
	app *ConnectorApp,
	secrets map[string]string,
	route *WebhookRoute,
	wireEvent ConnectorEvent,
) DeliveryLog {
	payloadBytes, _ := json.Marshal(wireEvent)
	started := time.Now()

	dl := DeliveryLog{
		TenantID:  app.TenantID,
		EventID:   wireEvent.ID,
		RouteID:   route.ID,
		TargetURL: route.TargetURL,
		Status:    "failed",
		CreatedAt: time.Now().UTC(),
	}

	targetURL := strings.TrimSpace(route.TargetURL)
	if isRelativeConnectGatewayPath(targetURL) {
		if h.pfc == nil {
			dl.ErrorMsg = "pfclient is not configured for internal gateway route"
			dl.LatencyMS = time.Since(started).Milliseconds()
			_ = h.logRepo.Create(tctx, &dl)
			return dl
		}
		doErr := h.pfc.DoJSON(tctx, http.MethodPost, targetURL, wireEvent, nil)
		dl.LatencyMS = time.Since(started).Milliseconds()
		if doErr == nil {
			dl.HTTPStatus = http.StatusOK
			dl.Status = "ok"
		} else {
			var apiErr *pfclient.APIError
			if errors.As(doErr, &apiErr) {
				dl.HTTPStatus = apiErr.StatusCode
			}
			msg := strings.TrimSpace(doErr.Error())
			if len(msg) > 512 {
				msg = msg[:512]
			}
			dl.ErrorMsg = msg
		}
		_ = h.logRepo.Create(tctx, &dl)
		return dl
	}

	if err := pfnet.ValidateExternalURL(targetURL); err != nil {
		dl.ErrorMsg = err.Error()
		dl.LatencyMS = time.Since(started).Milliseconds()
		_ = h.logRepo.Create(tctx, &dl)
		return dl
	}
	if strings.EqualFold(strings.TrimSpace(route.AuthMode), "service_token") {
		dl.ErrorMsg = "refusing to send service_token to external URL"
		dl.LatencyMS = time.Since(started).Milliseconds()
		_ = h.logRepo.Create(tctx, &dl)
		return dl
	}

	req, err := http.NewRequestWithContext(tctx, http.MethodPost, targetURL, bytes.NewReader(payloadBytes))
	if err != nil {
		dl.ErrorMsg = err.Error()
		dl.LatencyMS = time.Since(started).Milliseconds()
		_ = h.logRepo.Create(tctx, &dl)
		return dl
	}

	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("X-Connect-Provider", app.Provider)
	req.Header.Set("X-Connect-App-Key", app.AppKey)
	req.Header.Set("X-Connect-Event-Type", wireEvent.EventType)
	req.Header.Set("X-Connect-Event-Id", strconv.FormatInt(wireEvent.ID, 10))
	req.Header.Set("X-Connect-External-Event-Id", wireEvent.ExternalEventID)
	req.Header.Set("X-Connect-Delivery-Route-Id", strconv.FormatInt(route.ID, 10))

	if strings.EqualFold(strings.TrimSpace(route.AuthMode), "hmac") {
		secretKey := strings.TrimSpace(route.SecretConfigKey)
		if secretKey == "" {
			secretKey = "webhook_secret"
		}
		secVal := ResolveSecretKey(secrets, app.AppKey, secretKey)
		if secVal != "" {
			ts := strconv.FormatInt(time.Now().Unix(), 10)
			req.Header.Set("X-Connect-Timestamp", ts)
			req.Header.Set("X-Connect-Signature", "sha256="+computeHMACSHA256Hex(secVal, payloadBytes))
		}
	}

	resp, doErr := h.deliverHC.Do(req)
	dl.LatencyMS = time.Since(started).Milliseconds()
	if doErr != nil {
		dl.ErrorMsg = doErr.Error()
		_ = h.logRepo.Create(tctx, &dl)
		return dl
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	dl.HTTPStatus = resp.StatusCode
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		dl.Status = "ok"
	} else {
		dl.Status = "failed"
		msg := strings.TrimSpace(string(respBody))
		if len(msg) > 512 {
			msg = msg[:512]
		}
		dl.ErrorMsg = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, msg)
	}
	_ = h.logRepo.Create(tctx, &dl)
	return dl
}

func (h *WebhookHub) ReplayDelivery(ctx context.Context, tenantID int, deliveryID int64) (*DeliveryLog, error) {
	tctx := pform.WithTenantID(ctx, tenantID)
	orig, err := h.logRepo.Find(tctx, deliveryID)
	if err != nil {
		return nil, err
	}
	ev, err := h.eventRepo.Find(tctx, orig.EventID)
	if err != nil {
		return nil, err
	}
	rt, err := h.routeRepo.Find(tctx, orig.RouteID)
	if err != nil {
		return nil, err
	}
	appRepo := pform.NewTenantRepo[ConnectorApp](h.db)
	app, err := appRepo.FirstWhere(tctx, "app_key = ?", ev.AppKey)
	if err != nil {
		return nil, err
	}
	app.Hydrate()
	secrets, _ := h.secrets.Resolve(ctx, app)

	wireEvent := buildWireEventFromStored(ev)
	dl := h.deliverToRoute(tctx, app, secrets, rt, wireEvent)
	return &dl, nil
}

func (h *WebhookHub) ReplayEvent(ctx context.Context, tenantID int, eventID int64) ([]DeliveryLog, error) {
	tctx := pform.WithTenantID(ctx, tenantID)
	ev, err := h.eventRepo.Find(tctx, eventID)
	if err != nil {
		return nil, err
	}
	appRepo := pform.NewTenantRepo[ConnectorApp](h.db)
	app, err := appRepo.FirstWhere(tctx, "app_key = ?", ev.AppKey)
	if err != nil {
		return nil, err
	}
	app.Hydrate()
	secrets, _ := h.secrets.Resolve(ctx, app)

	routes, err := h.routeRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("app_key = ? AND enabled = ?", ev.AppKey, true).Order("priority ASC, id ASC")
	})
	if err != nil {
		return nil, err
	}
	wireEvent := buildWireEventFromStored(ev)
	logs := make([]DeliveryLog, 0, len(routes))
	for i := range routes {
		if !matchEventPattern(routes[i].EventPattern, ev.EventType) {
			continue
		}
		logs = append(logs, h.deliverToRoute(tctx, app, secrets, &routes[i], wireEvent))
	}
	return logs, nil
}

func buildWireEventFromStored(ev *WebhookEvent) ConnectorEvent {
	var stored struct {
		Data map[string]any `json:"data"`
		Raw  string         `json:"raw"`
	}
	_ = json.Unmarshal(ev.PayloadJSON, &stored)
	if stored.Data == nil {
		stored.Data = map[string]any{}
	}
	return ConnectorEvent{
		ID:              ev.ID,
		TenantID:        ev.TenantID,
		AppKey:          ev.AppKey,
		Provider:        ev.Provider,
		ExternalEventID: ev.ExternalEventID,
		EventType:       ev.EventType,
		ReceivedAt:      ev.ReceivedAt,
		Data:            stored.Data,
		Raw:             stored.Raw,
	}
}

// ── Pattern Matching & Crypto / Parsing Helpers ─────────────────────

func matchEventPattern(pattern, eventType string) bool {
	p := strings.TrimSpace(pattern)
	if p == "" || p == "*" {
		return true
	}
	for _, part := range strings.Split(p, ",") {
		sub := strings.TrimSpace(part)
		if sub == "" {
			continue
		}
		if sub == "*" {
			return true
		}
		if strings.HasSuffix(sub, "*") {
			prefix := strings.TrimSuffix(sub, "*")
			if strings.HasPrefix(eventType, prefix) {
				return true
			}
			continue
		}
		if sub == eventType {
			return true
		}
	}
	return false
}

func verifyWeChatSHA1(expectedSig string, parts ...string) bool {
	if strings.TrimSpace(expectedSig) == "" {
		return false
	}
	cp := append([]string(nil), parts...)
	sort.Strings(cp)
	sum := sha1.Sum([]byte(strings.Join(cp, "")))
	actual := hex.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(strings.ToLower(expectedSig)), []byte(actual)) == 1
}

// DecryptWeComMessage decrypts a WeCom / WeChat AES-256-CBC PKCS#7 (32-byte block) message.
// encodingAESKey is the 43-char Base64 string from WeCom / WeChat MP admin console.
func DecryptWeComMessage(encodingAESKey, encryptedB64, expectedReceiveID string) ([]byte, string, error) {
	aesKey, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encodingAESKey) + "=")
	if err != nil || len(aesKey) != 32 {
		return nil, "", errors.New("invalid encoding_aes_key (expected 43-char base64 -> 32 bytes)")
	}
	ciphertext, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encryptedB64))
	if err != nil || len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return nil, "", errors.New("invalid encrypted base64 payload")
	}
	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return nil, "", err
	}
	plain := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, aesKey[:aes.BlockSize]).CryptBlocks(plain, ciphertext)

	unpadded, err := pkcs7Unpad(plain, 32)
	if err != nil {
		return nil, "", err
	}
	if len(unpadded) < 20 {
		return nil, "", errors.New("decrypted wecom payload too short")
	}
	msgLen := int(binary.BigEndian.Uint32(unpadded[16:20]))
	if msgLen < 0 || 20+msgLen > len(unpadded) {
		return nil, "", errors.New("invalid decrypted wecom message length")
	}
	msg := append([]byte(nil), unpadded[20:20+msgLen]...)
	receiveID := string(unpadded[20+msgLen:])
	if expectedReceiveID != "" && receiveID != "" && receiveID != expectedReceiveID {
		return nil, receiveID, fmt.Errorf("wecom receiveid mismatch: got %q want %q", receiveID, expectedReceiveID)
	}
	return msg, receiveID, nil
}

// EncryptWeComMessage encrypts a message using WeCom AES-256-CBC PKCS#7 (32-byte block) format.
func EncryptWeComMessage(encodingAESKey string, plaintext []byte, receiveID string) (string, error) {
	aesKey, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encodingAESKey) + "=")
	if err != nil || len(aesKey) != 32 {
		return "", errors.New("invalid encoding_aes_key")
	}
	var rnd [16]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", err
	}
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(plaintext)))

	buf := make([]byte, 0, 20+len(plaintext)+len(receiveID)+32)
	buf = append(buf, rnd[:]...)
	buf = append(buf, lenBuf[:]...)
	buf = append(buf, plaintext...)
	buf = append(buf, []byte(receiveID)...)
	padded := pkcs7Pad(buf, 32)

	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return "", err
	}
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, aesKey[:aes.BlockSize]).CryptBlocks(out, padded)
	return base64.StdEncoding.EncodeToString(out), nil
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	padLen := blockSize - (len(data) % blockSize)
	if padLen == 0 {
		padLen = blockSize
	}
	pad := bytes.Repeat([]byte{byte(padLen)}, padLen)
	return append(data, pad...)
}

func pkcs7Unpad(data []byte, maxBlockSize int) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("empty padded buffer")
	}
	pad := int(data[len(data)-1])
	if pad < 1 || pad > maxBlockSize || pad > len(data) {
		return nil, errors.New("invalid PKCS#7 padding")
	}
	for i := len(data) - pad; i < len(data); i++ {
		if int(data[i]) != pad {
			return nil, errors.New("corrupted PKCS#7 padding bytes")
		}
	}
	return data[:len(data)-pad], nil
}

func verifyFeishuSignature(timestamp, nonce, encryptKey string, rawBody []byte, expectedSig string) bool {
	if timestamp == "" || nonce == "" || encryptKey == "" || expectedSig == "" {
		return false
	}
	h := sha256.New()
	h.Write([]byte(timestamp))
	h.Write([]byte(nonce))
	h.Write([]byte(encryptKey))
	h.Write(rawBody)
	actual := hex.EncodeToString(h.Sum(nil))
	return subtle.ConstantTimeCompare([]byte(strings.ToLower(expectedSig)), []byte(actual)) == 1
}

func decryptFeishuPayload(encryptKey, encryptedB64 string) ([]byte, error) {
	ciphertext, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encryptedB64))
	if err != nil || len(ciphertext) < aes.BlockSize*2 || (len(ciphertext)-aes.BlockSize)%aes.BlockSize != 0 {
		return nil, errors.New("invalid feishu encrypted payload")
	}
	key := sha256.Sum256([]byte(encryptKey))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	iv := ciphertext[:aes.BlockSize]
	enc := ciphertext[aes.BlockSize:]
	plain := make([]byte, len(enc))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, enc)
	return pkcs7Unpad(plain, aes.BlockSize)
}

func verifyDiscordEd25519(pubHex, sigHex, timestamp string, rawBody []byte) bool {
	pub, err := hex.DecodeString(pubHex)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return false
	}
	sig, err := hex.DecodeString(sigHex)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	msg := make([]byte, 0, len(timestamp)+len(rawBody))
	msg = append(msg, []byte(timestamp)...)
	msg = append(msg, rawBody...)
	return ed25519.Verify(ed25519.PublicKey(pub), msg, sig)
}

func computeHMACSHA256Hex(secret string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

func verifyHMACSHA256(secret string, payload []byte, provided string) bool {
	sig := strings.TrimSpace(provided)
	sig = strings.TrimPrefix(sig, "sha256=")
	if sig == "" {
		return false
	}
	expected := computeHMACSHA256Hex(secret, payload)
	return subtle.ConstantTimeCompare([]byte(strings.ToLower(sig)), []byte(expected)) == 1
}

func parseFlatXML(raw []byte) (map[string]any, error) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	out := make(map[string]any)
	depth := 0
	var curKey string
	var curVal strings.Builder

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if depth == 2 {
				curKey = t.Name.Local
				curVal.Reset()
			}
		case xml.CharData:
			if depth == 2 && curKey != "" {
				curVal.Write(t)
			}
		case xml.EndElement:
			if depth == 2 && curKey != "" {
				out[curKey] = strings.TrimSpace(curVal.String())
				curKey = ""
			}
			depth--
		}
	}
	if len(out) == 0 {
		return nil, errors.New("empty XML document")
	}
	return out, nil
}

func normalizeWeChatEventType(m map[string]any) string {
	msgType := strings.ToLower(strings.TrimSpace(stringFromMap(m, "MsgType")))
	ev := strings.ToLower(strings.TrimSpace(stringFromMap(m, "Event")))
	if msgType == "event" && ev != "" {
		return "event." + ev
	}
	if msgType != "" {
		return "message." + msgType
	}
	return "wechat.unknown"
}

func normalizeWeChatExternalID(m map[string]any, rawText string) string {
	if v := stringFromMap(m, "MsgId"); v != "" {
		return v
	}
	if v := stringFromMap(m, "MsgID"); v != "" {
		return v
	}
	if v := stringFromMap(m, "Token"); v != "" {
		// WeCom kf_msg_or_event includes a unique Token per notification batch.
		return "kf:" + v
	}
	from := stringFromMap(m, "FromUserName")
	ct := stringFromMap(m, "CreateTime")
	mt := stringFromMap(m, "MsgType")
	ev := stringFromMap(m, "Event")
	if from != "" && ct != "" {
		return fmt.Sprintf("%s:%s:%s:%s", from, ct, mt, ev)
	}
	return sha256Hex(rawText)
}

func stringFromMap(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key]; ok && v != nil {
		return strings.TrimSpace(fmt.Sprint(v))
	}
	return ""
}

func firstNonEmptyString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s := stringFromMap(m, k); s != "" {
			return s
		}
	}
	return ""
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
