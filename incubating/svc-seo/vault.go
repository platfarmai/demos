package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	vaultNamespace = "svc-seo"

	SecretGoogleSA         = "google_sa_json"
	SecretGA4APISecret     = "ga4_api_secret"
	SecretBingAPIKey       = "bing_api_key"
	SecretFBAccessToken    = "fb_access_token"
	SecretRelayIngestToken = "relay_ingest_token"
	SecretAdsPurchaseToken = "ads_purchase_token"
)

// secretVault stores site secrets in PlatFarm's svc-config (Encrypted: true, namespace "svc-seo"),
// with a transparent AES-256-GCM encrypted fallback (DB + memory ciphertext) when svc-config is
// unreachable in standalone mode or unit tests. Plaintext secrets are NEVER stored in business tables.
type secretVault struct {
	pfc     *pfclient.Client
	repo    *pform.Repo[SeoSecretVaultRow]
	aead    cipher.AEAD
	mu      sync.RWMutex
	memCiph map[string]string
}

func newSecretVault(db *gorm.DB, pfc *pfclient.Client) *secretVault {
	var keyBytes [32]byte
	if raw := strings.TrimSpace(os.Getenv("SEO_VAULT_KEY")); raw != "" {
		sum := sha256.Sum256([]byte(raw))
		keyBytes = sum
	} else {
		_, _ = io.ReadFull(rand.Reader, keyBytes[:])
	}
	blk, err := aes.NewCipher(keyBytes[:])
	if err != nil {
		panic(err)
	}
	aead, err := cipher.NewGCM(blk)
	if err != nil {
		panic(err)
	}
	var repo *pform.Repo[SeoSecretVaultRow]
	if db != nil {
		repo = pform.NewRepo[SeoSecretVaultRow](db)
	}
	return &secretVault{
		pfc:     pfc,
		repo:    repo,
		aead:    aead,
		memCiph: make(map[string]string),
	}
}

func vaultKey(tenantID int, siteKey, secretName string) string {
	return fmt.Sprintf("t%d.%s.%s", tenantID, strings.ToLower(strings.TrimSpace(siteKey)), secretName)
}

func (v *secretVault) encryptLocal(plaintext string) (string, error) {
	nonce := make([]byte, v.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := v.aead.Seal(nonce, nonce, []byte(plaintext), nil)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

func (v *secretVault) decryptLocal(encoded string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	ns := v.aead.NonceSize()
	if len(raw) < ns {
		return "", errors.New("ciphertext too short")
	}
	plain, err := v.aead.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// Put stores a secret in svc-config (Encrypted: true) and seals an AES-256-GCM fallback copy.
// Passing empty value deletes the secret.
func (v *secretVault) Put(ctx context.Context, tenantID int, siteKey, secretName, plaintext string) error {
	trimmed := strings.TrimSpace(plaintext)
	if trimmed == "" {
		return v.Delete(ctx, tenantID, siteKey, secretName)
	}
	key := vaultKey(tenantID, siteKey, secretName)

	// 1. Primary: svc-config secret vault
	if v.pfc != nil {
		cctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		_ = v.pfc.ConfigUpsert(cctx, vaultNamespace, key, pfclient.ConfigUpsertRequest{
			Value:     trimmed,
			ValType:   "secret",
			Encrypted: true,
		})
		cancel()
	}

	// 2. AES-256-GCM fallback (never plaintext in memory or DB)
	ciph, err := v.encryptLocal(trimmed)
	if err != nil {
		return err
	}
	v.mu.Lock()
	v.memCiph[key] = ciph
	v.mu.Unlock()

	if v.repo != nil {
		row := SeoSecretVaultRow{
			VaultKey:   key,
			Ciphertext: ciph,
			UpdatedAt:  time.Now().UTC(),
		}
		_ = v.repo.DB().WithContext(ctx).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "vault_key"}},
			DoUpdates: clause.AssignmentColumns([]string{"ciphertext", "updated_at"}),
		}).Create(&row).Error
	}
	return nil
}

// Get retrieves a decrypted secret from svc-config first, falling back to local AES-256-GCM ciphertext.
func (v *secretVault) Get(ctx context.Context, tenantID int, siteKey, secretName string) (string, error) {
	key := vaultKey(tenantID, siteKey, secretName)

	if v.pfc != nil {
		cctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		val, err := v.pfc.ConfigGet(cctx, vaultNamespace, key)
		cancel()
		if err == nil && strings.TrimSpace(val) != "" {
			return strings.TrimSpace(val), nil
		}
	}

	v.mu.RLock()
	ciph := v.memCiph[key]
	v.mu.RUnlock()

	if ciph == "" && v.repo != nil {
		if row, err := v.repo.FirstWhere(ctx, "vault_key = ?", key); err == nil && row != nil {
			ciph = row.Ciphertext
		}
	}
	if ciph == "" {
		return "", nil
	}
	return v.decryptLocal(ciph)
}

// Delete removes a secret from both svc-config and local AES-256-GCM fallback.
func (v *secretVault) Delete(ctx context.Context, tenantID int, siteKey, secretName string) error {
	key := vaultKey(tenantID, siteKey, secretName)
	if v.pfc != nil {
		cctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		_ = v.pfc.ConfigDelete(cctx, vaultNamespace, key)
		cancel()
	}
	v.mu.Lock()
	delete(v.memCiph, key)
	v.mu.Unlock()
	if v.repo != nil {
		_ = v.repo.DB().WithContext(ctx).Where("vault_key = ?", key).Delete(&SeoSecretVaultRow{}).Error
	}
	return nil
}

func (v *secretVault) DeleteAllForSite(ctx context.Context, tenantID int, siteKey string) {
	for _, name := range []string{
		SecretGoogleSA,
		SecretGA4APISecret,
		SecretBingAPIKey,
		SecretFBAccessToken,
		SecretRelayIngestToken,
		SecretAdsPurchaseToken,
	} {
		_ = v.Delete(ctx, tenantID, siteKey, name)
	}
}
