package main

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
)

func setupTestRSA(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubPath := filepath.Join(t.TempDir(), "jwt.pub")
	if err := os.WriteFile(pubPath, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JWT_PUBLIC_KEY_FILE", pubPath)
	t.Setenv("PF_ACCEPT_SERVICE_TOKENS", "*")
	pfauth.Load()
	return priv
}

func mintAccessJWT(t *testing.T, priv *rsa.PrivateKey, userID int, username, role string, tenantID int) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"aud":       "platfarm",
		"tokenType": "access",
		"userId":    userID,
		"username":  username,
		"role":      role,
		"tenantId":  tenantID,
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

type storedMockFile struct {
	Meta pfclient.FileMeta
	Data []byte
}

type mockIOPlatform struct {
	mu             sync.Mutex
	nextFileID     int64
	files          map[int64]*storedMockFile
	realtimeEvents []pfclient.RealtimePushRequest
	auditEvents    []pfclient.AuditEvent
}

func (m *mockIOPlatform) seedFile(fileID int64, tenantID, ownerID int, filename, mime string, raw []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := append([]byte(nil), raw...)
	m.files[fileID] = &storedMockFile{
		Meta: pfclient.FileMeta{
			ID:         fileID,
			OwnerID:    ownerID,
			TenantID:   tenantID,
			Visibility: "private",
			Filename:   filename,
			Mime:       mime,
			Size:       int64(len(cp)),
			CreatedAt:  time.Now().UTC().Format(time.RFC3339),
		},
		Data: cp,
	}
	if fileID >= m.nextFileID {
		m.nextFileID = fileID + 1
	}
}

func (m *mockIOPlatform) readFileBytes(fileID int64) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sf, ok := m.files[fileID]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), sf.Data...), true
}

