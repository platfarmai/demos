package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfnet"
	"github.com/platfarmai/sdk/go/pform"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"gorm.io/gorm"
)

const (
	cfDefaultBaseURL        = "https://api.cloudflare.com/client/v4"
	cfCodeDuplicateHostname = 1406
)

var (
	customDomainsGauge = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "domains_custom_domains",
		Help: "Bound custom domains by TLS status and Cloudflare management mode.",
	}, []string{"tls_status", "managed"})
	domainsOldestUnverified = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "domains_unverified_oldest_seconds",
		Help: "Age of the oldest Cloudflare-managed custom domain that is not active yet (0 when none).",
	})
	cfRequestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "domains_cloudflare_requests_total",
		Help: "Cloudflare for SaaS API calls by operation and outcome.",
	}, []string{"op", "outcome"})
)

var cfReservedTLDs = map[string]bool{
	"local": true, "localhost": true, "test": true, "internal": true,
	"invalid": true, "example": true, "lan": true, "home": true,
}

// cfManageable guards against attempting public Cloudflare DCV for local, reserved,
// single-label, or IP-literal hosts.
func cfManageable(host string) bool {
	if net.ParseIP(host) != nil {
		return false
	}
	i := strings.LastIndex(host, ".")
	if i <= 0 || i == len(host)-1 {
		return false
	}
	tld := host[i+1:]
	if cfReservedTLDs[tld] {
		return false
	}
	if _, err := strconv.Atoi(tld); err == nil {
		return false
	}
	return true
}

type cfClient struct {
	token       string
	zoneID      string
	baseURL     string
	cnameTarget string
	sslMethod   string
	http        *http.Client
}

var errDomainAlreadyRegisteredOnCF = errors.New("domain already registered on Cloudflare")

type dnsOwnershipResolver interface {
	LookupCNAME(ctx context.Context, host string) (string, error)
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

func newCFHTTPClient() *http.Client {
	return pfnet.NewSafeExternalClient(15 * time.Second)
}

func newCFClient(token, zoneID, baseURL, cnameTarget, sslMethod string) *cfClient {
	token = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(token), "Bearer "))
	zoneID = strings.TrimSpace(zoneID)
	if token == "" || zoneID == "" {
		return nil
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = cfDefaultBaseURL
	}
	if err := pfnet.ValidateExternalURL(baseURL); err != nil {
		log.Printf("svc-domains: rejecting unsafe CF_API_BASE_URL %q: %v", baseURL, err)
		return nil
	}
	sslMethod = strings.ToLower(strings.TrimSpace(sslMethod))
	if sslMethod != "txt" {
		sslMethod = "http"
	}
	target := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(cnameTarget)), ".")
	return &cfClient{
		token:       token,
		zoneID:      zoneID,
		baseURL:     baseURL,
		cnameTarget: target,
		sslMethod:   sslMethod,
		http:        newCFHTTPClient(),
	}
}

type cfAPIError struct {
	HTTPStatus int
	Code       int
	Message    string
}

func (e *cfAPIError) Error() string {
	return fmt.Sprintf("cloudflare: http %d code %d: %s", e.HTTPStatus, e.Code, e.Message)
}

func cfIsNotFound(err error) bool {
	var ae *cfAPIError
	return errors.As(err, &ae) && ae.HTTPStatus == http.StatusNotFound
}

func cfIsAuth(err error) bool {
	var ae *cfAPIError
	return errors.As(err, &ae) && (ae.HTTPStatus == http.StatusUnauthorized || ae.HTTPStatus == http.StatusForbidden)
}

func cfIsDuplicate(err error) bool {
	var ae *cfAPIError
	return errors.As(err, &ae) && (ae.Code == cfCodeDuplicateHostname || ae.HTTPStatus == http.StatusConflict)
}

type cfValidationRecord struct {
	Status   string `json:"status"`
	TxtName  string `json:"txt_name"`
	TxtValue string `json:"txt_value"`
	HTTPURL  string `json:"http_url"`
	HTTPBody string `json:"http_body"`
}

