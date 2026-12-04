// Package pfcrypto provides PlatFarm's zero-dependency bi-directional API payload encryption
// toolkit (RFC 5869 HKDF-SHA256 + ECDH P-256 + AES-256-GCM + anti-replay Gin middleware),
// wire-compatible with sdk/js/pf-crypto.js and Browser WebCrypto (window.crypto.subtle).
package pfcrypto

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	HeaderEncrypted       = "X-PF-Encrypted"
	HeaderAcceptEncrypted = "Accept-PF-Encrypted"
)

// Envelope matches PlatFarm's wire encryption envelope (compatible with Kong Appendix F & pf-crypto.js).
type Envelope struct {
	V     int    `json:"v"`
	Alg   string `json:"alg"`             // "A256GCM" | "ECDH-ES+A256GCM"
	KID   string `json:"kid,omitempty"`   // Key ID or token ID
	EPK   string `json:"epk,omitempty"`   // Base64 uncompressed P-256 client ephemeral public key (ECDH mode)
	IV    string `json:"iv"`              // Base64 12-byte GCM nonce
	CT    string `json:"ct"`              // Base64 (ciphertext || 16-byte GCM tag)
	TS    int64  `json:"ts,omitempty"`    // Unix timestamp (seconds) for anti-replay
	Nonce string `json:"nonce,omitempty"` // Unique request nonce
}

// HKDFSHA256 implements RFC 5869 Extract-and-Expand over SHA-256 with zero external dependencies.
func HKDFSHA256(ikm, salt, info []byte, length int) ([]byte, error) {
	if length <= 0 || length > 255*sha256.Size {
		return nil, errors.New("pfcrypto: invalid hkdf length")
	}
	if len(salt) == 0 {
		salt = make([]byte, sha256.Size)
	}
	extractor := hmac.New(sha256.New, salt)
	extractor.Write(ikm)
	prk := extractor.Sum(nil)

	var out []byte
	var prev []byte
	blocks := (length + sha256.Size - 1) / sha256.Size
	for i := 1; i <= blocks; i++ {
		mac := hmac.New(sha256.New, prk)
		mac.Write(prev)
		mac.Write(info)
		mac.Write([]byte{byte(i)})
		prev = mac.Sum(nil)
		out = append(out, prev...)
	}
	return out[:length], nil
}

// EncryptAESGCM seals plaintext with a 32-byte key and returns an Envelope (base64 IV and ciphertext||tag).
func EncryptAESGCM(key32 []byte, kid string, plaintext []byte) (*Envelope, error) {
	if len(key32) != 32 {
		return nil, errors.New("pfcrypto: AES-256-GCM requires a 32-byte key")
	}
	block, err := aes.NewCipher(key32)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	iv := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return nil, err
	}
	sealed := gcm.Seal(nil, iv, plaintext, nil)
	return &Envelope{
		V:   1,
		Alg: "A256GCM",
		KID: kid,
		IV:  base64.StdEncoding.EncodeToString(iv),
		CT:  base64.StdEncoding.EncodeToString(sealed),
	}, nil
}

// DecryptAESGCM opens an Envelope using a 32-byte key.
func DecryptAESGCM(key32 []byte, env Envelope) ([]byte, error) {
	if len(key32) != 32 {
		return nil, errors.New("pfcrypto: AES-256-GCM requires a 32-byte key")
	}
	iv, err := decodeB64Any(env.IV)
	if err != nil {
		return nil, fmt.Errorf("pfcrypto: invalid iv: %w", err)
	}
	ct, err := decodeB64Any(env.CT)
	if err != nil {
		return nil, fmt.Errorf("pfcrypto: invalid ct: %w", err)
	}
	block, err := aes.NewCipher(key32)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(iv) != gcm.NonceSize() {
		return nil, errors.New("pfcrypto: unexpected iv length")
	}
	return gcm.Open(nil, iv, ct, nil)
}

// DeriveECDHKeys performs P-256 ECDH with peerPubBytes and derives independent 32-byte request & response keys.
func DeriveECDHKeys(priv *ecdh.PrivateKey, peerPubBytes, salt []byte, kid string) (reqKey, resKey []byte, err error) {
	pub, err := ecdh.P256().NewPublicKey(peerPubBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("pfcrypto: invalid P-256 public key: %w", err)
	}
	shared, err := priv.ECDH(pub)
	if err != nil {
		return nil, nil, fmt.Errorf("pfcrypto: ecdh failed: %w", err)
	}
	reqKey, err = HKDFSHA256(shared, salt, []byte("pf-crypto-req:"+kid), 32)
	if err != nil {
		return nil, nil, err
	}
	resKey, err = HKDFSHA256(shared, salt, []byte("pf-crypto-res:"+kid), 32)
	if err != nil {
		return nil, nil, err
	}
	return reqKey, resKey, nil
}

