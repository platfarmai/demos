package main

// v0.2.0 incremental feed helpers: source tags/lang/keywords normalization, keyword matching,
// lightweight language detection, per-item realtime events, write RBAC, and the built-in
// multi-replica-safe scheduler (optimistic conditional claim on next_run_at).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

const (
	maxSourceTags         = 32
	maxSourceKeywords     = 64
	maxListEntryRunes     = 80
	maxIntervalMinutes    = 43200 // 30 days
	maxItemEventsPerRun   = 50
	itemEventPushTimeout  = 3 * time.Second
	defaultSchedulerTick  = 60 * time.Second
	defaultSchedulerBatch = 20
)

// ── String-list (JSON text) helpers ─────────────────────────────────

// normalizeStringList trims, drops empties, truncates overly long entries and de-duplicates case-insensitively,
// preserving the first spelling and input order.
func normalizeStringList(in []string, maxItems int) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if utf8.RuneCountInString(s) > maxListEntryRunes {
			s = strings.TrimSpace(string([]rune(s)[:maxListEntryRunes]))
		}
		key := strings.ToLower(s)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, s)
		if maxItems > 0 && len(out) >= maxItems {
			break
		}
	}
	return out
}

func encodeStringList(list []string) string {
	b, _ := json.Marshal(nonNilStrings(list))
	return string(b)
}

func decodeStringList(raw string) []string {
	var out []string
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	if out == nil {
		out = []string{}
	}
	return out
}

func hasTagFold(tags []string, tag string) bool {
	tag = strings.TrimSpace(tag)
	for _, t := range tags {
		if strings.EqualFold(strings.TrimSpace(t), tag) {
			return true
		}
	}
	return false
}

// loadSourceTags returns sourceID → tags for the tenant bound in tctx (one lightweight query).
func loadSourceTags(tctx context.Context, sourceRepo *pform.TenantRepo[ScoutSource]) (map[int64][]string, error) {
	srcs, err := sourceRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Select("id", "tags_json")
	})
	if err != nil {
		return nil, err
	}
	out := make(map[int64][]string, len(srcs))
	for i := range srcs {
		out[srcs[i].ID] = decodeStringList(srcs[i].TagsJSON)
	}
	return out, nil
}

// ── Source metadata validation ──────────────────────────────────────

var langCodeRE = regexp.MustCompile(`^[a-z]{2,3}(-[a-z0-9]{2,8}){0,2}$`)

func normalizeLang(raw string) (string, error) {
	l := strings.ToLower(strings.TrimSpace(raw))
	l = strings.ReplaceAll(l, "_", "-")
	if l == "" {
		return "", nil
	}
	if !langCodeRE.MatchString(l) {
		return "", fmt.Errorf("lang must be a short language code such as en, zh or zh-cn")
	}
	return l, nil
}

func validateIntervalMinutes(v int) error {
	if v < 0 || v > maxIntervalMinutes {
		return fmt.Errorf("intervalMinutes must be between 0 (manual only) and %d", maxIntervalMinutes)
	}
	return nil
}

// ── Keyword matching & language detection ───────────────────────────

// matchKeywords returns the source keywords (original spelling) found case-insensitively in any of texts.
func matchKeywords(keywords []string, texts ...string) []string {
	out := []string{}
	if len(keywords) == 0 {
		return out
	}
	hay := strings.ToLower(strings.Join(texts, "\n"))
	seen := make(map[string]bool, len(keywords))
	for _, kw := range keywords {
		kw = strings.TrimSpace(kw)
		k := strings.ToLower(kw)
		if k == "" || seen[k] {
			continue
		}
		if strings.Contains(hay, k) {
			seen[k] = true
			out = append(out, kw)
		}
	}
	return out
}

var englishStopwordRE = regexp.MustCompile(`(?i)\b(the|and|of|to|is|in|for|with|that)\b`)

// detectLang is a dependency-free heuristic used only when a source does not declare its lang.
// It returns "zh", "ja", "ko", "en" or "" when uncertain.
func detectLang(text string) string {
	if utf8.RuneCountInString(text) > 4000 {
		text = string([]rune(text)[:4000])
	}
	var han, kana, hangul, latin int
	for _, r := range text {
		switch {
		case unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r):
			kana++
		case unicode.Is(unicode.Hangul, r):
			hangul++
		case unicode.Is(unicode.Han, r):
			han++
		case r < unicode.MaxASCII && unicode.IsLetter(r):
			latin++
		}
	}
	cjk := han + kana + hangul
	if cjk >= 8 && cjk*4 >= latin {
		switch {
		case kana*5 >= cjk:
			return "ja"
		case hangul*2 >= cjk:
			return "ko"
		default:
			return "zh"
		}
	}
	if latin >= 40 && len(englishStopwordRE.FindAllStringIndex(text, 6)) >= 3 {
		return "en"
	}
	return ""
}

