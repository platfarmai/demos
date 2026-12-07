// Package pfcrypto provides PlatFarm's zero-dependency bi-directional API payload encryption
// toolkit (RFC 5869 HKDF-SHA256 + ECDH P-256 + AES-256-GCM + anti-replay Gin middleware),
// wire-compatible with sdk/js/pf-crypto.js and Browser WebCrypto (window.crypto.subtle).
package pfcrypto

import (
	"bufio"
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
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
//
// Architectural default ("North-South Encrypted × East-West Plaintext"):
//   - Public/external client traffic arriving through Kong (:18000) is decrypted/encrypted on demand
//     (X-PF-Encrypted: 1 / Accept-PF-Encrypted: 1) or enforced via RequireExternalEncryption.
//   - Internal microservice-to-microservice calls inside core-net (no X-Forwarded-* headers + private/loopback peer,
//     or carrying an RS256-verified pf-auth JWT with tokenType="service") automatically bypass forced encryption
//     and response buffering with zero CPU or memory overhead unless DisableInternalBypass is set.
type Config struct {
	// Secret is the shared master secret (derived via SHA-256 into 32-byte AES-GCM key).
	Secret string
	// KID identifies the key in response envelopes (default: "psk-v1").
	KID string
	// MaxSkewSeconds enforces anti-replay timestamp freshness when > 0 (default: 300s).
	MaxSkewSeconds int64
	// AlwaysEncryptResponse encrypts 2xx JSON responses for external callers even without Accept-PF-Encrypted: 1.
	// Internal East-West calls still stay plaintext unless DisableInternalBypass is true or Accept-PF-Encrypted: 1 is sent.
	AlwaysEncryptResponse bool
	// RequireExternalEncryption enforces X-PF-Encrypted: 1 (with timestamp + nonce anti-replay) on external
	// mutating/body requests and encrypts external JSON responses, while letting internal East-West calls
	// pass through in plaintext at native speed.
	RequireExternalEncryption bool
	// DisableInternalBypass forces AlwaysEncryptResponse / RequireExternalEncryption onto internal East-West calls too.
	DisableInternalBypass bool
	// ExemptPaths lists exact paths or path prefixes (in addition to /healthz, /readyz, /metrics) that stay plaintext.
	ExemptPaths []string
	// ServiceTokenPublicKey optionally provides the RS256 public key to verify internal tokenType="service" JWTs.
	// When nil, Middleware lazily attempts to load JWT_PUBLIC_KEY_FILE (or /pf/jwt.pub).
	ServiceTokenPublicKey *rsa.PublicKey
}

const (
	maxNonceLength  = 128
	maxNonceEntries = 16384
)

type bufferedWriter struct {
	gin.ResponseWriter
	buf         bytes.Buffer
	statusCode  int
	wroteHeader bool
	passthrough bool
}

func (w *bufferedWriter) isStreaming() bool {
	if w.passthrough {
		return true
	}
	if strings.Contains(strings.ToLower(w.Header().Get("Content-Type")), "text/event-stream") {
		w.passthrough = true
		return true
	}
	return false
}

func (w *bufferedWriter) WriteHeader(code int) {
	if w.isStreaming() {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.statusCode = code
	w.wroteHeader = true
}

func (w *bufferedWriter) WriteHeaderNow() {
	if w.isStreaming() {
		w.ResponseWriter.WriteHeaderNow()
	}
}

func (w *bufferedWriter) Status() int {
	if w.passthrough {
		return w.ResponseWriter.Status()
	}
	if w.wroteHeader {
		return w.statusCode
	}
	return w.ResponseWriter.Status()
}

func (w *bufferedWriter) Size() int {
	if w.passthrough {
		return w.ResponseWriter.Size()
	}
	return w.buf.Len()
}

func (w *bufferedWriter) Write(b []byte) (int, error) {
	if w.isStreaming() {
		if w.wroteHeader {
			w.wroteHeader = false
			w.ResponseWriter.WriteHeader(w.statusCode)
		}
		return w.ResponseWriter.Write(b)
	}
	if !w.wroteHeader {
		w.statusCode = http.StatusOK
		w.wroteHeader = true
	}
	return w.buf.Write(b)
}

func (w *bufferedWriter) WriteString(s string) (int, error) {
	if w.isStreaming() {
		if w.wroteHeader {
			w.wroteHeader = false
			w.ResponseWriter.WriteHeader(w.statusCode)
		}
		return w.ResponseWriter.WriteString(s)
	}
	if !w.wroteHeader {
		w.statusCode = http.StatusOK
		w.wroteHeader = true
	}
	return w.buf.WriteString(s)
}

// Unwrap exposes the underlying http.ResponseWriter for http.ResponseController.
func (w *bufferedWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *bufferedWriter) Flush() {
	if w.isStreaming() {
		w.ResponseWriter.Flush()
	}
}

func (w *bufferedWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.passthrough = true
	return w.ResponseWriter.Hijack()
}

type serviceKeyRing struct {
	current *rsa.PublicKey
	byKID   map[string]*rsa.PublicKey
}

func parseRSAPublicKeyPEM(raw []byte) *rsa.PublicKey {
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil
	}
	if pubAny, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
		if pk, ok := pubAny.(*rsa.PublicKey); ok {
			return pk
		}
	}
	if pk, err := x509.ParsePKCS1PublicKey(block.Bytes); err == nil {
		return pk
	}
	return nil
}

