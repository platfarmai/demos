package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

var (
	siteKeyRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	themePresetRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	hexColorRe    = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)
	hostLabelRe   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// DomainSite represents a tenant-scoped white-label site (SaaS portal, docs site, storefront, AI app, etc.).
type DomainSite struct {
	ID           int64         `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID     int           `gorm:"column:tenant_id;not null;uniqueIndex:idx_domain_sites_tenant_key;index:idx_domain_sites_tenant_status" json:"tenantId"`
	SiteKey      string        `gorm:"column:site_key;not null;uniqueIndex:idx_domain_sites_tenant_key" json:"siteKey"`
	Name         string        `gorm:"column:name;not null" json:"name"`
	Tagline      string        `gorm:"column:tagline;not null;default:''" json:"tagline"`
	ThemePreset  string        `gorm:"column:theme_preset;not null;default:'default'" json:"themePreset"`
	BrandColor   string        `gorm:"column:brand_color;not null;default:''" json:"brandColor"`
	OnBrandColor string        `gorm:"column:on_brand_color;not null;default:''" json:"onBrandColor"`
	Locale       string        `gorm:"column:locale;not null;default:'en'" json:"locale"`
	Currency     string        `gorm:"column:currency;not null;default:'USD'" json:"currency"`
	SEOJSON      pform.RawJSON `gorm:"column:seo_json;type:jsonb;not null;default:'{}'" json:"seo"`
	MetaJSON     pform.RawJSON `gorm:"column:meta_json;type:jsonb;not null;default:'{}'" json:"meta"`
	Status       string        `gorm:"column:status;not null;default:'active';index:idx_domain_sites_tenant_status" json:"status"`
	CreatedAt    time.Time     `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
	UpdatedAt    time.Time     `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`
}

func (DomainSite) TableName() string {
	return pform.TableName("domain_sites")
}

func (s *DomainSite) hydrate() {
	s.OnBrandColor = computeOnBrand(s.BrandColor)
	if len(s.SEOJSON) == 0 || string(s.SEOJSON) == "null" {
		s.SEOJSON = pform.RawJSON(`{}`)
	}
	if len(s.MetaJSON) == 0 || string(s.MetaJSON) == "null" {
		s.MetaJSON = pform.RawJSON(`{}`)
	}
}

func (s *DomainSite) BeforeSave(_ *gorm.DB) error {
	s.hydrate()
	return nil
}

func (s *DomainSite) AfterFind(_ *gorm.DB) error {
	s.hydrate()
	return nil
}

// CustomDomain represents a globally unique host bound to a tenant's DomainSite.
type CustomDomain struct {
	ID                  int64         `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID            int           `gorm:"column:tenant_id;not null;index:idx_custom_domains_tenant_site" json:"tenantId"`
	SiteID              int64         `gorm:"column:site_id;not null;index:idx_custom_domains_tenant_site" json:"siteId"`
	Host                string        `gorm:"column:host;not null;uniqueIndex" json:"host"`
	IsPrimary           bool          `gorm:"column:is_primary;not null;default:false" json:"isPrimary"`
	TLSStatus           string        `gorm:"column:tls_status;not null;default:'pending';index:idx_custom_domains_cf_poll" json:"tlsStatus"`
	CFHostnameID        string        `gorm:"column:cf_hostname_id;not null;default:'';index:idx_custom_domains_cf_poll" json:"cfHostnameId"`
	VerificationRecords pform.RawJSON `gorm:"column:verification_records;type:jsonb;not null;default:'[]'" json:"verificationRecords"`
	VerifiedAt          *time.Time    `gorm:"column:verified_at" json:"verifiedAt,omitempty"`
	CreatedAt           time.Time     `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
	UpdatedAt           time.Time     `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`
}

func (CustomDomain) TableName() string {
	return pform.TableName("custom_domains")
}

func (d *CustomDomain) hydrate() {
	if len(d.VerificationRecords) == 0 || string(d.VerificationRecords) == "null" {
		d.VerificationRecords = pform.RawJSON(`[]`)
	}
}

