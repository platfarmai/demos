package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"regexp"
	"strings"

	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pfcrypto"
	"golang.org/x/crypto/sha3"
)

const (
	// e2eeHKDFInfo binds HKDF-SHA256 derived AES-256-GCM keys to PlatFarm NFTMail v1 envelopes.
	// Identical in Go (crypto/ecdh + HKDFSHA256) and Browser WebCrypto (window.crypto.subtle).
	e2eeHKDFInfo = "platfarm-nftmail-e2ee-v1"

	// s3OffloadThresholdBytes automatically offloads ciphertext envelopes > 4 KB to svc-file (S3/MinIO).
	s3OffloadThresholdBytes = 4096
)

var evmAddrRE = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)

// SealedEnvelope represents an E2EE P-256 + HKDF-SHA256 + AES-256-GCM message envelope.
type SealedEnvelope struct {
	EncryptionMode  string `json:"encryptionMode"`
	EphemeralPubKey string `json:"ephemeralPubKey"`
	IVHex           string `json:"ivHex"`
	Ciphertext      string `json:"ciphertext"`
	AADHex          string `json:"aadHex,omitempty"`
}

// GenerateP256KeyPair creates a fresh non-custodial ECDH P-256 keypair (Base64 SPKI public + Base64 PKCS#8 private).
func GenerateP256KeyPair() (pubSPKIB64 string, privPKCS8B64 string, err error) {
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	pubDER, err := x509.MarshalPKIXPublicKey(priv.PublicKey())
	if err != nil {
		return "", "", err
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(pubDER), base64.StdEncoding.EncodeToString(privDER), nil
}

// ParseP256PublicKey parses PEM, Base64/Hex SPKI DER, or Base64/Hex 65-byte uncompressed P-256 public keys,
// returning both *ecdh.PublicKey and canonical Base64 SPKI DER for WebCrypto interoperability.
func ParseP256PublicKey(raw string) (*ecdh.PublicKey, string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, "", errors.New("empty P-256 public key")
	}

	var candidateBytes []byte
	if strings.HasPrefix(s, "-----BEGIN") {
		block, _ := pem.Decode([]byte(s))
		if block == nil {
			return nil, "", errors.New("invalid PEM public key")
		}
		candidateBytes = block.Bytes
	} else {
		trimmedHex := strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
		if b, err := decodeBase64Flexible(s); err == nil && len(b) >= 64 {
			candidateBytes = b
		} else if b, err := hex.DecodeString(trimmedHex); err == nil && len(b) >= 64 {
			candidateBytes = b
		} else {
			return nil, "", errors.New("invalid P-256 public key encoding (expected SPKI base64/hex or uncompressed SEC1 point)")
		}
	}

	var ecdhPub *ecdh.PublicKey
	if parsed, err := x509.ParsePKIXPublicKey(candidateBytes); err == nil {
		switch k := parsed.(type) {
		case *ecdsa.PublicKey:
			p, cErr := k.ECDH()
			if cErr != nil {
				return nil, "", fmt.Errorf("convert ecdsa public key to ecdh: %w", cErr)
			}
			if p.Curve() != ecdh.P256() {
				return nil, "", errors.New("public key must use P-256 curve")
			}
			ecdhPub = p
		case *ecdh.PublicKey:
			if k.Curve() != ecdh.P256() {
				return nil, "", errors.New("public key must use P-256 curve")
			}
			ecdhPub = k
		default:
			return nil, "", errors.New("unsupported SPKI public key algorithm (expected P-256)")
		}
	} else if p, rawErr := ecdh.P256().NewPublicKey(candidateBytes); rawErr == nil {
		ecdhPub = p
	} else {
		return nil, "", errors.New("invalid P-256 SPKI or uncompressed public key bytes")
	}

	spkiDER, err := x509.MarshalPKIXPublicKey(ecdhPub)
	if err != nil {
		return nil, "", err
	}
	return ecdhPub, base64.StdEncoding.EncodeToString(spkiDER), nil
}