func newMockIOPlatformServer(t *testing.T) (*httptest.Server, *mockIOPlatform) {
	t.Helper()
	st := &mockIOPlatform{
		nextFileID: 200,
		files:      make(map[int64]*storedMockFile),
	}

	const issuedSvcToken = "mock-svc-io-service-token"
	var srvURL string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/auth/service-token":
			w.Header().Set("Content-Type", "application/json")
			var req struct {
				ClientID     string `json:"clientId"`
				ClientSecret string `json:"clientSecret"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.ClientID != "svc-io" || req.ClientSecret != "io-secret-xyz" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid client credentials"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accessToken": issuedSvcToken,
				"expiresIn":   3600,
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/file/upload-url":
			w.Header().Set("Content-Type", "application/json")
			if r.Header.Get("Authorization") != "Bearer "+issuedSvcToken {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "missing service token"})
				return
			}
			var in pfclient.FileUploadRequest
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}

			var tenantID, ownerID int
			if obo := strings.TrimSpace(r.Header.Get("X-PF-User-Token")); obo != "" {
				if uc, err := pfauth.Verify(obo); err == nil {
					tenantID = uc.TenantId
					ownerID = uc.UserId
				}
			}

			st.mu.Lock()
			fid := st.nextFileID
			st.nextFileID++
			st.files[fid] = &storedMockFile{
				Meta: pfclient.FileMeta{
					ID:         fid,
					OwnerID:    ownerID,
					TenantID:   tenantID,
					Visibility: in.Visibility,
					Filename:   in.Filename,
					Mime:       in.Mime,
					Size:       in.Size,
					CreatedAt:  time.Now().UTC().Format(time.RFC3339),
				},
			}
			st.mu.Unlock()

			_ = json.NewEncoder(w).Encode(pfclient.FileUploadTicket{
				FileID:    fid,
				UploadURL: fmt.Sprintf("%s/s3-presigned/%d", srvURL, fid),
				ExpiresIn: 900,
			})

		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/s3-presigned/"):
			idStr := strings.TrimPrefix(r.URL.Path, "/s3-presigned/")
			fid, err := strconv.ParseInt(idStr, 10, 64)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			st.mu.Lock()
			sf, ok := st.files[fid]
			if ok {
				sf.Data = raw
				sf.Meta.Size = int64(len(raw))
			}
			st.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/file/") && strings.HasSuffix(r.URL.Path, "/download-url"):
			w.Header().Set("Content-Type", "application/json")
			if r.Header.Get("Authorization") != "Bearer "+issuedSvcToken {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "missing service token"})
				return
			}
			trimmed := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/file/"), "/download-url")
			fid, err := strconv.ParseInt(trimmed, 10, 64)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			st.mu.Lock()
			sf, ok := st.files[fid]
			st.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "file not found"})
				return
			}
			_ = json.NewEncoder(w).Encode(pfclient.FileDownloadTicket{
				DownloadURL: fmt.Sprintf("%s/s3-presigned/%d", srvURL, fid),
				ExpiresIn:   900,
				File:        sf.Meta,
			})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/s3-presigned/"):
			idStr := strings.TrimPrefix(r.URL.Path, "/s3-presigned/")
			fid, err := strconv.ParseInt(idStr, 10, 64)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			st.mu.Lock()
			sf, ok := st.files[fid]
			var payload []byte
			var mime string
			if ok {
				payload = append([]byte(nil), sf.Data...)
				mime = sf.Meta.Mime
			}
			st.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if mime != "" {
				w.Header().Set("Content-Type", mime)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)

		case r.Method == http.MethodPost && r.URL.Path == "/api/realtime/publish":
			w.Header().Set("Content-Type", "application/json")
			var ev pfclient.RealtimePushRequest
			_ = json.NewDecoder(r.Body).Decode(&ev)
			st.mu.Lock()
			st.realtimeEvents = append(st.realtimeEvents, ev)
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})

		case r.Method == http.MethodPost && r.URL.Path == "/api/audit/events":
			w.Header().Set("Content-Type", "application/json")
			var ev pfclient.AuditEvent
			_ = json.NewDecoder(r.Body).Decode(&ev)
			st.mu.Lock()
			st.auditEvents = append(st.auditEvents, ev)
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})

		case r.Method == http.MethodGet && r.URL.Path == "/remote-public/report.csv":
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			_, _ = w.Write([]byte("name,email\nRemoteUser,remote@example.com\n"))

		default:
			http.NotFound(w, r)
		}
	}))
	srvURL = srv.URL
	return srv, st
}

func waitForTaskTerminal(t *testing.T, r *gin.Engine, jwtToken string, taskID int64) IOTask {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/io/tasks/%d", taskID), nil)
		req.Header.Set("Authorization", "Bearer "+jwtToken)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("poll task %d failed: HTTP %d %s", taskID, w.Code, w.Body.String())
		}
		var out struct {
			Task IOTask `json:"task"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		switch out.Task.Status {
		case "succeeded", "partial_failed", "failed", "canceled":
			return out.Task
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for task %d to finish", taskID)
	return IOTask{}
}

func TestAsyncImportExportMaskingAndZipPipeline(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupTestRSA(t)

	adminTenantAJWT := mintAccessJWT(t, priv, 1, "admin", "admin", 10)
	tenantBJWT := mintAccessJWT(t, priv, 202, "bob", "member", 20)

	mockSrv, mockState := newMockIOPlatformServer(t)
	defer mockSrv.Close()

	pfc := pfclient.New(pfclient.Config{
		GatewayURL:   mockSrv.URL,
		AuthURL:      mockSrv.URL,
		ClientID:     "svc-io",
		ClientSecret: "io-secret-xyz",
		HTTPClient:   mockSrv.Client(),
	})

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := initIODB(db); err != nil {
		t.Fatal(err)
	}

	worker := newWorker(db, pfc)
	worker.Start()
	defer worker.Stop()

	r := newRouter(db, pfc, worker)

	// ── (a) /api/io/me auth contract check ──────────────────────────────
	noTokW := httptest.NewRecorder()
	r.ServeHTTP(noTokW, httptest.NewRequest(http.MethodGet, "/api/io/me", nil))
	if noTokW.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", noTokW.Code)
	}

	meReq := httptest.NewRequest(http.MethodGet, "/api/io/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+adminTenantAJWT)
	meW := httptest.NewRecorder()
	r.ServeHTTP(meW, meReq)
	if meW.Code != http.StatusOK {
		t.Fatalf("expected 200 on /api/io/me, got %d %s", meW.Code, meW.Body.String())
	}
	var meBody map[string]any
	_ = json.Unmarshal(meW.Body.Bytes(), &meBody)
	if meBody["service"] != "svc-io" || meBody["username"] != "admin" {
		t.Fatalf("unexpected /api/io/me payload: %v", meBody)
	}

	tamperedReq := httptest.NewRequest(http.MethodGet, "/api/io/me", nil)
	tamperedReq.Header.Set("Authorization", "Bearer "+adminTenantAJWT[:len(adminTenantAJWT)-2]+"xx")
	tamperedW := httptest.NewRecorder()
	r.ServeHTTP(tamperedW, tamperedReq)
	if tamperedW.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on tampered token, got %d", tamperedW.Code)
	}

	// Verify blank .xlsx template download
	tplReq := httptest.NewRequest(http.MethodGet, "/api/io/profiles/contacts/template?format=xlsx", nil)
	tplReq.Header.Set("Authorization", "Bearer "+adminTenantAJWT)
	tplW := httptest.NewRecorder()
	r.ServeHTTP(tplW, tplReq)
	if tplW.Code != http.StatusOK {
		t.Fatalf("expected 200 on template download, got %d", tplW.Code)
	}
	tplGrid, err := DecodeXLSX(tplW.Body.Bytes())
	if err != nil || len(tplGrid) != 1 || len(tplGrid[0]) != 3 || tplGrid[0][0] != "姓名" {
		t.Fatalf("unexpected template xlsx grid: %v (err=%v)", tplGrid, err)
	}

	// ── (b) Native .xlsx Round-Trip & Async Import with Partial Validation Errors ──
	contactCols := []ColumnSpec{
		{Key: "name", Header: "姓名", Required: true, Type: "string"},
		{Key: "email", Header: "邮箱", Required: true, Type: "email"},
		{Key: "quota", Header: "初始额度", Required: false, Type: "int"},
	}
	sourceXLSX, err := EncodeXLSX("客户名录", contactCols, []map[string]any{
		{"name": "张三", "email": "zhangsan@example.com", "quota": 500},
		{"name": "李四", "email": "invalid-email-without-at", "quota": 200},
		{"name": "王五", "email": "wangwu@platfarm.ai", "quota": 1200},
	})
	if err != nil {
		t.Fatalf("EncodeXLSX failed: %v", err)
	}
	mockState.seedFile(101, 10, 1, "contacts_batch.xlsx", mimeForFormat("xlsx"), sourceXLSX)

	impPayload, _ := json.Marshal(map[string]any{
		"sourceFileId": 101,
		"profileCode":  "contacts",
	})
	impReq := httptest.NewRequest(http.MethodPost, "/api/io/imports", bytes.NewReader(impPayload))
	impReq.Header.Set("Content-Type", "application/json")
	impReq.Header.Set("Authorization", "Bearer "+adminTenantAJWT)
	impW := httptest.NewRecorder()
	r.ServeHTTP(impW, impReq)
	if impW.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted on POST /api/io/imports, got %d %s", impW.Code, impW.Body.String())
	}
	var impAccepted struct {
		TaskID int64 `json:"taskId"`
	}
	_ = json.Unmarshal(impW.Body.Bytes(), &impAccepted)

	impTask := waitForTaskTerminal(t, r, adminTenantAJWT, impAccepted.TaskID)
	if impTask.Status != "partial_failed" {
		t.Fatalf("expected partial_failed, got %s (lastError=%s)", impTask.Status, impTask.LastError)
	}
	if impTask.TotalRows != 3 || impTask.SuccessRows != 2 || impTask.FailedRows != 1 {
		t.Fatalf("unexpected row counts: total=%d success=%d failed=%d", impTask.TotalRows, impTask.SuccessRows, impTask.FailedRows)
	}
	if impTask.ErrorFileID <= 0 {
		t.Fatalf("expected errorFileId > 0 uploaded to svc-file, got %d", impTask.ErrorFileID)
	}

	// Verify downloading the error report CSV via presigned URL from svc-file
	errDlReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/io/tasks/%d/download?kind=error", impTask.ID), nil)
	errDlReq.Header.Set("Authorization", "Bearer "+adminTenantAJWT)
	errDlW := httptest.NewRecorder()
	r.ServeHTTP(errDlW, errDlReq)
	if errDlW.Code != http.StatusOK {
		t.Fatalf("expected 200 on error download endpoint, got %d %s", errDlW.Code, errDlW.Body.String())
	}
	var errDlTicket struct {
		FileID      int64  `json:"fileId"`
		DownloadURL string `json:"downloadUrl"`
	}
	_ = json.Unmarshal(errDlW.Body.Bytes(), &errDlTicket)
	if errDlTicket.FileID != impTask.ErrorFileID || !strings.Contains(errDlTicket.DownloadURL, "/s3-presigned/") {
		t.Fatalf("unexpected error download ticket: %+v", errDlTicket)
	}
	errCSVResp, err := mockSrv.Client().Get(errDlTicket.DownloadURL)
	if err != nil {
		t.Fatal(err)
	}
	errCSVBytes, _ := io.ReadAll(errCSVResp.Body)
	errCSVResp.Body.Close()
	if !bytes.HasPrefix(errCSVBytes, utf8BOM) {
		t.Fatalf("expected UTF-8 BOM on error report CSV")
	}
	errCSVText := string(errCSVBytes)
	if !strings.Contains(errCSVText, "invalid-email-without-at") || !strings.Contains(errCSVText, "邮箱格式无效") {
		t.Fatalf("expected invalid row & reason in error report CSV, got:\n%s", errCSVText)
	}

	// ── (c) Async .xlsx Export linked to svc-file + Cross-Tenant Isolation ──
	expPayload, _ := json.Marshal(map[string]any{
		"profileCode": "contacts",
		"format":      "xlsx",
		"filename":    "tenant_a_contacts.xlsx",
	})
	expReq := httptest.NewRequest(http.MethodPost, "/api/io/exports", bytes.NewReader(expPayload))
	expReq.Header.Set("Content-Type", "application/json")
	expReq.Header.Set("Authorization", "Bearer "+adminTenantAJWT)
	expW := httptest.NewRecorder()
	r.ServeHTTP(expW, expReq)
	if expW.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted on POST /api/io/exports, got %d %s", expW.Code, expW.Body.String())
	}
	var expAccepted struct {
		TaskID int64 `json:"taskId"`
	}
	_ = json.Unmarshal(expW.Body.Bytes(), &expAccepted)

	expTask := waitForTaskTerminal(t, r, adminTenantAJWT, expAccepted.TaskID)
	if expTask.Status != "succeeded" || expTask.ResultFileID <= 0 || expTask.SuccessRows != 2 {
		t.Fatalf("unexpected export task outcome: %+v", expTask)
	}

	exportedXLSXBytes, ok := mockState.readFileBytes(expTask.ResultFileID)
	if !ok {
		t.Fatalf("expected exported xlsx file %d stored in mock svc-file", expTask.ResultFileID)
	}
	decodedGrid, err := DecodeXLSX(exportedXLSXBytes)
	if err != nil {
		t.Fatalf("DecodeXLSX on exported file failed: %v", err)
	}
	if len(decodedGrid) != 3 {
		t.Fatalf("expected 1 header + 2 valid contact rows, got %d rows: %v", len(decodedGrid), decodedGrid)
	}
	if decodedGrid[0][0] != "姓名" || decodedGrid[0][1] != "邮箱" || decodedGrid[0][2] != "初始额度" {
		t.Fatalf("unexpected Chinese headers in exported xlsx: %v", decodedGrid[0])
	}
	if decodedGrid[1][0] != "张三" || decodedGrid[1][1] != "zhangsan@example.com" || decodedGrid[1][2] != "500" {
		t.Fatalf("unexpected row 1 in exported xlsx: %v", decodedGrid[1])
	}
	if decodedGrid[2][0] != "王五" || decodedGrid[2][1] != "wangwu@platfarm.ai" || decodedGrid[2][2] != "1200" {
		t.Fatalf("unexpected row 2 in exported xlsx: %v", decodedGrid[2])
	}

	// Verify Tenant B CANNOT view or download Tenant A's export task (404)
	crossViewReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/io/tasks/%d", expTask.ID), nil)
	crossViewReq.Header.Set("Authorization", "Bearer "+tenantBJWT)
	crossViewW := httptest.NewRecorder()
	r.ServeHTTP(crossViewW, crossViewReq)
	if crossViewW.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when Tenant B views Tenant A task, got %d %s", crossViewW.Code, crossViewW.Body.String())
	}

	crossDlReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/io/tasks/%d/download?kind=result", expTask.ID), nil)
	crossDlReq.Header.Set("Authorization", "Bearer "+tenantBJWT)
	crossDlW := httptest.NewRecorder()
	r.ServeHTTP(crossDlW, crossDlReq)
	if crossDlW.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when Tenant B downloads Tenant A task, got %d %s", crossDlW.Code, crossDlW.Body.String())
	}

	// Also verify Tenant B's GET /api/io/tasks list is empty
	listBReq := httptest.NewRequest(http.MethodGet, "/api/io/tasks", nil)
	listBReq.Header.Set("Authorization", "Bearer "+tenantBJWT)
	listBW := httptest.NewRecorder()
	r.ServeHTTP(listBW, listBReq)
	var listBBody struct {
		Tasks []IOTask `json:"tasks"`
	}
	_ = json.Unmarshal(listBW.Body.Bytes(), &listBBody)
	if len(listBBody.Tasks) != 0 {
		t.Fatalf("expected 0 tasks visible to Tenant B, got %d", len(listBBody.Tasks))
	}

	// ── (d) Column-Level Export Masking (email / phone / secret) + CSV Formula Guard ──
	profBody, _ := json.Marshal(map[string]any{
		"name": "脱敏外发客户模板",
		"columns": []ColumnSpec{
			{Key: "name", Header: "姓名", Required: true, Type: "string"},
			{Key: "email", Header: "邮箱", Required: true, Type: "email", Mask: "email"},
			{Key: "phone", Header: "手机", Required: false, Type: "string", Mask: "phone"},
			{Key: "apiKey", Header: "密钥", Required: false, Type: "string", Mask: "secret"},
			{Key: "note", Header: "备注", Required: false, Type: "string"},
		},
	})
	profReq := httptest.NewRequest(http.MethodPut, "/api/io/admin/profiles/vip_masked", bytes.NewReader(profBody))
	profReq.Header.Set("Content-Type", "application/json")
	profReq.Header.Set("Authorization", "Bearer "+adminTenantAJWT)
	profW := httptest.NewRecorder()
	r.ServeHTTP(profW, profReq)
	if profW.Code != http.StatusOK {
		t.Fatalf("expected 200 on PUT profile vip_masked, got %d %s", profW.Code, profW.Body.String())
	}

	maskExpBody, _ := json.Marshal(map[string]any{
		"profileCode": "vip_masked",
		"format":      "csv",
		"rows": []map[string]any{
			{
				"name":   "Alice",
				"email":  "alice@example.com",
				"phone":  "13812345678",
				"apiKey": "sk-12345678",
				"note":   "=CMD|'/C calc'!A0",
			},
		},
	})
	maskExpReq := httptest.NewRequest(http.MethodPost, "/api/io/exports", bytes.NewReader(maskExpBody))
	maskExpReq.Header.Set("Content-Type", "application/json")
	maskExpReq.Header.Set("Authorization", "Bearer "+adminTenantAJWT)
	maskExpW := httptest.NewRecorder()
	r.ServeHTTP(maskExpW, maskExpReq)
	if maskExpW.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on masked CSV export, got %d %s", maskExpW.Code, maskExpW.Body.String())
	}
	var maskAccepted struct {
		TaskID int64 `json:"taskId"`
	}
	_ = json.Unmarshal(maskExpW.Body.Bytes(), &maskAccepted)
	maskTask := waitForTaskTerminal(t, r, adminTenantAJWT, maskAccepted.TaskID)
	if maskTask.Status != "succeeded" || maskTask.ResultFileID <= 0 {
		t.Fatalf("expected masked CSV export succeeded, got %+v", maskTask)
	}
	maskedCSVBytes, _ := mockState.readFileBytes(maskTask.ResultFileID)
	maskedCSVStr := string(maskedCSVBytes)
	for _, want := range []string{"a***@example.com", "138****5678", "sk-****5678", "'=CMD|'/C calc'!A0"} {
		if !strings.Contains(maskedCSVStr, want) {
			t.Fatalf("expected masked/escaped token %q in exported CSV, got:\n%s", want, maskedCSVStr)
		}
	}

	// ── (e) Batch .zip Packaging (archive_zip) & SSRF-Safe Remote URL Fetch ──
	zipReqBody, _ := json.Marshal(map[string]any{
		"fileIds":     []int64{101, expTask.ResultFileID, maskTask.ResultFileID},
		"archiveName": "invoices-2026.zip",
	})
	zipReq := httptest.NewRequest(http.MethodPost, "/api/io/archives", bytes.NewReader(zipReqBody))
	zipReq.Header.Set("Content-Type", "application/json")
	zipReq.Header.Set("Authorization", "Bearer "+adminTenantAJWT)
	zipW := httptest.NewRecorder()
	r.ServeHTTP(zipW, zipReq)
	if zipW.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on POST /api/io/archives, got %d %s", zipW.Code, zipW.Body.String())
	}
	var zipAccepted struct {
		TaskID int64 `json:"taskId"`
	}
	_ = json.Unmarshal(zipW.Body.Bytes(), &zipAccepted)
	zipTask := waitForTaskTerminal(t, r, adminTenantAJWT, zipAccepted.TaskID)
	if zipTask.Status != "succeeded" || zipTask.ResultFileID <= 0 || zipTask.SuccessRows != 3 {
		t.Fatalf("unexpected archive_zip task result: %+v", zipTask)
	}
	zipBytes, ok := mockState.readFileBytes(zipTask.ResultFileID)
	if !ok {
		t.Fatalf("expected archive zip stored in svc-file")
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil || len(zr.File) != 3 {
		t.Fatalf("expected valid zip with 3 entries, got len=%d err=%v", len(zr.File), err)
	}

	// Verify SSRF guard blocks loopback URL by default
	ssrfBody, _ := json.Marshal(map[string]any{
		"sourceUrl": mockSrv.URL + "/remote-public/report.csv",
		"filename":  "should-block.csv",
	})
	ssrfReq := httptest.NewRequest(http.MethodPost, "/api/io/fetch-url", bytes.NewReader(ssrfBody))
	ssrfReq.Header.Set("Content-Type", "application/json")
	ssrfReq.Header.Set("Authorization", "Bearer "+adminTenantAJWT)
	ssrfW := httptest.NewRecorder()
	r.ServeHTTP(ssrfW, ssrfReq)
	if ssrfW.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 SSRF block for loopback URL when IO_ALLOW_PRIVATE_FETCH unset, got %d", ssrfW.Code)
	}

	// Enable IO_ALLOW_PRIVATE_FETCH=1 for local httptest transfer verification
	t.Setenv("IO_ALLOW_PRIVATE_FETCH", "1")
	fetchReq := httptest.NewRequest(http.MethodPost, "/api/io/fetch-url", bytes.NewReader(ssrfBody))
	fetchReq.Header.Set("Content-Type", "application/json")
	fetchReq.Header.Set("Authorization", "Bearer "+adminTenantAJWT)
	fetchW := httptest.NewRecorder()
	r.ServeHTTP(fetchW, fetchReq)
	if fetchW.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on POST /api/io/fetch-url with IO_ALLOW_PRIVATE_FETCH=1, got %d %s", fetchW.Code, fetchW.Body.String())
	}
	var fetchAccepted struct {
		TaskID int64 `json:"taskId"`
	}
	_ = json.Unmarshal(fetchW.Body.Bytes(), &fetchAccepted)
	fetchTask := waitForTaskTerminal(t, r, adminTenantAJWT, fetchAccepted.TaskID)
	if fetchTask.Status != "succeeded" || fetchTask.ResultFileID <= 0 {
		t.Fatalf("expected fetch_url task succeeded, got %+v", fetchTask)
	}
	fetchedBytes, _ := mockState.readFileBytes(fetchTask.ResultFileID)
	if !strings.Contains(string(fetchedBytes), "remote@example.com") {
		t.Fatalf("unexpected fetched content in svc-file: %s", string(fetchedBytes))
	}

	mockState.mu.Lock()
	rtCount := len(mockState.realtimeEvents)
	auditCount := len(mockState.auditEvents)
	mockState.mu.Unlock()
	if rtCount < 5 || auditCount < 5 {
		t.Fatalf("expected realtime (%d) and audit (%d) events recorded", rtCount, auditCount)
	}
}

