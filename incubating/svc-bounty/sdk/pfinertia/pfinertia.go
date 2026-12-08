// Package pfinertia provides PlatFarm's zero-bloat Gin + Inertia.js (v1/v2) server adapter
// with Vite manifest asset injection, shared props, partial reloads, lazy props,
// HttpOnly flash/validation error cookies, and 303/409 Inertia redirects.
package pfinertia

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
)

const (
	HeaderInertia          = "X-Inertia"
	HeaderVersion          = "X-Inertia-Version"
	HeaderLocation         = "X-Inertia-Location"
	HeaderPartialComponent = "X-Inertia-Partial-Component"
	HeaderPartialData      = "X-Inertia-Partial-Data"
	HeaderPartialExcept    = "X-Inertia-Partial-Except"
	HeaderErrorBag         = "X-Inertia-Error-Bag"

	DefaultCookieName = "pf_inertia_flash"

	// DefaultPFUIHead injects PlatFarm's built-in pf-ui Web Components & Tailwind utility sheet.
	DefaultPFUIHead = `<link rel="stylesheet" href="/platform/ui/v1/pf-ui.css?v=20261209c"><link rel="stylesheet" href="/platform/ui/v1/tw.css?v=20261209c"><script type="module" src="/platform/ui/v1/pf-ui.js?v=20261209c"></script>`
)

// Props is an alias for map[string]any for concise Inertia page prop maps.
type Props = map[string]any

// Page is the Inertia protocol JSON payload rendered either inline in data-page or via XHR.
type Page struct {
	Component string         `json:"component"`
	Props     map[string]any `json:"props"`
	URL       string         `json:"url"`
	Version   string         `json:"version"`
}

// LazyProp wraps a deferred prop resolver function.
// When IncludeOnStandard is false (default via Lazy(fn)), the resolver is evaluated ONLY when
// explicitly requested in X-Inertia-Partial-Data.
// When IncludeOnStandard is true (via LazyOnVisit(fn)), the resolver is evaluated on standard
// visits as well as partial reloads that request its key, while skipped on unrelated partial reloads.
type LazyProp struct {
	Fn                func(c *gin.Context) (any, error)
	IncludeOnStandard bool
}

// Lazy creates an Inertia lazy prop evaluated ONLY when requested via X-Inertia-Partial-Data.
func Lazy(fn func(c *gin.Context) (any, error)) LazyProp {
	return LazyProp{Fn: fn, IncludeOnStandard: false}
}

// LazyOnVisit creates a deferred prop evaluated on standard visits AND when requested in partial reloads,
// but skipped when a partial reload requests other keys.
func LazyOnVisit(fn func(c *gin.Context) (any, error)) LazyProp {
	return LazyProp{Fn: fn, IncludeOnStandard: true}
}

// Config configures a PlatFarm Inertia Engine instance.
type Config struct {
	RootTitle  string // HTML <title> on initial visit (default: "PlatFarm Console")
	Version    string // Asset version; auto-derived from Vite manifest SHA-256 if empty
	BasePath   string // Mount prefix for static Vite assets, e.g. "/admin"
	DistFS     fs.FS  // Optional embedded dist filesystem containing .vite/manifest.json + assets/*
	DistDir    string // Optional local filesystem dist directory override for live reload/deploy
	EntryName  string // Vite entry key (default: "src/main.ts")
	HeadHTML   string // Optional extra raw HTML injected into <head>
	CookieName string // Optional flash cookie name override (default: "pf_inertia_flash")
}

// Engine manages Inertia.js rendering, Vite manifest resolution, and shared props.
type Engine struct {
	cfg        Config
	mu         sync.RWMutex
	shared     map[string]any
	shareFuncs []func(*gin.Context) map[string]any
}

// New constructs a configured Inertia Engine.
func New(cfg Config) *Engine {
	if strings.TrimSpace(cfg.RootTitle) == "" {
		cfg.RootTitle = "PlatFarm Console"
	}
	if strings.TrimSpace(cfg.EntryName) == "" {
		cfg.EntryName = "src/main.ts"
	}
	if strings.TrimSpace(cfg.CookieName) == "" {
		cfg.CookieName = DefaultCookieName
	}
	cfg.BasePath = normalizeBasePath(cfg.BasePath)

	return &Engine{
		cfg:    cfg,
		shared: make(map[string]any),
	}
}

func normalizeBasePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || p == "/" {
		return ""
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return strings.TrimRight(p, "/")
}

// Version returns the active asset version string (explicit Config.Version, Vite manifest hash, or "1").
func (e *Engine) Version() string {
	e.mu.RLock()
	explicit := e.cfg.Version
	e.mu.RUnlock()
	if explicit != "" {
		return explicit
	}
	if raw, err := e.readManifestBytes(); err == nil && len(raw) > 0 {
		sum := sha256.Sum256(raw)
		return hex.EncodeToString(sum[:6])
	}
	return "1"
}

// SetVersion updates the active asset version at runtime.
func (e *Engine) SetVersion(version string) {
	e.mu.Lock()
	e.cfg.Version = version
	e.mu.Unlock()
}

// Share registers a static shared prop merged into every Render response.
func (e *Engine) Share(key string, val any) {
	e.mu.Lock()
	e.shared[key] = val
	e.mu.Unlock()
}

// ShareFunc registers a per-request shared prop provider merged into every Render response.
func (e *Engine) ShareFunc(fn func(*gin.Context) map[string]any) {
	if fn == nil {
		return
	}
	e.mu.Lock()
	e.shareFuncs = append(e.shareFuncs, fn)
	e.mu.Unlock()
}

// IsInertia reports whether the request carries the X-Inertia: true header.
func IsInertia(c *gin.Context) bool {
	return strings.EqualFold(strings.TrimSpace(c.GetHeader(HeaderInertia)), "true")
}

func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func hasPFAccessCookie(r *http.Request) bool {
	if r == nil {
		return false
	}
	ck, err := r.Cookie("pf_access")
	return err == nil && ck != nil && strings.TrimSpace(ck.Value) != ""
}

func originMatchesHost(originURL *url.URL, candidateHost string) bool {
	candidateHost = strings.TrimSpace(candidateHost)
	if comma := strings.IndexByte(candidateHost, ','); comma >= 0 {
		candidateHost = strings.TrimSpace(candidateHost[:comma])
	}
	if originURL == nil || originURL.Host == "" || candidateHost == "" {
		return false
	}
	if strings.EqualFold(originURL.Host, candidateHost) {
		return true
	}
	// Normalize explicit default port (:80 for http, :443 for https) when comparing hostnames.
	candU, err := url.Parse(originURL.Scheme + "://" + candidateHost)
	if err != nil || candU.Host == "" {
		return false
	}
	origPort := originURL.Port()
	if origPort == "" {
		if strings.EqualFold(originURL.Scheme, "https") {
			origPort = "443"
		} else {
			origPort = "80"
		}
	}
	candPort := candU.Port()
	if candPort == "" {
		if strings.EqualFold(originURL.Scheme, "https") {
			candPort = "443"
		} else {
			candPort = "80"
		}
	}
	return strings.EqualFold(originURL.Hostname(), candU.Hostname()) && origPort == candPort
}

