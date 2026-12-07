package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pfnet"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	HeaderMeshChain    = "X-PF-Mesh-Chain"
	HeaderMeshAgent    = "X-PF-Mesh-Agent"
	defaultStepCredits = int64(10)
)

var (
	errAgentNotFound     = errors.New("agent not found or disabled")
	errToolNotFound      = errors.New("mcp tool not found or disabled")
	errScopeDenied       = errors.New("agent scope guardrail denied tool execution")
	errLoopDetected      = errors.New("mesh loop or max hop limit exceeded")
	errBudgetExceeded    = errors.New("mesh credit budget cap exceeded")
	errApprovalNotFound  = errors.New("approval request not found")
	errApprovalForbidden = errors.New("forbidden: cannot access or decide another tenant's approval")
	errApprovalProcessed = errors.New("approval request already decided")

	slugIdentRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,63}$`)
	curlyParamRE = regexp.MustCompile(`\{[a-zA-Z0-9_.-]+\}`)
	orderTokenRE = regexp.MustCompile(`(?i)\b([A-Z]{2,8}-[A-Z0-9_-]{2,32})\b`)
	amountYuanRE = regexp.MustCompile(`(\d+(?:\.\d{1,2})?)\s*元`)
	plainIntRE   = regexp.MustCompile(`\b(\d{1,9})\b`)
)

// ── Persistent ORM Models ───────────────────────────────────────────

type MeshAgent struct {
	ID            string    `gorm:"primaryKey;column:id" json:"id"`
	TenantID      int       `gorm:"primaryKey;column:tenant_id" json:"tenantId"`
	Name          string    `gorm:"column:name" json:"name"`
	Description   string    `gorm:"column:description" json:"description"`
	Engine        string    `gorm:"column:engine" json:"engine"` // "llm" | "cli" | "external-a2a"
	Model         string    `gorm:"column:model" json:"model"`
	EndpointURL   string    `gorm:"column:endpoint_url" json:"endpointUrl"`
	SystemPrompt  string    `gorm:"column:system_prompt" json:"systemPrompt"`
	AllowedScopes string    `gorm:"column:allowed_scopes" json:"allowedScopes"`
	SkillsTags    string    `gorm:"column:skills_tags" json:"skillsTags"`
	MaxHops       int       `gorm:"column:max_hops" json:"maxHops"`
	MaxCredits    int64     `gorm:"column:max_credits" json:"maxCredits"`
	Enabled       bool      `gorm:"column:enabled" json:"enabled"`
	UpdatedAt     time.Time `gorm:"column:updated_at" json:"updatedAt"`
}

func (MeshAgent) TableName() string { return pform.TableName("mesh_agents") }

type MeshCustomTool struct {
	Name             string    `gorm:"primaryKey;column:name" json:"name"`
	TenantID         int       `gorm:"primaryKey;column:tenant_id" json:"tenantId"`
	Service          string    `gorm:"column:service" json:"service"`
	Description      string    `gorm:"column:description" json:"description"`
	Method           string    `gorm:"column:method" json:"method"`
	Path             string    `gorm:"column:path" json:"path"`
	Scope            string    `gorm:"column:scope" json:"scope"`
	ApprovalRequired bool      `gorm:"column:approval_required" json:"approvalRequired"`
	InputSchemaJSON  string    `gorm:"column:input_schema_json" json:"inputSchemaJson"`
	Enabled          bool      `gorm:"column:enabled" json:"enabled"`
	CreatedAt        time.Time `gorm:"column:created_at" json:"createdAt"`
}

func (MeshCustomTool) TableName() string { return pform.TableName("mesh_custom_tools") }

type MeshStep struct {
	StepType   string `json:"stepType"`
	Actor      string `json:"actor"`
	Detail     string `json:"detail"`
	DurationMs int64  `json:"durationMs"`
	Credits    int64  `json:"credits"`
	Status     string `json:"status,omitempty"`
	Timestamp  string `json:"timestamp,omitempty"`
}

type MeshRun struct {
	RunID       string     `gorm:"primaryKey;column:run_id" json:"runId"`
	TenantID    int        `gorm:"column:tenant_id" json:"tenantId"`
	UserID      int        `gorm:"column:user_id" json:"userId"`
	Actor       string     `gorm:"column:actor" json:"actor"`
	AgentID     string     `gorm:"column:agent_id" json:"agentId"`
	TaskInput   string     `gorm:"column:task_input" json:"taskInput"`
	Status      string     `gorm:"column:status" json:"status"`
	Output      string     `gorm:"column:output" json:"output"`
	HopsUsed    int        `gorm:"column:hops_used" json:"hopsUsed"`
	MaxHops     int        `gorm:"column:max_hops" json:"maxHops"`
	CreditsUsed int64      `gorm:"column:credits_used" json:"creditsUsed"`
	MaxCredits  int64      `gorm:"column:max_credits" json:"maxCredits"`
	TraceID     string     `gorm:"column:trace_id" json:"traceId"`
	StepsJSON   string     `gorm:"column:steps_json" json:"stepsJson"`
	Steps       []MeshStep `gorm:"-" json:"steps"`
	CreatedAt   time.Time  `gorm:"column:created_at" json:"createdAt"`
	UpdatedAt   time.Time  `gorm:"column:updated_at" json:"updatedAt"`
}

func (MeshRun) TableName() string { return pform.TableName("mesh_runs") }

func (r *MeshRun) Hydrate() {
	r.Steps = []MeshStep{}
	if strings.TrimSpace(r.StepsJSON) != "" {
		_ = json.Unmarshal([]byte(r.StepsJSON), &r.Steps)
	}
	if r.Steps == nil {
		r.Steps = []MeshStep{}
	}
}

type MeshApproval struct {
	ID            int64          `gorm:"primaryKey;autoIncrement;column:id" json:"id"`
	TenantID      int            `gorm:"column:tenant_id" json:"tenantId"`
	RunID         string         `gorm:"column:run_id" json:"runId"`
	AgentID       string         `gorm:"column:agent_id" json:"agentId"`
	ToolName      string         `gorm:"column:tool_name" json:"toolName"`
	Method        string         `gorm:"column:method" json:"method"`
	TargetPath    string         `gorm:"column:target_path" json:"targetPath"`
	ArgumentsJSON string         `gorm:"column:arguments_json" json:"argumentsJson"`
	Arguments     map[string]any `gorm:"-" json:"arguments"`
	RequestedBy     string         `gorm:"column:requested_by" json:"requestedBy"`
	RequesterUserID int            `gorm:"column:requester_user_id" json:"requesterUserId"`
	RequesterRole   string         `gorm:"column:requester_role" json:"requesterRole"`
	UserToken       string         `gorm:"column:user_token" json:"-"`
	Status        string         `gorm:"column:status" json:"status"`
	DecidedBy     string         `gorm:"column:decided_by" json:"decidedBy"`
	DecisionNote  string         `gorm:"column:decision_note" json:"decisionNote"`
	ResultJSON    string         `gorm:"column:result_json" json:"resultJson"`
	Result        any            `gorm:"-" json:"result,omitempty"`
	CreatedAt     time.Time      `gorm:"column:created_at" json:"createdAt"`
	DecidedAt     *time.Time     `gorm:"column:decided_at" json:"decidedAt"`
}

func (MeshApproval) TableName() string { return pform.TableName("mesh_approvals") }

func (a *MeshApproval) Hydrate() {
	a.Arguments = map[string]any{}
	if strings.TrimSpace(a.ArgumentsJSON) != "" {
		_ = json.Unmarshal([]byte(a.ArgumentsJSON), &a.Arguments)
	}
	if strings.TrimSpace(a.ResultJSON) != "" {
		var parsed any
		if err := json.Unmarshal([]byte(a.ResultJSON), &parsed); err == nil {
			a.Result = parsed
		} else {
			a.Result = a.ResultJSON
		}
	}
}

// ── Merged MCP Tool Representation ──────────────────────────────────

type MeshTool struct {
	Name             string         `json:"name"`
	Service          string         `json:"service"`
	Description      string         `json:"description"`
	Desc             string         `json:"desc"`
	Method           string         `json:"method"`
	Path             string         `json:"path"`
	Scope            string         `json:"scope"`
	ApprovalRequired bool           `json:"approvalRequired"`
	Source           string         `json:"source"` // "catalog" | "builtin" | "custom"
	TenantID         int            `json:"tenantId,omitempty"`
	InputSchema      map[string]any `json:"inputSchema"`
}

type rawCatalogEntry struct {
	Name             string         `json:"name"`
	Service          string         `json:"service"`
	Desc             string         `json:"desc"`
	Description      string         `json:"description"`
	Method           string         `json:"method"`
	Path             string         `json:"path"`
	Scope            string         `json:"scope"`
	ApprovalRequired bool           `json:"approvalRequired"`
	InputSchema      map[string]any `json:"inputSchema"`
}

// seedDefaultAgents seeds the 3 core enterprise specialist agents on startup (idempotent).
func seedDefaultAgents(db *gorm.DB) error {
	now := time.Now().UTC()
	seeds := []MeshAgent{
		{
			ID:            "supervisor",
			TenantID:      0,
			Name:          "平台总控路由智能体",
			Description:   "全局总控编排智能体，自动理解复杂业务意图并通过 Google A2A 协议将子任务移交至最小权限专职智能体。",
			Engine:        "llm",
			Model:         "auto",
			SystemPrompt:  "你是 PlatFarm 智能体网格总控路由器，负责语义分析用户任务并委派给最合适的专职专家智能体。",
			AllowedScopes: "*",
			SkillsTags:    "orchestration,routing,a2a,supervisor,总控,路由,协同",
			MaxHops:       5,
			MaxCredits:    1000,
			Enabled:       true,
			UpdatedAt:     now,
		},
		{
			ID:            "rag-specialist",
			TenantID:      0,
			Name:          "企业知识库专家智能体",
			Description:   "专职企业知识库混合检索、技术架构文档查询与溯源问答（遵循最小权限原则，仅授予 svc-rag:rag.read）。",
			Engine:        "llm",
			Model:         "auto",
			SystemPrompt:  "你是企业知识库检索专家，仅通过受控 rag.query 工具检索租户隔离的知识库切片并输出精准结论。",
			AllowedScopes: "svc-rag:rag.read",
			SkillsTags:    "rag,knowledge,search,qa,文档,知识库,检索,架构",
			MaxHops:       3,
			MaxCredits:    300,
			Enabled:       true,
			UpdatedAt:     now,
		},
		{
			ID:            "finops-specialist",
			TenantID:      0,
			Name:          "商业订阅与收付专员智能体",
			Description:   "专职 SaaS 套餐权益核查、收款经营汇总与订单原路退款（资金高危操作强制触发人工审批闸门）。",
			Engine:        "llm",
			Model:         "auto",
			SystemPrompt:  "你是商业订阅与财务收付专员，负责套餐查询、收款汇总与受人工审批保护的退款操作。",
			AllowedScopes: "svc-sub:sub.read,svc-pay:pay.order.read,svc-pay:pay.order.write,svc-pay:pay.refund.write",
			SkillsTags:    "billing,payment,refund,subscription,账单,退款,套餐,支付,订单",
			MaxHops:       3,
			MaxCredits:    500,
			Enabled:       true,
			UpdatedAt:     now,
		},
	}

	for _, a := range seeds {
		if err := db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "id"}},
			DoNothing: true,
		}).Create(&a).Error; err != nil {
			return err
		}
	}
	return nil
}

func defaultBuiltinCatalog() []MeshTool {
	return []MeshTool{
		{
			Name:             "rag.query",
			Service:          "svc-rag",
			Description:      "在租户企业知识库中执行 BM25 × 向量混合召回检索并返回精准溯源段落",
			Desc:             "在租户企业知识库中执行 BM25 × 向量混合召回检索并返回精准溯源段落",
			Method:           http.MethodPost,
			Path:             "/api/rag/query",
			Scope:            "svc-rag:rag.read",
			ApprovalRequired: false,
			Source:           "builtin",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"query"},
				"properties": map[string]any{
					"collectionId": map[string]any{"type": "integer", "description": "知识库集合 ID（默认 1）"},
					"query":        map[string]any{"type": "string", "description": "检索问题或关键词"},
					"topK":         map[string]any{"type": "integer", "description": "召回切片数（默认 3）"},
				},
			},
		},
		{
			Name:             "sub.current_entitlement",
			Service:          "svc-sub",
			Description:      "查询当前租户生效中的商业化套餐等级、到期时间、席位与额度余额",
			Desc:             "查询当前租户生效中的商业化套餐等级、到期时间、席位与额度余额",
			Method:           http.MethodGet,
			Path:             "/api/sub/current",
			Scope:            "svc-sub:sub.read",
			ApprovalRequired: false,
			Source:           "builtin",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			Name:             "pay.summary",
			Service:          "svc-pay",
			Description:      "查询当前租户收款、退款与净收入统计汇总",
			Desc:             "查询当前租户收款、退款与净收入统计汇总",
			Method:           http.MethodGet,
			Path:             "/api/pay/v1/summary",
			Scope:            "svc-pay:pay.order.read",
			ApprovalRequired: false,
			Source:           "builtin",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			Name:             "pay.refund",
			Service:          "svc-pay",
			Description:      "对已支付订单发起原路全额或部分退款（资金高危操作，强制触发人工审批闸门）",
			Desc:             "对已支付订单发起原路全额或部分退款（资金高危操作，强制触发人工审批闸门）",
			Method:           http.MethodPost,
			Path:             "/api/pay/v1/refunds",
			Scope:            "svc-pay:pay.refund.write",
			ApprovalRequired: true,
			Source:           "builtin",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"orderNo", "amount", "reason"},
				"properties": map[string]any{
					"orderNo": map[string]any{"type": "string", "description": "原支付单号或业务单号"},
					"amount":  map[string]any{"type": "integer", "description": "退款金额（单位：分）"},
					"reason":  map[string]any{"type": "string", "description": "退款原因说明"},
				},
			},
		},
	}
}

func normalizeSchema(in map[string]any) map[string]any {
	if len(in) == 0 {
		return map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		}
	}
	if _, ok := in["type"]; !ok {
		cp := make(map[string]any, len(in)+1)
		for k, v := range in {
			cp[k] = v
		}
		cp["type"] = "object"
		return cp
	}
	return in
}

var (
	catalogFileMu      sync.Mutex
	cachedCatalogPath  string
	cachedCatalogMTime time.Time
	cachedCatalogSize  int64
	cachedCatalogItems []rawCatalogEntry
)

func decodeCatalogJSON(raw []byte) ([]rawCatalogEntry, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false
	}
	if trimmed[0] == '[' {
		var entries []rawCatalogEntry
		if err := json.Unmarshal(trimmed, &entries); err == nil && len(entries) > 0 {
			return entries, true
		}
		return nil, false
	}
	var env struct {
		Tools []rawCatalogEntry `json:"tools"`
		Items []rawCatalogEntry `json:"items"`
	}
	if err := json.Unmarshal(trimmed, &env); err == nil {
		if len(env.Tools) > 0 {
			return env.Tools, true
		}
		if len(env.Items) > 0 {
			return env.Items, true
		}
	}
	return nil, false
}

func loadCatalogEntriesFromSource() ([]rawCatalogEntry, bool) {
	catFile := strings.TrimSpace(os.Getenv("PF_MCP_CATALOG_FILE"))
	if catFile == "" && strings.TrimSpace(os.Getenv("PF_MCP_CATALOG")) == "" {
		if _, err := os.Stat("/pf/mcp-catalog.json"); err == nil {
			catFile = "/pf/mcp-catalog.json"
		}
	}
	if catFile != "" {
		if st, err := os.Stat(catFile); err == nil && !st.IsDir() {
			catalogFileMu.Lock()
			if cachedCatalogPath == catFile &&
				st.ModTime().Equal(cachedCatalogMTime) &&
				st.Size() == cachedCatalogSize &&
				cachedCatalogItems != nil {
				cp := make([]rawCatalogEntry, len(cachedCatalogItems))
				copy(cp, cachedCatalogItems)
				catalogFileMu.Unlock()
				return cp, len(cp) > 0
			}
			catalogFileMu.Unlock()

			if raw, rErr := os.ReadFile(catFile); rErr == nil {
				if entries, ok := decodeCatalogJSON(raw); ok {
					catalogFileMu.Lock()
					cachedCatalogPath = catFile
					cachedCatalogMTime = st.ModTime()
					cachedCatalogSize = st.Size()
					cachedCatalogItems = append([]rawCatalogEntry(nil), entries...)
					catalogFileMu.Unlock()
					return entries, true
				}
			}
		}
	}
	if rawEnv := strings.TrimSpace(os.Getenv("PF_MCP_CATALOG")); rawEnv != "" {
		return decodeCatalogJSON([]byte(rawEnv))
	}
	return nil, false
}

// loadMergedTools merges PF_MCP_CATALOG_FILE / PF_MCP_CATALOG (or built-in standalone defaults) with tenant custom tools.
func loadMergedTools(db *gorm.DB, tenantID int) ([]MeshTool, error) {
	byName := make(map[string]MeshTool)
	order := make([]string, 0, 16)

	putTool := func(t MeshTool) {
		t.Name = strings.TrimSpace(t.Name)
		if t.Name == "" {
			return
		}
		if t.Method == "" {
			t.Method = http.MethodPost
		} else {
			t.Method = strings.ToUpper(strings.TrimSpace(t.Method))
		}
		if t.Description == "" {
			t.Description = t.Desc
		}
		if t.Desc == "" {
			t.Desc = t.Description
		}
		t.InputSchema = normalizeSchema(t.InputSchema)
		if _, exists := byName[t.Name]; !exists {
			order = append(order, t.Name)
		}
		byName[t.Name] = t
	}

	if entries, parsedAny := loadCatalogEntriesFromSource(); parsedAny {
		for _, e := range entries {
			desc := strings.TrimSpace(e.Description)
			if desc == "" {
				desc = strings.TrimSpace(e.Desc)
			}
			putTool(MeshTool{
				Name:             e.Name,
				Service:          e.Service,
				Description:      desc,
				Desc:             desc,
				Method:           e.Method,
				Path:             e.Path,
				Scope:            e.Scope,
				ApprovalRequired: e.ApprovalRequired,
				Source:           "catalog",
				InputSchema:      e.InputSchema,
			})
		}
	} else {
		for _, bt := range defaultBuiltinCatalog() {
			putTool(bt)
		}
	}

	var customRows []MeshCustomTool
	if err := db.Where("enabled = ? AND tenant_id IN ?", true, []int{0, tenantID}).
		Order("tenant_id ASC, created_at ASC").
		Find(&customRows).Error; err != nil {
		return nil, err
	}
	for _, ct := range customRows {
		var schema map[string]any
		if strings.TrimSpace(ct.InputSchemaJSON) != "" {
			_ = json.Unmarshal([]byte(ct.InputSchemaJSON), &schema)
		}
		svc := strings.TrimSpace(ct.Service)
		if svc == "" {
			svc = "custom"
		}
		putTool(MeshTool{
			Name:             ct.Name,
			Service:          svc,
			Description:      ct.Description,
			Desc:             ct.Description,
			Method:           ct.Method,
			Path:             ct.Path,
			Scope:            ct.Scope,
			ApprovalRequired: ct.ApprovalRequired,
			Source:           "custom",
			TenantID:         ct.TenantID,
			InputSchema:      schema,
		})
	}

	out := make([]MeshTool, 0, len(order))
	for _, name := range order {
		out = append(out, byName[name])
	}
	return out, nil
}

func findToolByName(tools []MeshTool, name string) (MeshTool, bool) {
	target := strings.TrimSpace(name)
	for _, t := range tools {
		if t.Name == target {
			return t, true
		}
	}
	return MeshTool{}, false
}

func listAgentsForTenant(db *gorm.DB, tenantID int, onlyEnabled bool) ([]MeshAgent, error) {
	var rows []MeshAgent
	q := db.Where("tenant_id IN ?", []int{0, tenantID})
	if onlyEnabled {
		q = q.Where("enabled = ?", true)
	}
	if err := q.Order("CASE WHEN id = 'supervisor' THEN 0 ELSE 1 END, id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	// If a tenant overrides a global (tenant_id=0) agent ID, prefer the tenant-specific row.
	dedup := make(map[string]MeshAgent, len(rows))
	keys := make([]string, 0, len(rows))
	for _, r := range rows {
		prev, exists := dedup[r.ID]
		if !exists {
			keys = append(keys, r.ID)
			dedup[r.ID] = r
		} else if r.TenantID == tenantID && prev.TenantID == 0 {
			dedup[r.ID] = r
		}
	}
	out := make([]MeshAgent, 0, len(keys))
	for _, k := range keys {
		out = append(out, dedup[k])
	}
	return out, nil
}

func loadAgentByID(db *gorm.DB, tenantID int, agentID string) (*MeshAgent, error) {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		agentID = "supervisor"
	}
	var rows []MeshAgent
	if err := db.Where("id = ? AND enabled = ? AND tenant_id IN ?", agentID, true, []int{0, tenantID}).
		Order("tenant_id DESC").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, errAgentNotFound
	}
	return &rows[0], nil
}

// ── Guardrail Layer 1: Least-Privilege Scope Checker ────────────────

func agentAllowsTool(allowedScopes, toolScope string) bool {
	reqScope := strings.TrimSpace(toolScope)
	if reqScope == "" {
		return true
	}
	for _, raw := range strings.Split(allowedScopes, ",") {
		rule := strings.TrimSpace(raw)
		if rule == "" {
			continue
		}
		if rule == "*" || rule == reqScope {
			return true
		}
		if strings.HasSuffix(rule, ":*") {
			prefix := strings.TrimSuffix(rule, "*") // e.g. "svc-pay:"
			if strings.HasPrefix(reqScope, prefix) {
				return true
			}
		}
		if !strings.Contains(rule, ":") && strings.HasPrefix(reqScope, rule+":") {
			return true
		}
	}
	return false
}

// ── Guardrail Layer 2: Anti-Loop Hop & Cycle Helpers ────────────────

func parseMeshHop(hdr string) int {
	v, err := strconv.Atoi(strings.TrimSpace(hdr))
	if err != nil || v < 0 {
		return 0
	}
	return v
}

func parseMeshChain(hdr string) []string {
	var out []string
	for _, p := range strings.Split(hdr, ",") {
		s := strings.TrimSpace(p)
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func chainContains(chain []string, agentID string) bool {
	target := strings.ToLower(strings.TrimSpace(agentID))
	for _, item := range chain {
		if strings.ToLower(strings.TrimSpace(item)) == target {
			return true
		}
	}
	return false
}

// ── A2A Agent Card Builder ──────────────────────────────────────────

func buildAgentCard(baseURL string, agent MeshAgent, allAgents []MeshAgent) map[string]any {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = "http://localhost:18000"
	}

	var skills []map[string]any
	if agent.ID == "supervisor" && len(allAgents) > 0 {
		for _, sub := range allAgents {
			if !sub.Enabled {
				continue
			}
			tags := splitCSV(sub.SkillsTags)
			skills = append(skills, map[string]any{
				"id":          sub.ID,
				"name":        sub.Name,
				"description": sub.Description,
				"tags":        tags,
				"inputModes":  []string{"text/plain", "application/json"},
				"outputModes": []string{"text/plain", "application/json"},
			})
		}
	} else {
		skills = append(skills, map[string]any{
			"id":          agent.ID,
			"name":        agent.Name,
			"description": agent.Description,
			"tags":        splitCSV(agent.SkillsTags),
			"inputModes":  []string{"text/plain", "application/json"},
			"outputModes": []string{"text/plain", "application/json"},
		})
	}

	return map[string]any{
		"name":        agent.Name,
		"agentId":     agent.ID,
		"description": agent.Description,
		"url":         base + mount + "/a2a/tasks",
		"version":     "0.1.0",
		"provider": map[string]any{
			"organization": "PlatFarm Agent Mesh",
			"url":          base,
		},
		"capabilities": map[string]any{
			"streaming":              false,
			"pushNotifications":      true,
			"stateTransitionHistory": true,
		},
		"authentication": map[string]any{
			"schemes": []string{"Bearer"},
		},
		"guardrails": map[string]any{
			"allowedScopes": agent.AllowedScopes,
			"maxHops":       agent.MaxHops,
			"maxCredits":    agent.MaxCredits,
			"engine":        agent.Engine,
		},
		"skills": skills,
	}
}

func splitCSV(s string) []string {
	out := []string{}
	for _, part := range strings.Split(s, ",") {
		v := strings.TrimSpace(part)
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// ── Supervisor Semantic Specialist Matcher & Tool Planner ───────────

func selectSpecialistForTask(task string, explicitTool *ExplicitToolCall, agents []MeshAgent, tools []MeshTool) *MeshAgent {
	lowerTask := strings.ToLower(strings.TrimSpace(task))

	var requiredScope string
	if explicitTool != nil && explicitTool.Name != "" {
		if t, ok := findToolByName(tools, explicitTool.Name); ok {
			requiredScope = t.Scope
		}
	}

	type scored struct {
		agent MeshAgent
		score int
	}
	var candidates []scored

	for _, a := range agents {
		if !a.Enabled || a.ID == "supervisor" {
			continue
		}
		if requiredScope != "" && !agentAllowsTool(a.AllowedScopes, requiredScope) {
			continue
		}
		score := 0
		if requiredScope != "" && agentAllowsTool(a.AllowedScopes, requiredScope) && a.AllowedScopes != "*" {
			score += 25
		}
		for _, tag := range splitCSV(a.SkillsTags) {
			lt := strings.ToLower(tag)
			if lt != "" && strings.Contains(lowerTask, lt) {
				score += 10
			}
		}
		if strings.Contains(lowerTask, strings.ToLower(a.ID)) {
			score += 15
		}
		// Domain intent synonyms boost
		if a.ID == "finops-specialist" {
			for _, kw := range []string{"退款", "订单", "支付", "账单", "收款", "套餐", "订阅", "权益", "refund", "pay", "order", "sub", "billing"} {
				if strings.Contains(lowerTask, kw) {
					score += 8
				}
			}
		}
		if a.ID == "rag-specialist" {
			for _, kw := range []string{"知识库", "文档", "检索", "架构", "查询", "规范", "手册", "问答", "rag", "doc", "knowledge", "search", "architecture"} {
				if strings.Contains(lowerTask, kw) {
					score += 8
				}
			}
		}
		if score > 0 {
			candidates = append(candidates, scored{agent: a, score: score})
		}
	}

	if len(candidates) == 0 {
		return nil
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].score > candidates[j].score
	})
	chosen := candidates[0].agent
	return &chosen
}

type ExplicitToolCall struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
}

func planToolFromTask(ctx context.Context, pfc *pfclient.Client, agent MeshAgent, task string, tools []MeshTool) (*ExplicitToolCall, string) {
	trimmed := strings.TrimSpace(task)
	lower := strings.ToLower(trimmed)

	// Optional live LLM planning via svc-ai when MESH_LLM_ENABLED=1
	if os.Getenv("MESH_LLM_ENABLED") == "1" && pfc != nil {
		if planned, note := tryLLMToolPlan(ctx, pfc, agent, trimmed, tools); planned != nil {
			return planned, note
		}
	}

	// Check if a custom or catalog tool name is explicitly mentioned in the task text
	for _, t := range tools {
		if strings.Contains(lower, strings.ToLower(t.Name)) {
			return &ExplicitToolCall{
				Name:      t.Name,
				Arguments: buildHeuristicArgs(t.Name, trimmed),
			}, fmt.Sprintf("匹配显式工具名 %s", t.Name)
		}
	}

	// 1) Refund high-risk intent
	if strings.Contains(lower, "退款") || strings.Contains(lower, "refund") {
		if _, ok := findToolByName(tools, "pay.refund"); ok {
			return &ExplicitToolCall{
				Name:      "pay.refund",
				Arguments: buildHeuristicArgs("pay.refund", trimmed),
			}, "识别到资金原路退款意图 -> 选择受控工具 pay.refund"
		}
	}

	// 2) Subscription / entitlement intent
	if strings.Contains(lower, "套餐") || strings.Contains(lower, "订阅") || strings.Contains(lower, "权益") ||
		strings.Contains(lower, "entitlement") || strings.Contains(lower, "subscription") {
		if _, ok := findToolByName(tools, "sub.current_entitlement"); ok {
			return &ExplicitToolCall{
				Name:      "sub.current_entitlement",
				Arguments: map[string]any{},
			}, "识别到租户套餐权益核查意图 -> 选择工具 sub.current_entitlement"
		}
	}

	// 3) Payment summary / revenue intent
	if strings.Contains(lower, "汇总") || strings.Contains(lower, "营收") || strings.Contains(lower, "流水") ||
		strings.Contains(lower, "收款") || strings.Contains(lower, "summary") {
		if _, ok := findToolByName(tools, "pay.summary"); ok {
			return &ExplicitToolCall{
				Name:      "pay.summary",
				Arguments: map[string]any{},
			}, "识别到经营收付统计意图 -> 选择工具 pay.summary"
		}
	}

	// 4) Knowledge base / RAG search intent
	if agent.ID == "rag-specialist" ||
		strings.Contains(lower, "知识库") || strings.Contains(lower, "检索") ||
		strings.Contains(lower, "文档") || strings.Contains(lower, "架构") ||
		strings.Contains(lower, "查询") || strings.Contains(lower, "rag") ||
		strings.Contains(lower, "search") || strings.Contains(lower, "doc") {
		if _, ok := findToolByName(tools, "rag.query"); ok {
			return &ExplicitToolCall{
				Name:      "rag.query",
				Arguments: buildHeuristicArgs("rag.query", trimmed),
			}, "识别到企业知识库检索意图 -> 选择工具 rag.query"
		}
	}

	return nil, "无需外部工具调用，直接生成响应"
}

func buildHeuristicArgs(toolName, task string) map[string]any {
	switch toolName {
	case "pay.refund":
		orderNo := "ORD-1001"
		if m := orderTokenRE.FindStringSubmatch(task); len(m) > 1 {
			orderNo = m[1]
		}
		amountCents := int64(9900)
		if m := amountYuanRE.FindStringSubmatch(task); len(m) > 1 {
			if f, err := strconv.ParseFloat(m[1], 64); err == nil && f > 0 {
				amountCents = int64(f*100 + 0.5)
			}
		} else if allNums := plainIntRE.FindAllString(task, -1); len(allNums) > 0 {
			// Pick a standalone number not part of ORD-xxxx if present
			cleaned := orderTokenRE.ReplaceAllString(task, "")
			if nums := plainIntRE.FindAllString(cleaned, -1); len(nums) > 0 {
				if v, err := strconv.ParseInt(nums[0], 10, 64); err == nil && v > 0 {
					amountCents = v
				}
			}
		}
		return map[string]any{
			"orderNo": orderNo,
			"amount":  amountCents,
			"reason":  task,
		}
	case "rag.query":
		return map[string]any{
			"collectionId": 1,
			"query":        task,
			"topK":         3,
		}
	default:
		return map[string]any{"query": task}
	}
}

func tryLLMToolPlan(ctx context.Context, pfc *pfclient.Client, agent MeshAgent, task string, tools []MeshTool) (*ExplicitToolCall, string) {
	var allowedList []string
	for _, t := range tools {
		if agentAllowsTool(agent.AllowedScopes, t.Scope) {
			allowedList = append(allowedList, fmt.Sprintf("- %s: %s", t.Name, t.Description))
		}
	}
	model := strings.TrimSpace(agent.Model)
	if model == "" || model == "auto" {
		model = "gpt-4o-mini"
	}
	sys := fmt.Sprintf("%s\n可用工具列表:\n%s\n请仅输出 JSON: {\"tool\":\"<name>\",\"arguments\":{...}}", agent.SystemPrompt, strings.Join(allowedList, "\n"))
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	err := pfc.DoJSON(cctx, http.MethodPost, "/api/ai/v1/chat/completions", map[string]any{
		"model": model,
		"messages": []map[string]string{
			{"role": "system", "content": sys},
			{"role": "user", "content": task},
		},
		"temperature": 0,
	}, &resp)
	if err != nil || len(resp.Choices) == 0 {
		return nil, ""
	}
	raw := strings.TrimSpace(resp.Choices[0].Message.Content)
	raw = strings.TrimPrefix(strings.TrimSuffix(raw, "```"), "```json")
	var parsed struct {
		Tool      string         `json:"tool"`
		Arguments map[string]any `json:"arguments"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(raw)), &parsed) == nil && parsed.Tool != "" {
		if parsed.Arguments == nil {
			parsed.Arguments = map[string]any{}
		}
		return &ExplicitToolCall{Name: parsed.Tool, Arguments: parsed.Arguments}, "svc-ai 大模型规划工具 " + parsed.Tool
	}
	return nil, ""
}