func (d *CustomDomain) BeforeSave(_ *gorm.DB) error {
	d.hydrate()
	return nil
}

func (d *CustomDomain) AfterFind(_ *gorm.DB) error {
	d.hydrate()
	return nil
}

// normalizeSiteKey validates and normalizes a tenant-scoped site key.
func normalizeSiteKey(raw string) (string, error) {
	key := strings.ToLower(strings.TrimSpace(raw))
	if key == "" {
		return "", errors.New("siteKey is required")
	}
	if !siteKeyRe.MatchString(key) {
		return "", errors.New("siteKey must match ^[a-z0-9][a-z0-9_-]{0,63}$")
	}
	return key, nil
}

// normalizeHost strips optional :port, trailing dots, and normalizes to lowercase.
func normalizeHost(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("host is required")
	}
	if strings.ContainsAny(s, "/\\ \t\r\n?#") {
		return "", errors.New("invalid host format")
	}
	if strings.Contains(s, ":") {
		h, p, err := net.SplitHostPort(s)
		if err != nil {
			return "", errors.New("invalid host format")
		}
		pn, perr := strconv.Atoi(p)
		if perr != nil || pn < 1 || pn > 65535 {
			return "", errors.New("invalid host port")
		}
		s = h
	}
	s = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), ".")
	if len(s) == 0 || len(s) > 253 {
		return "", errors.New("host length must be between 1 and 253")
	}
	for _, label := range strings.Split(s, ".") {
		if !hostLabelRe.MatchString(label) {
			return "", fmt.Errorf("invalid host label %q", label)
		}
	}
	return s, nil
}

// computeOnBrand returns '#17120a' (dark ink) or '#ffffff' (light ink) based on
// WCAG 2.x relative luminance for optimal foreground contrast on a brand hex color.
// Returns "" if hex is empty or invalid.
func computeOnBrand(hex string) string {
	if !hexColorRe.MatchString(hex) {
		return ""
	}
	n, err := strconv.ParseUint(hex[1:], 16, 32)
	if err != nil {
		return ""
	}
	lin := func(c float64) float64 {
		c /= 255.0
		if c <= 0.03928 {
			return c / 12.92
		}
		return math.Pow((c+0.055)/1.055, 2.4)
	}
	r := float64((n >> 16) & 0xff)
	g := float64((n >> 8) & 0xff)
	b := float64(n & 0xff)
	lum := 0.2126*lin(r) + 0.7152*lin(g) + 0.0722*lin(b)
	if lum > 0.2 {
		return "#17120a"
	}
	return "#ffffff"
}

func validateThemeAndBrand(themePreset, brandColor string) (string, string, error) {
	themePreset = strings.ToLower(strings.TrimSpace(themePreset))
	if themePreset == "" {
		themePreset = "default"
	}
	if !themePresetRe.MatchString(themePreset) {
		return "", "", errors.New("themePreset must match ^[a-z0-9][a-z0-9_-]{0,63}$")
	}
	brandColor = strings.ToLower(strings.TrimSpace(brandColor))
	if brandColor != "" && !hexColorRe.MatchString(brandColor) {
		return "", "", errors.New("brandColor must be empty or a 6-digit hex color like #2563eb")
	}
	return themePreset, brandColor, nil
}

func validateSiteStatus(status string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(status))
	if s == "" {
		return "active", nil
	}
	switch s {
	case "draft", "active", "paused":
		return s, nil
	default:
		return "", errors.New("status must be draft, active, or paused")
	}
}

func validateTLSStatus(status string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(status))
	if s == "" {
		return "pending", nil
	}
	switch s {
	case "pending", "verifying", "active", "failed":
		return s, nil
	default:
		return "", errors.New("tlsStatus must be pending, verifying, active, or failed")
	}
}

func ensureJSONObject(raw json.RawMessage) (pform.RawJSON, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return pform.RawJSON(`{}`), nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return nil, errors.New("must be a JSON object")
	}
	return pform.RawJSON(trimmed), nil
}

func clipRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	return string(runes[:max])
}