type cfHostname struct {
	ID       string `json:"id"`
	Hostname string `json:"hostname"`
	Status   string `json:"status"`
	SSL      struct {
		Status            string               `json:"status"`
		Method            string               `json:"method"`
		ValidationRecords []cfValidationRecord `json:"validation_records"`
		ValidationErrors  []struct {
			Message string `json:"message"`
		} `json:"validation_errors"`
	} `json:"ssl"`
	OwnershipVerification *struct {
		Type  string `json:"type"`
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"ownership_verification"`
	OwnershipVerificationHTTP *struct {
		HTTPURL  string `json:"http_url"`
		HTTPBody string `json:"http_body"`
	} `json:"ownership_verification_http"`
	VerificationErrors []string `json:"verification_errors"`
}

func (c *cfClient) do(ctx context.Context, op, method, path string, body any, out any) (err error) {
	defer func() {
		outcome := "ok"
		if err != nil {
			outcome = "error"
		}
		cfRequestsTotal.WithLabelValues(op, outcome).Inc()
	}()
	var rdr io.Reader
	if body != nil {
		payload, merr := json.Marshal(body)
		if merr != nil {
			return merr
		}
		rdr = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+"/zones/"+url.PathEscape(c.zoneID)+path, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("cloudflare unreachable: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var env struct {
		Success bool `json:"success"`
		Errors  []struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
		Result json.RawMessage `json:"result"`
	}
	jerr := json.Unmarshal(raw, &env)
	if resp.StatusCode < 200 || resp.StatusCode > 299 || jerr != nil || !env.Success {
		ae := &cfAPIError{HTTPStatus: resp.StatusCode, Message: "unexpected response"}
		if jerr == nil && len(env.Errors) > 0 {
			ae.Code = env.Errors[0].Code
			ae.Message = clipRunes(env.Errors[0].Message, 200)
		}
		return ae
	}
	if out != nil {
		if len(env.Result) == 0 || string(env.Result) == "null" {
			return &cfAPIError{HTTPStatus: resp.StatusCode, Message: "empty result"}
		}
		if err := json.Unmarshal(env.Result, out); err != nil {
			return &cfAPIError{HTTPStatus: resp.StatusCode, Message: "malformed result"}
		}
	}
	return nil
}

func (c *cfClient) createHostname(ctx context.Context, host string) (*cfHostname, error) {
	var h cfHostname
	err := c.do(ctx, "create", http.MethodPost, "/custom_hostnames", map[string]any{
		"hostname": host,
		"ssl": map[string]any{
			"method":   c.sslMethod,
			"type":     "dv",
			"settings": map[string]any{"min_tls_version": "1.2"},
		},
	}, &h)
	if err != nil {
		return nil, err
	}
	if h.ID == "" {
		return nil, &cfAPIError{HTTPStatus: http.StatusOK, Message: "result has no id"}
	}
	return &h, nil
}

func (c *cfClient) GetHostname(ctx context.Context, id string) (*cfHostname, error) {
	var h cfHostname
	if err := c.do(ctx, "get", http.MethodGet, "/custom_hostnames/"+url.PathEscape(id), nil, &h); err != nil {
		return nil, err
	}
	return &h, nil
}

func (c *cfClient) FindHostname(ctx context.Context, host string) (*cfHostname, error) {
	var list []cfHostname
	if err := c.do(ctx, "find", http.MethodGet, "/custom_hostnames?hostname="+url.QueryEscape(host), nil, &list); err != nil {
		return nil, err
	}
	for i := range list {
		if strings.EqualFold(list[i].Hostname, host) && list[i].ID != "" {
			return &list[i], nil
		}
	}
	return nil, nil
}

func (c *cfClient) DeleteHostname(ctx context.Context, id string) error {
	err := c.do(ctx, "delete", http.MethodDelete, "/custom_hostnames/"+url.PathEscape(id), nil, nil)
	if cfIsNotFound(err) {
		return nil
	}
	return err
}

// ensureOrAdoptHostname creates a Cloudflare custom hostname. On 1406 duplicate,
// it ONLY adopts if no other tenant owns the host/CFHostnameID in DB AND live DNS TXT/CNAME
// ownership matches this site's expected target; otherwise it returns errDomainAlreadyRegisteredOnCF.
func (s *server) ensureOrAdoptHostname(ctx context.Context, cf *cfClient, tenantID int, site *DomainSite, host string) (*cfHostname, error) {
	h, err := cf.createHostname(ctx, host)
	if err == nil {
		return h, nil
	}
	if !cfIsDuplicate(err) {
		return nil, err
	}

	if existing, dErr := s.globalDomains.FirstWhere(ctx, "host = ?", host); dErr == nil && existing != nil && existing.TenantID != tenantID {
		return nil, errDomainAlreadyRegisteredOnCF
	}
	found, ferr := cf.FindHostname(ctx, host)
	if ferr != nil {
		return nil, ferr
	}
	if found == nil {
		return nil, errDomainAlreadyRegisteredOnCF
	}
	if otherCF, cErr := s.globalDomains.FirstWhere(ctx, "cf_hostname_id = ? AND tenant_id <> ?", found.ID, tenantID); cErr == nil && otherCF != nil {
		return nil, errDomainAlreadyRegisteredOnCF
	}
	if !s.verifyDNSOwnershipForSite(ctx, cf, tenantID, site, host) {
		return nil, errDomainAlreadyRegisteredOnCF
	}
	return found, nil
}

func (s *server) verifyDNSOwnershipForSite(ctx context.Context, cf *cfClient, tenantID int, site *DomainSite, host string) bool {
	if site == nil || cf == nil {
		return false
	}
	resolver := s.dnsResolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	dctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	cleanHost := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	expectedTarget := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(cf.cnameTarget)), ".")
	expectedSiteTarget := ""
	if expectedTarget != "" && site.SiteKey != "" {
		expectedSiteTarget = strings.ToLower(site.SiteKey) + "." + expectedTarget
	}

	if expectedTarget != "" {
		if cname, err := resolver.LookupCNAME(dctx, cleanHost); err == nil {
			cleanCNAME := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(cname)), ".")
			if cleanCNAME != "" && cleanCNAME != cleanHost && (cleanCNAME == expectedTarget || cleanCNAME == expectedSiteTarget) {
				return true
			}
		}
	}

	wantSiteTXT := fmt.Sprintf("platfarm-site=%d:%s", tenantID, strings.ToLower(site.SiteKey))
	if txts, err := resolver.LookupTXT(dctx, "_platfarm-verification."+cleanHost); err == nil {
		for _, rec := range txts {
			val := strings.ToLower(strings.TrimSpace(rec))
			if val == wantSiteTXT || (expectedTarget != "" && val == "platfarm-cname="+expectedTarget) {
				return true
			}
		}
	}
	return false
}

func cfTLSStatus(hostnameStatus, sslStatus string) string {
	hs := strings.ToLower(strings.TrimSpace(hostnameStatus))
	ss := strings.ToLower(strings.TrimSpace(sslStatus))
	switch hs {
	case "blocked", "moved", "deleted", "pending_deletion", "pending_blocked", "test_blocked", "test_failed":
		return "failed"
	}
	switch {
	case strings.HasSuffix(ss, "_timed_out"):
		return "failed"
	case ss == "expired" || ss == "deleted" || ss == "inactive" || ss == "pending_deletion" || ss == "deactivating":
		return "failed"
	}
	if (hs == "active" || hs == "active_redeploying") && ss == "active" {
		return "active"
	}
	if hs == "active" || hs == "active_redeploying" || hs == "provisioned" {
		return "verifying"
	}
	switch ss {
	case "active", "pending_issuance", "pending_deployment", "holding_deployment", "backup_issued",
		"staging_deployment", "staging_active":
		return "verifying"
	}
	return "pending"
}

type verificationRecord struct {
	Purpose string `json:"purpose"` // routing | ownership | certificate
	Type    string `json:"type"`    // CNAME | TXT | HTTP
	Name    string `json:"name"`
	Value   string `json:"value"`
}

func (c *cfClient) VerificationRecords(host string, h *cfHostname) pform.RawJSON {
	recs := []verificationRecord{}
	if c.cnameTarget != "" {
		recs = append(recs, verificationRecord{Purpose: "routing", Type: "CNAME", Name: host, Value: c.cnameTarget})
	}
	if h != nil {
		if ov := h.OwnershipVerification; ov != nil && ov.Name != "" && ov.Value != "" {
			typ := strings.ToUpper(strings.TrimSpace(ov.Type))
			if typ == "" {
				typ = "TXT"
			}
			recs = append(recs, verificationRecord{Purpose: "ownership", Type: typ, Name: ov.Name, Value: ov.Value})
		}
		if ov := h.OwnershipVerificationHTTP; ov != nil && ov.HTTPURL != "" && ov.HTTPBody != "" {
			recs = append(recs, verificationRecord{Purpose: "ownership", Type: "HTTP", Name: ov.HTTPURL, Value: ov.HTTPBody})
		}
		for _, vr := range h.SSL.ValidationRecords {
			if vr.TxtName != "" && vr.TxtValue != "" {
				recs = append(recs, verificationRecord{Purpose: "certificate", Type: "TXT", Name: vr.TxtName, Value: vr.TxtValue})
			}
			if vr.HTTPURL != "" && vr.HTTPBody != "" {
				recs = append(recs, verificationRecord{Purpose: "certificate", Type: "HTTP", Name: vr.HTTPURL, Value: vr.HTTPBody})
			}
		}
	}
	out, _ := json.Marshal(recs)
	return pform.RawJSON(out)
}

type cfState struct {
	HostnameStatus string   `json:"hostnameStatus"`
	SSLStatus      string   `json:"sslStatus"`
	Errors         []string `json:"errors"`
}

func cfStateOf(h *cfHostname) *cfState {
	st := &cfState{HostnameStatus: h.Status, SSLStatus: h.SSL.Status, Errors: []string{}}
	for _, e := range h.VerificationErrors {
		if e = clipRunes(e, 300); e != "" {
			st.Errors = append(st.Errors, e)
		}
	}
	for _, e := range h.SSL.ValidationErrors {
		if m := clipRunes(e.Message, 300); m != "" {
			st.Errors = append(st.Errors, m)
		}
	}
	return st
}

func (c *cfClient) ApplyCFState(d *CustomDomain, h *cfHostname) {
	d.CFHostnameID = h.ID
	d.TLSStatus = cfTLSStatus(h.Status, h.SSL.Status)
	d.VerificationRecords = c.VerificationRecords(d.Host, h)
	if d.TLSStatus == "active" && d.VerifiedAt == nil {
		now := time.Now().UTC()
		d.VerifiedAt = &now
	}
}

func writeCFError(c *gin.Context, err error, action string) {
	var ae *cfAPIError
	switch {
	case cfIsAuth(err):
		c.JSON(http.StatusBadGateway, gin.H{"error": "Cloudflare rejected the API token", "code": "cf_auth_failed"})
	case errors.As(err, &ae):
		c.JSON(http.StatusBadGateway, gin.H{
			"error":    "Cloudflare rejected the " + action + ": " + ae.Message,
			"code":     "cf_rejected",
			"cfStatus": ae.HTTPStatus,
			"cfCode":   ae.Code,
		})
	default:
		c.JSON(http.StatusBadGateway, gin.H{"error": "Cloudflare is unreachable", "code": "cf_unreachable"})
	}
}

func (s *server) saveCFState(ctx context.Context, d *CustomDomain) error {
	d.UpdatedAt = time.Now().UTC()
	return s.db.WithContext(ctx).Model(&CustomDomain{}).Where("id = ?", d.ID).Updates(map[string]any{
		"tls_status":           d.TLSStatus,
		"cf_hostname_id":       d.CFHostnameID,
		"verification_records": d.VerificationRecords,
		"verified_at":          d.VerifiedAt,
		"updated_at":           d.UpdatedAt,
	}).Error
}

func (s *server) refreshDomainMetrics(ctx context.Context) error {
	all, err := s.globalDomains.All(ctx)
	if err != nil {
		return err
	}
	counts := map[[2]string]float64{}
	var oldest time.Time
	for _, d := range all {
		managed := d.CFHostnameID != ""
		counts[[2]string{d.TLSStatus, strconv.FormatBool(managed)}]++
		if managed && d.TLSStatus != "active" && (oldest.IsZero() || d.CreatedAt.Before(oldest)) {
			oldest = d.CreatedAt
		}
	}
	for _, status := range []string{"pending", "verifying", "active", "failed"} {
		for _, managed := range []string{"true", "false"} {
			customDomainsGauge.WithLabelValues(status, managed).Set(counts[[2]string{status, managed}])
		}
	}
	age := 0.0
	if !oldest.IsZero() {
		if dur := time.Since(oldest).Seconds(); dur > 0 {
			age = dur
		}
	}
	domainsOldestUnverified.Set(age)
	return nil
}

func (s *server) pollCloudflare(ctx context.Context) {
	_, cf := s.cfg.Resolve(ctx)
	if cf == nil {
		return
	}
	cutoff := time.Now().UTC().Add(-6 * time.Hour)
	domains, err := s.globalDomains.All(ctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("cf_hostname_id <> '' AND (tls_status IN ? OR updated_at < ?)",
			[]string{"pending", "verifying"}, cutoff).
			Order("updated_at ASC").Limit(50)
	})
	if err != nil {
		log.Printf("cloudflare poll: query failed: %v", err)
		return
	}
	for i := range domains {
		d := &domains[i]
		rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		h, gerr := cf.GetHostname(rctx, d.CFHostnameID)
		cancel()
		if cfIsNotFound(gerr) {
			d.CFHostnameID = ""
			d.TLSStatus = "failed"
			d.VerificationRecords = pform.RawJSON(`[]`)
			if serr := s.saveCFState(ctx, d); serr != nil {
				log.Printf("cloudflare poll: %s: store failed: %v", d.Host, serr)
			}
			continue
		}
		if gerr != nil {
			log.Printf("cloudflare poll: %s: %v", d.Host, gerr)
			continue
		}
		before := d.TLSStatus
		cf.ApplyCFState(d, h)
		if serr := s.saveCFState(ctx, d); serr != nil {
			log.Printf("cloudflare poll: %s: store failed: %v", d.Host, serr)
			continue
		}
		if before != d.TLSStatus {
			log.Printf("cloudflare poll: %s tls_status %s -> %s", d.Host, before, d.TLSStatus)
		}
	}
}

func (s *server) runBackground(ctx context.Context, pollEvery time.Duration) {
	metricsTick := time.NewTicker(30 * time.Second)
	defer metricsTick.Stop()
	var pollC <-chan time.Time
	if pollEvery > 0 {
		pollTick := time.NewTicker(pollEvery)
		defer pollTick.Stop()
		pollC = pollTick.C
	}
	refresh := func() {
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := s.refreshDomainMetrics(rctx); err != nil && ctx.Err() == nil {
			log.Printf("domain metrics: %v", err)
		}
	}
	refresh()
	for {
		select {
		case <-ctx.Done():
			return
		case <-metricsTick.C:
			refresh()
		case <-pollC:
			s.pollCloudflare(ctx)
			refresh()
		}
	}
}