// ParseP256PrivateKey parses PEM, Base64/Hex PKCS#8 DER, or Base64/Hex 32-byte raw P-256 private keys.
func ParseP256PrivateKey(raw string) (*ecdh.PrivateKey, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("empty P-256 private key")
	}

	var b []byte
	if strings.HasPrefix(s, "-----BEGIN") {
		block, _ := pem.Decode([]byte(s))
		if block == nil {
			return nil, errors.New("invalid PEM private key")
		}
		b = block.Bytes
	} else {
		trimmedHex := strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
		if dec, err := decodeBase64Flexible(s); err == nil && len(dec) >= 32 {
			b = dec
		} else if dec, err := hex.DecodeString(trimmedHex); err == nil && len(dec) >= 32 {
			b = dec
		} else {
			return nil, errors.New("invalid P-256 private key encoding")
		}
	}

	if parsed, err := x509.ParsePKCS8PrivateKey(b); err == nil {
		switch k := parsed.(type) {
		case *ecdsa.PrivateKey:
			p, cErr := k.ECDH()
			if cErr != nil {
				return nil, cErr
			}
			if p.Curve() != ecdh.P256() {
				return nil, errors.New("private key must use P-256 curve")
			}
			return p, nil
		case *ecdh.PrivateKey:
			if k.Curve() != ecdh.P256() {
				return nil, errors.New("private key must use P-256 curve")
			}
			return k, nil
		}
	}
	if ecPriv, err := x509.ParseECPrivateKey(b); err == nil {
		p, cErr := ecPriv.ECDH()
		if cErr == nil && p.Curve() == ecdh.P256() {
			return p, nil
		}
	}
	if len(b) == 32 {
		return ecdh.P256().NewPrivateKey(b)
	}
	return nil, errors.New("invalid P-256 private key")
}

// SealEnvelopeForPublicKey encrypts plaintext for recipientPubRaw using ephemeral ECDH P-256 + HKDF-SHA256 + AES-256-GCM.
// Ephemeral private key material exists only in memory for this call and is immediately discarded.
func SealEnvelopeForPublicKey(recipientPubRaw string, plaintext []byte, aad []byte) (*SealedEnvelope, error) {
	recipientPub, _, err := ParseP256PublicKey(recipientPubRaw)
	if err != nil {
		return nil, fmt.Errorf("recipient public key: %w", err)
	}

	ephPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	ephSPKIDER, err := x509.MarshalPKIXPublicKey(ephPriv.PublicKey())
	if err != nil {
		return nil, err
	}

	iv := make([]byte, 12)
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return nil, err
	}

	shared, err := ephPriv.ECDH(recipientPub)
	if err != nil {
		return nil, fmt.Errorf("ecdh derive: %w", err)
	}
	aesKey, err := pfcrypto.HKDFSHA256(shared, iv, []byte(e2eeHKDFInfo), 32)
	if err != nil {
		return nil, err
	}

	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	sealed := gcm.Seal(nil, iv, plaintext, aad)
	out := &SealedEnvelope{
		EncryptionMode:  "e2ee_p256_aesgcm",
		EphemeralPubKey: base64.StdEncoding.EncodeToString(ephSPKIDER),
		IVHex:           hex.EncodeToString(iv),
		Ciphertext:      base64.StdEncoding.EncodeToString(sealed),
	}
	if len(aad) > 0 {
		out.AADHex = hex.EncodeToString(aad)
	}
	return out, nil
}

// OpenEnvelopeWithPrivateKey decrypts an E2EE envelope using the recipient's P-256 private key.
func OpenEnvelopeWithPrivateKey(recipientPrivRaw string, env SealedEnvelope) ([]byte, error) {
	priv, err := ParseP256PrivateKey(recipientPrivRaw)
	if err != nil {
		return nil, err
	}
	ephPub, _, err := ParseP256PublicKey(env.EphemeralPubKey)
	if err != nil {
		return nil, fmt.Errorf("ephemeral public key: %w", err)
	}
	iv, err := decodeIV12(env.IVHex)
	if err != nil {
		return nil, err
	}
	ct, err := decodeCiphertextBytes(env.Ciphertext)
	if err != nil {
		return nil, err
	}
	var aad []byte
	if strings.TrimSpace(env.AADHex) != "" {
		cleanAAD := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(env.AADHex), "0x"), "0X")
		aad, err = hex.DecodeString(cleanAAD)
		if err != nil {
			return nil, fmt.Errorf("invalid aadHex: %w", err)
		}
	}

	shared, err := priv.ECDH(ephPub)
	if err != nil {
		return nil, fmt.Errorf("ecdh derive: %w", err)
	}
	aesKey, err := pfcrypto.HKDFSHA256(shared, iv, []byte(e2eeHKDFInfo), 32)
	if err != nil {
		return nil, err
	}

	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, iv, ct, aad)
}

