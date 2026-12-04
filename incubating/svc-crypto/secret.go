package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
	"sync"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type clusterKV struct {
	K string `gorm:"column:k;primaryKey"`
	V string `gorm:"column:v;not null"`
}

func (clusterKV) TableName() string { return "_pf_cluster_kv" }

var (
	secretMu  sync.Mutex
	cachedKey []byte
)

func resolveMasterKey(db *gorm.DB) ([]byte, error) {
	secretMu.Lock()
	defer secretMu.Unlock()
	if len(cachedKey) == 32 {
		return cachedKey, nil
	}
	if raw := strings.TrimSpace(os.Getenv("CRYPTO_SECRET_KEY")); raw != "" {
		if decoded, err := hex.DecodeString(raw); err == nil && len(decoded) == 32 {
			cachedKey = decoded
			return cachedKey, nil
		}
		sum := sha256.Sum256([]byte(raw))
		cachedKey = sum[:]
		return cachedKey, nil
	}
	buf := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return nil, err
	}
	row := clusterKV{K: "crypto_master_key_v1", V: hex.EncodeToString(buf)}
	_ = db.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "k"}}, DoNothing: true}).Create(&row).Error

	var stored clusterKV
	if err := db.Where("k = ?", "crypto_master_key_v1").First(&stored).Error; err != nil {
		return nil, err
	}
	if decoded, err := hex.DecodeString(strings.TrimSpace(stored.V)); err == nil && len(decoded) == 32 {
		cachedKey = decoded
		return cachedKey, nil
	}
	sum := sha256.Sum256([]byte(stored.V))
	cachedKey = sum[:]
	return cachedKey, nil
}

func encryptAtRest(db *gorm.DB, plain []byte) (string, error) {
	key, err := resolveMasterKey(db)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	iv := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return "", err
	}
	return "enc:v1:" + base64.StdEncoding.EncodeToString(gcm.Seal(iv, iv, plain, nil)), nil
}

func decryptAtRest(db *gorm.DB, cipherText string) ([]byte, error) {
	if !strings.HasPrefix(cipherText, "enc:v1:") {
		return []byte(cipherText), nil
	}
	key, err := resolveMasterKey(db)
	if err != nil {
		return nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(cipherText, "enc:v1:"))
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	ns := gcm.NonceSize()
	if len(raw) < ns {
		return nil, errors.New("ciphertext too short")
	}
	return gcm.Open(nil, raw[:ns], raw[ns:], nil)
}