// ── Governed Execution Engine (A2A + Direct Tool + HITL Resume) ─────

type ExecuteTaskInput struct {
	TenantID      int
	UserID        int
	RequesterRole string
	Actor         string
	RawUserToken  string
	AgentID       string
	Task          string
	ExplicitTool  *ExplicitToolCall
	Context       map[string]any
	IncomingHop   int
	IncomingChain []string
	ReqMaxHops    int
	ReqMaxCredits int64
	TraceID       string
}

type ExecuteTaskOutput struct {
	HTTPStatus      int            `json:"-"`
	RunID           string         `json:"runId"`
	AgentID         string         `json:"agentId"`
	EntryAgentID    string         `json:"entryAgentId,omitempty"`
	DelegatedTo     string         `json:"delegatedTo,omitempty"`
	Status          string         `json:"status"`
	Output          string         `json:"output"`
	ToolName        string         `json:"toolName,omitempty"`
	ToolResult      any            `json:"toolResult,omitempty"`
	HopsUsed        int            `json:"hopsUsed"`
	MaxHops         int            `json:"maxHops"`
	CreditsConsumed int64          `json:"creditsConsumed"`
	MaxCredits      int64          `json:"maxCredits"`
	ApprovalID      int64          `json:"approvalId,omitempty"`
	TraceID         string         `json:"traceId,omitempty"`
	Error           string         `json:"error,omitempty"`
	Steps           []MeshStep     `json:"steps"`
	Meta            map[string]any `json:"meta,omitempty"`
}