func checkCookieCSRF(c *gin.Context) bool {
	if !isMutatingMethod(c.Request.Method) {
		return true
	}
	if strings.TrimSpace(c.GetHeader("Authorization")) != "" {
		return true
	}
	if !hasPFAccessCookie(c.Request) {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(c.GetHeader("Sec-Fetch-Site")), "cross-site") {
		return false
	}
	if origin := strings.TrimSpace(c.GetHeader("Origin")); origin != "" {
		ou, err := url.Parse(origin)
		if err != nil || ou.Host == "" {
			return false
		}
		matched := originMatchesHost(ou, c.Request.Host)
		if !matched {
			if xfh := strings.TrimSpace(c.GetHeader("X-Forwarded-Host")); xfh != "" {
				matched = originMatchesHost(ou, xfh)
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// Middleware enforces Inertia Vary headers, cookie-auth CSRF protection on mutating requests,
// GET asset version checks, and 303 redirect status codes after PUT / PATCH / DELETE mutations.
func (e *Engine) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Vary", HeaderInertia)

		if !checkCookieCSRF(c) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "csrf: cross-origin cookie mutation blocked"})
			return
		}

		if IsInertia(c) && c.Request.Method == http.MethodGet {
			clientVer := strings.TrimSpace(c.GetHeader(HeaderVersion))
			serverVer := e.Version()
			if clientVer != "" && serverVer != "" && clientVer != serverVer {
				e.conflictReload(c)
				return
			}
		}

		c.Next()

		if IsInertia(c) {
			method := c.Request.Method
			status := c.Writer.Status()
			if (method == http.MethodPut || method == http.MethodPatch || method == http.MethodDelete) &&
				(status == http.StatusFound || status == http.StatusMovedPermanently) {
				c.Status(http.StatusSeeOther)
			}
		}
	}
}

// Render renders an Inertia component as either initial HTML (with escaped data-page)
// or X-Inertia JSON, honoring version mismatch (409), partial reloads, lazy props, shared props, and flash cookies.
func (e *Engine) Render(c *gin.Context, component string, props map[string]any) {
	if err := e.RenderE(c, component, props); err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
	}
}

// RenderE is the error-returning variant of Render.
func (e *Engine) RenderE(c *gin.Context, component string, props map[string]any) error {
	inertiaReq := IsInertia(c)
	serverVer := e.Version()

	// Check X-Inertia-Version mismatch on GET even if Middleware() was not mounted.
	if inertiaReq && c.Request.Method == http.MethodGet {
		clientVer := strings.TrimSpace(c.GetHeader(HeaderVersion))
		if clientVer != "" && serverVer != "" && clientVer != serverVer {
			e.conflictReload(c)
			return nil
		}
	}

	// Assemble base + shared + flash + page props before partial filtering & lazy evaluation.
	rawProps := make(map[string]any, len(props)+6)
	rawProps["errors"] = map[string]string{}
	rawProps["flash"] = map[string]any{}

	e.mu.RLock()
	for k, v := range e.shared {
		rawProps[k] = v
	}
	funcs := append([]func(*gin.Context) map[string]any(nil), e.shareFuncs...)
	e.mu.RUnlock()

	for _, fn := range funcs {
		for k, v := range fn(c) {
			rawProps[k] = v
		}
	}

	// Read & clear flash/validation errors cookie on actual Render.
	if fp, ok := readAndClearFlashCookie(c, e.cfg.CookieName); ok {
		if len(fp.Flash) > 0 {
			if existing, ok := rawProps["flash"].(map[string]any); ok {
				mergedFlash := make(map[string]any, len(existing)+len(fp.Flash))
				for k, v := range existing {
					mergedFlash[k] = v
				}
				for k, v := range fp.Flash {
					mergedFlash[k] = v
				}
				rawProps["flash"] = mergedFlash
			} else {
				rawProps["flash"] = fp.Flash
			}
		}
		if len(fp.Errors) > 0 {
			bag := strings.TrimSpace(c.GetHeader(HeaderErrorBag))
			if bag != "" {
				rawProps["errors"] = map[string]any{bag: fp.Errors}
			} else {
				rawProps["errors"] = fp.Errors
			}
		}
	}

	for k, v := range props {
		rawProps[k] = v
	}

	// Partial reload detection (Inertia v1/v2).
	partialComp := strings.TrimSpace(c.GetHeader(HeaderPartialComponent))
	partialOnlyHeader := strings.TrimSpace(c.GetHeader(HeaderPartialData))
	partialExceptHeader := strings.TrimSpace(c.GetHeader(HeaderPartialExcept))
	isPartial := inertiaReq && partialComp == component && (partialOnlyHeader != "" || partialExceptHeader != "")

	var candidateKeys map[string]bool
	if isPartial {
		candidateKeys = make(map[string]bool)
		if partialOnlyHeader != "" {
			for _, part := range strings.Split(partialOnlyHeader, ",") {
				if key := strings.TrimSpace(part); key != "" {
					candidateKeys[key] = true
				}
			}
		} else {
			for k := range rawProps {
				candidateKeys[k] = true
			}
		}
		if partialExceptHeader != "" {
			for _, part := range strings.Split(partialExceptHeader, ",") {
				if key := strings.TrimSpace(part); key != "" {
					delete(candidateKeys, key)
				}
			}
		}
	}

	resolvedProps := make(map[string]any, len(rawProps))
	for k, val := range rawProps {
		if isPartial && !candidateKeys[k] {
			continue
		}
		evaluated, include, err := evaluatePropValue(c, val, isPartial)
		if err != nil {
			return fmt.Errorf("pfinertia: resolve prop %q: %w", k, err)
		}
		if include {
			resolvedProps[k] = evaluated
		}
	}

	page := Page{
		Component: component,
		Props:     resolvedProps,
		URL:       requestRelativeURL(c),
		Version:   serverVer,
	}

	c.Header("Vary", HeaderInertia)
	if inertiaReq {
		body, err := marshalJSONRaw(page)
		if err != nil {
			return fmt.Errorf("pfinertia: encode json: %w", err)
		}
		c.Header(HeaderInertia, "true")
		c.Data(http.StatusOK, "application/json; charset=utf-8", body)
		return nil
	}

	htmlBytes, err := e.renderHTMLShell(page)
	if err != nil {
		return err
	}
	c.Data(http.StatusOK, "text/html; charset=utf-8", htmlBytes)
	return nil
}

