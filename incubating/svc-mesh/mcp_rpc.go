package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfclient"
	"gorm.io/gorm"
)

// MCP JSON-RPC 2.0 Streamable HTTP types (POST /api/mesh/mcp)

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string        `json:"jsonrpc"`
	ID      any           `json:"id"`
	Result  any           `json:"result,omitempty"`
	Error   *jsonRPCError `json:"error,omitempty"`
}

func writeRPCResult(c *gin.Context, id any, result any) {
	c.JSON(http.StatusOK, jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

func writeRPCError(c *gin.Context, httpStatus int, id any, code int, msg string, data any) {
	c.JSON(httpStatus, jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &jsonRPCError{
			Code:    code,
			Message: msg,
			Data:    data,
		},
	})
}

func handleMCPRPC(c *gin.Context, db *gorm.DB, pfc *pfclient.Client, claims *pfauth.Claims) {
	var req jsonRPCRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeRPCError(c, http.StatusBadRequest, nil, -32700, "Parse error: invalid JSON-RPC payload", nil)
		return
	}

	tenantID := resolveTenantID(c, claims, 0)
	method := strings.TrimSpace(req.Method)

	switch method {
	case "initialize":
		var initParams struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params, &initParams)
		}
		protoVer := "2024-11-05"
		if initParams.ProtocolVersion == "2025-03-26" {
			protoVer = "2025-03-26"
		}
		writeRPCResult(c, req.ID, map[string]any{
			"protocolVersion": protoVer,
			"capabilities": map[string]any{
				"tools": map[string]any{
					"listChanged": true,
				},
			},
			"serverInfo": map[string]any{
				"name":    "platfarm-svc-mesh",
				"version": "0.1.0",
			},
		})

	case "notifications/initialized", "notifications/cancelled":
		writeRPCResult(c, req.ID, map[string]any{"ok": true})

	case "ping":
		writeRPCResult(c, req.ID, map[string]any{})

	case "tools/list":
		tools, err := loadMergedTools(db, tenantID)
		if err != nil {
			writeRPCError(c, http.StatusOK, req.ID, -32603, err.Error(), nil)
			return
		}
		filterAgentID := strings.TrimSpace(c.GetHeader(HeaderMeshAgent))
		var filterAgent *MeshAgent
		if filterAgentID != "" {
			filterAgent, _ = loadAgentByID(db, tenantID, filterAgentID)
		}

		mcpTools := make([]map[string]any, 0, len(tools))
		for _, t := range tools {
			if filterAgent != nil && !agentAllowsTool(filterAgent.AllowedScopes, t.Scope) {
				continue
			}
			desc := t.Description
			if t.ApprovalRequired && !strings.Contains(desc, "审批") {
				desc += "（高危操作：强制触发人工审批）"
			}
			mcpTools = append(mcpTools, map[string]any{
				"name":        t.Name,
				"description": desc,
				"inputSchema": t.InputSchema,
				"annotations": map[string]any{
					"service":          t.Service,
					"scope":            t.Scope,
					"source":           t.Source,
					"approvalRequired": t.ApprovalRequired,
					"destructiveHint":  t.ApprovalRequired,
				},
			})
		}
		writeRPCResult(c, req.ID, map[string]any{
			"tools": mcpTools,
		})

	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
			AgentID   string         `json:"agentId"`
		}
		if len(req.Params) > 0 {
			if err := json.Unmarshal(req.Params, &p); err != nil {
				writeRPCError(c, http.StatusOK, req.ID, -32602, "Invalid params for tools/call", nil)
				return
			}
		}
		if strings.TrimSpace(p.Name) == "" {
			writeRPCError(c, http.StatusOK, req.ID, -32602, "tools/call requires params.name", nil)
			return
		}
		agentID := strings.TrimSpace(p.AgentID)
		if agentID == "" {
			agentID = strings.TrimSpace(c.GetHeader(HeaderMeshAgent))
		}
		if agentID == "" {
			agentID = "supervisor"
		}

		out, err := executeMeshTask(requestContextWithTrace(c), db, pfc, ExecuteTaskInput{
			TenantID:      tenantID,
			UserID:        claims.UserId,
			RequesterRole: claims.Role,
			Actor:         actorLabel(claims),
			RawUserToken:  extractRawUserToken(c, claims),
			AgentID:       agentID,
			Task:          "mcp:" + p.Name,
			ExplicitTool:  &ExplicitToolCall{Name: p.Name, Arguments: p.Arguments},
			IncomingHop:   parseMeshHop(c.GetHeader(pfclient.HeaderMeshHop)),
			IncomingChain: parseMeshChain(c.GetHeader(HeaderMeshChain)),
			TraceID:       c.GetHeader(pfclient.HeaderMeshTrace),
		})
		if err != nil {
			writeRPCError(c, http.StatusOK, req.ID, -32603, err.Error(), nil)
			return
		}

		if out.Status == "awaiting_approval" {
			text := fmt.Sprintf("⏳ High-risk tool suspended awaiting human approval #%d", out.ApprovalID)
			writeRPCResult(c, req.ID, map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": text},
				},
				"isError":    false,
				"approvalId": out.ApprovalID,
				"runId":      out.RunID,
				"status":     "awaiting_approval",
				"_meta": map[string]any{
					"approvalId": out.ApprovalID,
					"runId":      out.RunID,
					"toolName":   p.Name,
					"status":     "awaiting_approval",
				},
			})
			return
		}

		if out.Status != "succeeded" {
			writeRPCResult(c, req.ID, map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": out.Output},
				},
				"isError": true,
				"runId":   out.RunID,
				"status":  out.Status,
			})
			return
		}

		rawJSON, _ := json.Marshal(out.ToolResult)
		writeRPCResult(c, req.ID, map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": string(rawJSON)},
			},
			"structuredContent": out.ToolResult,
			"isError":           false,
			"runId":             out.RunID,
			"status":            "succeeded",
		})

	default:
		writeRPCError(c, http.StatusOK, req.ID, -32601, fmt.Sprintf("Method not found: %s", method), nil)
	}
}