func newRunID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("run_%d_%s", time.Now().UTC().UnixMilli(), hex.EncodeToString(b[:]))
}

func newTraceID(existing string) string {
	if s := strings.TrimSpace(existing); s != "" {
		return s
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "tr_" + hex.EncodeToString(b[:])
}

func persistRun(db *gorm.DB, run *MeshRun, steps []MeshStep) error {
	if steps == nil {
		steps = []MeshStep{}
	}
	b, _ := json.Marshal(steps)
	run.StepsJSON = string(b)
	run.Steps = steps
	run.UpdatedAt = time.Now().UTC()
	if run.CreatedAt.IsZero() {
		run.CreatedAt = run.UpdatedAt
	}
	return db.Clauses(clause.OnConflict{UpdateAll: true}).Create(run).Error
}

func chargeStepBudget(
	ctx context.Context,
	pfc *pfclient.Client,
	tenantID int,
	runID string,
	agentID string,
	stepIndex int,
	cost int64,
	currentUsed int64,
	maxCredits int64,
) (int64, error) {
	if currentUsed+cost > maxCredits {
		return currentUsed, errBudgetExceeded
	}
	if os.Getenv("MESH_ENFORCE_BILLING") == "1" && pfc != nil {
		_, err := pfc.BillingCharge(ctx, pfclient.LedgerMutationRequest{
			TenantID:       tenantID,
			Amount:         cost,
			Subject:        fmt.Sprintf("svc-mesh:%s", agentID),
			IdempotencyKey: fmt.Sprintf("mesh:%s:step:%d", runID, stepIndex),
		})
		if err != nil {
			if pfclient.IsInsufficientCredits(err) {
				return currentUsed, errBudgetExceeded
			}
			return currentUsed, err
		}
	}
	return currentUsed + cost, nil
}

func isExternalHTTPPath(p string) bool {
	lp := strings.ToLower(strings.TrimSpace(p))
	return strings.HasPrefix(lp, "http://") || strings.HasPrefix(lp, "https://")
}

func validateCustomToolTarget(rawPath string) error {
	p := strings.TrimSpace(rawPath)
	if p == "" || strings.ContainsAny(p, "\r\n\t\\") {
		return errors.New("path cannot be empty or contain control characters")
	}
	if isExternalHTTPPath(p) {
		sanitized := curlyParamRE.ReplaceAllString(p, "param")
		return pfnet.ValidateExternalURL(sanitized)
	}
	if !strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "//") {
		return errors.New("internal tool path must start with '/api/'")
	}
	return nil
}

