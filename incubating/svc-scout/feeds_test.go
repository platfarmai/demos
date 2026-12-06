package main

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

// ── v0.2.0 test helpers ─────────────────────────────────────────────

type feedsTestEnv struct {
	priv     *rsa.PrivateKey
	db       *gorm.DB
	platform *mockScoutPlatform
	pfc      *pfclient.Client
	engine   *ScoutEngine
	router   http.Handler
}

func newFeedsTestEnv(t *testing.T) *feedsTestEnv {
	t.Helper()
	priv := setupTestRSA(t)
	t.Setenv("SCOUT_ALLOW_PRIVATE_FETCH", "1")
	t.Setenv("SCOUT_MIN_HOST_INTERVAL_MS", "5")
	t.Setenv("SCOUT_BROWSER_URL", "")
	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("open sqlite memory db: %v", err)
	}
	if err := initScoutDB(db); err != nil {
		t.Fatalf("migrate scout db: %v", err)
	}
	_, state, pfc := newMockPlatformServer(t)
	engine := NewScoutEngine(db, pfc)
	return &feedsTestEnv{priv: priv, db: db, platform: state, pfc: pfc, engine: engine, router: newRouter(db, pfc, engine)}
}

func mintServiceJWT(t *testing.T, priv *rsa.PrivateKey, svc string) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"aud":       "platfarm",
		"tokenType": "service",
		"svc":       svc,
		"tenantId":  0,
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func doJSONReqHeaders(t *testing.T, handler http.Handler, method, path string, headers map[string]string, body any) (int, map[string]any) {
	t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (m *mockScoutPlatform) eventsNamed(name string) []pfclient.RealtimePushRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []pfclient.RealtimePushRequest
	for _, ev := range m.realtimeEvents {
		if ev.Event == name {
			out = append(out, ev)
		}
	}
	return out
}

func loadSource(t *testing.T, db *gorm.DB, tenantID int, id int64) *ScoutSource {
	t.Helper()
	src, err := pform.NewTenantRepo[ScoutSource](db).Find(pform.WithTenantID(context.Background(), tenantID), id)
	if err != nil {
		t.Fatalf("load source %d: %v", id, err)
	}
	hydrateSource(src)
	return src
}

func persistDoc(t *testing.T, env *feedsTestEnv, tenantID int, src *ScoutSource, url, title, markdown string) (*ScoutItem, persistOutcome) {
	t.Helper()
	tctx := pform.WithTenantID(context.Background(), tenantID)
	doc := &ReadableDocument{
		CanonicalURL: url,
		Title:        title,
		Markdown:     markdown,
		ContentHash:  hashContent(title + "\n" + markdown),
		Extracted:    map[string]any{},
		Images:       []string{},
	}
	item, outcome, err := env.engine.persistItem(context.Background(), tctx, pform.NewTenantRepo[ScoutItem](env.db), src, doc)
	if err != nil {
		t.Fatalf("persist %s: %v", url, err)
	}
	return item, outcome
}

func itemIDs(t *testing.T, body map[string]any) []int64 {
	t.Helper()
	raw, _ := body["items"].([]any)
	out := make([]int64, 0, len(raw))
	for _, it := range raw {
		out = append(out, int64(it.(map[string]any)["id"].(float64)))
	}
	return out
}

// ── 1. sinceId cursor + nextSinceId, tag & matched filters, source metadata JSON ──

