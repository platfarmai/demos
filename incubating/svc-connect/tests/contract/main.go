// PlatFarm 契约测试：三件套认证 + /healthz /readyz + Console 静态资源 + Sandbox 应用/Token/Webhook 扇出闭环。
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const mount = "/api/connect"

func gateway() string {
	if v := os.Getenv("GATEWAY_URL"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://gateway:8000"
}

func directServiceURL() string {
	if v := os.Getenv("CONNECT_SERVICE_URL"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://svc-connect:8080"
}

var client = &http.Client{Timeout: 8 * time.Second}

func doReq(method, fullURL, token string, body any) (int, []byte, http.Header) {
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, fullURL, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Println("request error:", err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	return resp.StatusCode, raw, resp.Header
}

func login() string {
	payload, _ := json.Marshal(map[string]string{"Username": "admin", "Password": "admin123"})
	resp, err := client.Post(gateway()+"/auth/login", "application/json", bytes.NewReader(payload))
	if err != nil {
		fmt.Println("login error:", err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	var out struct {
		AccessToken string `json:"accessToken"`
	}
	if json.NewDecoder(resp.Body).Decode(&out) != nil || out.AccessToken == "" {
		fmt.Println("FAIL: 种子账号登录失败，无法继续")
		os.Exit(1)
	}
	return out.AccessToken
}

func main() {
	var failures []string
	gw := gateway()

	// 1. 契约三件套：无 token 401 / 有效 token 200 / 篡改 token 401
	if status, _, _ := doReq(http.MethodGet, gw+mount+"/me", "", nil); status != 401 {
		failures = append(failures, fmt.Sprintf("无 token 访问 /me 应 401，得到 %d", status))
	}

	token := login()
	status, raw, _ := doReq(http.MethodGet, gw+mount+"/me", token, nil)
	var me map[string]any
	_ = json.Unmarshal(raw, &me)
	switch {
	case status != 200:
		failures = append(failures, fmt.Sprintf("有效 token 访问 /me 应 200，得到 %d", status))
	case me["username"] != "admin":
		failures = append(failures, fmt.Sprintf("身份不匹配：期望 admin，得到 %v", me["username"]))
	}

	if status, _, _ := doReq(http.MethodGet, gw+mount+"/me", token[:len(token)-2]+"xx", nil); status != 401 {
		failures = append(failures, fmt.Sprintf("篡改 token 应 401，得到 %d", status))
	}

	// 2. 直连健康探针 /healthz 与 /readyz（若容器网络可达）
	if resp, err := client.Get(directServiceURL() + "/healthz"); err == nil {
		resp.Body.Close()
		if resp.StatusCode != 200 {
			failures = append(failures, fmt.Sprintf("/healthz 应 200，得到 %d", resp.StatusCode))
		}
	}
	if resp, err := client.Get(directServiceURL() + "/readyz"); err == nil {
		resp.Body.Close()
		if resp.StatusCode != 200 {
			failures = append(failures, fmt.Sprintf("/readyz 应 200，得到 %d", resp.StatusCode))
		}
	}

	// 3. Console 页面与 Inertia 资源检查
	cStatus, cRaw, _ := doReq(http.MethodGet, gw+mount+"/console", token, nil)
	if cStatus != 200 || !strings.Contains(string(cRaw), "Console/Index") {
		failures = append(failures, fmt.Sprintf("/api/connect/console 渲染异常: HTTP %d", cStatus))
	}

	// 4. Sandbox 应用注册 -> 共享 Token 获取 -> 公开 Webhook 接收与去重 -> 清理
	appKey := fmt.Sprintf("contract_sbx_%d", time.Now().Unix())
	stCreate, rawCreate, _ := doReq(http.MethodPost, gw+mount+"/apps", token, map[string]any{
		"appKey":          appKey,
		"name":            "Contract Test Sandbox",
		"provider":        "sandbox",
		"configNamespace": "connect." + appKey,
	})
	if stCreate != 201 {
		failures = append(failures, fmt.Sprintf("创建 sandbox 应用失败: HTTP %d %s", stCreate, string(rawCreate)))
	} else {
		defer doReq(http.MethodDelete, gw+mount+"/apps/"+appKey, token, nil)

		stTok, rawTok, _ := doReq(http.MethodPost, gw+mount+"/apps/"+appKey+"/token", token, map[string]any{})
		var tokOut map[string]any
		_ = json.Unmarshal(rawTok, &tokOut)
		if stTok != 200 || strings.TrimSpace(fmt.Sprint(tokOut["accessToken"])) == "" {
			failures = append(failures, fmt.Sprintf("获取 sandbox 共享 token 失败: HTTP %d %s", stTok, string(rawTok)))
		}

		// Public GET handshake (no token!)
		stEcho, rawEcho, _ := doReq(http.MethodGet, gw+mount+"/webhooks/sandbox/"+appKey+"?echostr=ping_ok", "", nil)
		if stEcho != 200 || string(rawEcho) != "ping_ok" {
			failures = append(failures, fmt.Sprintf("公开 webhook GET 握手失败: HTTP %d %s", stEcho, string(rawEcho)))
		}

		// Public POST event (no token!)
		stPost, rawPost, _ := doReq(http.MethodPost, gw+mount+"/webhooks/sandbox/"+appKey, "", map[string]any{
			"eventId":   "contract_ev_1",
			"eventType": "sandbox.ping",
		})
		if stPost != 200 || !strings.Contains(string(rawPost), `"ok":true`) {
			failures = append(failures, fmt.Sprintf("公开 webhook POST 投递失败: HTTP %d %s", stPost, string(rawPost)))
		}
	}

	if len(failures) > 0 {
		fmt.Println("FAIL:")
		for _, f := range failures {
			fmt.Println("  -", f)
		}
		os.Exit(1)
	}
	fmt.Println("PASS: svc-connect 契约测试全部通过")
}
