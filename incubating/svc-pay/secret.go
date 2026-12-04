// secret.go — 渠道私钥与 Webhook 密钥保护（AES-256-GCM）。
// 多机无状态设计：优先读取 PAY_SECRET_KEY（64 位 hex），未配置时在共享数据库 _pf_cluster_kv 原子自举，
// 彻底解决旧版单机 /data/secret.key 在多副本扩容时出现的密钥分裂问题。
package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log"
	"os"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type secretBox struct {
	key []byte
}

func mustInitSecretBox(ormDB *gorm.DB) *secretBox {
	raw := strings.TrimSpace(os.Getenv("PAY_SECRET_KEY"))
	if raw == "" {
		raw = bootstrapPayClusterKey(ormDB)
	}
	key, err := hex.DecodeString(raw)
	if err != nil || len(key) != 32 {
		log.Fatal("PAY_SECRET_KEY must be 32 bytes hex (64 chars)")
	}
	return &secretBox{key: key}
}

func bootstrapPayClusterKey(ormDB *gorm.DB) string {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		log.Fatalf("rand: %v", err)
	}
	candidate := hex.EncodeToString(buf)
	if ormDB == nil {
		return candidate
	}
	_ = ormDB.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "k"}},
		DoNothing: true,
	}).Create(&clusterKV{K: "pay_secret_key", V: candidate}).Error

	var row clusterKV
	if err := ormDB.Where("k = ?", "pay_secret_key").First(&row).Error; err != nil {
		log.Fatalf("load pay_secret_key: %v", err)
	}
	return strings.TrimSpace(row.V)
}

func (b *secretBox) sealMap(cfg map[string]string) (string, error) {
	if len(cfg) == 0 {
		return "", nil
	}
	plain, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(b.key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return hex.EncodeToString(gcm.Seal(nonce, nonce, plain, nil)), nil
}

func (b *secretBox) openMap(sealed string) map[string]string {
	out := map[string]string{}
	if strings.TrimSpace(sealed) == "" {
		return out
	}
	raw, err := hex.DecodeString(strings.TrimSpace(sealed))
	if err != nil {
		return out
	}
	block, err := aes.NewCipher(b.key)
	if err != nil {
		return out
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil || len(raw) < gcm.NonceSize() {
		return out
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return out
	}
	_ = json.Unmarshal(plain, &out)
	return out
}