// VerifyEnvelopeStructure validates client-encrypted E2EE fields without knowing the private key or plaintext.
func VerifyEnvelopeStructure(ephemeralPubKey, ivRaw, ciphertextRaw string) (normEphSPKI, normIVHex, normCTB64 string, ctByteLen int, err error) {
	_, normEphSPKI, err = ParseP256PublicKey(ephemeralPubKey)
	if err != nil {
		return "", "", "", 0, fmt.Errorf("invalid ephemeralPubKey: %w", err)
	}
	ivBytes, err := decodeIV12(ivRaw)
	if err != nil {
		return "", "", "", 0, err
	}
	ctBytes, err := decodeCiphertextBytes(ciphertextRaw)
	if err != nil {
		return "", "", "", 0, err
	}
	return normEphSPKI, hex.EncodeToString(ivBytes), base64.StdEncoding.EncodeToString(ctBytes), len(ctBytes), nil
}

func decodeIV12(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	cleanHex := strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
	if len(cleanHex) == 24 {
		if b, err := hex.DecodeString(cleanHex); err == nil && len(b) == 12 {
			return b, nil
		}
	}
	if b, err := decodeBase64Flexible(s); err == nil && len(b) == 12 {
		return b, nil
	}
	return nil, errors.New("invalid AES-GCM IV (expected 12 bytes / 24 hex chars)")
}

func decodeCiphertextBytes(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("empty ciphertext")
	}
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		if b, err := hex.DecodeString(s[2:]); err == nil && len(b) >= 16 {
			return b, nil
		}
	}
	if b, err := decodeBase64Flexible(s); err == nil && len(b) >= 16 {
		return b, nil
	}
	if b, err := hex.DecodeString(s); err == nil && len(b) >= 16 {
		return b, nil
	}
	return nil, errors.New("invalid AES-GCM ciphertext (must include 16-byte authentication tag)")
}

func decodeBase64Flexible(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	if b, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "=")); err == nil {
		return b, nil
	}
	if b, err := base64.URLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}

// ── svc-file S3/MinIO Ciphertext Offload & Hydration ─────────────────

type offloadedEnvelopeBlob struct {
	MessageUID      string `json:"messageUid"`
	EncryptionMode  string `json:"encryptionMode"`
	EphemeralPubKey string `json:"ephemeralPubKey,omitempty"`
	IVHex           string `json:"ivHex,omitempty"`
	Ciphertext      string `json:"ciphertext"`
	AADHex          string `json:"aadHex,omitempty"`
}

func maybeOffloadMessageBody(ctx context.Context, pfc *pfclient.Client, msg *MailMessage, forceOffload bool) {
	if pfc == nil || msg == nil || msg.CiphertextInline == "" {
		return
	}
	if !forceOffload && len(msg.CiphertextInline) <= s3OffloadThresholdBytes {
		return
	}
	blob := offloadedEnvelopeBlob{
		MessageUID:      msg.MessageUID,
		EncryptionMode:  msg.EncryptionMode,
		EphemeralPubKey: msg.EphemeralPubKey,
		IVHex:           msg.IVHex,
		Ciphertext:      msg.CiphertextInline,
		AADHex:          msg.AADHex,
	}
	data, err := json.Marshal(blob)
	if err != nil {
		return
	}
	filename := fmt.Sprintf("nftmail-%s.json", msg.MessageUID)
	ticket, err := pfc.FileUploadBytes(ctx, filename, "application/json", data, "private")
	if err != nil || ticket == nil || ticket.FileID <= 0 {
		// Graceful inline fallback when svc-file is offline in local/unit tests.
		return
	}
	msg.BodyFileID = ticket.FileID
	msg.CiphertextInline = ""
}

