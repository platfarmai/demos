// PlatFarm contract test for svc-relay:
// 1. /healthz & /readyz
// 2. Auth trio on /api/relay/me (no token 401 / valid token 200 / tampered token 401)
// 3. End-to-end sandbox channel + inbound ingest + outbound send + cleanup
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"
)

const meTarget = "/api/relay/me"

func gateway() string {
	if v := os.Getenv("GATEWAY_URL"); v != "" {
		return v
	}
	return "http://gateway:8000"
}

func serviceURL() string {
	if v := os.Getenv("SERVICE_URL"); v != "" {
		return v
	}
	return "http://svc-relay:8080"
}

var client = &http.Client{Timeout: 8 * time.Second}

func doJSON(base, method, path, token string, payload any) (int, map[string]any) {
	var body *bytes.Reader
	if payload != nil {
		b, _ := json.Marshal(payload)
		body = bytes.NewReader(b)
	} else {
		body = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, base+path, body)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("request error (%s %s%s): %v\n", method, base, path, err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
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
		fmt.Println("FAIL: seed admin login failed")
		os.Exit(1)
	}
	return out.AccessToken
}

func main() {
	var failures []string

	// 1. Direct health & readiness probes (best-effort if SERVICE_URL reachable)
	for _, probe := range []string{"/healthz", "/readyz"} {
		resp, err := client.Get(serviceURL() + probe)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				failures = append(failures, fmt.Sprintf("%s returned %d", probe, resp.StatusCode))
			}
		}
	}

	// 2. Auth contract trio on /api/relay/me
	if st, _ := doJSON(gateway(), http.MethodGet, meTarget, "", nil); st != 401 {
		failures = append(failures, fmt.Sprintf("no token expected 401, got %d", st))
	}

	token := login()
	st, meBody := doJSON(gateway(), http.MethodGet, meTarget, token, nil)
	if st != 200 {
		failures = append(failures, fmt.Sprintf("valid token expected 200, got %d", st))
	} else if meBody["username"] != "admin" {
		failures = append(failures, fmt.Sprintf("username mismatch: got %v", meBody["username"]))
	}

	if st, _ := doJSON(gateway(), http.MethodGet, meTarget, token[:len(token)-2]+"xx", nil); st != 401 {
		failures = append(failures, fmt.Sprintf("tampered token expected 401, got %d", st))
	}

	// 3. Sandbox channel + inbound + send smoke flow
	chCode := fmt.Sprintf("contract_sb_%d", time.Now().UnixNano()%1000000)
	st, _ = doJSON(gateway(), http.MethodPost, "/api/relay/channels", token, map[string]any{
		"channelCode": chCode,
		"name":        "Contract Test Sandbox",
		"kind":        "sandbox",
	})
	if st != 201 {
		failures = append(failures, fmt.Sprintf("create sandbox channel expected 201, got %d", st))
	} else {
		defer doJSON(gateway(), http.MethodDelete, "/api/relay/channels/"+chCode, token, nil)

		st, inBody := doJSON(gateway(), http.MethodPost, "/api/relay/channels/"+chCode+"/inbound", token, map[string]any{
			"externalPeerId": "contract_user_1",
			"peerName":       "Contract Visitor",
			"externalMsgId":  "ct_msg_" + chCode,
			"text":           "hello relay contract",
		})
		convNo, _ := inBody["convNo"].(string)
		if st != 200 || convNo == "" {
			failures = append(failures, fmt.Sprintf("sandbox inbound expected 200+convNo, got %d (%v)", st, inBody))
		} else {
			st, sendBody := doJSON(gateway(), http.MethodPost, "/api/relay/conversations/"+convNo+"/send", token, map[string]any{
				"msgType": "text",
				"text":    "reply from contract test",
			})
			if st != 200 || sendBody["ok"] != true {
				failures = append(failures, fmt.Sprintf("sandbox send expected 200+ok, got %d (%v)", st, sendBody))
			}
		}
	}

	if len(failures) > 0 {
		fmt.Println("FAIL:")
		for _, f := range failures {
			fmt.Println("  -", f)
		}
		os.Exit(1)
	}
	fmt.Println("PASS: svc-relay contract checks passed")
}