func loadServiceRSAPublicKey(explicit *rsa.PublicKey) *rsa.PublicKey {
	if explicit != nil {
		return explicit
	}
	path := strings.TrimSpace(os.Getenv("JWT_PUBLIC_KEY_FILE"))
	if path == "" {
		path = "/pf/jwt.pub"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return parseRSAPublicKeyPEM(raw)
}

func loadServiceRSAPublicKeys(explicit *rsa.PublicKey) serviceKeyRing {
	ring := serviceKeyRing{
		current: loadServiceRSAPublicKey(explicit),
		byKID:   map[string]*rsa.PublicKey{},
	}
	if dir := strings.TrimSpace(os.Getenv("JWT_EXTRA_PUB_DIR")); dir != "" {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".pub") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				continue
			}
			if pk := parseRSAPublicKeyPEM(raw); pk != nil {
				ring.byKID[strings.TrimSuffix(e.Name(), ".pub")] = pk
			}
		}
	}
	return ring
}

func isVerifiedServiceToken(authHeader string, ring serviceKeyRing, now int64) bool {
	if (ring.current == nil && len(ring.byKID) == 0) || !strings.HasPrefix(authHeader, "Bearer ") {
		return false
	}
	tok := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return false
	}
	hdrJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return false
	}
	var hdr struct {
		Alg string `json:"alg"`
		KID string `json:"kid"`
	}
	if json.Unmarshal(hdrJSON, &hdr) != nil || hdr.Alg != "RS256" {
		return false
	}
	pub := ring.current
	if hdr.KID != "" {
		if rotated := ring.byKID[hdr.KID]; rotated != nil {
			pub = rotated
		}
	}
	if pub == nil {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig) != nil {
		return false
	}
	payJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	var claims struct {
		Iss       string `json:"iss"`
		TokenType string `json:"tokenType"`
		Exp       int64  `json:"exp"`
	}
	if json.Unmarshal(payJSON, &claims) != nil {
		return false
	}
	if claims.Iss != "pf-auth" || claims.TokenType != "service" {
		return false
	}
	if claims.Exp > 0 && claims.Exp < now-5 {
		return false
	}
	return true
}

func isDirectPrivatePeer(r *http.Request) bool {
	if r == nil {
		return false
	}
	// Any proxy/gateway ingress header indicates North-South traffic entering through Kong / reverse proxy.
	for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-IP", "Forwarded"} {
		if strings.TrimSpace(r.Header.Get(h)) != "" {
			return false
		}
	}
	host := strings.TrimSpace(r.RemoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if idx := strings.IndexByte(host, '%'); idx >= 0 {
		host = host[:idx]
	}
	addr, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil || !addr.IsValid() {
		return false
	}
	return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast()
}

// IsInternalEastWestRequest reports whether c originates from an internal microservice call:
// either a direct private/loopback connection inside core-net without gateway X-Forwarded-* headers,
// or a call authenticated by an RS256-verified pf-auth service JWT (tokenType="service").
func IsInternalEastWestRequest(c *gin.Context, pub *rsa.PublicKey) bool {
	return isInternalEastWestWithRing(c, loadServiceRSAPublicKeys(pub))
}

func isInternalEastWestWithRing(c *gin.Context, ring serviceKeyRing) bool {
	if c == nil {
		return false
	}
	if isDirectPrivatePeer(c.Request) {
		return true
	}
	return isVerifiedServiceToken(c.GetHeader("Authorization"), ring, time.Now().Unix())
}

