package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/crypto/sha3"
)

const (
	eip712DomainName    = "PlatFarmDEX"
	eip712DomainVersion = "1"
	zeroEVMAddress      = "0x0000000000000000000000000000000000000000"
	zeroSolanaAddress   = "11111111111111111111111111111111"

	defaultEVMVerifyingContract   = "0xDef1C0ded9bec7F1a1670819833240f027b25EfF"
	defaultSolanaSettlementProgID = "DeXSettle1111111111111111111111111111111111"

	eip712DomainTypeStr = "EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"
	eip712OrderTypeStr  = "DexOrder(address maker,address taker,bytes32 assetKindHash,address sellToken,uint256 sellTokenId,uint256 sellAmount,address buyToken,uint256 buyAmount,uint256 salt,uint256 expiry,uint256 feeBps)"

	fulfillOrderSigStr       = "fulfillOrder(bytes32,address,address,address,uint256,uint256,address,uint256,uint256,uint256,uint256,bytes)"
	swapExactTokensForTokSig = "swapExactTokensForTokens(uint256,uint256,address[],address,uint256)"
)

var (
	evmAddrRE = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)
	maxUint256 = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))

	secpP, _    = new(big.Int).SetString("FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEFFFFFC2F", 16)
	secpN, _    = new(big.Int).SetString("FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEBAAEDCE6AF48A03BBFD25E8CD0364141", 16)
	secpHalfN   = new(big.Int).Rsh(secpN, 1)
	secpGx, _   = new(big.Int).SetString("79BE667EF9DCBBAC55A06295CE870B07029BFCDB2DCE28D959F2815B16F81798", 16)
	secpGy, _   = new(big.Int).SetString("483ADA7726A3C4655DA4FBFC0E1108A8FD17B448A68554199C47D08FFB10D4B8", 16)
	secpB       = big.NewInt(7)
	secpSqrtExp = new(big.Int).Rsh(new(big.Int).Add(secpP, big.NewInt(1)), 2) // (P + 1) / 4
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
	if p.x == nil || k == nil || k.Sign() <= 0 {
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

func equalAddress(chain, a, b string) bool {
	if strings.EqualFold(chain, "solana") {
		return subtle.ConstantTimeCompare([]byte(strings.TrimSpace(a)), []byte(strings.TrimSpace(b))) == 1
	}
	al := strings.ToLower(strings.TrimSpace(a))
	bl := strings.ToLower(strings.TrimSpace(b))
	return subtle.ConstantTimeCompare([]byte(al), []byte(bl)) == 1
}

func isZeroTakerAddress(chain, addr string) bool {
	t := strings.TrimSpace(addr)
	if t == "" {
		return true
	}
	if strings.EqualFold(chain, "solana") {
		return t == zeroSolanaAddress || strings.EqualFold(t, zeroEVMAddress)
	}
	return strings.EqualFold(t, zeroEVMAddress)
}

func decodeSignatureBytes65(sigHex string) ([]byte, error) {
	clean := strings.TrimSpace(sigHex)
	clean = strings.TrimPrefix(clean, "0x")
	clean = strings.TrimPrefix(clean, "0X")
	sig, err := hex.DecodeString(clean)
	if err != nil || len(sig) != 65 {
		return nil, errors.New("invalid 65-byte EVM signature hex")
	}
	return sig, nil
}

// recoverAddressFromDigest recovers an EIP-55 EVM address from a 32-byte digest (e.g. EIP-712 or EIP-191)
// and a 65-byte r||s||v signature, strictly enforcing EIP-2 low-s canonical bounds.
func recoverAddressFromDigest(digest32 []byte, sigHex string) (string, error) {
	if len(digest32) != 32 {
		return "", errors.New("digest must be 32 bytes")
	}
	sig, err := decodeSignatureBytes65(sigHex)
	if err != nil {
		return "", err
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
	// EIP-2 anti-malleability: 0 < r < N and 0 < s <= N/2
	if r.Sign() <= 0 || r.Cmp(secpN) >= 0 || s.Sign() <= 0 || s.Cmp(secpHalfN) > 0 {
		return "", errors.New("signature r/s out of EIP-2 canonical bounds")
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
	e := new(big.Int).SetBytes(digest32)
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
		return "", errors.New("failed to recover valid secp256k1 public key")
	}

	pubUncompressed := make([]byte, 64)
	qxBytes := q.x.Bytes()
	qyBytes := q.y.Bytes()
	copy(pubUncompressed[32-len(qxBytes):32], qxBytes)
	copy(pubUncompressed[64-len(qyBytes):64], qyBytes)

	addrHex := "0x" + hex.EncodeToString(keccak256(pubUncompressed)[12:])
	return eip55Checksum(addrHex)
}

func recoverEVMPersonalSignAddress(message []byte, sigHex string) (string, error) {
	return recoverAddressFromDigest(eip191PersonalHash(message), sigHex)
}

// deriveEVMAddressFromPrivKey computes the EIP-55 Ethereum address for a secp256k1 private scalar d.
// Used exclusively in cryptographic verification tests; svc-dex never holds user private keys at runtime.
func deriveEVMAddressFromPrivKey(d *big.Int) (string, error) {
	if d == nil || d.Sign() <= 0 || d.Cmp(secpN) >= 0 {
		return "", errors.New("invalid secp256k1 private key")
	}
	q := secpScalarMult(secpPoint{x: secpGx, y: secpGy}, d)
	if q.x == nil || !secpIsOnCurve(q.x, q.y) {
		return "", errors.New("invalid derived public key")
	}
	pub := make([]byte, 64)
	qx := q.x.Bytes()
	qy := q.y.Bytes()
	copy(pub[32-len(qx):32], qx)
	copy(pub[64-len(qy):64], qy)
	return eip55Checksum("0x" + hex.EncodeToString(keccak256(pub)[12:]))
}

// signDigestSecp256k1 produces an EIP-2 canonical 65-byte Ethereum signature (0x + r || s || v, v in {27,28}).
// Used exclusively in unit tests to simulate client-side non-custodial wallet EIP-712 signing.
func signDigestSecp256k1(d *big.Int, digest32 []byte) (string, error) {
	if d == nil || d.Sign() <= 0 || d.Cmp(secpN) >= 0 {
		return "", errors.New("invalid secp256k1 private key")
	}
	if len(digest32) != 32 {
		return "", errors.New("digest must be 32 bytes")
	}
	e := new(big.Int).SetBytes(digest32)
	e.Mod(e, secpN)
	nMinusOne := new(big.Int).Sub(secpN, big.NewInt(1))

	for attempt := 0; attempt < 64; attempt++ {
		kRand, err := rand.Int(rand.Reader, nMinusOne)
		if err != nil {
			return "", err
		}
		k := new(big.Int).Add(kRand, big.NewInt(1))
		pt := secpScalarMult(secpPoint{x: secpGx, y: secpGy}, k)
		if pt.x == nil {
			continue
		}
		r := new(big.Int).Mod(pt.x, secpN)
		if r.Sign() == 0 {
			continue
		}
		recID := int(pt.y.Bit(0))
		if pt.x.Cmp(secpN) >= 0 {
			recID |= 2
		}
		kInv := new(big.Int).ModInverse(k, secpN)
		if kInv == nil {
			continue
		}
		s := new(big.Int).Mul(r, d)
		s.Add(s, e)
		s.Mod(s, secpN)
		s.Mul(s, kInv)
		s.Mod(s, secpN)
		if s.Sign() == 0 {
			continue
		}
		if s.Cmp(secpHalfN) > 0 {
			s.Sub(secpN, s)
			recID ^= 1
		}
		out := make([]byte, 65)
		rBytes := r.Bytes()
		sBytes := s.Bytes()
		copy(out[32-len(rBytes):32], rBytes)
		copy(out[64-len(sBytes):64], sBytes)
		out[64] = byte(27 + recID)
		return "0x" + hex.EncodeToString(out), nil
	}
	return "", errors.New("failed to sign secp256k1 digest")
}

// ── Pure-Go Base58 & Solana Ed25519 Verifier ────────────────────────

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
	if b, err := base64.StdEncoding.DecodeString(s); err == nil && len(b) == 64 {
		return b, nil
	}
	if b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "=")); err == nil && len(b) == 64 {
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

// ── ABI Word Helpers & EIP-712 TypedData Hashing ────────────────────

func abiWordAddress(addr string) ([32]byte, string, error) {
	var word [32]byte
	cs, err := eip55Checksum(addr)
	if err != nil {
		return word, "", err
	}
	raw, err := hex.DecodeString(cs[2:])
	if err != nil || len(raw) != 20 {
		return word, "", errors.New("invalid 20-byte EVM address")
	}
	copy(word[12:], raw)
	return word, cs, nil
}

func parseUint256Big(raw string) (*big.Int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("empty uint256 value")
	}
	n := new(big.Int)
	var ok bool
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		n, ok = n.SetString(s[2:], 16)
	} else {
		n, ok = n.SetString(s, 10)
	}
	if !ok || n.Sign() < 0 || n.Cmp(maxUint256) > 0 {
		return nil, fmt.Errorf("invalid uint256 value %q", raw)
	}
	return n, nil
}

