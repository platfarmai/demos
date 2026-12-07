package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/platfarmai/sdk/go/pfnet"
)

type ProxyRequest struct {
	Method   string            `json:"method"`
	Path     string            `json:"path"`
	Query    map[string]string `json:"query,omitempty"`
	Headers  map[string]string `json:"headers,omitempty"`
	Body     any               `json:"body,omitempty"`
	AuthMode string            `json:"authMode,omitempty"` // query:access_token | bearer | bot | none
}

type ProxyResponse struct {
	Status       int               `json:"status"`
	Headers      map[string]string `json:"headers,omitempty"`
	Body         any               `json:"body"`
	Retried      bool              `json:"retried"`
	TokenVersion int64             `json:"tokenVersion"`
}

func (m *TokenManager) ExecuteProxy(ctx context.Context, app *ConnectorApp, in ProxyRequest) (*ProxyResponse, error) {
	if app == nil {
		return nil, errors.New("connector app not found")
	}
	app.Hydrate()
	if !app.Enabled {
		return nil, fmt.Errorf("connector app %q is disabled", app.AppKey)
	}

	method := strings.ToUpper(strings.TrimSpace(in.Method))
	if method == "" {
		method = http.MethodGet
	}
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return nil, fmt.Errorf("unsupported proxy method %q", method)
	}

	reqPath := strings.TrimSpace(in.Path)
	if reqPath == "" || !strings.HasPrefix(reqPath, "/") || strings.HasPrefix(reqPath, "//") {
		return nil, errors.New("proxy path must be a relative path starting with '/'")
	}
	if strings.Contains(reqPath, "://") {
		return nil, errors.New("proxy path must not contain URL scheme")
	}

	authMode := strings.ToLower(strings.TrimSpace(in.AuthMode))
	if authMode == "" {
		authMode = DefaultAuthModeForProvider(app.Provider)
	}
	switch authMode {
	case "query:access_token", "bearer", "bot", "none":
	default:
		return nil, fmt.Errorf("unsupported authMode %q", authMode)
	}

	var bodyBytes []byte
	if in.Body != nil {
		switch v := in.Body.(type) {
		case string:
			bodyBytes = []byte(v)
		case json.RawMessage:
			bodyBytes = v
		default:
			b, err := json.Marshal(v)
			if err != nil {
				return nil, fmt.Errorf("encode proxy body: %w", err)
			}
			bodyBytes = b
		}
	}

	baseURL := strings.TrimRight(strings.TrimSpace(app.APIBaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultAPIBaseURL(app.Provider)
	}

	// Built-in offline sandbox simulator when using default sandbox.local base URL.
	if app.Provider == ProviderSandbox && strings.EqualFold(baseURL, "http://sandbox.local") {
		var tokVer int64
		if authMode != "none" {
			tr, err := m.GetToken(ctx, app, false)
			if err != nil {
				return nil, err
			}
			tokVer = tr.Version
		}
		return &ProxyResponse{
			Status: http.StatusOK,
			Headers: map[string]string{
				"Content-Type": "application/json",
			},
			Body: map[string]any{
				"ok":       true,
				"sandbox":  true,
				"appKey":   app.AppKey,
				"method":   method,
				"path":     reqPath,
				"query":    in.Query,
				"received": decodeJSONOrString(bodyBytes),
			},
			Retried:      false,
			TokenVersion: tokVer,
		}, nil
	}

	if err := pfnet.ValidateExternalURL(baseURL); err != nil {
		return nil, fmt.Errorf("invalid connector apiBaseUrl: %w", err)
	}

	hc := m.httpClientFor(app.Provider)
	retried := false

	for attempt := 0; attempt < 2; attempt++ {
		var (
			tok    string
			tokVer int64
		)
		if authMode != "none" {
			tr, err := m.GetToken(ctx, app, attempt == 1)
			if err != nil {
				return nil, err
			}
			tok = tr.AccessToken
			tokVer = tr.Version
		}

		targetURL, err := buildUpstreamURL(baseURL, reqPath, in.Query, authMode, tok)
		if err != nil {
			return nil, err
		}

		var bodyReader io.Reader
		if len(bodyBytes) > 0 {
			bodyReader = bytes.NewReader(bodyBytes)
		}
		httpReq, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
		if err != nil {
			return nil, err
		}
		if len(bodyBytes) > 0 {
			httpReq.Header.Set("Content-Type", "application/json; charset=utf-8")
		}
		for k, v := range in.Headers {
			hk := http.CanonicalHeaderKey(strings.TrimSpace(k))
			if hk == "" || hk == "Host" || hk == "Content-Length" || hk == "Connection" {
				continue
			}
			httpReq.Header.Set(hk, v)
		}
		switch authMode {
		case "bearer":
			httpReq.Header.Set("Authorization", "Bearer "+tok)
		case "bot":
			httpReq.Header.Set("Authorization", "Bot "+tok)
		}

		resp, err := hc.Do(httpReq)
		if err != nil {
			return nil, fmt.Errorf("upstream proxy request failed: %w", err)
		}
		rawResp, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read upstream response: %w", readErr)
		}

		if attempt == 0 && authMode != "none" && isTokenExpiredResponse(app.Provider, resp.StatusCode, rawResp) {
			retried = true
			continue
		}

		respHeaders := make(map[string]string)
		for _, k := range []string{"Content-Type", "X-Request-Id", "X-Tt-Logid"} {
			if v := resp.Header.Get(k); v != "" {
				respHeaders[k] = v
			}
		}

		return &ProxyResponse{
			Status:       resp.StatusCode,
			Headers:      respHeaders,
			Body:         decodeJSONOrString(rawResp),
			Retried:      retried,
			TokenVersion: tokVer,
		}, nil
	}

	return nil, errors.New("upstream proxy failed after token refresh retry")
}

func buildUpstreamURL(baseURL, reqPath string, query map[string]string, authMode, tok string) (string, error) {
	u, err := url.Parse(baseURL + reqPath)
	if err != nil {
		return "", fmt.Errorf("invalid upstream URL: %w", err)
	}
	q := u.Query()
	for k, v := range query {
		if strings.TrimSpace(k) != "" {
			q.Set(k, v)
		}
	}
	if authMode == "query:access_token" && tok != "" {
		q.Set("access_token", tok)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// isTokenExpiredResponse detects expired/invalid access tokens across HTTP 401,
// WeChat/WeCom errcodes (40001, 42001, 40014), and Feishu codes (99991663, 99991661).
func isTokenExpiredResponse(provider string, statusCode int, body []byte) bool {
	if statusCode == http.StatusUnauthorized {
		return true
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var probe struct {
		ErrCode int `json:"errcode"`
		Code    int `json:"code"`
	}
	if err := json.Unmarshal(trimmed, &probe); err != nil {
		return false
	}
	switch probe.ErrCode {
	case 40001, 42001, 40014:
		return true
	}
	switch probe.Code {
	case 99991663, 99991661:
		return true
	}
	_ = provider
	return false
}

func decodeJSONOrString(raw []byte) any {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(trimmed, &v); err == nil {
		return v
	}
	return string(raw)
}
