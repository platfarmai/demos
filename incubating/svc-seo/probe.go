package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

var probeETag = computeProbeETag(initProbeJS)

func computeProbeETag(js string) string {
	sum := sha256.Sum256([]byte(js))
	return `"pfseo-` + hex.EncodeToString(sum[:6]) + `"`
}

// initProbeJS is a lightweight (~3 KB), zero-dependency, AdBlock-immune attribution & session
// timeline probe served at /api/seo/public/init.js:
//   - Captures gclid, gbraid, wbraid, msclkid, fbclid, ttclid, _fbp, _fbc (synthesizing fb.1.<ts>.<fbclid>), and UTM params.
//   - Tracks per-session monotonic step_seq (1, 2, 3...), SPA route transitions (pushState/replaceState/popstate),
//     max scroll_pct (0..100), and foreground-only active dwell_ms (excluding hidden tab duration!).
//   - Exposes window.pfSeo ({ event, step, getAttribution }) and backward-compatible window.track alias.
const initProbeJS = `(function(){
  if (window.pfSeo) return;
  var sc = document.currentScript;
  var base = (function(){
    try { return sc && sc.src ? new URL(sc.src).origin + '/api/seo' : '/api/seo'; }
    catch(_) { return '/api/seo'; }
  })();
  var autoTrack = !(sc && sc.getAttribute('data-pfseo-auto') === 'false');
  function rnd(n){ return Math.random().toString(36).slice(2, 2 + (n||8)); }
  function freshId(p){ return p + Date.now().toString(36) + rnd(6); }
  function qp(k){ try { return new URLSearchParams(location.search).get(k) || ''; } catch(_) { return ''; } }
  function getCookie(name){
    try {
      var m = document.cookie.match(new RegExp('(?:^|;\\s*)' + name.replace(/[$()*+.?[\\]^{|}]/g,'\\$&') + '=([^;]*)'));
      return m ? decodeURIComponent(m[1]) : '';
    } catch(_) { return ''; }
  }
  function lsGet(k){ try { return localStorage.getItem(k) || ''; } catch(_) { return ''; } }
  function lsSet(k,v){ try { localStorage.setItem(k, v); } catch(_) {} }
  function ssGet(k){ try { return sessionStorage.getItem(k) || ''; } catch(_) { return ''; } }
  function ssSet(k,v){ try { sessionStorage.setItem(k, v); } catch(_) {} }

  var vid = lsGet('_pfseo_vid') || lsGet('_vid');
  if (!vid) { vid = freshId('v'); lsSet('_pfseo_vid', vid); lsSet('_vid', vid); }

  var CLICK_KEYS = ['gclid','gbraid','wbraid','msclkid','fbclid','ttclid'];
  var clicks = {};
  try { clicks = JSON.parse(ssGet('_pfseo_clicks') || '{}') || {}; } catch(_) { clicks = {}; }
  var primaryClickId = ssGet('_pfseo_cid') || '';
  var primaryClickSrc = ssGet('_pfseo_csrc') || '';
  var newClickDetected = false;
  for (var i = 0; i < CLICK_KEYS.length; i++) {
    var ck = CLICK_KEYS[i], cv = qp(ck);
    if (cv) {
      if (clicks[ck] !== cv) newClickDetected = true;
      clicks[ck] = cv;
      if (!primaryClickId || i === 0 || newClickDetected) {
        primaryClickId = cv;
        primaryClickSrc = ck;
      }
    }
  }
  ssSet('_pfseo_clicks', JSON.stringify(clicks));
  if (primaryClickId) {
    ssSet('_pfseo_cid', primaryClickId);
    ssSet('_pfseo_csrc', primaryClickSrc);
    lsSet('_pfseo_last_click', JSON.stringify({ id: primaryClickId, src: primaryClickSrc, clicks: clicks, ts: Date.now() }));
  }

  var sid = ssGet('_pfseo_sid') || ssGet('_sid');
  if (!sid || newClickDetected) {
    sid = freshId('s');
    ssSet('_pfseo_sid', sid);
    ssSet('_sid', sid);
    ssSet('_pfseo_seq', '0');
  }

  var fbp = getCookie('_fbp') || lsGet('_pfseo_fbp');
  if (!fbp) {
    fbp = 'fb.1.' + Date.now() + '.' + Math.floor(1000000000 + Math.random() * 9000000000);
    lsSet('_pfseo_fbp', fbp);
  }
  var fbc = getCookie('_fbc') || ssGet('_pfseo_fbc');
  if (!fbc && clicks.fbclid) {
    fbc = 'fb.1.' + Date.now() + '.' + clicks.fbclid;
  }
  if (fbc) ssSet('_pfseo_fbc', fbc);

  var UTM_KEYS = ['utm_source','utm_medium','utm_campaign','utm_term','utm_content'];
  var utm = (function(){
    var out = {}, found = false;
    for (var j = 0; j < UTM_KEYS.length; j++) {
      var uv = qp(UTM_KEYS[j]);
      if (uv) { out[UTM_KEYS[j]] = uv; found = true; }
    }
    if (found) { ssSet('_pfseo_utm', JSON.stringify(out)); return out; }
    try { return JSON.parse(ssGet('_pfseo_utm') || '{}') || {}; } catch(_) { return {}; }
  })();

  function nextSeq(){
    var n = (parseInt(ssGet('_pfseo_seq') || '0', 10) || 0) + 1;
    ssSet('_pfseo_seq', String(n));
    return n;
  }
  function curSeq(){ return parseInt(ssGet('_pfseo_seq') || '0', 10) || 0; }
  function newEvtId(){
    return 'evt-' + (typeof crypto !== 'undefined' && crypto.randomUUID ? crypto.randomUUID().replace(/-/g,'').slice(0,24) : Date.now().toString(36) + rnd(8));
  }

  var curPath = location.pathname || '/';
  var curUrl = location.href;
  var fromPath = ssGet('_pfseo_last_path') || (function(){
    try {
      if (document.referrer) {
        var ru = new URL(document.referrer);
        if (ru.host === location.host) return ru.pathname || '';
      }
    } catch(_) {}
    return '';
  })();
  var enterTs = Date.now();
  var activeAccum = 0;
  var visibleSince = (document.visibilityState === 'hidden') ? 0 : enterTs;
  var lastExitDwell = -1;
  var maxScrollPct = 0;

  function calcScroll(){
    try {
      var de = document.documentElement, b = document.body;
      var sh = Math.max(de ? de.scrollHeight : 0, b ? b.scrollHeight : 0, 1);
      var vh = window.innerHeight || (de ? de.clientHeight : 0) || 0;
      var sy = window.scrollY || window.pageYOffset || (de ? de.scrollTop : 0) || 0;
      var pct = sh <= vh ? 100 : Math.round(((sy + vh) / sh) * 100);
      if (pct > maxScrollPct) maxScrollPct = Math.min(100, Math.max(0, pct));
    } catch(_) {}
  }
  calcScroll();
  try { window.addEventListener('scroll', calcScroll, { passive: true }); } catch(_) {}

  function activeDwellMs(){
    var extra = visibleSince > 0 ? Math.max(0, Date.now() - visibleSince) : 0;
    return Math.round(activeAccum + extra);
  }

  function sendPayload(payload){
    try {
      fetch(base + '/public/collect', {
        method: 'POST',
        body: JSON.stringify(payload),
        keepalive: true,
        credentials: 'omit',
        headers: { 'Content-Type': 'application/json' }
      }).catch(function(){});
    } catch(_) {}
  }

  function emit(eventName, userProps, overridePath, overrideUrl, explicitDwell){
    if (!eventName || String(eventName).toLowerCase() === 'purchase') return;
    calcScroll();
    var seq = nextSeq();
    var pth = overridePath || curPath || location.pathname || '/';
    var purl = overrideUrl || curUrl || location.href;
    var sinceEnter = activeDwellMs();
    var dwell = typeof explicitDwell === 'number' ? Math.round(explicitDwell) : 0;
    var mergedProps = {};
    if (userProps && typeof userProps === 'object') {
      for (var pk in userProps) {
        if (Object.prototype.hasOwnProperty.call(userProps, pk)) mergedProps[pk] = userProps[pk];
      }
    }
    mergedProps.step_seq = seq;
    mergedProps.enter_ts = enterTs;
    mergedProps.dwell_ms_since_enter = sinceEnter;
    mergedProps.scroll_pct = maxScrollPct;
    if (fromPath) mergedProps.from_path = fromPath;
    if (eventName === 'page_exit') {
      mergedProps.dwell_ms = dwell;
      mergedProps.max_scroll = maxScrollPct;
    }

    var body = {
      event: eventName,
      event_id: newEvtId(),
      occurred_ms: Date.now(),
      session_id: sid,
      visitor_id: vid,
      page_url: purl,
      path: pth,
      from_path: fromPath,
      step_seq: seq,
      enter_ts: enterTs,
      dwell_ms: eventName === 'page_exit' ? dwell : 0,
      dwell_ms_since_enter: sinceEnter,
      scroll_pct: maxScrollPct,
      click_id: primaryClickId,
      click_src: primaryClickSrc,
      gclid: clicks.gclid || '',
      gbraid: clicks.gbraid || '',
      wbraid: clicks.wbraid || '',
      msclkid: clicks.msclkid || '',
      fbclid: clicks.fbclid || '',
      ttclid: clicks.ttclid || '',
      fbp: fbp,
      fbc: fbc,
      props: mergedProps
    };
    for (var uk in utm) { if (utm[uk]) body[uk] = utm[uk]; }
    if (typeof mergedProps.value === 'number') body.value = mergedProps.value;
    if (typeof mergedProps.currency === 'string') body.currency = mergedProps.currency;
    sendPayload(body);
    return body;
  }

  function flushExit(){
    var d = activeDwellMs();
    if (d === lastExitDwell) return;
    lastExitDwell = d;
    emit('page_exit', { path: curPath, dwell_ms: d, scroll_pct: maxScrollPct }, curPath, curUrl, d);
  }

  function onRouteChange(){
    var nextPath = location.pathname || '/';
    var nextUrl = location.href;
    if (nextPath === curPath) return;
    if (visibleSince > 0) {
      activeAccum += Math.max(0, Date.now() - visibleSince);
      visibleSince = Date.now();
    }
    flushExit();
    fromPath = curPath;
    ssSet('_pfseo_last_path', curPath);
    curPath = nextPath;
    curUrl = nextUrl;
    enterTs = Date.now();
    activeAccum = 0;
    visibleSince = (document.visibilityState === 'hidden') ? 0 : enterTs;
    lastExitDwell = -1;
    maxScrollPct = 0;
    calcScroll();
    if (autoTrack) emit('page_view', { from_path: fromPath });
  }

  try {
    document.addEventListener('visibilitychange', function(){
      if (document.visibilityState === 'hidden') {
        if (visibleSince > 0) {
          activeAccum += Math.max(0, Date.now() - visibleSince);
          visibleSince = 0;
        }
        if (autoTrack) flushExit();
      } else {
        if (visibleSince === 0) visibleSince = Date.now();
      }
    });
    window.addEventListener('pagehide', function(){
      if (visibleSince > 0) {
        activeAccum += Math.max(0, Date.now() - visibleSince);
        visibleSince = 0;
      }
      ssSet('_pfseo_last_path', curPath);
      if (autoTrack) flushExit();
    });
    var origPush = history.pushState, origReplace = history.replaceState;
    if (origPush) {
      history.pushState = function(){
        var r = origPush.apply(this, arguments);
        setTimeout(onRouteChange, 0);
        return r;
      };
    }
    if (origReplace) {
      history.replaceState = function(){
        var r = origReplace.apply(this, arguments);
        setTimeout(onRouteChange, 0);
        return r;
      };
    }
    window.addEventListener('popstate', function(){ setTimeout(onRouteChange, 0); });
  } catch(_) {}

  window.pfSeo = {
    event: function(name, props){ return emit(name, props); },
    step: function(name, props){ return emit(name, props); },
    getAttribution: function(){
      var saved = {};
      try { saved = JSON.parse(lsGet('_pfseo_last_click') || '{}') || {}; } catch(_) {}
      var cid = primaryClickId || saved.id || '';
      var csrc = primaryClickSrc || saved.src || '';
      var cMap = saved.clicks || {};
      return {
        session_id: sid,
        visitor_id: vid,
        click_id: cid,
        click_src: csrc,
        gclid: clicks.gclid || cMap.gclid || '',
        gbraid: clicks.gbraid || cMap.gbraid || '',
        wbraid: clicks.wbraid || cMap.wbraid || '',
        msclkid: clicks.msclkid || cMap.msclkid || '',
        fbclid: clicks.fbclid || cMap.fbclid || '',
        ttclid: clicks.ttclid || cMap.ttclid || '',
        fbp: fbp,
        fbc: fbc,
        step_seq: curSeq(),
        enter_ts: enterTs,
        path: curPath,
        utm: utm
      };
    }
  };
  if (typeof window.track === 'undefined') {
    window.track = function(ev, pr){ return window.pfSeo.event(ev, pr); };
  }
  if (autoTrack) {
    ssSet('_pfseo_last_path', curPath);
    emit('page_view', fromPath ? { from_path: fromPath } : {});
  }
})();
`