func abiWordBigUint256(n *big.Int) ([32]byte, error) {
	var word [32]byte
	if n == nil || n.Sign() < 0 || n.Cmp(maxUint256) > 0 {
		return word, errors.New("uint256 out of bounds")
	}
	b := n.Bytes()
	copy(word[32-len(b):], b)
	return word, nil
}

func abiWordUint256(raw string) ([32]byte, *big.Int, error) {
	n, err := parseUint256Big(raw)
	if err != nil {
		var zero [32]byte
		return zero, nil, err
	}
	w, err := abiWordBigUint256(n)
	return w, n, err
}

type OrderSignParams struct {
	Chain             string `json:"chain"`
	ChainID           int    `json:"chainId"`
	VerifyingContract string `json:"verifyingContract"`
	Maker             string `json:"maker"`
	Taker             string `json:"taker"`
	AssetKind         string `json:"assetKind"`
	SellToken         string `json:"sellToken"`
	SellSymbol        string `json:"sellSymbol,omitempty"`
	SellTokenID       string `json:"sellTokenId"`
	SellAmount        string `json:"sellAmount"`
	BuyToken          string `json:"buyToken"`
	BuySymbol         string `json:"buySymbol,omitempty"`
	BuyAmount         string `json:"buyAmount"`
	Salt              string `json:"salt"`
	Expiry            int64  `json:"expiry"`
	FeeBps            int    `json:"feeBps"`
}