func lookupArgValue(args map[string]any, name string) (any, string, bool) {
	if len(args) == 0 {
		return nil, "", false
	}
	if v, ok := args[name]; ok && v != nil && strings.TrimSpace(fmt.Sprint(v)) != "" {
		return v, name, true
	}
	for k, v := range args {
		if strings.EqualFold(k, name) && v != nil && strings.TrimSpace(fmt.Sprint(v)) != "" {
			return v, k, true
		}
	}
	return nil, "", false
}

// substituteToolPathParams replaces :param and {param} placeholders in rawPath using escaped values from args.
func substituteToolPathParams(rawPath string, args map[string]any) (string, map[string]any, error) {
	remaining := make(map[string]any, len(args))
	for k, v := range args {
		remaining[k] = v
	}

	prefix := ""
	pathAndQuery := strings.TrimSpace(rawPath)
	if isExternalHTTPPath(pathAndQuery) {
		schemeIdx := strings.Index(pathAndQuery, "://")
		rest := pathAndQuery[schemeIdx+3:]
		slashIdx := strings.IndexAny(rest, "/?")
		if slashIdx < 0 {
			return pathAndQuery, remaining, nil
		}
		prefix = pathAndQuery[:schemeIdx+3+slashIdx]
		pathAndQuery = rest[slashIdx:]
	}

	pathPart := pathAndQuery
	rawQuery := ""
	if qIdx := strings.IndexByte(pathAndQuery, '?'); qIdx >= 0 {
		pathPart = pathAndQuery[:qIdx]
		rawQuery = pathAndQuery[qIdx:]
	}

	segs := strings.Split(pathPart, "/")
	for i, seg := range segs {
		paramName := ""
		if strings.HasPrefix(seg, ":") && len(seg) > 1 {
			paramName = seg[1:]
		} else if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") && len(seg) > 2 {
			paramName = seg[1 : len(seg)-1]
		}
		if paramName == "" {
			continue
		}
		val, matchedKey, ok := lookupArgValue(args, paramName)
		if !ok {
			return "", nil, fmt.Errorf("missing required path parameter %q for tool path %s", paramName, rawPath)
		}
		segs[i] = url.PathEscape(fmt.Sprint(val))
		delete(remaining, matchedKey)
	}

	resolved := prefix + strings.Join(segs, "/") + rawQuery
	return resolved, remaining, nil
}