func evaluatePropValue(c *gin.Context, val any, isPartial bool) (any, bool, error) {
	switch v := val.(type) {
	case LazyProp:
		if !isPartial && !v.IncludeOnStandard {
			return nil, false, nil
		}
		if v.Fn == nil {
			return nil, true, nil
		}
		res, err := v.Fn(c)
		return res, true, err
	case *LazyProp:
		if v == nil {
			return nil, false, nil
		}
		if !isPartial && !v.IncludeOnStandard {
			return nil, false, nil
		}
		if v.Fn == nil {
			return nil, true, nil
		}
		res, err := v.Fn(c)
		return res, true, err
	case func(*gin.Context) (any, error):
		res, err := v(c)
		return res, true, err
	case func(*gin.Context) any:
		return v(c), true, nil
	case func() (any, error):
		res, err := v()
		return res, true, err
	case func() any:
		return v(), true, nil
	default:
		return val, true, nil
	}
}

func (e *Engine) renderHTMLShell(page Page) ([]byte, error) {
	rawJSON, err := marshalJSONRaw(page)
	if err != nil {
		return nil, fmt.Errorf("pfinertia: encode data-page json: %w", err)
	}
	escapedDataPage := escapeHTMLAttr(string(rawJSON))
	safeScriptJSON := strings.ReplaceAll(string(rawJSON), "</", "<\\/")
	escapedTitle := escapeHTMLAttr(e.cfg.RootTitle)
	assetTags := e.resolveViteTags()

	var buf bytes.Buffer
	buf.Grow(len(escapedDataPage) + len(safeScriptJSON) + len(assetTags) + 640)
	buf.WriteString("<!DOCTYPE html>\n<html lang=\"zh-CN\">\n<head>\n")
	buf.WriteString("  <meta charset=\"utf-8\">\n")
	buf.WriteString("  <meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n")
	buf.WriteString("  <title>" + escapedTitle + "</title>\n")
	if e.cfg.HeadHTML != "" {
		buf.WriteString("  " + e.cfg.HeadHTML + "\n")
	}
	if assetTags != "" {
		buf.WriteString(assetTags)
	}
	buf.WriteString("</head>\n<body>\n")
	buf.WriteString("  <script type=\"application/json\" data-page=\"app\">")
	buf.WriteString(safeScriptJSON)
	buf.WriteString("</script>\n")
	buf.WriteString("  <div id=\"app\" data-page='")
	buf.WriteString(escapedDataPage)
	buf.WriteString("'></div>\n")
	buf.WriteString("</body>\n</html>\n")
	return buf.Bytes(), nil
}