type EIP712Bundle struct {
	Chain            string         `json:"chain"`
	ChainID          int            `json:"chainId"`
	VerifyingContract string        `json:"verifyingContract"`
	TypedData        map[string]any `json:"typedData,omitempty"`
	SigningMessage   string         `json:"signingMessage,omitempty"`
	AssetKindHashHex string         `json:"assetKindHash"`
	DomainSeparator  string         `json:"domainSeparator"`
	StructHash       string         `json:"structHash"`
	DigestBytes      []byte         `json:"-"`
	DigestHex        string         `json:"digestHex"`
	OrderHash        string         `json:"orderHash"`
	CanonicalOrder   OrderSignParams `json:"canonicalOrder"`
}

func normalizeAssetKind(kind, chain string) (string, error) {
	k := strings.ToLower(strings.TrimSpace(kind))
	if k == "" {
		if strings.EqualFold(chain, "solana") {
			return "spl", nil
		}
		return "erc20", nil
	}
	switch k {
	case "erc20", "erc721", "spl":
		return k, nil
	default:
		return "", fmt.Errorf("unsupported assetKind %q (expected erc20, erc721, or spl)", kind)
	}
}

// buildOrderSigningBundle constructs the deterministic EIP-712 TypedData + digest (for EVM chains)
// or canonical Ed25519 signing message (for Solana).
func buildOrderSigningBundle(in OrderSignParams) (*EIP712Bundle, error) {
	chain := strings.ToLower(strings.TrimSpace(in.Chain))
	if chain == "" {
		if in.ChainID == 8453 {
			chain = "base"
		} else if in.ChainID == 101 {
			chain = "solana"
		} else {
			chain = "ethereum"
		}
	}
	chainID := in.ChainID
	if chainID <= 0 {
		switch chain {
		case "base":
			chainID = 8453
		case "solana":
			chainID = 101
		default:
			chainID = 1
		}
	}

	assetKind, err := normalizeAssetKind(in.AssetKind, chain)
	if err != nil {
		return nil, err
	}
	sellTokenID := strings.TrimSpace(in.SellTokenID)
	if sellTokenID == "" {
		sellTokenID = "0"
	}
	saltStr := strings.TrimSpace(in.Salt)
	if saltStr == "" {
		return nil, errors.New("salt is required")
	}
	if in.Expiry <= 0 {
		return nil, errors.New("expiry must be a positive unix timestamp")
	}
	if in.FeeBps < 0 || in.FeeBps > 1000 {
		return nil, errors.New("feeBps must be between 0 and 1000")
	}

	sellAmtBig, err := parseUint256Big(in.SellAmount)
	if err != nil || (assetKind != "erc721" && sellAmtBig.Sign() <= 0) {
		return nil, errors.New("sellAmount must be a positive uint256 integer string")
	}
	if assetKind == "erc721" && sellAmtBig.Sign() == 0 {
		sellAmtBig = big.NewInt(1)
	}
	buyAmtBig, err := parseUint256Big(in.BuyAmount)
	if err != nil || buyAmtBig.Sign() <= 0 {
		return nil, errors.New("buyAmount must be a positive uint256 integer string")
	}
	sellTokIDBig, err := parseUint256Big(sellTokenID)
	if err != nil {
		return nil, errors.New("invalid sellTokenId uint256")
	}
	saltBig, err := parseUint256Big(saltStr)
	if err != nil {
		return nil, errors.New("invalid salt uint256")
	}

	assetKindHash := keccak256([]byte(assetKind))
	assetKindHashHex := "0x" + hex.EncodeToString(assetKindHash)

	// Branch 1: Solana Ed25519 Canonical Off-Chain Order
	if chain == "solana" {
		makerPub, err := decodeBase58(in.Maker)
		if err != nil || len(makerPub) != ed25519.PublicKeySize {
			return nil, errors.New("invalid Solana maker Base58 public key")
		}
		taker := strings.TrimSpace(in.Taker)
		if taker == "" || strings.EqualFold(taker, zeroEVMAddress) {
			taker = zeroSolanaAddress
		} else {
			if tp, terr := decodeBase58(taker); terr != nil || len(tp) != ed25519.PublicKeySize {
				return nil, errors.New("invalid Solana taker Base58 public key")
			}
		}
		verifying := strings.TrimSpace(in.VerifyingContract)
		if verifying == "" || strings.HasPrefix(verifying, "0x") {
			verifying = defaultSolanaSettlementProgID
		}
		sellTok := strings.TrimSpace(in.SellToken)
		buyTok := strings.TrimSpace(in.BuyToken)
		if sellTok == "" || buyTok == "" {
			return nil, errors.New("sellToken and buyToken mint addresses are required")
		}
		canon := OrderSignParams{
			Chain:             "solana",
			ChainID:           chainID,
			VerifyingContract: verifying,
			Maker:             strings.TrimSpace(in.Maker),
			Taker:             taker,
			AssetKind:         assetKind,
			SellToken:         sellTok,
			SellSymbol:        in.SellSymbol,
			SellTokenID:       sellTokIDBig.String(),
			SellAmount:        sellAmtBig.String(),
			BuyToken:          buyTok,
			BuySymbol:         in.BuySymbol,
			BuyAmount:         buyAmtBig.String(),
			Salt:              saltBig.String(),
			Expiry:            in.Expiry,
			FeeBps:            in.FeeBps,
		}
		msg := fmt.Sprintf(
			"PlatFarmDEX:SolanaOrder:v1|chainId=%d|program=%s|maker=%s|taker=%s|assetKind=%s|sellToken=%s|sellTokenId=%s|sellAmount=%s|buyToken=%s|buyAmount=%s|salt=%s|expiry=%d|feeBps=%d",
			canon.ChainID, canon.VerifyingContract, canon.Maker, canon.Taker, canon.AssetKind,
			canon.SellToken, canon.SellTokenID, canon.SellAmount, canon.BuyToken, canon.BuyAmount,
			canon.Salt, canon.Expiry, canon.FeeBps,
		)
		domSep := keccak256([]byte("PlatFarmDEX:SolanaDomain:v1|" + canon.VerifyingContract))
		sHash := keccak256([]byte(msg))
		digest := keccak256(domSep, sHash)
		digestHex := "0x" + hex.EncodeToString(digest)
		return &EIP712Bundle{
			Chain:             "solana",
			ChainID:           chainID,
			VerifyingContract: verifying,
			SigningMessage:    msg,
			AssetKindHashHex:  assetKindHashHex,
			DomainSeparator:   "0x" + hex.EncodeToString(domSep),
			StructHash:        "0x" + hex.EncodeToString(sHash),
			DigestBytes:       []byte(msg),
			DigestHex:         digestHex,
			OrderHash:         digestHex,
			CanonicalOrder:    canon,
		}, nil
	}

	// Branch 2: EVM EIP-712 TypedData (Ethereum, Base, BNB Chain, Arbitrum, Polygon, etc.)
	verifyingRaw := strings.TrimSpace(in.VerifyingContract)
	if verifyingRaw == "" {
		verifyingRaw = defaultEVMVerifyingContract
	}
	verifyingWord, verifyingCS, err := abiWordAddress(verifyingRaw)
	if err != nil {
		return nil, errors.New("invalid verifyingContract EVM address")
	}
	makerWord, makerCS, err := abiWordAddress(in.Maker)
	if err != nil {
		return nil, errors.New("invalid maker EVM address")
	}
	takerRaw := strings.TrimSpace(in.Taker)
	if takerRaw == "" {
		takerRaw = zeroEVMAddress
	}
	takerWord, takerCS, err := abiWordAddress(takerRaw)
	if err != nil {
		return nil, errors.New("invalid taker EVM address")
	}
	sellTokWord, sellTokCS, err := abiWordAddress(in.SellToken)
	if err != nil {
		return nil, errors.New("invalid sellToken EVM address")
	}
	buyTokWord, buyTokCS, err := abiWordAddress(in.BuyToken)
	if err != nil {
		return nil, errors.New("invalid buyToken EVM address")
	}

	chainIDWord, _ := abiWordBigUint256(big.NewInt(int64(chainID)))
	sellTokIDWord, _ := abiWordBigUint256(sellTokIDBig)
	sellAmtWord, _ := abiWordBigUint256(sellAmtBig)
	buyAmtWord, _ := abiWordBigUint256(buyAmtBig)
	saltWord, _ := abiWordBigUint256(saltBig)
	expiryWord, _ := abiWordBigUint256(big.NewInt(in.Expiry))
	feeBpsWord, _ := abiWordBigUint256(big.NewInt(int64(in.FeeBps)))

	// domainSeparator = keccak256(typeHash || keccak256(name) || keccak256(version) || chainId || verifyingContract)
	domainTypeHash := keccak256([]byte(eip712DomainTypeStr))
	nameHash := keccak256([]byte(eip712DomainName))
	versionHash := keccak256([]byte(eip712DomainVersion))
	domainSeparator := keccak256(
		domainTypeHash,
		nameHash,
		versionHash,
		chainIDWord[:],
		verifyingWord[:],
	)

	// structHash = keccak256(orderTypeHash || maker || taker || assetKindHash || sellToken || sellTokenId || sellAmount || buyToken || buyAmount || salt || expiry || feeBps)
	orderTypeHash := keccak256([]byte(eip712OrderTypeStr))
	structHash := keccak256(
		orderTypeHash,
		makerWord[:],
		takerWord[:],
		assetKindHash,
		sellTokWord[:],
		sellTokIDWord[:],
		sellAmtWord[:],
		buyTokWord[:],
		buyAmtWord[:],
		saltWord[:],
		expiryWord[:],
		feeBpsWord[:],
	)

	// EIP-712 Final Digest = keccak256("\x19\x01" || domainSeparator || structHash)
	digest := keccak256([]byte{0x19, 0x01}, domainSeparator, structHash)
	digestHex := "0x" + hex.EncodeToString(digest)

	canon := OrderSignParams{
		Chain:             chain,
		ChainID:           chainID,
		VerifyingContract: verifyingCS,
		Maker:             makerCS,
		Taker:             takerCS,
		AssetKind:         assetKind,
		SellToken:         sellTokCS,
		SellSymbol:        in.SellSymbol,
		SellTokenID:       sellTokIDBig.String(),
		SellAmount:        sellAmtBig.String(),
		BuyToken:          buyTokCS,
		BuySymbol:         in.BuySymbol,
		BuyAmount:         buyAmtBig.String(),
		Salt:              saltBig.String(),
		Expiry:            in.Expiry,
		FeeBps:            in.FeeBps,
	}

	typedData := map[string]any{
		"types": map[string]any{
			"EIP712Domain": []map[string]string{
				{"name": "name", "type": "string"},
				{"name": "version", "type": "string"},
				{"name": "chainId", "type": "uint256"},
				{"name": "verifyingContract", "type": "address"},
			},
			"DexOrder": []map[string]string{
				{"name": "maker", "type": "address"},
				{"name": "taker", "type": "address"},
				{"name": "assetKindHash", "type": "bytes32"},
				{"name": "sellToken", "type": "address"},
				{"name": "sellTokenId", "type": "uint256"},
				{"name": "sellAmount", "type": "uint256"},
				{"name": "buyToken", "type": "address"},
				{"name": "buyAmount", "type": "uint256"},
				{"name": "salt", "type": "uint256"},
				{"name": "expiry", "type": "uint256"},
				{"name": "feeBps", "type": "uint256"},
			},
		},
		"primaryType": "DexOrder",
		"domain": map[string]any{
			"name":              eip712DomainName,
			"version":           eip712DomainVersion,
			"chainId":           chainID,
			"verifyingContract": verifyingCS,
		},
		"message": map[string]any{
			"maker":         makerCS,
			"taker":         takerCS,
			"assetKindHash": assetKindHashHex,
			"sellToken":     sellTokCS,
			"sellTokenId":   canon.SellTokenID,
			"sellAmount":    canon.SellAmount,
			"buyToken":      buyTokCS,
			"buyAmount":     canon.BuyAmount,
			"salt":          canon.Salt,
			"expiry":        strconv.FormatInt(canon.Expiry, 10),
			"feeBps":        strconv.Itoa(canon.FeeBps),
		},
	}

	return &EIP712Bundle{
		Chain:             chain,
		ChainID:           chainID,
		VerifyingContract: verifyingCS,
		TypedData:         typedData,
		AssetKindHashHex:  assetKindHashHex,
		DomainSeparator:   "0x" + hex.EncodeToString(domainSeparator),
		StructHash:        "0x" + hex.EncodeToString(structHash),
		DigestBytes:       digest,
		DigestHex:         digestHex,
		OrderHash:         digestHex,
		CanonicalOrder:    canon,
	}, nil
}