func TestItemsIncrementalCursorTagAndMatchedFilters(t *testing.T) {
	env := newFeedsTestEnv(t)
	admin := mintAccessJWT(t, env.priv, 1, "alice", "admin", 101)
	other := mintAccessJWT(t, env.priv, 2, "bob", "admin", 202)

	code, created := doJSONReq(t, env.router, http.MethodPost, "/api/scout/sources", admin, map[string]any{
		"name":            "AI Feed",
		"kind":            "rss",
		"entryUrl":        "http://127.0.0.1:9/feed.xml",
		"tags":            []string{"AI", "news", " ai ", ""},
		"keywords":        []string{"Agent", "PlatFarm", "agent"},
		"lang":            "EN",
		"intervalMinutes": 0,
	})
	if code != http.StatusCreated {
		t.Fatalf("create source: %d %+v", code, created)
	}
	s1 := created["source"].(map[string]any)
	if fmt.Sprint(s1["tags"]) != "[AI news]" || fmt.Sprint(s1["keywords"]) != "[Agent PlatFarm]" || s1["lang"] != "en" || s1["intervalMinutes"].(float64) != 0 {
		t.Fatalf("unexpected normalized source metadata: %+v", s1)
	}
	if _, has := s1["nextRunAt"]; has {
		t.Fatalf("manual-only source must not have nextRunAt: %+v", s1)
	}
	code, created2 := doJSONReq(t, env.router, http.MethodPost, "/api/scout/sources", admin, map[string]any{
		"name": "Finance Feed", "kind": "rss", "entryUrl": "http://127.0.0.1:9/fin.xml", "tags": []string{"finance"},
	})
	if code != http.StatusCreated {
		t.Fatalf("create source 2: %d %+v", code, created2)
	}
	if code, bad := doJSONReq(t, env.router, http.MethodPost, "/api/scout/sources", admin, map[string]any{
		"name": "Bad", "entryUrl": "http://127.0.0.1:9/x", "lang": "not a lang!",
	}); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid lang, got %d %+v", code, bad)
	}
	if code, bad := doJSONReq(t, env.router, http.MethodPost, "/api/scout/sources", admin, map[string]any{
		"name": "Bad", "entryUrl": "http://127.0.0.1:9/x", "intervalMinutes": -5,
	}); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for negative intervalMinutes, got %d %+v", code, bad)
	}

	src1 := loadSource(t, env.db, 101, int64(s1["id"].(float64)))
	src2 := loadSource(t, env.db, 101, int64(created2["source"].(map[string]any)["id"].(float64)))

	a, oa := persistDoc(t, env, 101, src1, "https://example.com/a", "Agent Mesh for platfarm", "Governed multi-agent execution body text.")
	b, ob := persistDoc(t, env, 101, src1, "https://example.com/b", "Weather report", "Sunny with light winds all day long.")
	c, oc := persistDoc(t, env, 101, src2, "https://example.com/c", "Markets close higher", "Equities rallied into the close today.")
	if oa != persistInserted || ob != persistInserted || oc != persistInserted {
		t.Fatalf("expected 3 inserts, got %v %v %v", oa, ob, oc)
	}
	if fmt.Sprint(a.MatchedKeywords) != "[Agent PlatFarm]" || len(b.MatchedKeywords) != 0 || a.Lang != "en" {
		t.Fatalf("unexpected keyword matches / lang: a=%v (%s) b=%v", a.MatchedKeywords, a.Lang, b.MatchedKeywords)
	}

	// Cursor page 1
	code, p1 := doJSONReq(t, env.router, http.MethodGet, "/api/scout/items?sinceId=0&perPage=2", admin, nil)
	if code != http.StatusOK {
		t.Fatalf("cursor page 1: %d %+v", code, p1)
	}
	if ids := itemIDs(t, p1); len(ids) != 2 || ids[0] != a.ID || ids[1] != b.ID {
		t.Fatalf("expected ascending [%d %d], got %v", a.ID, b.ID, ids)
	}
	if int64(p1["nextSinceId"].(float64)) != b.ID || p1["hasMore"] != true {
		t.Fatalf("unexpected cursor metadata page 1: %+v", p1)
	}
	// Cursor page 2
	_, p2 := doJSONReq(t, env.router, http.MethodGet, fmt.Sprintf("/api/scout/items?sinceId=%d&perPage=2", b.ID), admin, nil)
	if ids := itemIDs(t, p2); len(ids) != 1 || ids[0] != c.ID || int64(p2["nextSinceId"].(float64)) != c.ID || p2["hasMore"] != false {
		t.Fatalf("unexpected cursor page 2: %+v", p2)
	}
	// Exhausted cursor keeps the given sinceId
	_, p3 := doJSONReq(t, env.router, http.MethodGet, fmt.Sprintf("/api/scout/items?sinceId=%d", c.ID), admin, nil)
	if ids := itemIDs(t, p3); len(ids) != 0 || int64(p3["nextSinceId"].(float64)) != c.ID {
		t.Fatalf("unexpected exhausted cursor: %+v", p3)
	}
	// perPage cap still applies in cursor mode
	_, capped := doJSONReq(t, env.router, http.MethodGet, "/api/scout/items?sinceId=0&perPage=500", admin, nil)
	if int(capped["perPage"].(float64)) != 100 {
		t.Fatalf("expected perPage capped at 100, got %v", capped["perPage"])
	}
	if code, _ := doJSONReq(t, env.router, http.MethodGet, "/api/scout/items?sinceId=-1", admin, nil); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for negative sinceId, got %d", code)
	}

	// Legacy mode unchanged: id DESC and no cursor keys
	_, legacy := doJSONReq(t, env.router, http.MethodGet, "/api/scout/items", admin, nil)
	if ids := itemIDs(t, legacy); len(ids) != 3 || ids[0] != c.ID {
		t.Fatalf("legacy listing should be id DESC, got %v", ids)
	}
	if _, has := legacy["nextSinceId"]; has {
		t.Fatalf("legacy listing must not include nextSinceId")
	}

	// Tag filter (case-insensitive)
	for tag, want := range map[string]int{"ai": 2, "NEWS": 2, "finance": 1, "missing": 0} {
		_, body := doJSONReq(t, env.router, http.MethodGet, "/api/scout/items?tag="+tag, admin, nil)
		if int(body["total"].(float64)) != want {
			t.Fatalf("tag=%s expected %d items, got %+v", tag, want, body["total"])
		}
	}
	// matched=1 filter
	_, matched := doJSONReq(t, env.router, http.MethodGet, "/api/scout/items?matched=1", admin, nil)
	if ids := itemIDs(t, matched); len(ids) != 1 || ids[0] != a.ID {
		t.Fatalf("matched=1 expected only item %d, got %v", a.ID, ids)
	}
	first := matched["items"].([]any)[0].(map[string]any)
	if fmt.Sprint(first["matchedKeywords"]) != "[Agent PlatFarm]" || first["lang"] != "en" {
		t.Fatalf("item JSON missing matchedKeywords/lang: %+v", first)
	}
	// Consumer contract (e.g. svc-irobot): every item carries its source tags and core content fields.
	if fmt.Sprint(first["tags"]) != "[AI news]" || first["canonicalUrl"] != "https://example.com/a" ||
		first["title"] != "Agent Mesh for platfarm" || first["markdown"] == "" || int64(first["sourceId"].(float64)) != src1.ID {
		t.Fatalf("item JSON missing consumer fields: %+v", first)
	}
	_, finItems := doJSONReq(t, env.router, http.MethodGet, "/api/scout/items?tag=finance", admin, nil)
	if fi := finItems["items"].([]any)[0].(map[string]any); fmt.Sprint(fi["tags"]) != "[finance]" {
		t.Fatalf("expected finance item tags, got %+v", fi)
	}
	// Combined filters
	_, combo := doJSONReq(t, env.router, http.MethodGet, "/api/scout/items?tag=finance&matched=1&sinceId=0", admin, nil)
	if len(itemIDs(t, combo)) != 0 || int64(combo["nextSinceId"].(float64)) != 0 {
		t.Fatalf("combined filters expected empty, got %+v", combo)
	}
	// Tenant isolation in cursor mode
	_, iso := doJSONReq(t, env.router, http.MethodGet, "/api/scout/items?sinceId=0", other, nil)
	if len(itemIDs(t, iso)) != 0 {
		t.Fatalf("tenant 202 must not see tenant 101 items: %+v", iso)
	}

	// PUT updates new metadata; intervalMinutes>0 schedules, 0 clears
	code, upd := doJSONReq(t, env.router, http.MethodPut, fmt.Sprintf("/api/scout/sources/%d", src1.ID), admin, map[string]any{
		"tags": []string{"robotics"}, "intervalMinutes": 15, "lang": "zh",
	})
	if code != http.StatusOK {
		t.Fatalf("update source: %d %+v", code, upd)
	}
	us := upd["source"].(map[string]any)
	if fmt.Sprint(us["tags"]) != "[robotics]" || fmt.Sprint(us["keywords"]) != "[Agent PlatFarm]" || us["lang"] != "zh" || us["intervalMinutes"].(float64) != 15 || us["nextRunAt"] == nil {
		t.Fatalf("unexpected updated source: %+v", us)
	}
	_, upd2 := doJSONReq(t, env.router, http.MethodPut, fmt.Sprintf("/api/scout/sources/%d", src1.ID), admin, map[string]any{"intervalMinutes": 0})
	if us2 := upd2["source"].(map[string]any); us2["intervalMinutes"].(float64) != 0 || us2["nextRunAt"] != nil {
		t.Fatalf("intervalMinutes=0 must clear nextRunAt: %+v", us2)
	}
}