func decodeB64Any(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}

// Config configures the Gin bi-directional encryption middleware.
type Config struct {
	// Secret is the shared master secret (derived via SHA-256/HKDF into 32-byte AES-GCM key).
	Secret string
	// KID identifies the key in response envelopes (default: "psk-v1").
	KID string
	// MaxSkewSeconds enforces anti-replay timestamp freshness when > 0 (default: 300s).
	MaxSkewSeconds int64
	// AlwaysEncryptResponse encrypts all 2xx JSON responses even without Accept-PF-Encrypted: 1.
	AlwaysEncryptResponse bool
}

type bufferedWriter struct {
	gin.ResponseWriter
	buf bytes.Buffer
}

func (w *bufferedWriter) Write(b []byte) (int, error) {
	return w.buf.Write(b)
}

func (w *bufferedWriter) WriteString(s string) (int, error) {
	return w.buf.WriteString(s)
}

// Middleware transparently decrypts X-PF-Encrypted: 1 JSON requests (with timestamp + nonce replay guard)
// and encrypts JSON responses when requested via Accept-PF-Encrypted: 1 or AlwaysEncryptResponse.
func Middleware(cfg Config) gin.HandlerFunc {
	kid := strings.TrimSpace(cfg.KID)
	if kid == "" {
		kid = "psk-v1"
	}
	maxSkew := cfg.MaxSkewSeconds
	if maxSkew <= 0 {
		maxSkew = 300
	}
	keyHash := sha256.Sum256([]byte(cfg.Secret))
	key32 := keyHash[:]

	var (
		nonceMu sync.Mutex
		nonces  = map[string]int64{}
	)

	checkNonce := func(nonce string, now int64) bool {
		if nonce == "" {
			return false
		}
		nonceMu.Lock()
		defer nonceMu.Unlock()
		if len(nonces) > 4096 {
			for k, exp := range nonces {
				if exp < now {
					delete(nonces, k)
				}
			}
		}
		if exp, seen := nonces[nonce]; seen && exp >= now {
			return false
		}
		nonces[nonce] = now + maxSkew + 30
		return true
	}

	return func(c *gin.Context) {
		reqEncrypted := strings.TrimSpace(c.GetHeader(HeaderEncrypted)) == "1"
		wantEncResp := cfg.AlwaysEncryptResponse || reqEncrypted || strings.TrimSpace(c.GetHeader(HeaderAcceptEncrypted)) == "1"

		if reqEncrypted && c.Request.Body != nil {
			rawBody, err := io.ReadAll(io.LimitReader(c.Request.Body, 4<<20))
			if err != nil {
				c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "read encrypted body failed"})
				return
			}
			var env Envelope
			if err := json.Unmarshal(rawBody, &env); err != nil {
				c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "invalid encrypted envelope"})
				return
			}
			now := time.Now().Unix()
			if env.TS == 0 || int64(math.Abs(float64(now-env.TS))) > maxSkew {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "encrypted request timestamp expired"})
				return
			}
			if !checkNonce(env.Nonce, now) {
				c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "replay detected"})
				return
			}
			plain, derr := DecryptAESGCM(key32, env)
			if derr != nil {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "decrypt request failed"})
				return
			}
			c.Request.Body = io.NopCloser(bytes.NewReader(plain))
			c.Request.ContentLength = int64(len(plain))
			c.Request.Header.Set("Content-Type", "application/json; charset=utf-8")
		}

		if !wantEncResp {
			c.Next()
			return
		}

		bw := &bufferedWriter{ResponseWriter: c.Writer}
		c.Writer = bw
		c.Next()

		status := bw.Status()
		ct := bw.Header().Get("Content-Type")
		rawOut := bw.buf.Bytes()
		c.Writer = bw.ResponseWriter

		if status >= 200 && status < 300 && strings.Contains(strings.ToLower(ct), "json") && len(rawOut) > 0 {
			if envOut, err := EncryptAESGCM(key32, kid, rawOut); err == nil {
				encoded, _ := json.Marshal(envOut)
				c.Header(HeaderEncrypted, "1")
				c.Header("Content-Type", "application/json; charset=utf-8")
				c.Writer.WriteHeader(status)
				_, _ = c.Writer.Write(encoded)
				return
			}
		}
		c.Writer.WriteHeader(status)
		_, _ = c.Writer.Write(rawOut)
	}
}