func extractClientIP(c *gin.Context) string {
	if v := strings.TrimSpace(c.GetHeader("CF-Connecting-IP")); v != "" {
		return v
	}
	if v := strings.TrimSpace(c.GetHeader("X-Forwarded-For")); v != "" {
		return strings.TrimSpace(strings.Split(v, ",")[0])
	}
	return c.ClientIP()
}

func requestOriginHeader(c *gin.Context) string {
	if v := strings.TrimSpace(c.GetHeader("Origin")); v != "" {
		return v
	}
	return strings.TrimSpace(c.GetHeader("Referer"))
}

// lookupEnabledSiteByOrigin matches an incoming browser Origin/Referer hostname against enabled seo_sites.origins.
func (s *server) lookupEnabledSiteByOrigin(ctx context.Context, rawOrigin string) *SeoSite {
	host, err := parseOriginHost(rawOrigin)
	if err != nil || host == "" {
		return nil
	}
	sites, err := s.globalSites.All(ctx)
	if err != nil {
		return nil
	}
	for i := range sites {
		st := &sites[i]
		if !st.Enabled {
			continue
		}
		st.Hydrate()
		for _, allowedHost := range st.Origins {
			if strings.EqualFold(allowedHost, host) {
				cp := *st
				return &cp
			}
		}
	}
	return nil
}