func TestSharedStringsXLSXAndJSONLCodecs(t *testing.T) {
	// Synthesize an Excel-saved .xlsx with xl/sharedStrings.xml (t="s") and sparse column refs (A2 + C2, skipping empty B2)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	writeEntry := func(name, content string) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(content))
	}
	writeEntry("xl/sharedStrings.xml", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" count="4" uniqueCount="4">
  <si><t>订单号</t></si>
  <si><t>渠道</t></si>
  <si><t>金额(分)</t></si>
  <si><r><t>ORD-</t></r><r><t>9001</t></r></si>
</sst>`)
	writeEntry("xl/worksheets/sheet1.xml", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <sheetData>
    <row r="1">
      <c r="A1" t="s"><v>0</v></c>
      <c r="B1" t="s"><v>1</v></c>
      <c r="C1" t="s"><v>2</v></c>
    </row>
    <row r="2">
      <c r="A2" t="s"><v>3</v></c>
      <c r="C2" t="n"><v>4900</v></c>
    </row>
  </sheetData>
</worksheet>`)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	grid, err := DecodeXLSX(buf.Bytes())
	if err != nil {
		t.Fatalf("DecodeXLSX sharedStrings failed: %v", err)
	}
	cols := []ColumnSpec{
		{Key: "orderNo", Header: "订单号", Required: true, Type: "string"},
		{Key: "amountCents", Header: "金额(分)", Required: true, Type: "int"},
		{Key: "channel", Header: "渠道", Required: false, Type: "string"},
	}
	rows := MapSheetGrid(grid, cols)
	if len(rows) != 1 {
		t.Fatalf("expected 1 mapped row, got %d", len(rows))
	}
	clean, reason := ValidateAndCoerceRow(rows[0].Data, cols)
	if reason != "" {
		t.Fatalf("expected valid row, got reason: %s", reason)
	}
	if clean["orderNo"] != "ORD-9001" || clean["amountCents"] != int64(4900) {
		t.Fatalf("unexpected coerced row from sharedStrings xlsx: %+v", clean)
	}

	// JSONL encode + mask + decode round-trip
	jsonlBytes, err := EncodeJSONL(
		[]ColumnSpec{{Key: "email", Header: "邮箱", Type: "email", Mask: "email"}},
		[]map[string]any{{"email": "bob@platfarm.ai"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	parsedJSONL, err := DecodeJSONL(jsonlBytes, nil)
	if err != nil || len(parsedJSONL) != 1 || parsedJSONL[0].Data["email"] != "b***@platfarm.ai" {
		t.Fatalf("unexpected JSONL round-trip: %+v (err=%v)", parsedJSONL, err)
	}
}

func TestSSRFPathGuardZeroUserTokenAndTenantProfileIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupTestRSA(t)

	superAdminJWT := mintAccessJWT(t, priv, 1, "root", "admin", 0)
	tenant10AdminJWT := mintAccessJWT(t, priv, 10, "t10admin", "admin", 10)
	tenant20AdminJWT := mintAccessJWT(t, priv, 20, "t20admin", "admin", 20)

	mockSrv, _ := newMockIOPlatformServer(t)
	defer mockSrv.Close()

	pfc := pfclient.New(pfclient.Config{
		GatewayURL:   mockSrv.URL,
		AuthURL:      mockSrv.URL,
		ClientID:     "svc-io",
		ClientSecret: "io-secret-xyz",
		HTTPClient:   mockSrv.Client(),
	})

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := initIODB(db); err != nil {
		t.Fatal(err)
	}

	worker := newWorker(db, pfc)
	worker.Start()
	defer worker.Stop()

	r := newRouter(db, pfc, worker)

	// 1. External / internal-auth sourcePath & targetWebhook must be rejected (400/403)
	badPaths := []string{
		"https://evil.example.com/exfil",
		"http://svc-config:8080/api/config/secrets",
		"//evil.example.com/api/items",
		"/auth/internal/keys",
		"/api/../auth/keys",
	}
	for _, bad := range badPaths {
		expBody, _ := json.Marshal(map[string]any{
			"format":     "csv",
			"sourcePath": bad,
		})
		expReq := httptest.NewRequest(http.MethodPost, "/api/io/exports", bytes.NewReader(expBody))
		expReq.Header.Set("Content-Type", "application/json")
		expReq.Header.Set("Authorization", "Bearer "+tenant10AdminJWT)
		expW := httptest.NewRecorder()
		r.ServeHTTP(expW, expReq)
		if expW.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for bad sourcePath %q, got %d %s", bad, expW.Code, expW.Body.String())
		}

		impBody, _ := json.Marshal(map[string]any{
			"rows":          []map[string]any{{"name": "A"}},
			"targetWebhook": bad,
		})
		impReq := httptest.NewRequest(http.MethodPost, "/api/io/imports", bytes.NewReader(impBody))
		impReq.Header.Set("Content-Type", "application/json")
		impReq.Header.Set("Authorization", "Bearer "+tenant10AdminJWT)
		impW := httptest.NewRecorder()
		r.ServeHTTP(impW, impReq)
		if impW.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for bad targetWebhook %q, got %d %s", bad, impW.Code, impW.Body.String())
		}
	}

	// Cross-tenant query smuggling in sourcePath must be rejected with 403 for tenant admin
	smuggleBody, _ := json.Marshal(map[string]any{
		"format":     "csv",
		"sourcePath": "/api/catalog/skus?tenantId=20",
	})
	smuggleReq := httptest.NewRequest(http.MethodPost, "/api/io/exports", bytes.NewReader(smuggleBody))
	smuggleReq.Header.Set("Content-Type", "application/json")
	smuggleReq.Header.Set("Authorization", "Bearer "+tenant10AdminJWT)
	smuggleW := httptest.NewRecorder()
	r.ServeHTTP(smuggleW, smuggleReq)
	if smuggleW.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-tenant sourcePath query, got %d %s", smuggleW.Code, smuggleW.Body.String())
	}

	// 2. Verify io_tasks NEVER persists plaintext user_token in DB
	validExpBody, _ := json.Marshal(map[string]any{
		"format": "csv",
		"rows":   []map[string]any{{"name": "ZeroTokenUser"}},
	})
	validExpReq := httptest.NewRequest(http.MethodPost, "/api/io/exports", bytes.NewReader(validExpBody))
	validExpReq.Header.Set("Content-Type", "application/json")
	validExpReq.Header.Set("Authorization", "Bearer "+tenant10AdminJWT)
	validExpW := httptest.NewRecorder()
	r.ServeHTTP(validExpW, validExpReq)
	if validExpW.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on inline export, got %d %s", validExpW.Code, validExpW.Body.String())
	}
	var accepted struct {
		TaskID int64 `json:"taskId"`
	}
	_ = json.Unmarshal(validExpW.Body.Bytes(), &accepted)
	_ = waitForTaskTerminal(t, r, tenant10AdminJWT, accepted.TaskID)

	var persistedToken string
	if err := db.Model(&IOTask{}).Where("id = ?", accepted.TaskID).Pluck("user_token", &persistedToken).Error; err != nil {
		t.Fatal(err)
	}
	if persistedToken != "" {
		t.Fatalf("expected empty user_token in io_tasks DB row, got %q", persistedToken)
	}

	// 3. Superadmin creates global profile (tenant_id=0); Tenant 10 admin cannot overwrite or delete it (403)
	globalProfBody, _ := json.Marshal(map[string]any{
		"tenantId": 0,
		"name":     "全局 ERP 导入模板",
		"columns":  []ColumnSpec{{Key: "sku", Header: "SKU", Required: true, Type: "string"}},
	})
	globalPutReq := httptest.NewRequest(http.MethodPut, "/api/io/admin/profiles/global_erp", bytes.NewReader(globalProfBody))
	globalPutReq.Header.Set("Content-Type", "application/json")
	globalPutReq.Header.Set("Authorization", "Bearer "+superAdminJWT)
	globalPutW := httptest.NewRecorder()
	r.ServeHTTP(globalPutW, globalPutReq)
	if globalPutW.Code != http.StatusOK {
		t.Fatalf("expected 200 on superadmin global profile upsert, got %d %s", globalPutW.Code, globalPutW.Body.String())
	}

	// Tenant 10 admin attempts to mutate tenantId=0 or tenantId=20 -> 403
	for _, forbiddenTid := range []int{0, 20} {
		hijackBody, _ := json.Marshal(map[string]any{
			"tenantId": forbiddenTid,
			"name":     "篡改模板",
			"columns":  []ColumnSpec{{Key: "sku", Header: "SKU", Required: true, Type: "string"}},
		})
		hijackReq := httptest.NewRequest(http.MethodPut, "/api/io/admin/profiles/global_erp", bytes.NewReader(hijackBody))
		hijackReq.Header.Set("Content-Type", "application/json")
		hijackReq.Header.Set("Authorization", "Bearer "+tenant10AdminJWT)
		hijackW := httptest.NewRecorder()
		r.ServeHTTP(hijackW, hijackReq)
		if hijackW.Code != http.StatusForbidden {
			t.Fatalf("expected 403 when tenant admin mutates tenantId=%d profile, got %d %s", forbiddenTid, hijackW.Code, hijackW.Body.String())
		}
	}

	// Tenant 10 admin attempts to delete global_erp -> 403
	delGlobalReq := httptest.NewRequest(http.MethodDelete, "/api/io/admin/profiles/global_erp", nil)
	delGlobalReq.Header.Set("Authorization", "Bearer "+tenant10AdminJWT)
	delGlobalW := httptest.NewRecorder()
	r.ServeHTTP(delGlobalW, delGlobalReq)
	if delGlobalW.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when tenant admin deletes global profile, got %d %s", delGlobalW.Code, delGlobalW.Body.String())
	}

	// Tenant 10 & Tenant 20 can each maintain independent same-code custom_crm profiles without collision
	t10ProfBody, _ := json.Marshal(map[string]any{
		"name":    "租户10专属CRM",
		"columns": []ColumnSpec{{Key: "t10Field", Header: "T10", Required: true, Type: "string"}},
	})
	t10PutReq := httptest.NewRequest(http.MethodPut, "/api/io/admin/profiles/custom_crm", bytes.NewReader(t10ProfBody))
	t10PutReq.Header.Set("Content-Type", "application/json")
	t10PutReq.Header.Set("Authorization", "Bearer "+tenant10AdminJWT)
	t10PutW := httptest.NewRecorder()
	r.ServeHTTP(t10PutW, t10PutReq)
	if t10PutW.Code != http.StatusOK {
		t.Fatalf("expected 200 on tenant 10 custom_crm upsert, got %d %s", t10PutW.Code, t10PutW.Body.String())
	}

	t20ProfBody, _ := json.Marshal(map[string]any{
		"name":    "租户20专属CRM",
		"columns": []ColumnSpec{{Key: "t20Field", Header: "T20", Required: true, Type: "string"}},
	})
	t20PutReq := httptest.NewRequest(http.MethodPut, "/api/io/admin/profiles/custom_crm", bytes.NewReader(t20ProfBody))
	t20PutReq.Header.Set("Content-Type", "application/json")
	t20PutReq.Header.Set("Authorization", "Bearer "+tenant20AdminJWT)
	t20PutW := httptest.NewRecorder()
	r.ServeHTTP(t20PutW, t20PutReq)
	if t20PutW.Code != http.StatusOK {
		t.Fatalf("expected 200 on tenant 20 custom_crm upsert, got %d %s", t20PutW.Code, t20PutW.Body.String())
	}

	listT10Req := httptest.NewRequest(http.MethodGet, "/api/io/profiles", nil)
	listT10Req.Header.Set("Authorization", "Bearer "+tenant10AdminJWT)
	listT10W := httptest.NewRecorder()
	r.ServeHTTP(listT10W, listT10Req)
	if !strings.Contains(listT10W.Body.String(), "租户10专属CRM") || strings.Contains(listT10W.Body.String(), "租户20专属CRM") {
		t.Fatalf("tenant 10 profile isolation broken: %s", listT10W.Body.String())
	}
}

