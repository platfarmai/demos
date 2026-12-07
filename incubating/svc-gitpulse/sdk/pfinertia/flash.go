package pfinertia

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

const outgoingFlashContextKey = "_pfinertia_outgoing_flash"

type flashPayload struct {
	Flash  map[string]any    `json:"flash,omitempty"`
	Errors map[string]string `json:"errors,omitempty"`
}

// SetFlash stores a one-time flash message in a short-lived base64url JSON HttpOnly cookie
// that is automatically merged into props.flash and cleared on the next Render.
func (e *Engine) SetFlash(c *gin.Context, key string, val any) {
	setFlashWithCookie(c, e.cfg.CookieName, key, val)
}

// SetValidationErrors stores validation errors in a short-lived base64url JSON HttpOnly cookie
// that is automatically merged into props.errors and cleared on the next Render.
func (e *Engine) SetValidationErrors(c *gin.Context, errs map[string]string) {
	setValidationErrorsWithCookie(c, e.cfg.CookieName, errs)
}

// SetFlash stores a one-time flash message using DefaultCookieName ("pf_inertia_flash").
func SetFlash(c *gin.Context, key string, val any) {
	setFlashWithCookie(c, DefaultCookieName, key, val)
}

// SetValidationErrors stores validation errors using DefaultCookieName ("pf_inertia_flash").
func SetValidationErrors(c *gin.Context, errs map[string]string) {
	setValidationErrorsWithCookie(c, DefaultCookieName, errs)
}

func getOrCreateOutgoingFlash(c *gin.Context) *flashPayload {
	if existing, ok := c.Get(outgoingFlashContextKey); ok {
		if fp, valid := existing.(*flashPayload); valid && fp != nil {
			return fp
		}
	}
	fp := &flashPayload{
		Flash:  make(map[string]any),
		Errors: make(map[string]string),
	}
	c.Set(outgoingFlashContextKey, fp)
	return fp
}

func setFlashWithCookie(c *gin.Context, cookieName, key string, val any) {
	if c == nil || key == "" {
		return
	}
	if cookieName == "" {
		cookieName = DefaultCookieName
	}
	fp := getOrCreateOutgoingFlash(c)
	if fp.Flash == nil {
		fp.Flash = make(map[string]any)
	}
	fp.Flash[key] = val
	writeFlashCookie(c, cookieName, fp)
}

func setValidationErrorsWithCookie(c *gin.Context, cookieName string, errs map[string]string) {
	if c == nil || len(errs) == 0 {
		return
	}
	if cookieName == "" {
		cookieName = DefaultCookieName
	}
	fp := getOrCreateOutgoingFlash(c)
	if fp.Errors == nil {
		fp.Errors = make(map[string]string, len(errs))
	}
	for k, v := range errs {
		fp.Errors[k] = v
	}
	writeFlashCookie(c, cookieName, fp)
}

func isHTTPSRequest(c *gin.Context) bool {
	if c == nil || c.Request == nil {
		return false
	}
	if c.Request.TLS != nil {
		return true
	}
	proto := strings.TrimSpace(c.GetHeader("X-Forwarded-Proto"))
	if comma := strings.IndexByte(proto, ','); comma >= 0 {
		proto = strings.TrimSpace(proto[:comma])
	}
	return strings.EqualFold(proto, "https")
}

func writeFlashCookie(c *gin.Context, cookieName string, fp *flashPayload) {
	raw, err := json.Marshal(fp)
	if err != nil {
		return
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	replaceSetCookie(c.Writer.Header(), &http.Cookie{
		Name:     cookieName,
		Value:    encoded,
		Path:     "/",
		MaxAge:   60,
		HttpOnly: true,
		Secure:   isHTTPSRequest(c),
		SameSite: http.SameSiteLaxMode,
	})
}

func readAndClearFlashCookie(c *gin.Context, cookieName string) (*flashPayload, bool) {
	if c == nil || c.Request == nil {
		return nil, false
	}
	if cookieName == "" {
		cookieName = DefaultCookieName
	}
	ck, err := c.Request.Cookie(cookieName)
	if err != nil || ck == nil || ck.Value == "" {
		return nil, false
	}

	// Clear cookie immediately on read so flash fires strictly once.
	replaceSetCookie(c.Writer.Header(), &http.Cookie{
		Name:     cookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isHTTPSRequest(c),
		SameSite: http.SameSiteLaxMode,
	})

	decoded, err := base64.RawURLEncoding.DecodeString(ck.Value)
	if err != nil {
		// Also accept padded base64url just in case
		decoded, err = base64.URLEncoding.DecodeString(ck.Value)
		if err != nil {
			return nil, false
		}
	}

	var fp flashPayload
	if err := json.Unmarshal(decoded, &fp); err != nil {
		return nil, false
	}
	return &fp, true
}

func replaceSetCookie(h http.Header, cookie *http.Cookie) {
	rendered := cookie.String()
	if rendered == "" {
		return
	}
	prefix := cookie.Name + "="
	existing := h.Values("Set-Cookie")
	if len(existing) == 0 {
		h.Add("Set-Cookie", rendered)
		return
	}
	kept := make([]string, 0, len(existing)+1)
	for _, line := range existing {
		if strings.HasPrefix(line, prefix) {
			continue
		}
		kept = append(kept, line)
	}
	kept = append(kept, rendered)
	h["Set-Cookie"] = kept
}