// ── 2. Keyword matching & language heuristics ───────────────────────

func TestKeywordMatchingAndLangDetection(t *testing.T) {
	got := matchKeywords([]string{"OpenAI", "agent", "机器人", "AGENT", "", "missing"}, "New AGENTS from openai", "国产机器人 发布")
	if fmt.Sprint(got) != "[OpenAI agent 机器人]" {
		t.Fatalf("unexpected matches: %v", got)
	}
	if out := matchKeywords(nil, "anything"); out == nil || len(out) != 0 {
		t.Fatalf("no keywords must yield empty non-nil list, got %#v", out)
	}
	if l := detectLang("人形机器人公司今日发布新一代通用机器人平台，支持多模态感知"); l != "zh" {
		t.Fatalf("expected zh, got %q", l)
	}
	if l := detectLang("The robot company announced a new platform for the warehouse and the factory floor today."); l != "en" {
		t.Fatalf("expected en, got %q", l)
	}
	if l := detectLang("ok"); l != "" {
		t.Fatalf("expected undetermined lang, got %q", l)
	}
	if l, err := normalizeLang(" ZH_CN "); err != nil || l != "zh-cn" {
		t.Fatalf("normalizeLang: %q %v", l, err)
	}
}

// ── 3. Cross-source content-hash dedupe + scout.item.created events ──