// ── Per-item realtime events (best-effort) ──────────────────────────

func itemEventPayload(src *ScoutSource, it *ScoutItem) map[string]any {
	var tags []string
	if src != nil {
		tags = src.Tags
	}
	return map[string]any{
		"id":              it.ID,
		"sourceId":        it.SourceID,
		"sourceName":      it.SourceName,
		"title":           it.Title,
		"url":             it.CanonicalURL,
		"canonicalUrl":    it.CanonicalURL,
		"lang":            it.Lang,
		"tags":            nonNilStrings(tags),
		"matchedKeywords": nonNilStrings(it.MatchedKeywords),
		"publishedAt":     it.PublishedAt,
	}
}

// publishItemEvents pushes `scout.item.created` (topic `scout`) for up to maxItemEventsPerRun items.
// Failures are swallowed: realtime delivery must never break an ingestion run.
func (e *ScoutEngine) publishItemEvents(ctx context.Context, src *ScoutSource, items []ScoutItem) int {
	if e == nil || e.pfc == nil || len(items) == 0 {
		return 0
	}
	tenantID := 0
	if src != nil {
		tenantID = src.TenantID
	}
	sent := 0
	for i := range items {
		if sent >= maxItemEventsPerRun {
			break
		}
		it := &items[i]
		if tenantID == 0 {
			tenantID = it.TenantID
		}
		pctx, cancel := context.WithTimeout(ctx, itemEventPushTimeout)
		func() {
			defer func() { _ = recover() }()
			_ = e.pfc.RealtimePush(pctx, pfclient.RealtimePushRequest{
				TenantID: tenantID,
				Topic:    "scout",
				Event:    "scout.item.created",
				Data:     itemEventPayload(src, it),
			})
		}()
		cancel()
		sent++
	}
	return sent
}

// ── Write RBAC ──────────────────────────────────────────────────────

// canWrite reports whether the caller may mutate sources/items or trigger runs.
// PlatFarm has no plugin-role resolution in the Go SDK (svc-grants roles are not carried in the JWT),
// so writes require platform role "admin" (which svc-grants bootstraps to this plugin's admin role via
// `bootstrap: platform-admin=admin`). Pure service tokens (svc-mesh MCP, svc-jobs) remain allowed.
// OBO calls (service token + X-PF-User-Token) are evaluated with the represented user's role.
func hasWriteScope(c *pfauth.Claims) bool {
	return c.HasScope("svc-scout:scout.write") || c.HasScope("scout.write") || c.HasScope("svc-scout:write") || c.HasScope("write")
}

func canWrite(claims *pfauth.Claims) bool {
	if claims == nil {
		return false
	}
	if claims.TokenType == "service" {
		if len(claims.Scopes) > 0 {
			return hasWriteScope(claims)
		}
		return true
	}
	if claims.TokenType == "app" {
		return len(claims.Scopes) > 0 && hasWriteScope(claims)
	}
	if len(claims.CallerScopes) > 0 {
		probe := &pfauth.Claims{Scopes: claims.CallerScopes}
		if !hasWriteScope(probe) {
			return false
		}
	}
	return strings.EqualFold(strings.TrimSpace(claims.Role), "admin")
}

func requireWriteAuth(c *gin.Context) (*pfauth.Claims, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, false
	}
	if !canWrite(claims) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin role required"})
		return nil, false
	}
	return claims, true
}

func queryFlag(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// ── Built-in Scheduler (multi-replica safe, no extra dependencies) ──

func schedulerEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("SCOUT_SCHEDULER"))) {
	case "off", "0", "false", "no", "disabled":
		return false
	}
	return true
}

func schedulerTick() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("SCOUT_SCHEDULER_TICK_SECONDS")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			return time.Duration(v) * time.Second
		}
	}
	return defaultSchedulerTick
}

// schedNow returns the scheduler clock truncated to whole seconds in UTC, so timestamps compare
// consistently in both PostgreSQL TIMESTAMPTZ and SQLite text storage.
func schedNow(t time.Time) time.Time {
	return t.UTC().Truncate(time.Second)
}