// verifyMakerOrderSignature verifies the Maker's EIP-712 secp256k1 signature (or Solana Ed25519 signature).
func verifyMakerOrderSignature(bundle *EIP712Bundle, signature string) error {
	if bundle == nil {
		return errors.New("missing signing bundle")
	}
	sig := strings.TrimSpace(signature)
	if sig == "" {
		return errors.New("signature is required")
	}
	if bundle.Chain == "solana" {
		return verifySolanaSignMessage(bundle.CanonicalOrder.Maker, []byte(bundle.SigningMessage), sig)
	}
	recovered, err := recoverAddressFromDigest(bundle.DigestBytes, sig)
	if err != nil {
		return err
	}
	if !equalAddress(bundle.Chain, recovered, bundle.CanonicalOrder.Maker) {
		return fmt.Errorf("recovered signer %s does not match maker %s", recovered, bundle.CanonicalOrder.Maker)
	}
	return nil
}

// ── Solidity & Solana Unsigned Transaction Calldata Builders ────────

// encodeFulfillOrderCalldata ABI-encodes unsigned fulfillOrder(...) calldata for the Taker's wallet.
func encodeFulfillOrderCalldata(order DexOrder) (string, error) {
	if strings.EqualFold(order.Chain, "solana") {
		sigBytes, err := decodeFlexibleSignature64(order.Signature)
		if err != nil {
			return "", err
		}
		hashBytes, _ := hex.DecodeString(strings.TrimPrefix(order.OrderHash, "0x"))
		buf := make([]byte, 0, 8+len(hashBytes)+len(sigBytes))
		// 8-byte Anchor-style instruction discriminator for fulfill_order
		buf = append(buf, keccak256([]byte("global:fulfill_order"))[:8]...)
		buf = append(buf, hashBytes...)
		buf = append(buf, sigBytes...)
		return "0x" + hex.EncodeToString(buf), nil
	}

	selector := keccak256([]byte(fulfillOrderSigStr))[:4]
	assetKindHash := keccak256([]byte(order.AssetKind))

	makerWord, _, err := abiWordAddress(order.Maker)
	if err != nil {
		return "", err
	}
	takerAddr := order.Taker
	if strings.TrimSpace(takerAddr) == "" {
		takerAddr = zeroEVMAddress
	}
	takerWord, _, err := abiWordAddress(takerAddr)
	if err != nil {
		return "", err
	}
	sellTokWord, _, err := abiWordAddress(order.SellToken)
	if err != nil {
		return "", err
	}
	sellTokIDWord, _, err := abiWordUint256(order.SellTokenID)
	if err != nil {
		return "", err
	}
	sellAmtWord, _, err := abiWordUint256(order.SellAmount)
	if err != nil {
		return "", err
	}
	buyTokWord, _, err := abiWordAddress(order.BuyToken)
	if err != nil {
		return "", err
	}
	buyAmtWord, _, err := abiWordUint256(order.BuyAmount)
	if err != nil {
		return "", err
	}
	saltWord, _, err := abiWordUint256(order.Salt)
	if err != nil {
		return "", err
	}
	expiryWord, err := abiWordBigUint256(big.NewInt(order.Expiry))
	if err != nil {
		return "", err
	}
	feeBpsWord, err := abiWordBigUint256(big.NewInt(int64(order.FeeBps)))
	if err != nil {
		return "", err
	}
	sigBytes, err := decodeSignatureBytes65(order.Signature)
	if err != nil {
		return "", err
	}

	// 12 static head slots = 384 (0x180) byte offset to dynamic bytes signature
	sigOffsetWord, _ := abiWordBigUint256(big.NewInt(12 * 32))
	sigLenWord, _ := abiWordBigUint256(big.NewInt(int64(len(sigBytes))))
	paddedLen := ((len(sigBytes) + 31) / 32) * 32
	paddedSig := make([]byte, paddedLen)
	copy(paddedSig, sigBytes)

	out := make([]byte, 0, 4+12*32+32+paddedLen)
	out = append(out, selector...)
	out = append(out, assetKindHash...)
	out = append(out, makerWord[:]...)
	out = append(out, takerWord[:]...)
	out = append(out, sellTokWord[:]...)
	out = append(out, sellTokIDWord[:]...)
	out = append(out, sellAmtWord[:]...)
	out = append(out, buyTokWord[:]...)
	out = append(out, buyAmtWord[:]...)
	out = append(out, saltWord[:]...)
	out = append(out, expiryWord[:]...)
	out = append(out, feeBpsWord[:]...)
	out = append(out, sigOffsetWord[:]...)
	out = append(out, sigLenWord[:]...)
	out = append(out, paddedSig...)
	return "0x" + hex.EncodeToString(out), nil
}