func isExemptPath(reqPath string, extra []string) bool {
	switch reqPath {
	case "/healthz", "/readyz", "/metrics":
		return true
	}
	for _, p := range extra {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if reqPath == p {
			return true
		}
		prefix := strings.TrimRight(p, "/") + "/"
		if prefix != "/" && strings.HasPrefix(reqPath, prefix) {
			return true
		}
	}
	return false
}

// Middleware transparently decrypts X-PF-Encrypted: 1 JSON requests (with timestamp + nonce replay guard)
// and encrypts JSON responses for external callers, while keeping internal East-West microservice calls
// on a zero-overhead plaintext fast path by default.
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
	serviceRing := loadServiceRSAPublicKeys(cfg.ServiceTokenPublicKey)

	var (
		nonceMu sync.Mutex
		nonces  = map[string]int64{}
	)

	checkNonce := func(nonce string, now int64) bool {
		if nonce == "" || len(nonce) > maxNonceLength {
			return false
		}
		nonceMu.Lock()
		defer nonceMu.Unlock()
		if exp, seen := nonces[nonce]; seen && exp >= now {
			return false
		}
		if _, exists := nonces[nonce]; !exists && len(nonces) >= maxNonceEntries {
			for k, exp := range nonces {
				if exp < now {
					delete(nonces, k)
				}
			}
			for len(nonces) >= maxNonceEntries {
				var oldestKey string
				var oldestExp int64 = math.MaxInt64
				for k, exp := range nonces {
					if exp < oldestExp {
						oldestExp = exp
						oldestKey = k
					}
				}
				if oldestKey == "" {
					break
				}
				delete(nonces, oldestKey)
			}
		}
		nonces[nonce] = now + maxSkew + 30
		return true
	}

	return func(c *gin.Context) {
		reqEncrypted := strings.TrimSpace(c.GetHeader(HeaderEncrypted)) == "1"
		explicitAcceptEnc := strings.TrimSpace(c.GetHeader(HeaderAcceptEncrypted)) == "1"

		if !reqEncrypted {
			if isExemptPath(c.Request.URL.Path, cfg.ExemptPaths) {
				c.Next()
				return
			}
			isInternal := !cfg.DisableInternalBypass && isInternalEastWestWithRing(c, serviceRing)
			if isInternal && !explicitAcceptEnc {
				// East-West internal plaintext fast path: zero buffering, zero AES-GCM CPU cost.
				c.Set("pf_crypto_internal_bypass", true)
				c.Next()
				return
			}
			if !isInternal && cfg.RequireExternalEncryption {
				m := c.Request.Method
				hasBodyOrMutating := c.Request.ContentLength > 0 ||
					m == http.MethodPost || m == http.MethodPut || m == http.MethodPatch || m == http.MethodDelete
				if hasBodyOrMutating {
					c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
						"error": "external API requires encrypted envelope (X-PF-Encrypted: 1)",
					})
					return
				}
			}
		}

		wantEncResp := cfg.AlwaysEncryptResponse || cfg.RequireExternalEncryption || reqEncrypted || explicitAcceptEnc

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
			if len(env.Nonce) > maxNonceLength {
				c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "nonce exceeds maximum length"})
				return
			}
			now := time.Now().Unix()
			if env.TS == 0 || int64(math.Abs(float64(now-env.TS))) > maxSkew {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "encrypted request timestamp expired"})
				return
			}
			// Verify authenticated AES-256-GCM tag BEFORE recording nonce so forged envelopes never allocate memory in nonces!
			plain, derr := DecryptAESGCM(key32, env)
			if derr != nil {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "decrypt request failed"})
				return
			}
			if !checkNonce(env.Nonce, now) {
				c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "replay detected"})
				return
			}
			c.Request.Body = io.NopCloser(bytes.NewReader(plain))
			c.Request.ContentLength = int64(len(plain))
			c.Request.Header.Set("Content-Type", "application/json; charset=utf-8")
		}

		if !wantEncResp ||
			strings.EqualFold(strings.TrimSpace(c.GetHeader("Upgrade")), "websocket") ||
			strings.Contains(strings.ToLower(c.GetHeader("Accept")), "text/event-stream") {
			c.Next()
			return
		}

		bw := &bufferedWriter{ResponseWriter: c.Writer, statusCode: http.StatusOK}
		c.Writer = bw
		c.Next()

		c.Writer = bw.ResponseWriter
		if bw.passthrough {
			return
		}

		status := bw.Status()
		ct := bw.Header().Get("Content-Type")
		rawOut := bw.buf.Bytes()

		if strings.Contains(strings.ToLower(ct), "text/event-stream") {
			c.Writer.WriteHeader(status)
			_, _ = c.Writer.Write(rawOut)
			return
		}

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