// marshalJSONRaw serializes v to compact JSON without escaping <, >, & as \u003c
// so HTML attribute escaping handles all five characters (&, ', <, >, ") uniformly.
func marshalJSONRaw(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\r\n"), nil
}

var htmlAttrReplacer = strings.NewReplacer(
	"&", "&amp;",
	"'", "&#39;",
	"\"", "&quot;",
	"<", "&lt;",
	">", "&gt;",
)

func escapeHTMLAttr(s string) string {
	return htmlAttrReplacer.Replace(s)
}

func requestRelativeURL(c *gin.Context) string {
	if c == nil || c.Request == nil || c.Request.URL == nil {
		return "/"
	}
	uri := c.Request.URL.RequestURI()
	if uri == "" {
		uri = "/"
	}
	return uri
}

func requestFullURL(c *gin.Context) string {
	rel := requestRelativeURL(c)
	if c == nil || c.Request == nil {
		return rel
	}
	host := strings.TrimSpace(c.GetHeader("X-Forwarded-Host"))
	if host == "" {
		host = strings.TrimSpace(c.Request.Host)
	}
	if host == "" {
		return rel
	}
	scheme := strings.TrimSpace(c.GetHeader("X-Forwarded-Proto"))
	if scheme == "" {
		if c.Request.TLS != nil {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}
	return scheme + "://" + host + rel
}

func (e *Engine) conflictReload(c *gin.Context) {
	c.Header(HeaderLocation, requestRelativeURL(c))
	c.Header("Vary", HeaderInertia)
	c.AbortWithStatus(http.StatusConflict)
}

// Redirect issues an Inertia-compliant 303 See Other redirect so browsers follow POST/PUT/PATCH/DELETE with GET.
func (e *Engine) Redirect(c *gin.Context, targetURL string) {
	Redirect(c, targetURL)
}

// Location issues an external/hard redirect: 409 Conflict + X-Inertia-Location for X-Inertia requests,
// or 302 Found for standard browser visits.
func (e *Engine) Location(c *gin.Context, targetURL string) {
	Location(c, targetURL)
}

// ConsoleGroup mounts static Vite assets (BasePath + "/assets/*filepath") and
// returns a *gin.RouterGroup rooted at BasePath with e.Middleware() attached.
// Use this when an admin console exposes multiple Inertia GET/POST routes under
// BasePath (e.g. /sites/:id, /orders/:orderNo).
func (e *Engine) ConsoleGroup(r *gin.Engine) *gin.RouterGroup {
	e.MountStatic(r)
	return r.Group(e.cfg.BasePath, e.Middleware())
}

// MountConsole is a convenience helper that wires static Vite asset serving (BasePath + "/assets/*filepath")
// and mounts both BasePath and BasePath + "/" GET routes wrapped with e.Middleware().
func (e *Engine) MountConsole(r *gin.Engine, renderFn gin.HandlerFunc) {
	e.MountStatic(r)
	mw := e.Middleware()
	base := e.cfg.BasePath
	if base == "" {
		r.GET("/", mw, renderFn)
		return
	}
	r.GET(base, mw, renderFn)
	r.GET(base+"/", mw, renderFn)
}

// Redirect issues an Inertia-compliant 303 See Other redirect so browsers follow POST/PUT/PATCH/DELETE with GET.
func Redirect(c *gin.Context, targetURL string) {
	if targetURL == "" {
		targetURL = "/"
	}
	c.Header("Location", targetURL)
	c.Status(http.StatusSeeOther)
	c.Abort()
}

// Location issues an external/hard redirect: 409 Conflict + X-Inertia-Location when X-Inertia: true,
// else standard 302 Found.
func Location(c *gin.Context, targetURL string) {
	if targetURL == "" {
		targetURL = "/"
	}
	if IsInertia(c) {
		c.Header(HeaderLocation, targetURL)
		c.AbortWithStatus(http.StatusConflict)
		return
	}
	c.Header("Location", targetURL)
	c.Status(http.StatusFound)
	c.Abort()
}