// lookupEnabledSiteByIngestToken authenticates Bearer pfseo_<32hex> in constant time against SHA-256 hashes.
func (s *server) lookupEnabledSiteByIngestToken(ctx context.Context, rawBearer string) *SeoSite {
	tok := strings.TrimSpace(rawBearer)
	if len(tok) >= 7 && strings.EqualFold(tok[:7], "Bearer ") {
		tok = strings.TrimSpace(tok[7:])
	}
	if tok == "" || !strings.HasPrefix(tok, IngestTokenPrefix) {
		return nil
	}
	wantHash := sha256Hex(tok)
	site, err := s.globalSites.FirstWhere(ctx, "enabled = ? AND ingest_token_hash = ?", true, wantHash)
	if err != nil || site == nil {
		return nil
	}
	if !verifyIngestTokenHash(tok, site.IngestTokenHash) {
		return nil
	}
	site.Hydrate()
	return site
}

func (s *server) corsCollectMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Vary", "Origin")
		rawOrigin := strings.TrimSpace(c.GetHeader("Origin"))
		if rawOrigin != "" {
			if site := s.lookupEnabledSiteByOrigin(c.Request.Context(), rawOrigin); site != nil {
				c.Header("Access-Control-Allow-Origin", rawOrigin)
				c.Header("Access-Control-Allow-Methods", "POST, OPTIONS")
				c.Header("Access-Control-Allow-Headers", "Content-Type")
				c.Header("Access-Control-Max-Age", "86400")
			}
		}
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