func pushMeshRealtimeBestEffort(ctx context.Context, pfc *pfclient.Client, req pfclient.RealtimePushRequest) {
	if pfc == nil {
		return
	}
	rCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = pfc.RealtimePush(rCtx, req)
}

func executeDownstreamToolHTTP(
	ctx context.Context,
	pfc *pfclient.Client,
	tool MeshTool,
	args map[string]any,
	rawUserToken string,
	nextHop int,
	traceID string,
) (any, error) {
	method := strings.ToUpper(strings.TrimSpace(tool.Method))
	if method == "" {
		method = http.MethodPost
	}

	targetPath, queryArgs, subErr := substituteToolPathParams(tool.Path, args)
	if subErr != nil {
		return nil, subErr
	}

	var reqBody any
	if method == http.MethodGet || method == http.MethodHead {
		if len(queryArgs) > 0 {
			q := url.Values{}
			for k, v := range queryArgs {
				if v != nil {
					q.Set(k, fmt.Sprintf("%v", v))
				}
			}
			if enc := q.Encode(); enc != "" {
				if strings.Contains(targetPath, "?") {
					targetPath += "&" + enc
				} else {
					targetPath += "?" + enc
				}
			}
		}
	} else {
		if args == nil {
			reqBody = map[string]any{}
		} else {
			reqBody = args
		}
	}

	// External HTTP/HTTPS custom tool: enforce SSRF guard via pfnet and NEVER forward internal service or OBO JWTs!
	if isExternalHTTPPath(targetPath) {
		if err := pfnet.ValidateExternalURL(targetPath); err != nil {
			return nil, err
		}
		var bodyReader io.Reader
		if reqBody != nil {
			b, mErr := json.Marshal(reqBody)
			if mErr != nil {
				return nil, mErr
			}
			bodyReader = bytes.NewReader(b)
		}
		req, rErr := http.NewRequestWithContext(ctx, method, targetPath, bodyReader)
		if rErr != nil {
			return nil, rErr
		}
		req.Header.Set("Accept", "application/json")
		if reqBody != nil {
			req.Header.Set("Content-Type", "application/json; charset=utf-8")
		}
		extClient := pfnet.NewSafeExternalClient(12 * time.Second)
		resp, dErr := extClient.Do(req)
		if dErr != nil {
			return nil, dErr
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, &pfclient.APIError{
				StatusCode: resp.StatusCode,
				RawBody:    strings.TrimSpace(string(raw)),
			}
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			return map[string]any{"ok": true}, nil
		}
		var out any
		if jErr := json.Unmarshal(raw, &out); jErr != nil {
			return map[string]any{"raw": string(raw)}, nil
		}
		return out, nil
	}

	callCtx := ctx
	if rawUserToken != "" {
		callCtx = pfclient.WithUserToken(callCtx, rawUserToken)
	}
	if nextHop > 0 {
		callCtx = pfclient.WithMeshHop(callCtx, nextHop)
	}
	if traceID != "" {
		callCtx = pfclient.WithMeshTrace(callCtx, traceID)
	}

	var out any
	if err := pfc.DoJSON(callCtx, method, targetPath, reqBody, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]any{"ok": true}
	}
	return out, nil
}