func TestContentHashDedupeAndItemEvents(t *testing.T) {
	env := newFeedsTestEnv(t)
	admin := mintAccessJWT(t, env.priv, 1, "alice", "admin", 101)

	longBody := strings.Repeat("Humanoid robot makers expand pilot deployments across logistics hubs. ", 4)
	var base string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed.xml":
			w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>t</title>
<item><title>Robots Expand</title><link>%[1]s/a?utm_source=x</link><description>%[2]s</description></item>
<item><title>Robots Expand</title><link>%[1]s/mirror/a</link><description>%[2]s</description></item>
<item><title>Other News</title><link>%[1]s/b</link><description>%[2]s Different tail.</description></item>
</channel></rss>`, base, longBody)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer target.Close()
	base = target.URL

	code, created := doJSONReq(t, env.router, http.MethodPost, "/api/scout/sources", admin, map[string]any{
		"name": "Robotics", "kind": "rss", "entryUrl": base + "/feed.xml", "renderMode": "http",
		"respectRobots": false, "tags": []string{"robotics"}, "keywords": []string{"humanoid"}, "lang": "en",
	})
	if code != http.StatusCreated {
		t.Fatalf("create source: %d %+v", code, created)
	}
	sid := int64(created["source"].(map[string]any)["id"].(float64))

	code, run := doJSONReq(t, env.router, http.MethodPost, fmt.Sprintf("/api/scout/sources/%d/run", sid), admin, nil)
	if code != http.StatusOK {
		t.Fatalf("run: %d %+v", code, run)
	}
	rd := run["run"].(map[string]any)
	if int(rd["newItems"].(float64)) != 2 || int(rd["skippedDuplicates"].(float64)) != 1 || int(rd["skippedExisting"].(float64)) != 0 {
		t.Fatalf("expected newItems=2 skippedDuplicates=1 skippedExisting=0, got %+v", rd)
	}
	if int(rd["itemEventsPublished"].(float64)) != 2 {
		t.Fatalf("expected 2 item events published, got %+v", rd)
	}
	if ri := rd["items"].([]any)[0].(map[string]any); fmt.Sprint(ri["tags"]) != "[robotics]" || fmt.Sprint(ri["matchedKeywords"]) != "[humanoid]" {
		t.Fatalf("run result items must carry tags/matchedKeywords: %+v", ri)
	}

	events := env.platform.eventsNamed("scout.item.created")
	if len(events) != 2 {
		t.Fatalf("expected 2 scout.item.created events, got %d", len(events))
	}
	ev := events[0]
	payload, _ := ev.Data.(map[string]any)
	if ev.Topic != "scout" || ev.TenantID != 101 || payload["title"] != "Robots Expand" || payload["lang"] != "en" ||
		fmt.Sprint(payload["tags"]) != "[robotics]" || fmt.Sprint(payload["matchedKeywords"]) != "[humanoid]" ||
		payload["url"] == "" || payload["sourceId"].(float64) != float64(sid) {
		t.Fatalf("unexpected item event: %+v", ev)
	}
	for _, k := range []string{"id", "publishedAt", "canonicalUrl"} {
		if _, ok := payload[k]; !ok {
			t.Fatalf("item event payload missing %q: %+v", k, payload)
		}
	}
	if len(env.platform.eventsNamed("scout.run.completed")) != 1 {
		t.Fatalf("scout.run.completed must still be published")
	}

	// Direct persist: empty-body docs never dedupe by hash; other tenants are unaffected.
	src := loadSource(t, env.db, 101, sid)
	if _, o := persistDoc(t, env, 101, src, "https://e.com/empty1", "Same", ""); o != persistInserted {
		t.Fatalf("empty body #1 should insert, got %v", o)
	}
	if _, o := persistDoc(t, env, 101, src, "https://e.com/empty2", "Same", ""); o != persistInserted {
		t.Fatalf("empty body #2 must not be hash-deduped, got %v", o)
	}
	if _, o := persistDoc(t, env, 101, src, "https://e.com/x1", "Dup", "identical body"); o != persistInserted {
		t.Fatalf("x1 should insert, got %v", o)
	}
	if existing, o := persistDoc(t, env, 101, src, "https://e.com/x2", "Dup", "identical body"); o != persistSkippedContent || existing == nil {
		t.Fatalf("x2 should be skipped as content duplicate with existing item, got %v %v", o, existing)
	}
	if _, o := persistDoc(t, env, 202, &ScoutSource{TenantID: 202}, "https://e.com/x2", "Dup", "identical body"); o != persistInserted {
		t.Fatalf("same content in another tenant must insert, got %v", o)
	}
	if _, o := persistDoc(t, env, 101, src, "https://e.com/x1", "Changed", "changed body"); o != persistSkippedURL {
		t.Fatalf("canonical URL uniqueness must still apply, got %v", o)
	}

	// Event cap: at most maxItemEventsPerRun per run
	before := len(env.platform.eventsNamed("scout.item.created"))
	many := make([]ScoutItem, 60)
	for i := range many {
		many[i] = ScoutItem{ID: int64(10000 + i), TenantID: 101, Title: "bulk"}
	}
	if sent := env.engine.publishItemEvents(context.Background(), src, many); sent != maxItemEventsPerRun {
		t.Fatalf("expected %d capped events, got %d", maxItemEventsPerRun, sent)
	}
	if after := len(env.platform.eventsNamed("scout.item.created")); after-before != maxItemEventsPerRun {
		t.Fatalf("expected %d events delivered, got %d", maxItemEventsPerRun, after-before)
	}
}

// ── 4. Optimistic scheduler claim & multi-replica RunDue ────────────

func TestSchedulerOptimisticClaim(t *testing.T) {
	env := newFeedsTestEnv(t)
	ctx := context.Background()
	now := schedNow(time.Now())
	past := now.Add(-time.Minute)

	mk := func(tenantID, interval int, enabled bool, next *time.Time) int64 {
		s := ScoutSource{
			TenantID: tenantID, Name: "s", Kind: "rss", EntryURL: "http://127.0.0.1:9/f", RenderMode: "http",
			ExtractRulesJSON: "[]", TagsJSON: "[]", KeywordsJSON: "[]", DailyLimit: 50, MaxItemsPerRun: 10,
			Enabled: enabled, LastStatus: "idle", CreatedAt: now, IntervalMinutes: interval, NextRunAt: next,
		}
		if err := env.db.Create(&s).Error; err != nil {
			t.Fatal(err)
		}
		if !enabled { // GORM skips zero-value bools with DB defaults; force it explicitly.
			env.db.Model(&ScoutSource{}).Where("id = ?", s.ID).Update("enabled", false)
		}
		return s.ID
	}
	due := mk(101, 5, true, &past)

	// Two (or more) concurrent claims → exactly one wins.
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := claimSourceRun(ctx, env.db, due, 5, now)
			if err != nil {
				t.Errorf("claim error: %v", err)
			}
			if ok {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 winning claim, got %d", wins.Load())
	}
	if ok, _ := claimSourceRun(ctx, env.db, due, 5, now); ok {
		t.Fatalf("re-claim before next_run_at must fail")
	}
	if ok, _ := claimSourceRun(ctx, env.db, due, 5, now.Add(5*time.Minute)); !ok {
		t.Fatalf("claim at next_run_at must succeed")
	}

	nullNext := mk(101, 5, true, nil)
	if ok, _ := claimSourceRun(ctx, env.db, nullNext, 5, now); !ok {
		t.Fatalf("source with NULL next_run_at must be claimable")
	}
	disabled := mk(101, 5, false, &past)
	if ok, _ := claimSourceRun(ctx, env.db, disabled, 5, now); ok {
		t.Fatalf("disabled source must not be claimable")
	}
	manual := mk(101, 0, true, &past)
	if ok, _ := claimSourceRun(ctx, env.db, manual, 0, now); ok {
		t.Fatalf("manual-only source must not be claimable")
	}
}

func TestSchedulerRunDueAcrossReplicasUsesSourceTenant(t *testing.T) {
	env := newFeedsTestEnv(t)
	var base string
	var feedHits atomic.Int32
	body := strings.Repeat("Scheduled ingestion keeps the intelligence feed fresh without svc-jobs. ", 4)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/feed.xml" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		feedHits.Add(1)
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>t</title>
<item><title>Scheduled Item</title><link>%s/s1</link><description>%s</description></item></channel></rss>`, base, body)
	}))
	defer target.Close()
	base = target.URL

	src := ScoutSource{
		TenantID: 303, Name: "sched", Kind: "rss", EntryURL: base + "/feed.xml", RenderMode: "http",
		ExtractRulesJSON: "[]", TagsJSON: `["ops"]`, KeywordsJSON: "[]", DailyLimit: 50, MaxItemsPerRun: 10,
		Enabled: true, LastStatus: "idle", CreatedAt: time.Now().UTC(), IntervalMinutes: 10,
	}
	if err := env.db.Create(&src).Error; err != nil {
		t.Fatal(err)
	}
	env.db.Model(&ScoutSource{}).Where("id = ?", src.ID).Update("respect_robots", false)

	replicaA := NewScheduler(env.db, env.pfc, NewScoutEngine(env.db, env.pfc))
	replicaB := NewScheduler(env.db, env.pfc, NewScoutEngine(env.db, env.pfc))
	var ran atomic.Int32
	var wg sync.WaitGroup
	for _, s := range []*Scheduler{replicaA, replicaB} {
		wg.Add(1)
		go func(s *Scheduler) {
			defer wg.Done()
			ran.Add(int32(s.RunDue(context.Background())))
		}(s)
	}
	wg.Wait()
	if ran.Load() != 1 || feedHits.Load() != 1 {
		t.Fatalf("expected exactly one replica to run the due source once, ran=%d hits=%d", ran.Load(), feedHits.Load())
	}

	items, err := pform.NewTenantRepo[ScoutItem](env.db).All(pform.WithTenantID(context.Background(), 303))
	if err != nil || len(items) != 1 || items[0].TenantID != 303 {
		t.Fatalf("scheduled run must persist under the source tenant 303, got %+v (%v)", items, err)
	}
	var fallback int64
	env.db.Model(&ScoutItem{}).Where("tenant_id = ?", 1).Count(&fallback)
	if fallback != 0 {
		t.Fatalf("scheduled run must not fall back to tenant 1")
	}
	reloaded := loadSource(t, env.db, 303, src.ID)
	if reloaded.NextRunAt == nil || !reloaded.NextRunAt.After(time.Now().Add(9*time.Minute)) || reloaded.LastStatus != "succeeded" {
		t.Fatalf("expected next_run_at pushed ~10m ahead and succeeded status, got %+v", reloaded)
	}
	if n := replicaA.RunDue(context.Background()); n != 0 {
		t.Fatalf("source is no longer due, expected 0 runs, got %d", n)
	}

	// Start/Stop lifecycle is graceful and idempotent.
	replicaA.tick = 10 * time.Millisecond
	replicaA.Start()
	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	replicaA.Stop(stopCtx)
}