func hydrateMessageBody(ctx context.Context, pfc *pfclient.Client, msg *MailMessage) error {
	if msg == nil || msg.BodyFileID <= 0 || msg.CiphertextInline != "" || pfc == nil {
		return nil
	}
	raw, _, err := pfc.FileDownloadBytes(ctx, msg.BodyFileID, 16<<20)
	if err != nil {
		return fmt.Errorf("download offloaded ciphertext file %d: %w", msg.BodyFileID, err)
	}
	var blob offloadedEnvelopeBlob
	if err := json.Unmarshal(raw, &blob); err != nil {
		return fmt.Errorf("decode offloaded ciphertext envelope: %w", err)
	}
	msg.CiphertextInline = blob.Ciphertext
	if msg.EphemeralPubKey == "" {
		msg.EphemeralPubKey = blob.EphemeralPubKey
	}
	if msg.IVHex == "" {
		msg.IVHex = blob.IVHex
	}
	if msg.AADHex == "" {
		msg.AADHex = blob.AADHex
	}
	return nil
}

// ── Pure-Go secp256k1 EIP-191 Recovery & Signer + Solana Ed25519 ─────

var (
	secpP, _    = new(big.Int).SetString("FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEFFFFFC2F", 16)
	secpN, _    = new(big.Int).SetString("FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEBAAEDCE6AF48A03BBFD25E8CD0364141", 16)
	secpHalfN   = new(big.Int).Rsh(secpN, 1)
	secpGx, _   = new(big.Int).SetString("79BE667EF9DCBBAC55A06295CE870B07029BFCDB2DCE28D959F2815B16F81798", 16)
	secpGy, _   = new(big.Int).SetString("483ADA7726A3C4655DA4FBFC0E1108A8FD17B448A68554199C47D08FFB10D4B8", 16)
	secpB       = big.NewInt(7)
	secpSqrtExp = new(big.Int).Rsh(new(big.Int).Add(secpP, big.NewInt(1)), 2)
)

type secpPoint struct {
	x, y *big.Int
}

func secpIsOnCurve(x, y *big.Int) bool {
	if x == nil || y == nil || x.Sign() < 0 || x.Cmp(secpP) >= 0 || y.Sign() < 0 || y.Cmp(secpP) >= 0 {
		return false
	}
	lhs := new(big.Int).Mul(y, y)
	lhs.Mod(lhs, secpP)
	rhs := new(big.Int).Exp(x, big.NewInt(3), secpP)
	rhs.Add(rhs, secpB)
	rhs.Mod(rhs, secpP)
	return lhs.Cmp(rhs) == 0
}

func secpAdd(p1, p2 secpPoint) secpPoint {
	if p1.x == nil {
		return p2
	}
	if p2.x == nil {
		return p1
	}
	if p1.x.Cmp(p2.x) == 0 {
		if p1.y.Cmp(p2.y) != 0 || p1.y.Sign() == 0 {
			return secpPoint{}
		}
		return secpDouble(p1)
	}
	dy := new(big.Int).Sub(p2.y, p1.y)
	dy.Mod(dy, secpP)
	dx := new(big.Int).Sub(p2.x, p1.x)
	dx.Mod(dx, secpP)
	dxInv := new(big.Int).ModInverse(dx, secpP)
	if dxInv == nil {
		return secpPoint{}
	}
	slope := new(big.Int).Mul(dy, dxInv)
	slope.Mod(slope, secpP)

	x3 := new(big.Int).Mul(slope, slope)
	x3.Sub(x3, p1.x)
	x3.Sub(x3, p2.x)
	x3.Mod(x3, secpP)

	y3 := new(big.Int).Sub(p1.x, x3)
	y3.Mul(y3, slope)
	y3.Sub(y3, p1.y)
	y3.Mod(y3, secpP)
	return secpPoint{x: x3, y: y3}
}

func secpDouble(p secpPoint) secpPoint {
	if p.x == nil || p.y.Sign() == 0 {
		return secpPoint{}
	}
	num := new(big.Int).Mul(p.x, p.x)
	num.Mul(num, big.NewInt(3))
	num.Mod(num, secpP)

	den := new(big.Int).Mul(p.y, big.NewInt(2))
	den.Mod(den, secpP)
	denInv := new(big.Int).ModInverse(den, secpP)
	if denInv == nil {
		return secpPoint{}
	}
	slope := new(big.Int).Mul(num, denInv)
	slope.Mod(slope, secpP)

	x3 := new(big.Int).Mul(slope, slope)
	x3.Sub(x3, new(big.Int).Mul(p.x, big.NewInt(2)))
	x3.Mod(x3, secpP)

	y3 := new(big.Int).Sub(p.x, x3)
	y3.Mul(y3, slope)
	y3.Sub(y3, p.y)
	y3.Mod(y3, secpP)
	return secpPoint{x: x3, y: y3}
}