// GET /api/seo/public/init.js
func (s *server) handlePublicInitJS(c *gin.Context) {
	c.Header("Content-Type", "application/javascript; charset=utf-8")
	c.Header("Cache-Control", "public, max-age=300, must-revalidate")
	c.Header("ETag", probeETag)
	if inm := strings.TrimSpace(c.GetHeader("If-None-Match")); inm != "" && inm == probeETag {
		c.Status(http.StatusNotModified)
		return
	}
	c.String(http.StatusOK, initProbeJS)
}

// GET /api/seo/public/indexnow/:keyFile
func (s *server) handlePublicIndexNowKey(c *gin.Context) {
	keyFile := strings.TrimSpace(c.Param("keyFile"))
	if !strings.HasSuffix(keyFile, ".txt") {
		c.String(http.StatusNotFound, "not found")
		return
	}
	key := strings.TrimSuffix(keyFile, ".txt")
	if !indexNowKeyRE.MatchString(key) {
		c.String(http.StatusNotFound, "not found")
		return
	}
	site, err := s.globalSites.FirstWhere(c.Request.Context(), "enabled = ? AND indexnow_key = ?", true, key)
	if err != nil || site == nil {
		c.String(http.StatusNotFound, "not found")
		return
	}
	c.Header("Content-Type", "text/plain; charset=utf-8")
	c.Header("Cache-Control", "public, max-age=600")
	c.String(http.StatusOK, site.IndexNowKey)
}

