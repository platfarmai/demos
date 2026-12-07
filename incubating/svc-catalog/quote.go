package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Stateless tamper-proof time-limited quote token:
//
//	q1.<base64url(JSON claims)>.<base64url(HMAC-SHA256(secret, "q1." + claims))>
//
// A client receives this token from POST /api/catalog/public/quote and presents it
// at reservation/checkout time. Signature verification happens strictly before any
// claim payload is decoded or trusted.
const (
	quoteVersion   = "q1"
	maxQuoteLength = 2048
	minSecretBytes = 32
)

var (
	errQuoteInvalid = errors.New("quote is malformed or its signature does not match")
	errQuoteExpired = errors.New("quote has expired")
)

type QuoteClaims struct {
	ID              string `json:"id"`
	TenantID        int    `json:"tid"`
	StoreKey        string `json:"store"`
	ProductID       int64  `json:"pid"`
	ProductSlug     string `json:"slug"`
	ProductName     string `json:"product"`
	VariantID       int64  `json:"vid"`
	SKUKey          string `json:"sku"`
	VariantName     string `json:"variant"`
	Amount          int64  `json:"amount"`
	Currency        string `json:"currency"`
	UnitPriceMicros int64  `json:"unitPriceMicros"`
	SubtotalCents   int64  `json:"subtotalCents"`
	DiscountBps     int    `json:"discountBps"`
	DiscountCents   int64  `json:"discountCents"`
	TotalCents      int64  `json:"totalCents"`
	IssuedAt        int64  `json:"iat"`
	ExpiresAt       int64  `json:"exp"`
}

type quoteSigner struct {
	secret []byte
	ttl    time.Duration
	now    func() time.Time
}

func newQuoteSigner(secret string, ttl time.Duration) (*quoteSigner, error) {
	if len(secret) < minSecretBytes {
		return nil, errors.New("quote secret must be at least 32 bytes")
	}
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return &quoteSigner{secret: []byte(secret), ttl: ttl, now: time.Now}, nil
}

func newQuoteID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "q_" + hex.EncodeToString(b)
}

func (q *quoteSigner) mac(signingInput string) []byte {
	h := hmac.New(sha256.New, q.secret)
	h.Write([]byte(signingInput))
	return h.Sum(nil)
}

// issue stamps id, iat and exp on the claims and returns the signed token.
func (q *quoteSigner) issue(c *QuoteClaims) (string, error) {
	now := q.now()
	c.ID = newQuoteID()
	c.IssuedAt = now.Unix()
	c.ExpiresAt = now.Add(q.ttl).Unix()
	return q.sign(*c)
}

func (q *quoteSigner) sign(c QuoteClaims) (string, error) {
	payload, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	input := quoteVersion + "." + base64.RawURLEncoding.EncodeToString(payload)
	return input + "." + base64.RawURLEncoding.EncodeToString(q.mac(input)), nil
}

// verify checks HMAC-SHA256 signature first before decoding or trusting any claim.
func (q *quoteSigner) verify(token string) (*QuoteClaims, error) {
	if len(token) == 0 || len(token) > maxQuoteLength {
		return nil, errQuoteInvalid
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != quoteVersion {
		return nil, errQuoteInvalid
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(sig, q.mac(parts[0]+"."+parts[1])) {
		return nil, errQuoteInvalid
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errQuoteInvalid
	}
	var c QuoteClaims
	if err := json.Unmarshal(payload, &c); err != nil {
		return nil, errQuoteInvalid
	}
	if c.ID == "" || c.TenantID < 1 || c.StoreKey == "" || c.ProductID < 1 || c.VariantID < 1 ||
		c.Amount < 1 || c.TotalCents < 1 ||
		c.TotalCents != c.SubtotalCents-c.DiscountCents ||
		c.ExpiresAt <= c.IssuedAt {
		return nil, errQuoteInvalid
	}
	if q.now().Unix() >= c.ExpiresAt {
		return nil, errQuoteExpired
	}
	return &c, nil
}