func secpScalarMult(p secpPoint, k *big.Int) secpPoint {
	if p.x == nil || k.Sign() <= 0 {
		return secpPoint{}
	}
	res := secpPoint{}
	addend := p
	for i := 0; i < k.BitLen(); i++ {
		if k.Bit(i) == 1 {
			res = secpAdd(res, addend)
		}
		addend = secpDouble(addend)
	}
	return res
}

func keccak256(data ...[]byte) []byte {
	h := sha3.NewLegacyKeccak256()
	for _, b := range data {
		_, _ = h.Write(b)
	}
	return h.Sum(nil)
}

func eip191PersonalHash(message []byte) []byte {
	prefix := fmt.Sprintf("\x19Ethereum Signed Message:\n%d", len(message))
	return keccak256([]byte(prefix), message)
}

func eip55Checksum(addr string) (string, error) {
	trimmed := strings.TrimSpace(addr)
	if !evmAddrRE.MatchString(trimmed) {
		return "", errors.New("invalid EVM 0x address")
	}
	lowerHex := strings.ToLower(trimmed[2:])
	hashHex := hex.EncodeToString(keccak256([]byte(lowerHex)))
	var out strings.Builder
	out.WriteString("0x")
	for i := 0; i < 40; i++ {
		ch := lowerHex[i]
		if ch >= 'a' && ch <= 'f' && hashHex[i] >= '8' {
			out.WriteByte(ch - ('a' - 'A'))
		} else {
			out.WriteByte(ch)
		}
	}
	return out.String(), nil
}

// recoverEVMPersonalSignAddress verifies a 65-byte Ethereum personal_sign signature and returns lowercase 0x address.
func recoverEVMPersonalSignAddress(message []byte, sigHex string) (string, error) {
	cleanSig := strings.TrimPrefix(strings.TrimSpace(sigHex), "0x")
	cleanSig = strings.TrimPrefix(cleanSig, "0X")
	sig, err := hex.DecodeString(cleanSig)
	if err != nil || len(sig) != 65 {
		return "", errors.New("invalid 65-byte EVM signature hex")
	}

	r := new(big.Int).SetBytes(sig[0:32])
	s := new(big.Int).SetBytes(sig[32:64])
	v := int(sig[64])
	if v >= 27 {
		v -= 27
	}
	if v < 0 || v > 3 {
		return "", errors.New("invalid recovery id v")
	}
	if r.Sign() <= 0 || r.Cmp(secpN) >= 0 || s.Sign() <= 0 || s.Cmp(secpHalfN) > 0 {
		return "", errors.New("signature r/s out of EIP-2 bounds")
	}

	rx := new(big.Int).Set(r)
	if v >= 2 {
		rx.Add(rx, secpN)
	}
	if rx.Cmp(secpP) >= 0 {
		return "", errors.New("invalid R.x coordinate")
	}
	ySq := new(big.Int).Exp(rx, big.NewInt(3), secpP)
	ySq.Add(ySq, secpB)
	ySq.Mod(ySq, secpP)
	ry := new(big.Int).Exp(ySq, secpSqrtExp, secpP)
	if !secpIsOnCurve(rx, ry) {
		return "", errors.New("R is not on secp256k1 curve")
	}
	if ry.Bit(0) != uint(v&1) {
		ry.Sub(secpP, ry)
	}

	rInv := new(big.Int).ModInverse(r, secpN)
	if rInv == nil {
		return "", errors.New("non-invertible r")
	}
	e := new(big.Int).SetBytes(eip191PersonalHash(message))
	e.Mod(e, secpN)

	negE := new(big.Int).Sub(secpN, e)
	negE.Mod(negE, secpN)
	u1 := new(big.Int).Mul(negE, rInv)
	u1.Mod(u1, secpN)
	u2 := new(big.Int).Mul(s, rInv)
	u2.Mod(u2, secpN)

	p1 := secpScalarMult(secpPoint{x: secpGx, y: secpGy}, u1)
	p2 := secpScalarMult(secpPoint{x: rx, y: ry}, u2)
	q := secpAdd(p1, p2)
	if q.x == nil || !secpIsOnCurve(q.x, q.y) {
		return "", errors.New("failed to recover valid public key")
	}

	pubUncompressed := make([]byte, 64)
	qxBytes := q.x.Bytes()
	qyBytes := q.y.Bytes()
	copy(pubUncompressed[32-len(qxBytes):32], qxBytes)
	copy(pubUncompressed[64-len(qyBytes):64], qyBytes)

	addrBytes := keccak256(pubUncompressed)[12:]
	return "0x" + hex.EncodeToString(addrBytes), nil
}