// executeMeshTask runs the full Agent Mesh pipeline with all 4 Guardrail Layers.
func executeMeshTask(ctx context.Context, db *gorm.DB, pfc *pfclient.Client, in ExecuteTaskInput) (*ExecuteTaskOutput, error) {
	runID := newRunID()
	traceID := newTraceID(in.TraceID)
	entryAgentID := strings.TrimSpace(in.AgentID)
	if entryAgentID == "" {
		entryAgentID = "supervisor"
	}
	taskText := strings.TrimSpace(in.Task)
	if taskText == "" && in.ExplicitTool != nil {
		argBytes, _ := json.Marshal(in.ExplicitTool.Arguments)
		taskText = fmt.Sprintf("tool:%s %s", in.ExplicitTool.Name, string(argBytes))
	}

	activeAgent, err := loadAgentByID(db, in.TenantID, entryAgentID)
	if err != nil {
		return &ExecuteTaskOutput{
			HTTPStatus: http.StatusNotFound,
			Status:     "failed",
			Error:      fmt.Sprintf("智能体 %q 不存在或已停用", entryAgentID),
		}, nil
	}

	effectiveMaxHops := activeAgent.MaxHops
	if effectiveMaxHops <= 0 {
		effectiveMaxHops = 5
	}
	if in.ReqMaxHops > 0 && in.ReqMaxHops < effectiveMaxHops {
		effectiveMaxHops = in.ReqMaxHops
	}

	effectiveMaxCredits := activeAgent.MaxCredits
	if effectiveMaxCredits <= 0 {
		effectiveMaxCredits = 500
	}
	if in.ReqMaxCredits > 0 && in.ReqMaxCredits < effectiveMaxCredits {
		effectiveMaxCredits = in.ReqMaxCredits
	}

	var steps []MeshStep
	addStep := func(stepType, actor, detail string, durMs, credits int64, status string) {
		steps = append(steps, MeshStep{
			StepType:   stepType,
			Actor:      actor,
			Detail:     detail,
			DurationMs: durMs,
			Credits:    credits,
			Status:     status,
			Timestamp:  time.Now().UTC().Format(time.RFC3339),
		})
	}

	run := &MeshRun{
		RunID:       runID,
		TenantID:    in.TenantID,
		UserID:      in.UserID,
		Actor:       in.Actor,
		AgentID:     activeAgent.ID,
		TaskInput:   taskText,
		Status:      "running",
		HopsUsed:    in.IncomingHop,
		MaxHops:     effectiveMaxHops,
		CreditsUsed: 0,
		MaxCredits:  effectiveMaxCredits,
		TraceID:     traceID,
	}

	// ── Layer 2 Check (Entry): Anti-Loop Hop & Cycle Detector ───────
	if in.IncomingHop >= effectiveMaxHops || chainContains(in.IncomingChain, activeAgent.ID) {
		reason := fmt.Sprintf("环路/跳数护栏熔断：当前跳数 %d (上限 %d)，调用链 [%s] -> %s",
			in.IncomingHop, effectiveMaxHops, strings.Join(in.IncomingChain, " -> "), activeAgent.ID)
		addStep("loop_guard", activeAgent.ID, reason, 0, 0, "halted_loop")
		run.Status = "halted_loop"
		run.Output = reason
		_ = persistRun(db, run, steps)
		return &ExecuteTaskOutput{
			HTTPStatus:      http.StatusTooManyRequests,
			RunID:           runID,
			AgentID:         activeAgent.ID,
			EntryAgentID:    entryAgentID,
			Status:          "halted_loop",
			Output:          reason,
			Error:           errLoopDetected.Error(),
			HopsUsed:        in.IncomingHop,
			MaxHops:         effectiveMaxHops,
			CreditsConsumed: 0,
			MaxCredits:      effectiveMaxCredits,
			TraceID:         traceID,
			Steps:           steps,
		}, nil
	}

	allTools, err := loadMergedTools(db, in.TenantID)
	if err != nil {
		return nil, err
	}
	allAgents, err := listAgentsForTenant(db, in.TenantID, true)
	if err != nil {
		return nil, err
	}

	hopsUsed := in.IncomingHop
	creditsUsed := int64(0)
	chain := append([]string{}, in.IncomingChain...)
	var delegatedTo string

	// ── Supervisor -> Specialist In-Mesh A2A Handoff ────────────────
	if activeAgent.ID == "supervisor" {
		startRoute := time.Now()
		specialist := selectSpecialistForTask(taskText, in.ExplicitTool, allAgents, allTools)
		if specialist != nil {
			// Budget check for Supervisor A2A orchestration step
			nextCredits, bErr := chargeStepBudget(ctx, pfc, in.TenantID, runID, activeAgent.ID, len(steps)+1, defaultStepCredits, creditsUsed, effectiveMaxCredits)
			if bErr != nil {
				reason := fmt.Sprintf("算力预算护栏熔断：总控路由步骤需要 %d 额度，超出单次预算上限 %d", creditsUsed+defaultStepCredits, effectiveMaxCredits)
				addStep("budget_guard", activeAgent.ID, reason, 0, 0, "halted_budget")
				run.Status = "halted_budget"
				run.Output = reason
				run.CreditsUsed = creditsUsed
				_ = persistRun(db, run, steps)
				return &ExecuteTaskOutput{
					HTTPStatus:      http.StatusPaymentRequired,
					RunID:           runID,
					AgentID:         activeAgent.ID,
					EntryAgentID:    entryAgentID,
					Status:          "halted_budget",
					Output:          reason,
					Error:           errBudgetExceeded.Error(),
					HopsUsed:        hopsUsed,
					MaxHops:         effectiveMaxHops,
					CreditsConsumed: creditsUsed,
					MaxCredits:      effectiveMaxCredits,
					TraceID:         traceID,
					Steps:           steps,
				}, nil
			}
			creditsUsed = nextCredits

			nextHop := hopsUsed + 1
			chain = append(chain, "supervisor")
			if nextHop >= effectiveMaxHops || chainContains(chain, specialist.ID) {
				reason := fmt.Sprintf("A2A 移交跳数/环路熔断：跳数 %d 达到上限 %d 或存在环路 (%s)", nextHop, effectiveMaxHops, specialist.ID)
				addStep("loop_guard", "supervisor", reason, time.Since(startRoute).Milliseconds(), 0, "halted_loop")
				run.Status = "halted_loop"
				run.HopsUsed = nextHop
				run.CreditsUsed = creditsUsed
				run.Output = reason
				_ = persistRun(db, run, steps)
				return &ExecuteTaskOutput{
					HTTPStatus:      http.StatusTooManyRequests,
					RunID:           runID,
					AgentID:         specialist.ID,
					EntryAgentID:    entryAgentID,
					DelegatedTo:     specialist.ID,
					Status:          "halted_loop",
					Output:          reason,
					Error:           errLoopDetected.Error(),
					HopsUsed:        nextHop,
					MaxHops:         effectiveMaxHops,
					CreditsConsumed: creditsUsed,
					MaxCredits:      effectiveMaxCredits,
					TraceID:         traceID,
					Steps:           steps,
				}, nil
			}

			hopsUsed = nextHop
			delegatedTo = specialist.ID
			activeAgent = specialist
			run.AgentID = activeAgent.ID
			run.HopsUsed = hopsUsed
			run.CreditsUsed = creditsUsed

			// Respect specialist's tighter credit bound if caller didn't override lower
			if activeAgent.MaxCredits > 0 && activeAgent.MaxCredits < effectiveMaxCredits {
				effectiveMaxCredits = activeAgent.MaxCredits
				run.MaxCredits = effectiveMaxCredits
			}

			addStep(
				"a2a_handoff",
				"supervisor",
				fmt.Sprintf("A2A 语义路由移交：supervisor -> %s（%s，hop=%d）", activeAgent.ID, activeAgent.Name, hopsUsed),
				time.Since(startRoute).Milliseconds(),
				defaultStepCredits,
				"delegated",
			)
		}
	}

	// ── Specialist / Direct Agent Tool Selection ────────────────────
	var chosenCall *ExplicitToolCall
	var planNote string
	if in.ExplicitTool != nil && strings.TrimSpace(in.ExplicitTool.Name) != "" {
		args := in.ExplicitTool.Arguments
		if args == nil {
			args = map[string]any{}
		}
		chosenCall = &ExplicitToolCall{
			Name:      strings.TrimSpace(in.ExplicitTool.Name),
			Arguments: args,
		}
		planNote = fmt.Sprintf("执行显式指定工具 %s", chosenCall.Name)
	} else {
		chosenCall, planNote = planToolFromTask(ctx, pfc, *activeAgent, taskText, allTools)
	}

	// If no tool needed (pure conversational task), still account 1 reasoning step against budget!
	if chosenCall == nil {
		nextCredits, bErr := chargeStepBudget(ctx, pfc, in.TenantID, runID, activeAgent.ID, len(steps)+1, defaultStepCredits, creditsUsed, effectiveMaxCredits)
		if bErr != nil {
			reason := fmt.Sprintf("算力预算护栏熔断：智能体推理需要 %d 额度，超出上限 %d", creditsUsed+defaultStepCredits, effectiveMaxCredits)
			addStep("budget_guard", activeAgent.ID, reason, 0, 0, "halted_budget")
			run.Status = "halted_budget"
			run.Output = reason
			run.CreditsUsed = creditsUsed
			_ = persistRun(db, run, steps)
			return &ExecuteTaskOutput{
				HTTPStatus:      http.StatusPaymentRequired,
				RunID:           runID,
				AgentID:         activeAgent.ID,
				EntryAgentID:    entryAgentID,
				DelegatedTo:     delegatedTo,
				Status:          "halted_budget",
				Output:          reason,
				Error:           errBudgetExceeded.Error(),
				HopsUsed:        hopsUsed,
				MaxHops:         effectiveMaxHops,
				CreditsConsumed: creditsUsed,
				MaxCredits:      effectiveMaxCredits,
				TraceID:         traceID,
				Steps:           steps,
			}, nil
		}
		creditsUsed = nextCredits
		reply := fmt.Sprintf("[%s] 已完成分析：%s", activeAgent.Name, taskText)
		addStep("agent_reply", activeAgent.ID, planNote, 1, defaultStepCredits, "succeeded")
		run.Status = "succeeded"
		run.Output = reply
		run.HopsUsed = hopsUsed
		run.CreditsUsed = creditsUsed
		_ = persistRun(db, run, steps)
		return &ExecuteTaskOutput{
			HTTPStatus:      http.StatusOK,
			RunID:           runID,
			AgentID:         activeAgent.ID,
			EntryAgentID:    entryAgentID,
			DelegatedTo:     delegatedTo,
			Status:          "succeeded",
			Output:          reply,
			HopsUsed:        hopsUsed,
			MaxHops:         effectiveMaxHops,
			CreditsConsumed: creditsUsed,
			MaxCredits:      effectiveMaxCredits,
			TraceID:         traceID,
			Steps:           steps,
		}, nil
	}

	tool, found := findToolByName(allTools, chosenCall.Name)
	if !found {
		msg := fmt.Sprintf("未注册或已禁用的受控 MCP 工具：%s", chosenCall.Name)
		addStep("tool_lookup", activeAgent.ID, msg, 0, 0, "failed")
		run.Status = "failed"
		run.Output = msg
		_ = persistRun(db, run, steps)
		return &ExecuteTaskOutput{
			HTTPStatus:      http.StatusNotFound,
			RunID:           runID,
			AgentID:         activeAgent.ID,
			EntryAgentID:    entryAgentID,
			DelegatedTo:     delegatedTo,
			Status:          "failed",
			Output:          msg,
			Error:           errToolNotFound.Error(),
			HopsUsed:        hopsUsed,
			MaxHops:         effectiveMaxHops,
			CreditsConsumed: creditsUsed,
			MaxCredits:      effectiveMaxCredits,
			TraceID:         traceID,
			Steps:           steps,
		}, nil
	}

	// ── Layer 1 Check: Least-Privilege Scope Guard ──────────────────
	if !agentAllowsTool(activeAgent.AllowedScopes, tool.Scope) {
		denyMsg := fmt.Sprintf("最小权限护栏拦截：智能体 %s (允许 %s) 越权调用 %s (要求 %s)",
			activeAgent.ID, activeAgent.AllowedScopes, tool.Name, tool.Scope)
		addStep("scope_guard", activeAgent.ID, denyMsg, 0, 0, "denied")
		run.Status = "failed"
		run.Output = denyMsg
		run.HopsUsed = hopsUsed
		run.CreditsUsed = creditsUsed
		_ = persistRun(db, run, steps)

		if pfc != nil {
			_ = pfc.AuditRecord(ctx, pfclient.AuditEvent{
				TenantID: in.TenantID,
				Service:  "svc-mesh",
				Actor:    in.Actor,
				Action:   "mesh.scope.denied",
				Target:   activeAgent.ID + "->" + tool.Name,
				Detail:   denyMsg,
			})
		}

		return &ExecuteTaskOutput{
			HTTPStatus:      http.StatusForbidden,
			RunID:           runID,
			AgentID:         activeAgent.ID,
			EntryAgentID:    entryAgentID,
			DelegatedTo:     delegatedTo,
			ToolName:        tool.Name,
			Status:          "failed",
			Output:          denyMsg,
			Error:           errScopeDenied.Error(),
			HopsUsed:        hopsUsed,
			MaxHops:         effectiveMaxHops,
			CreditsConsumed: creditsUsed,
			MaxCredits:      effectiveMaxCredits,
			TraceID:         traceID,
			Steps:           steps,
		}, nil
	}
	addStep(
		"scope_check",
		activeAgent.ID,
		fmt.Sprintf("最小权限核验通过：%s 具备 %s 权限（OBO 租户 #%d 身份已绑定）", activeAgent.ID, emptyDash(tool.Scope), in.TenantID),
		0,
		0,
		"passed",
	)

	// ── Layer 3 Check: Credit Budget Hard Cap ───────────────────────
	nextCredits, bErr := chargeStepBudget(ctx, pfc, in.TenantID, runID, activeAgent.ID, len(steps)+1, defaultStepCredits, creditsUsed, effectiveMaxCredits)
	if bErr != nil {
		reason := fmt.Sprintf("算力预算护栏熔断：调用工具 %s 需要 %d 额度，当前累计 %d + %d 超出上限 %d",
			tool.Name, defaultStepCredits, creditsUsed, defaultStepCredits, effectiveMaxCredits)
		addStep("budget_guard", activeAgent.ID, reason, 0, 0, "halted_budget")
		run.Status = "halted_budget"
		run.Output = reason
		run.HopsUsed = hopsUsed
		run.CreditsUsed = creditsUsed
		_ = persistRun(db, run, steps)
		return &ExecuteTaskOutput{
			HTTPStatus:      http.StatusPaymentRequired,
			RunID:           runID,
			AgentID:         activeAgent.ID,
			EntryAgentID:    entryAgentID,
			DelegatedTo:     delegatedTo,
			ToolName:        tool.Name,
			Status:          "halted_budget",
			Output:          reason,
			Error:           errBudgetExceeded.Error(),
			HopsUsed:        hopsUsed,
			MaxHops:         effectiveMaxHops,
			CreditsConsumed: creditsUsed,
			MaxCredits:      effectiveMaxCredits,
			TraceID:         traceID,
			Steps:           steps,
		}, nil
	}
	creditsUsed = nextCredits
	run.CreditsUsed = creditsUsed

	// ── Layer 4 Check: Human-in-the-Loop (HITL) Approval Gate ───────
	if tool.ApprovalRequired {
		argBytes, _ := json.Marshal(chosenCall.Arguments)
		if len(argBytes) == 0 {
			argBytes = []byte("{}")
		}
		approval := MeshApproval{
			TenantID:        in.TenantID,
			RunID:           runID,
			AgentID:         activeAgent.ID,
			ToolName:        tool.Name,
			Method:          tool.Method,
			TargetPath:      tool.Path,
			ArgumentsJSON:   string(argBytes),
			RequestedBy:     in.Actor,
			RequesterUserID: in.UserID,
			RequesterRole:   in.RequesterRole,
			UserToken:       "",
			Status:          "pending",
			CreatedAt:       time.Now().UTC(),
		}
		if err := db.Create(&approval).Error; err != nil {
			return nil, err
		}

		pauseMsg := fmt.Sprintf("⏳ 高危工具 %s (%s %s) 已触发人工审批闸门并挂起（审批单 #%d），等待管理员确认后方可执行。",
			tool.Name, tool.Method, tool.Path, approval.ID)
		addStep("hitl_gate", activeAgent.ID, pauseMsg, 1, defaultStepCredits, "awaiting_approval")

		run.Status = "awaiting_approval"
		run.Output = pauseMsg
		run.HopsUsed = hopsUsed
		run.CreditsUsed = creditsUsed
		if err := persistRun(db, run, steps); err != nil {
			return nil, err
		}

		if pfc != nil {
			pushMeshRealtimeBestEffort(ctx, pfc, pfclient.RealtimePushRequest{
				TenantID: in.TenantID,
				Event:    "mesh.approval.requested",
				Data: map[string]any{
					"approvalId":  approval.ID,
					"runId":       runID,
					"agentId":     activeAgent.ID,
					"toolName":    tool.Name,
					"requestedBy": in.Actor,
					"arguments":   chosenCall.Arguments,
				},
			})
			_ = pfc.AuditRecord(ctx, pfclient.AuditEvent{
				TenantID: in.TenantID,
				Service:  "svc-mesh",
				Actor:    in.Actor,
				Action:   "mesh.approval.requested",
				Target:   fmt.Sprintf("approval:%d:%s", approval.ID, tool.Name),
				Detail:   string(argBytes),
			})
		}

		return &ExecuteTaskOutput{
			HTTPStatus:      http.StatusOK,
			RunID:           runID,
			AgentID:         activeAgent.ID,
			EntryAgentID:    entryAgentID,
			DelegatedTo:     delegatedTo,
			ToolName:        tool.Name,
			Status:          "awaiting_approval",
			Output:          pauseMsg,
			HopsUsed:        hopsUsed,
			MaxHops:         effectiveMaxHops,
			CreditsConsumed: creditsUsed,
			MaxCredits:      effectiveMaxCredits,
			ApprovalID:      approval.ID,
			TraceID:         traceID,
			Steps:           steps,
		}, nil
	}

	// ── Execute Governed Downstream Tool via pfclient + OBO JWT ─────
	callStart := time.Now()
	toolOut, callErr := executeDownstreamToolHTTP(ctx, pfc, tool, chosenCall.Arguments, in.RawUserToken, hopsUsed+1, traceID)
	durMs := time.Since(callStart).Milliseconds()

	if callErr != nil {
		failMsg := fmt.Sprintf("下游工具 %s (%s %s) 调用失败：%v", tool.Name, tool.Method, tool.Path, callErr)
		addStep("tool_call", activeAgent.ID, failMsg, durMs, defaultStepCredits, "failed")
		run.Status = "failed"
		run.Output = failMsg
		run.HopsUsed = hopsUsed
		run.CreditsUsed = creditsUsed
		_ = persistRun(db, run, steps)

		httpCode := http.StatusBadGateway
		var apiErr *pfclient.APIError
		if errors.As(callErr, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 600 {
			httpCode = apiErr.StatusCode
		}
		return &ExecuteTaskOutput{
			HTTPStatus:      httpCode,
			RunID:           runID,
			AgentID:         activeAgent.ID,
			EntryAgentID:    entryAgentID,
			DelegatedTo:     delegatedTo,
			ToolName:        tool.Name,
			Status:          "failed",
			Output:          failMsg,
			Error:           callErr.Error(),
			HopsUsed:        hopsUsed,
			MaxHops:         effectiveMaxHops,
			CreditsConsumed: creditsUsed,
			MaxCredits:      effectiveMaxCredits,
			TraceID:         traceID,
			Steps:           steps,
		}, nil
	}

	outBytes, _ := json.Marshal(toolOut)
	summary := fmt.Sprintf("[%s] 已通过受控工具 %s 完成执行：%s", activeAgent.Name, tool.Name, truncateStr(string(outBytes), 600))
	addStep(
		"tool_call",
		activeAgent.ID,
		fmt.Sprintf("%s -> %s %s 返回成功", planNote, tool.Method, tool.Path),
		durMs,
		defaultStepCredits,
		"succeeded",
	)

	run.Status = "succeeded"
	run.Output = summary
	run.HopsUsed = hopsUsed
	run.CreditsUsed = creditsUsed
	if err := persistRun(db, run, steps); err != nil {
		return nil, err
	}

	if pfc != nil {
		_ = pfc.AuditRecord(ctx, pfclient.AuditEvent{
			TenantID: in.TenantID,
			Service:  "svc-mesh",
			Actor:    in.Actor,
			Action:   "mesh.tool.executed",
			Target:   activeAgent.ID + "->" + tool.Name,
			Detail:   truncateStr(string(outBytes), 500),
		})
	}

	return &ExecuteTaskOutput{
		HTTPStatus:      http.StatusOK,
		RunID:           runID,
		AgentID:         activeAgent.ID,
		EntryAgentID:    entryAgentID,
		DelegatedTo:     delegatedTo,
		ToolName:        tool.Name,
		ToolResult:      toolOut,
		Status:          "succeeded",
		Output:          summary,
		HopsUsed:        hopsUsed,
		MaxHops:         effectiveMaxHops,
		CreditsConsumed: creditsUsed,
		MaxCredits:      effectiveMaxCredits,
		TraceID:         traceID,
		Steps:           steps,
	}, nil
}

// decideApproval processes an admin HITL approval or rejection and resumes/terminates the suspended run.
func decideApproval(
	ctx context.Context,
	db *gorm.DB,
	pfc *pfclient.Client,
	approvalID int64,
	approverClaims *pfauth.Claims,
	adminUsername string,
	liveApproverToken string,
	decision string,
	note string,
) (*MeshApproval, *MeshRun, error) {
	dec := strings.ToLower(strings.TrimSpace(decision))
	switch dec {
	case "approve", "approved":
		dec = "approve"
	case "reject", "rejected":
		dec = "reject"
	default:
		return nil, nil, errors.New("decision must be 'approve' or 'reject'")
	}

	var approval MeshApproval
	if err := db.First(&approval, "id = ?", approvalID).Error; err != nil {
		if pform.IsNotFound(err) {
			return nil, nil, errApprovalNotFound
		}
		return nil, nil, err
	}
	if !canOverrideTenant(approverClaims) && approval.TenantID != effectiveTenantID(approverClaims) {
		return nil, nil, errApprovalForbidden
	}
	if approval.Status != "pending" {
		return nil, nil, errApprovalProcessed
	}

	var run MeshRun
	hasRun := db.First(&run, "run_id = ?", approval.RunID).Error == nil
	if hasRun {
		run.Hydrate()
	}

	now := time.Now().UTC()
	cleanNote := strings.TrimSpace(note)

	if dec == "reject" {
		if cleanNote == "" {
			cleanNote = "管理员驳回高危工具调用"
		}
		resMap := map[string]any{"rejected": true, "note": cleanNote}
		resBytes, _ := json.Marshal(resMap)

		res := db.Model(&MeshApproval{}).
			Where("id = ? AND status = ?", approval.ID, "pending").
			Updates(map[string]any{
				"status":        "rejected",
				"decided_by":    adminUsername,
				"decision_note": cleanNote,
				"result_json":   string(resBytes),
				"decided_at":    &now,
			})
		if res.Error != nil {
			return nil, nil, res.Error
		}
		if res.RowsAffected == 0 {
			return nil, nil, errApprovalProcessed
		}
		approval.Status = "rejected"
		approval.DecidedBy = adminUsername
		approval.DecisionNote = cleanNote
		approval.ResultJSON = string(resBytes)
		approval.DecidedAt = &now
		approval.Hydrate()

		if hasRun {
			steps := append(run.Steps, MeshStep{
				StepType:  "hitl_rejected",
				Actor:     adminUsername,
				Detail:    fmt.Sprintf("❌ 管理员驳回审批单 #%d：%s", approval.ID, cleanNote),
				Status:    "rejected",
				Timestamp: now.Format(time.RFC3339),
			})
			run.Status = "failed"
			run.Output = fmt.Sprintf("❌ 高危操作 %s 已被管理员 (%s) 驳回：%s", approval.ToolName, adminUsername, cleanNote)
			_ = persistRun(db, &run, steps)
		}

		if pfc != nil {
			pushMeshRealtimeBestEffort(ctx, pfc, pfclient.RealtimePushRequest{
				TenantID: approval.TenantID,
				Event:    "mesh.approval.resolved",
				Data: map[string]any{
					"approvalId": approval.ID,
					"runId":      approval.RunID,
					"toolName":   approval.ToolName,
					"status":     "rejected",
					"decidedBy":  adminUsername,
					"note":       cleanNote,
				},
			})
			_ = pfc.AuditRecord(ctx, pfclient.AuditEvent{
				TenantID: approval.TenantID,
				Service:  "svc-mesh",
				Actor:    adminUsername,
				Action:   "mesh.approval.rejected",
				Target:   fmt.Sprintf("approval:%d:%s", approval.ID, approval.ToolName),
				Detail:   cleanNote,
			})
		}
		return &approval, &run, nil
	}

	// Atomically claim approval before executing downstream side effect so concurrent clicks cannot double-refund!
	claimRes := db.Model(&MeshApproval{}).
		Where("id = ? AND status = ?", approval.ID, "pending").
		Updates(map[string]any{
			"status":        "approved",
			"decided_by":    adminUsername,
			"decision_note": cleanNote,
			"decided_at":    &now,
		})
	if claimRes.Error != nil {
		return nil, nil, claimRes.Error
	}
	if claimRes.RowsAffected == 0 {
		return nil, nil, errApprovalProcessed
	}

	var args map[string]any
	if strings.TrimSpace(approval.ArgumentsJSON) != "" {
		_ = json.Unmarshal([]byte(approval.ArgumentsJSON), &args)
	}
	oboToken := strings.TrimSpace(liveApproverToken)

	toolSpec := MeshTool{
		Name:   approval.ToolName,
		Method: approval.Method,
		Path:   approval.TargetPath,
	}
	nextHop := 1
	traceID := ""
	if hasRun {
		nextHop = run.HopsUsed + 1
		traceID = run.TraceID
	}

	callStart := time.Now()
	downstreamOut, callErr := executeDownstreamToolHTTP(ctx, pfc, toolSpec, args, oboToken, nextHop, traceID)
	durMs := time.Since(callStart).Milliseconds()

	var resultJSON string
	if callErr != nil {
		b, _ := json.Marshal(map[string]any{"error": callErr.Error()})
		resultJSON = string(b)
	} else {
		b, _ := json.Marshal(downstreamOut)
		resultJSON = string(b)
	}

	_ = db.Model(&MeshApproval{}).Where("id = ?", approval.ID).Update("result_json", resultJSON).Error
	approval.Status = "approved"
	approval.DecidedBy = adminUsername
	approval.DecisionNote = cleanNote
	approval.ResultJSON = resultJSON
	approval.DecidedAt = &now
	approval.Hydrate()

	if hasRun {
		if callErr != nil {
			steps := append(run.Steps, MeshStep{
				StepType:   "hitl_approved",
				Actor:      adminUsername,
				Detail:     fmt.Sprintf("管理员批准执行 %s，但下游返回错误：%v", approval.ToolName, callErr),
				DurationMs: durMs,
				Status:     "failed",
				Timestamp:  time.Now().UTC().Format(time.RFC3339),
			})
			run.Status = "failed"
			run.Output = fmt.Sprintf("审批已通过，但下游 %s 调用失败：%v", approval.ToolName, callErr)
			_ = persistRun(db, &run, steps)
		} else {
			steps := append(run.Steps, MeshStep{
				StepType:   "hitl_approved",
				Actor:      adminUsername,
				Detail:     fmt.Sprintf("✅ 管理员 (%s) 批准放行，下游 %s (%s %s) 执行成功", adminUsername, approval.ToolName, approval.Method, approval.TargetPath),
				DurationMs: durMs,
				Status:     "succeeded",
				Timestamp:  time.Now().UTC().Format(time.RFC3339),
			})
			run.Status = "succeeded"
			run.Output = fmt.Sprintf("✅ 人工审批 #%d 通过并已完成 %s：%s", approval.ID, approval.ToolName, truncateStr(resultJSON, 600))
			_ = persistRun(db, &run, steps)
		}
	}

	if pfc != nil {
		pushMeshRealtimeBestEffort(ctx, pfc, pfclient.RealtimePushRequest{
			TenantID: approval.TenantID,
			Event:    "mesh.approval.resolved",
			Data: map[string]any{
				"approvalId": approval.ID,
				"runId":      approval.RunID,
				"toolName":   approval.ToolName,
				"status":     "approved",
				"runStatus":  run.Status,
				"decidedBy":  adminUsername,
				"result":     approval.Result,
			},
		})
		_ = pfc.AuditRecord(ctx, pfclient.AuditEvent{
			TenantID: approval.TenantID,
			Service:  "svc-mesh",
			Actor:    adminUsername,
			Action:   "mesh.approval.approved",
			Target:   fmt.Sprintf("approval:%d:%s", approval.ID, approval.ToolName),
			Detail:   truncateStr(resultJSON, 500),
		})
	}

	return &approval, &run, nil
}

func emptyDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func truncateStr(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