func TestSchedulerEnvToggles(t *testing.T) {
	t.Setenv("SCOUT_SCHEDULER", "off")
	if schedulerEnabled() {
		t.Fatalf("SCOUT_SCHEDULER=off must disable the scheduler")
	}
	t.Setenv("SCOUT_SCHEDULER", "")
	if !schedulerEnabled() {
		t.Fatalf("scheduler must be enabled by default")
	}
	t.Setenv("SCOUT_SCHEDULER_TICK_SECONDS", "15")
	if schedulerTick() != 15*time.Second {
		t.Fatalf("expected 15s tick, got %s", schedulerTick())
	}
	t.Setenv("SCOUT_SCHEDULER_TICK_SECONDS", "bogus")
	if schedulerTick() != defaultSchedulerTick {
		t.Fatalf("invalid tick must fall back to default")
	}
}

// ── 5. Write RBAC ───────────────────────────────────────────────────

func TestWriteRBAC(t *testing.T) {
	env := newFeedsTestEnv(t)
	admin := mintAccessJWT(t, env.priv, 1, "alice", "admin", 101)
	user := mintAccessJWT(t, env.priv, 2, "carol", "user", 101)
	svcJobs := mintServiceJWT(t, env.priv, "svc-jobs")

	newSource := map[string]any{"name": "rbac", "kind": "rss", "entryUrl": "http://127.0.0.1:9/feed.xml"}
	code, created := doJSONReq(t, env.router, http.MethodPost, "/api/scout/sources", admin, newSource)
	if code != http.StatusCreated {
		t.Fatalf("admin create must succeed: %d %+v", code, created)
	}
	sid := int64(created["source"].(map[string]any)["id"].(float64))

	writes := []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/api/scout/sources", newSource},
		{http.MethodPut, fmt.Sprintf("/api/scout/sources/%d", sid), map[string]any{"name": "x"}},
		{http.MethodDelete, fmt.Sprintf("/api/scout/sources/%d", sid), nil},
		{http.MethodPost, fmt.Sprintf("/api/scout/sources/%d/run", sid), nil},
		{http.MethodPost, "/api/scout/sources/run", map[string]any{"sourceId": sid}},
		{http.MethodDelete, "/api/scout/items/1", nil},
	}
	for _, w := range writes {
		code, body := doJSONReq(t, env.router, w.method, w.path, user, w.body)
		if code != http.StatusForbidden || body["error"] != "admin role required" {
			t.Fatalf("non-admin %s %s expected 403 admin role required, got %d %+v", w.method, w.path, code, body)
		}
	}
	// OBO: service token representing a non-admin user is evaluated with the user's role.
	if code, _ := doJSONReqHeaders(t, env.router, http.MethodPost, "/api/scout/sources", map[string]string{
		"Authorization": "Bearer " + svcJobs, "X-PF-User-Token": user,
	}, newSource); code != http.StatusForbidden {
		t.Fatalf("OBO non-admin write expected 403, got %d", code)
	}

	// Reads stay open to any tenant user.
	for _, p := range []string{"/api/scout/sources", "/api/scout/items", "/api/scout/items?sinceId=0", "/api/scout/quotas"} {
		if code, body := doJSONReq(t, env.router, http.MethodGet, p, user, nil); code != http.StatusOK {
			t.Fatalf("non-admin read %s expected 200, got %d %+v", p, code, body)
		}
	}
	if _, me := doJSONReq(t, env.router, http.MethodGet, "/api/scout/me", user, nil); me["canWrite"] != false {
		t.Fatalf("/me must report canWrite=false for non-admin: %+v", me)
	}

	// Admin and pure service tokens are allowed.
	if code, body := doJSONReq(t, env.router, http.MethodPut, fmt.Sprintf("/api/scout/sources/%d", sid), admin, map[string]any{"name": "renamed"}); code != http.StatusOK {
		t.Fatalf("admin update expected 200, got %d %+v", code, body)
	}
	if code, _ := doJSONReq(t, env.router, http.MethodPost, "/api/scout/sources/999999/run", admin, nil); code != http.StatusNotFound {
		t.Fatalf("admin run of unknown source should pass RBAC and 404, got %d", code)
	}
	code, svcCreated := doJSONReq(t, env.router, http.MethodPost, "/api/scout/sources", svcJobs, newSource)
	if code != http.StatusCreated {
		t.Fatalf("service token create expected 201, got %d %+v", code, svcCreated)
	}
	if code, _ := doJSONReq(t, env.router, http.MethodPost, "/api/scout/sources/run", svcJobs, map[string]any{"sourceId": 999999}); code != http.StatusNotFound {
		t.Fatalf("service token run should pass RBAC and 404, got %d", code)
	}
	if code, body := doJSONReq(t, env.router, http.MethodDelete, fmt.Sprintf("/api/scout/sources/%d", sid), admin, nil); code != http.StatusOK {
		t.Fatalf("admin delete expected 200, got %d %+v", code, body)
	}
}