// signEVMPersonalMessage signs message with a 32-byte secp256k1 private key per EIP-191 (used in tests/sandbox).
func signEVMPersonalMessage(privKeyHex string, message []byte) (sigHex string, addrLower string, err error) {
	clean := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(privKeyHex), "0x"), "0X")
	privBytes, err := hex.DecodeString(clean)
	if err != nil || len(privBytes) != 32 {
		return "", "", errors.New("invalid 32-byte secp256k1 private key hex")
	}
	d := new(big.Int).SetBytes(privBytes)
	if d.Sign() <= 0 || d.Cmp(secpN) >= 0 {
		return "", "", errors.New("private key out of secp256k1 range")
	}

	pub := secpScalarMult(secpPoint{x: secpGx, y: secpGy}, d)
	pubUncompressed := make([]byte, 64)
	px, py := pub.x.Bytes(), pub.y.Bytes()
	copy(pubUncompressed[32-len(px):32], px)
	copy(pubUncompressed[64-len(py):64], py)
	addrLower = "0x" + hex.EncodeToString(keccak256(pubUncompressed)[12:])

	e := new(big.Int).SetBytes(eip191PersonalHash(message))
	e.Mod(e, secpN)

	for {
		kBytes := make([]byte, 32)
		if _, err := io.ReadFull(rand.Reader, kBytes); err != nil {
			return "", "", err
		}
		k := new(big.Int).SetBytes(kBytes)
		k.Mod(k, new(big.Int).Sub(secpN, big.NewInt(1)))
		k.Add(k, big.NewInt(1))

		rPt := secpScalarMult(secpPoint{x: secpGx, y: secpGy}, k)
		if rPt.x == nil {
			continue
		}
		r := new(big.Int).Mod(rPt.x, secpN)
		if r.Sign() == 0 {
			continue
		}
		v := int(rPt.y.Bit(0))
		if rPt.x.Cmp(secpN) >= 0 {
			v |= 2
		}

		kInv := new(big.Int).ModInverse(k, secpN)
		if kInv == nil {
			continue
		}
		s := new(big.Int).Mul(r, d)
		s.Add(s, e)
		s.Mul(s, kInv)
		s.Mod(s, secpN)
		if s.Sign() == 0 {
			continue
		}
		if s.Cmp(secpHalfN) > 0 {
			s.Sub(secpN, s)
			v ^= 1
		}

		sig := make([]byte, 65)
		rb, sb := r.Bytes(), s.Bytes()
		copy(sig[32-len(rb):32], rb)
		copy(sig[64-len(sb):64], sb)
		sig[64] = byte(v + 27)
		return "0x" + hex.EncodeToString(sig), addrLower, nil
	}
}

const b58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

func decodeBase58(input string) ([]byte, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return nil, errors.New("empty base58 string")
	}
	zeros := 0
	for zeros < len(input) && input[zeros] == '1' {
		zeros++
	}
	num := big.NewInt(0)
	radix := big.NewInt(58)
	for i := 0; i < len(input); i++ {
		idx := strings.IndexByte(b58Alphabet, input[i])
		if idx < 0 {
			return nil, fmt.Errorf("invalid base58 character %q", input[i])
		}
		num.Mul(num, radix)
		num.Add(num, big.NewInt(int64(idx)))
	}
	raw := num.Bytes()
	out := make([]byte, zeros+len(raw))
	copy(out[zeros:], raw)
	return out, nil
}

