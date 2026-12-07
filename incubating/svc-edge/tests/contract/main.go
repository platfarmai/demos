// PlatFarm 契约测试：
//   1. 无 token 访问 /api/edge/me -> 401
//   2. 有效 token 访问 /api/edge/me -> 200 且身份正确
//   3. 篡改 token 访问 /api/edge/me -> 401
//   4. 非法边缘准入 token 访问 /api/edge/public/tunnel -> 401
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"
)

const (
	meTarget     = "/api/edge/me"
	tunnelTarget = "/api/edge/public/tunnel"
)

func gateway() string {
	if v := os.Getenv("GATEWAY_URL"); v != "" {
		return v
	}
	return "http://gateway:8000"
}

var client = &http.Client{Timeout: 5 * time.Second}

func request(path, token string) (int, map[string]any) {
	req, _ := http.NewRequest(http.MethodGet, gateway()+path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Println("request error:", err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	var body map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return resp.StatusCode, body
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

	if status, _ := request(meTarget, ""); status != http.StatusUnauthorized {
		failures = append(failures, fmt.Sprintf("无 token 应 401，得到 %d", status))
	}

	token := login()
	status, body := request(meTarget, token)
	switch {
	case status != http.StatusOK:
		failures = append(failures, fmt.Sprintf("有效 token 应 200，得到 %d", status))
	case body["username"] != "admin":
		failures = append(failures, fmt.Sprintf("身份不匹配：期望 admin，得到 %v", body["username"]))
	}

	if status, _ := request(meTarget, token[:len(token)-2]+"xx"); status != http.StatusUnauthorized {
		failures = append(failures, fmt.Sprintf("篡改 token 应 401，得到 %d", status))
	}

	if status, _ := request(tunnelTarget, "pf_edge_invalid_token_probe"); status != http.StatusUnauthorized {
		failures = append(failures, fmt.Sprintf("非法边缘 token 应 401，得到 %d", status))
	}

	if len(failures) > 0 {
		fmt.Println("FAIL:")
		for _, f := range failures {
			fmt.Println("  -", f)
		}
		os.Exit(1)
	}
	fmt.Println("PASS: svc-edge 契约测试全部通过")
}