// encodeSwapCalldata encodes swapExactTokensForTokens (0x38ed1739...) for EVM chains
// or a deterministic Raydium swap instruction payload for Solana.
func encodeSwapCalldata(chain string, amountIn, minAmountOut *big.Int, path []string, recipient string, deadline int64) (string, error) {
	if strings.EqualFold(chain, "solana") {
		if _, err := decodeBase58(recipient); err != nil {
			return "", errors.New("invalid Solana recipient Base58 address")
		}
		buf := make([]byte, 1+8+8)
		buf[0] = 0x09 // Raydium AMM SwapBaseIn instruction discriminator
		binary.LittleEndian.PutUint64(buf[1:9], amountIn.Uint64())
		binary.LittleEndian.PutUint64(buf[9:17], minAmountOut.Uint64())
		return "0x" + hex.EncodeToString(buf), nil
	}

	if len(path) < 2 {
		return "", errors.New("swap path must contain at least 2 token addresses")
	}
	selector := keccak256([]byte(swapExactTokensForTokSig))[:4] // 0x38ed1739
	amtInWord, err := abiWordBigUint256(amountIn)
	if err != nil {
		return "", err
	}
	amtOutMinWord, err := abiWordBigUint256(minAmountOut)
	if err != nil {
		return "", err
	}
	pathOffsetWord, _ := abiWordBigUint256(big.NewInt(5 * 32)) // 160 (0xa0)
	toWord, _, err := abiWordAddress(recipient)
	if err != nil {
		return "", errors.New("invalid EVM recipient address")
	}
	deadlineWord, err := abiWordBigUint256(big.NewInt(deadline))
	if err != nil {
		return "", err
	}
	pathLenWord, _ := abiWordBigUint256(big.NewInt(int64(len(path))))

	out := make([]byte, 0, 4+(6+len(path))*32)
	out = append(out, selector...)
	out = append(out, amtInWord[:]...)
	out = append(out, amtOutMinWord[:]...)
	out = append(out, pathOffsetWord[:]...)
	out = append(out, toWord[:]...)
	out = append(out, deadlineWord[:]...)
	out = append(out, pathLenWord[:]...)
	for _, tokenAddr := range path {
		tw, _, terr := abiWordAddress(tokenAddr)
		if terr != nil {
			return "", fmt.Errorf("invalid token address %q in path: %w", tokenAddr, terr)
		}
		out = append(out, tw[:]...)
	}
	return "0x" + hex.EncodeToString(out), nil
}
