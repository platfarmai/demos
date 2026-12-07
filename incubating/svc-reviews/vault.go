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
	vaultNamespace = "svc-reviews"

	SecretTPAPIKey      = "tp_api_key"
	SecretTPAPISecret   = "tp_api_secret"
	SecretTPAccessToken = "tp_access_token"
	SecretWebhookSecret = "webhook_secret"
)

// secretVault stores Trustpilot & webhook secrets in PlatFarm's svc-config (Encrypted: true,
// namespace "svc-reviews"), with a transparent AES-256-GCM encrypted fallback (review_secret_vault +
// in-memory ciphertext) when svc-config is unavailable in standalone mode or unit tests.
// Plaintext secrets are NEVER stored in business tables.
type secretVault struct {
	pfc     *pfclient.Client
	repo    *pform.Repo[ReviewSecretVaultRow]
	aead    cipher.AEAD
	mu      sync.RWMutex
	memCiph map[string]string
}

func newSecretVault(db *gorm.DB, pfc *pfclient.Client) *secretVault {
	var keyBytes [32]byte
	if raw := strings.TrimSpace(os.Getenv("REVIEWS_VAULT_KEY")); raw != "" {
		keyBytes = sha256.Sum256([]byte(raw))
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
	var repo *pform.Repo[ReviewSecretVaultRow]
	if db != nil {
		repo = pform.NewRepo[ReviewSecretVaultRow](db)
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

func (v *secretVault) Put(ctx context.Context, tenantID int, siteKey, secretName, plaintext string) error {
	trimmed := strings.TrimSpace(plaintext)
	if trimmed == "" {
		return v.Delete(ctx, tenantID, siteKey, secretName)
	}
	key := vaultKey(tenantID, siteKey, secretName)

	// 1. Primary: svc-config encrypted vault
	if v.pfc != nil {
		cctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		_ = v.pfc.ConfigUpsert(cctx, vaultNamespace, key, pfclient.ConfigUpsertRequest{
			Value:     trimmed,
			ValType:   "secret",
			Encrypted: true,
		})
		cancel()
	}

	// 2. AES-256-GCM fallback (never plaintext in DB or memory)
	ciph, err := v.encryptLocal(trimmed)
	if err != nil {
		return err
	}
	v.mu.Lock()
	v.memCiph[key] = ciph
	v.mu.Unlock()

	if v.repo != nil {
		row := ReviewSecretVaultRow{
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
		_ = v.repo.DB().WithContext(ctx).Where("vault_key = ?", key).Delete(&ReviewSecretVaultRow{}).Error
	}
	return nil
}

func (v *secretVault) DeleteAllForSite(ctx context.Context, tenantID int, siteKey string) {
	for _, name := range []string{
		SecretTPAPIKey,
		SecretTPAPISecret,
		SecretTPAccessToken,
		SecretWebhookSecret,
	} {
		_ = v.Delete(ctx, tenantID, siteKey, name)
	}
}