func encodeBase58(input []byte) string {
	if len(input) == 0 {
		return ""
	}
	zeros := 0
	for zeros < len(input) && input[zeros] == 0 {
		zeros++
	}
	num := new(big.Int).SetBytes(input)
	radix := big.NewInt(58)
	rem := new(big.Int)
	var chars []byte
	for num.Sign() > 0 {
		num.DivMod(num, radix, rem)
		chars = append(chars, b58Alphabet[rem.Int64()])
	}
	for i := 0; i < zeros; i++ {
		chars = append(chars, '1')
	}
	for i, j := 0, len(chars)-1; i < j; i, j = i+1, j-1 {
		chars[i], chars[j] = chars[j], chars[i]
	}
	return string(chars)
}

func decodeFlexibleSignature64(sigStr string) ([]byte, error) {
	s := strings.TrimSpace(sigStr)
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		if b, err := hex.DecodeString(s[2:]); err == nil && len(b) == 64 {
			return b, nil
		}
	}
	if len(s) == 128 {
		if b, err := hex.DecodeString(s); err == nil && len(b) == 64 {
			return b, nil
		}
	}
	if b, err := decodeBase58(s); err == nil && len(b) == 64 {
		return b, nil
	}
	if b, err := decodeBase64Flexible(s); err == nil && len(b) == 64 {
		return b, nil
	}
	return nil, errors.New("invalid 64-byte Solana Ed25519 signature")
}

func verifySolanaSignMessage(addressB58 string, message []byte, signature string) error {
	pubBytes, err := decodeBase58(addressB58)
	if err != nil || len(pubBytes) != ed25519.PublicKeySize {
		return errors.New("invalid 32-byte Solana public key")
	}
	sigBytes, err := decodeFlexibleSignature64(signature)
	if err != nil {
		return err
	}
	if !ed25519.Verify(ed25519.PublicKey(pubBytes), message, sigBytes) {
		return errors.New("solana ed25519 signature verification failed")
	}
	return nil
}

// normalizeWalletAddress validates and normalizes an EVM (0x + 40 hex) or Solana (32-byte Base58) wallet address.
func normalizeWalletAddress(rawAddr, explicitChainFamily string) (canonicalAddr, displayAddr, chainFamily string, err error) {
	trimmed := strings.TrimSpace(rawAddr)
	cf := strings.ToLower(strings.TrimSpace(explicitChainFamily))
	if cf == "" {
		if strings.HasPrefix(trimmed, "0x") || strings.HasPrefix(trimmed, "0X") {
			cf = "evm"
		} else {
			cf = "solana"
		}
	}
	switch cf {
	case "evm":
		cs, err := eip55Checksum(trimmed)
		if err != nil {
			return "", "", "", errors.New("invalid EVM wallet address (expected 0x + 40 hex chars)")
		}
		return strings.ToLower(cs), cs, "evm", nil
	case "solana":
		pub, err := decodeBase58(trimmed)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			return "", "", "", errors.New("invalid Solana wallet address (expected 32-byte Base58 public key)")
		}
		return trimmed, trimmed, "solana", nil
	default:
		return "", "", "", fmt.Errorf("unsupported chainFamily %q (allowed: evm, solana)", cf)
	}
}

// verifySenderWalletSignature cryptographically verifies EIP-191 personal_sign (EVM) or Ed25519 (Solana) signatures.
func verifySenderWalletSignature(chainFamily, walletAddr string, signedPayload []byte, signature string) error {
	canonical, _, cf, err := normalizeWalletAddress(walletAddr, chainFamily)
	if err != nil {
		return err
	}
	switch cf {
	case "evm":
		recovered, err := recoverEVMPersonalSignAddress(signedPayload, signature)
		if err != nil {
			return fmt.Errorf("EVM signature verification failed: %w", err)
		}
		if subtle.ConstantTimeCompare([]byte(strings.ToLower(recovered)), []byte(strings.ToLower(canonical))) != 1 {
			return errors.New("recovered EVM signer does not match sender wallet")
		}
		return nil
	case "solana":
		return verifySolanaSignMessage(canonical, signedPayload, signature)
	default:
		return errors.New("unsupported signature chain family")
	}
}

func buildCanonicalMailSignPayload(fromWallet, toHandle, subject, ciphertextHash string) string {
	return fmt.Sprintf("PlatFarm NFTMail Dispatch\nFrom: %s\nTo: %s\nSubject: %s\nBodySHA256: %s",
		strings.TrimSpace(fromWallet),
		strings.TrimSpace(toHandle),
		strings.TrimSpace(subject),
		strings.TrimSpace(ciphertextHash),
	)
}