func (s *server) shouldDispatchInline(c *gin.Context, syncPtr *bool, asyncFlag bool) bool {
	if asyncFlag || c.Query("async") == "1" || strings.EqualFold(c.Query("async"), "true") {
		return false
	}
	if syncPtr != nil {
		return *syncPtr
	}
	if c.Query("sync") == "1" || strings.EqualFold(c.Query("sync"), "true") {
		return true
	}
	// When background worker is not active (e.g. unit tests / serverless invocation), execute inline deterministically.
	return !s.workerActive.Load()
}

// POST /api/seo/public/collect (Browser probe endpoint: Origin-matched, purchase strictly forbidden)
func (s *server) handlePublicCollect(c *gin.Context) {
	site := s.lookupEnabledSiteByOrigin(c.Request.Context(), requestOriginHeader(c))
	if site == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unregistered or missing site Origin"})
		return
	}
	var in ConversionInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON payload"})
		return
	}
	if strings.EqualFold(strings.TrimSpace(in.Event), "purchase") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "purchase event is forbidden on browser collect endpoint"})
		return
	}

	payload, err := NormalizeConversionInput(&in, site, extractClientIP(c), c.GetHeader("User-Agent"), time.Now().UnixMilli())
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	_ = s.recordSessionStep(c.Request.Context(), site, payload)

	rows, err := s.enqueueConversionDeliveries(c.Request.Context(), site, payload)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to enqueue event"})
		return
	}
	if s.shouldDispatchInline(c, in.Sync, in.Async) {
		rows = s.executeDeliveries(c.Request.Context(), rows)
	} else {
		s.notifyWorker()
	}

	c.JSON(http.StatusAccepted, gin.H{
		"ok":       true,
		"siteKey":  site.SiteKey,
		"eventId":  payload.EventID,
		"enqueued": len(rows),
	})
}

// POST /api/seo/public/ingest (Authenticated via Bearer pfseo_<32hex>: accepts URL pushes & server conversions/Relay)
func (s *server) handlePublicIngest(c *gin.Context) {
	site := s.lookupEnabledSiteByIngestToken(c.Request.Context(), c.GetHeader("Authorization"))
	if site == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "valid pfseo_ ingest token required"})
		return
	}

	var in ConversionInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON payload"})
		return
	}

	isURLPush := strings.EqualFold(strings.TrimSpace(in.Kind), KindURL) ||
		(strings.TrimSpace(in.Event) == "" && (len(in.URLs) > 0 || strings.TrimSpace(in.URL) != ""))

	if isURLPush {
		action, err := normalizeURLAction(in.Action)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		urls, err := validateTargetURLs(in.URL, in.URLs)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		rows, err := s.enqueueURLDeliveries(c.Request.Context(), site, urls, action, normalizeChannels(in.Channels))
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to enqueue URL deliveries"})
			return
		}
		if s.shouldDispatchInline(c, in.Sync, in.Async) {
			rows = s.executeDeliveries(c.Request.Context(), rows)
		} else {
			s.notifyWorker()
		}
		c.JSON(http.StatusAccepted, gin.H{
			"ok":         true,
			"kind":       KindURL,
			"siteKey":    site.SiteKey,
			"enqueued":   len(rows),
			"deliveries": rows,
		})
		return
	}

	if strings.EqualFold(strings.TrimSpace(in.Event), "purchase") && strings.TrimSpace(in.OrderNo) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "order_no is required for purchase conversion"})
		return
	}
	payload, err := NormalizeConversionInput(&in, site, extractClientIP(c), c.GetHeader("User-Agent"), time.Now().UnixMilli())
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	_ = s.recordSessionStep(c.Request.Context(), site, payload)
	rows, err := s.enqueueConversionDeliveries(c.Request.Context(), site, payload)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to enqueue conversion deliveries"})
		return
	}
	if s.shouldDispatchInline(c, in.Sync, in.Async) {
		rows = s.executeDeliveries(c.Request.Context(), rows)
	} else {
		s.notifyWorker()
	}
	c.JSON(http.StatusAccepted, gin.H{
		"ok":         true,
		"kind":       KindConversion,
		"siteKey":    site.SiteKey,
		"eventId":    payload.EventID,
		"enqueued":   len(rows),
		"deliveries": rows,
	})
}