// claimSourceRun atomically claims a due source by pushing next_run_at forward with an optimistic
// conditional UPDATE. Only the caller that observes RowsAffected == 1 may run the source, which keeps
// several replicas from executing the same source concurrently (portable across Postgres and SQLite).
func claimSourceRun(ctx context.Context, db *gorm.DB, sourceID int64, intervalMinutes int, now time.Time) (bool, error) {
	if intervalMinutes <= 0 {
		return false, nil
	}
	now = schedNow(now)
	next := now.Add(time.Duration(intervalMinutes) * time.Minute)
	res := db.WithContext(ctx).
		Model(&ScoutSource{}).
		Where("id = ? AND enabled = ? AND interval_minutes > 0 AND (next_run_at IS NULL OR next_run_at <= ?)", sourceID, true, now).
		Update("next_run_at", next)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// Scheduler periodically runs due sources (intervalMinutes > 0) under each source's own tenant.
type Scheduler struct {
	db     *gorm.DB
	pfc    *pfclient.Client
	engine *ScoutEngine
	tick   time.Duration
	batch  int
	now    func() time.Time

	mu        sync.Mutex
	started   bool
	loopStop  context.CancelFunc
	runCtx    context.Context
	runCancel context.CancelFunc
	wg        sync.WaitGroup
}

func NewScheduler(db *gorm.DB, pfc *pfclient.Client, engine *ScoutEngine) *Scheduler {
	if engine == nil {
		engine = NewScoutEngine(db, pfc)
	}
	runCtx, runCancel := context.WithCancel(context.Background())
	return &Scheduler{
		db:        db,
		pfc:       pfc,
		engine:    engine,
		tick:      schedulerTick(),
		batch:     defaultSchedulerBatch,
		now:       time.Now,
		runCtx:    runCtx,
		runCancel: runCancel,
	}
}

// Start launches the background sweep loop. Safe to call once.
func (s *Scheduler) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return
	}
	s.started = true
	loopCtx, stop := context.WithCancel(context.Background())
	s.loopStop = stop
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(s.tick)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				if draining.Load() {
					return
				}
				s.RunDue(loopCtx)
			}
		}
	}()
}

// Stop stops claiming new sources, waits for an in-flight run until ctx expires, then aborts it.
func (s *Scheduler) Stop(ctx context.Context) {
	s.mu.Lock()
	if s.loopStop != nil {
		s.loopStop()
	}
	s.mu.Unlock()
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
	s.runCancel()
}

// RunDue selects due sources, claims each one optimistically and runs the winners sequentially.
// It returns the number of sources this replica actually ran. loopCtx cancellation (shutdown) stops
// further claims; an already claimed run continues on the scheduler's run context.
func (s *Scheduler) RunDue(loopCtx context.Context) int {
	now := schedNow(s.now())
	var due []ScoutSource
	if err := s.db.WithContext(loopCtx).
		Where("enabled = ? AND interval_minutes > 0 AND (next_run_at IS NULL OR next_run_at <= ?)", true, now).
		Order("id ASC").
		Limit(s.batch).
		Find(&due).Error; err != nil {
		if !errors.Is(err, context.Canceled) {
			log.Printf("svc-scout scheduler: select due sources: %v", err)
		}
		return 0
	}
	ran := 0
	for i := range due {
		if loopCtx.Err() != nil || draining.Load() {
			break
		}
		src := due[i]
		won, err := claimSourceRun(loopCtx, s.db, src.ID, src.IntervalMinutes, now)
		if err != nil {
			log.Printf("svc-scout scheduler: claim source %d: %v", src.ID, err)
			continue
		}
		if !won {
			continue // another replica claimed it first
		}
		s.runClaimed(&src)
		ran++
	}
	return ran
}

func (s *Scheduler) runClaimed(src *ScoutSource) {
	ctx := s.runCtx
	tenantID := src.TenantID
	if tenantID <= 0 {
		tenantID = 1
	}
	src.TenantID = tenantID
	tctx := pform.WithTenantID(ctx, tenantID)
	hydrateSource(src)

	res, runErr := s.engine.RunSource(ctx, tctx, src)
	status, newItems, dups := "failed", 0, 0
	if res != nil {
		status, newItems, dups = res.Status, res.NewItems, res.SkippedDuplicates
	}
	if runErr != nil {
		log.Printf("svc-scout scheduler: tenant=%d source=%d status=%s err=%v", tenantID, src.ID, status, runErr)
	}
	if s.pfc != nil {
		_ = s.pfc.AuditRecord(ctx, pfclient.AuditEvent{
			TenantID: tenantID,
			Service:  "svc-scout",
			Actor:    "svc:svc-scout-scheduler",
			Action:   "scout.source.scheduled_run",
			Target:   fmt.Sprintf("source:%d", src.ID),
			Detail:   fmt.Sprintf("status=%s new=%d duplicates=%d", status, newItems, dups),
		})
	}
}
