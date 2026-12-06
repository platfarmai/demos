package main

import (
	"crypto/ed25519"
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
	SelectorOwnerOf          = "0x6352211e" // ownerOf(uint256)
	SelectorBalanceOfERC20   = "0x70a08231" // balanceOf(address)
	SelectorBalanceOfERC1155 = "0x00fdd58e" // balanceOf(address,uint256)
	SelectorENSResolver      = "0x0178b8bf" // resolver(bytes32)
	SelectorENSAddr          = "0x3b3b57de" // addr(bytes32)

	TopicTransfer       = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef" // Transfer(address,address,uint256)
	ENSRegistryMainnet  = "0x00000000000C2E074eC69A0dFb2997BA6C7d2e1e"
	ENSPublicResolver   = "0x231b0Ee14048e9dCcD1d247744d114a4EB5E8E63"
	b58Alphabet         = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
)

var (
	evmAddrRegex   = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)
	ErrZeroAddress = errors.New("zero EVM address")
	maxUint256     = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
)

// Keccak256 computes legacy Ethereum Keccak-256 (NOT NIST SHA3-256) in pure Go.
func Keccak256(chunks ...[]byte) []byte {
	h := sha3.NewLegacyKeccak256()
	for _, b := range chunks {
		_, _ = h.Write(b)
	}
	return h.Sum(nil)
}

// EIP55Checksum formats an Ethereum 0x + 40-hex-char address per EIP-55 mixed-case checksum.
func EIP55Checksum(addr string) (string, error) {
	trimmed := strings.TrimSpace(addr)
	if len(trimmed) == 42 && strings.HasPrefix(trimmed, "0X") {
		trimmed = "0x" + trimmed[2:]
	}
	if !evmAddrRegex.MatchString(trimmed) {
		return "", fmt.Errorf("invalid EVM 0x address %q", addr)
	}
	lowerHex := strings.ToLower(trimmed[2:])
	hashHex := hex.EncodeToString(Keccak256([]byte(lowerHex)))
	var out strings.Builder
	out.Grow(42)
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

// IsValidEVMAddress reports whether addr is a syntactically valid 0x + 40-hex-char EVM address.
func IsValidEVMAddress(addr string) bool {
	trimmed := strings.TrimSpace(addr)
	if len(trimmed) == 42 && strings.HasPrefix(trimmed, "0X") {
		trimmed = "0x" + trimmed[2:]
	}
	return evmAddrRegex.MatchString(trimmed)
}

// DecodeBase58 decodes a Bitcoin/Solana Base58 string into raw bytes.
func DecodeBase58(input string) ([]byte, error) {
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
	for i := zeros; i < len(input); i++ {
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

// IsValidSolanaAddress reports whether addr decodes to a 32-byte Ed25519 public key.
func IsValidSolanaAddress(addr string) bool {
	raw, err := DecodeBase58(addr)
	return err == nil && len(raw) == ed25519.PublicKeySize
}

// CanonicalizeABISignature normalizes human-readable Solidity function/event signatures such as
// "Transfer(address indexed from, address indexed to, uint256 value)" into "Transfer(address,address,uint256)".
func CanonicalizeABISignature(sig string) (name string, paramTypes []string, canonical string, err error) {
	s := strings.TrimSpace(sig)
	openIdx := strings.IndexByte(s, '(')
	closeIdx := strings.LastIndexByte(s, ')')
	if openIdx <= 0 || closeIdx < openIdx || closeIdx != len(s)-1 {
		return "", nil, "", fmt.Errorf("invalid ABI signature %q (expected Name(type1,type2,...))", sig)
	}
	name = strings.TrimSpace(s[:openIdx])
	if name == "" || strings.ContainsAny(name, " \t\r\n") {
		return "", nil, "", fmt.Errorf("invalid ABI identifier %q", name)
	}
	inner := strings.TrimSpace(s[openIdx+1 : closeIdx])
	if inner == "" {
		return name, []string{}, name + "()", nil
	}

	parts := splitTopLevelCSV(inner)
	paramTypes = make([]string, 0, len(parts))
	for _, p := range parts {
		tokens := strings.Fields(strings.TrimSpace(p))
		if len(tokens) == 0 {
			return "", nil, "", fmt.Errorf("empty parameter in ABI signature %q", sig)
		}
		typ := normalizeSolidityType(tokens[0])
		paramTypes = append(paramTypes, typ)
	}
	canonical = name + "(" + strings.Join(paramTypes, ",") + ")"
	return name, paramTypes, canonical, nil
}

func splitTopLevelCSV(s string) []string {
	var out []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}

func normalizeSolidityType(t string) string {
	switch t {
	case "uint":
		return "uint256"
	case "int":
		return "int256"
	case "uint[]":
		return "uint256[]"
	case "int[]":
		return "int256[]"
	default:
		return t
	}
}

// FunctionSelector computes the 4-byte Keccak-256 selector for a Solidity function signature.
func FunctionSelector(sig string) ([4]byte, error) {
	var sel [4]byte
	_, _, canonical, err := CanonicalizeABISignature(sig)
	if err != nil {
		return sel, err
	}
	sum := Keccak256([]byte(canonical))
	copy(sel[:], sum[:4])
	return sel, nil
}

// FunctionSelectorHex returns "0x" + 8 lowercase hex chars for a Solidity function signature.
func FunctionSelectorHex(sig string) (string, error) {
	sel, err := FunctionSelector(sig)
	if err != nil {
		return "", err
	}
	return "0x" + hex.EncodeToString(sel[:]), nil
}

// EventTopic0 computes the 32-byte Keccak-256 topic0 hash for a Solidity event signature.
func EventTopic0(sig string) ([32]byte, error) {
	var out [32]byte
	_, _, canonical, err := CanonicalizeABISignature(sig)
	if err != nil {
		return out, err
	}
	sum := Keccak256([]byte(canonical))
	copy(out[:], sum[:32])
	return out, nil
}

// EventTopic0Hex returns "0x" + 64 lowercase hex chars for a Solidity event signature (or validates a raw 0x topic0).
func EventTopic0Hex(sigOrHash string) (string, error) {
	trimmed := strings.TrimSpace(sigOrHash)
	if (strings.HasPrefix(trimmed, "0x") || strings.HasPrefix(trimmed, "0X")) && len(trimmed) == 66 {
		if _, err := hex.DecodeString(trimmed[2:]); err == nil {
			return "0x" + strings.ToLower(trimmed[2:]), nil
		}
	}
	t0, err := EventTopic0(trimmed)
	if err != nil {
		return "", err
	}
	return "0x" + hex.EncodeToString(t0[:]), nil
}

// ParseUint256 parses a decimal ("8888") or hex ("0x22b8") non-negative 256-bit integer.
func ParseUint256(raw string) (*big.Int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return big.NewInt(0), nil
	}
	val := new(big.Int)
	var ok bool
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		hexPart := s[2:]
		if hexPart == "" {
			return big.NewInt(0), nil
		}
		val, ok = val.SetString(hexPart, 16)
	} else {
		val, ok = val.SetString(s, 10)
	}
	if !ok || val.Sign() < 0 || val.Cmp(maxUint256) > 0 {
		return nil, fmt.Errorf("invalid uint256 value %q", raw)
	}
	return val, nil
}

// EncodeUint256Word left-pads a uint256 into a 32-byte big-endian ABI word.
func EncodeUint256Word(v *big.Int) ([]byte, error) {
	if v == nil || v.Sign() < 0 || v.Cmp(maxUint256) > 0 {
		return nil, errors.New("uint256 out of range")
	}
	word := make([]byte, 32)
	b := v.Bytes()
	copy(word[32-len(b):], b)
	return word, nil
}

// EncodeAddressWord left-pads a 20-byte EVM address into a 32-byte ABI word.
func EncodeAddressWord(addr string) ([]byte, error) {
	if !IsValidEVMAddress(addr) {
		return nil, fmt.Errorf("invalid EVM address %q", addr)
	}
	trimmed := strings.TrimSpace(addr)[2:]
	raw, err := hex.DecodeString(trimmed)
	if err != nil || len(raw) != 20 {
		return nil, fmt.Errorf("invalid EVM address hex %q", addr)
	}
	word := make([]byte, 32)
	copy(word[12:], raw)
	return word, nil
}

// EncodeOwnerOfCall encodes ERC-721 ownerOf(uint256) calldata (0x6352211e + tokenId).
func EncodeOwnerOfCall(tokenID string) (string, error) {
	idInt, err := ParseUint256(tokenID)
	if err != nil {
		return "", err
	}
	word, err := EncodeUint256Word(idInt)
	if err != nil {
		return "", err
	}
	return SelectorOwnerOf + hex.EncodeToString(word), nil
}

// EncodeBalanceOfERC20Call encodes ERC-20/ERC-721 balanceOf(address) calldata (0x70a08231 + owner).
func EncodeBalanceOfERC20Call(owner string) (string, error) {
	word, err := EncodeAddressWord(owner)
	if err != nil {
		return "", err
	}
	return SelectorBalanceOfERC20 + hex.EncodeToString(word), nil
}

// EncodeBalanceOfERC1155Call encodes ERC-1155 balanceOf(address,uint256) calldata (0x00fdd58e + owner + id).
func EncodeBalanceOfERC1155Call(owner, tokenID string) (string, error) {
	addrWord, err := EncodeAddressWord(owner)
	if err != nil {
		return "", err
	}
	idInt, err := ParseUint256(tokenID)
	if err != nil {
		return "", err
	}
	idWord, err := EncodeUint256Word(idInt)
	if err != nil {
		return "", err
	}
	return SelectorBalanceOfERC1155 + hex.EncodeToString(addrWord) + hex.EncodeToString(idWord), nil
}

// ENSNamehash computes the EIP-137 recursive Keccak-256 namehash for an ENS domain (e.g. "vitalik.eth").
func ENSNamehash(name string) ([32]byte, error) {
	var node [32]byte
	normalized := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
	if normalized == "" {
		return node, nil
	}
	labels := strings.Split(normalized, ".")
	for i := len(labels) - 1; i >= 0; i-- {
		lbl := strings.TrimSpace(labels[i])
		if lbl == "" {
			return node, fmt.Errorf("empty label in ENS name %q", name)
		}
		lblHash := Keccak256([]byte(lbl))
		combined := Keccak256(node[:], lblHash)
		copy(node[:], combined[:32])
	}
	return node, nil
}

// EncodeENSResolverCall encodes ENS Registry resolver(bytes32 node) calldata.
func EncodeENSResolverCall(node [32]byte) string {
	return SelectorENSResolver + hex.EncodeToString(node[:])
}

// EncodeENSAddrCall encodes ENS PublicResolver addr(bytes32 node) calldata.
func EncodeENSAddrCall(node [32]byte) string {
	return SelectorENSAddr + hex.EncodeToString(node[:])
}

// DecodeAddressWord decodes a 32-byte ABI word (or 20-byte raw hex) into an EIP-55 checksummed EVM address.
func DecodeAddressWord(hexData string) (string, error) {
	clean := strings.TrimSpace(hexData)
	clean = strings.TrimPrefix(clean, "0x")
	clean = strings.TrimPrefix(clean, "0X")
	if clean == "" {
		return "", errors.New("empty ABI address return data")
	}
	if len(clean)%2 == 1 {
		clean = "0" + clean
	}
	raw, err := hex.DecodeString(clean)
	if err != nil {
		return "", fmt.Errorf("invalid ABI hex data: %w", err)
	}
	var addrBytes []byte
	switch {
	case len(raw) == 20:
		addrBytes = raw
	case len(raw) >= 32:
		addrBytes = raw[12:32]
	default:
		return "", fmt.Errorf("unexpected ABI address byte length %d", len(raw))
	}
	allZero := true
	for _, b := range addrBytes {
		if b != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		return "", ErrZeroAddress
	}
	return EIP55Checksum("0x" + hex.EncodeToString(addrBytes))
}

// DecodeUint256Hex decodes either a JSON-RPC hex quantity ("0x22b8", "0x0") or a 32-byte ABI word into *big.Int.
func DecodeUint256Hex(hexData string) (*big.Int, error) {
	clean := strings.TrimSpace(hexData)
	clean = strings.TrimPrefix(clean, "0x")
	clean = strings.TrimPrefix(clean, "0X")
	if clean == "" {
		return big.NewInt(0), nil
	}
	if len(clean) > 64 {
		clean = clean[:64]
	}
	val, ok := new(big.Int).SetString(clean, 16)
	if !ok || val.Sign() < 0 {
		return nil, fmt.Errorf("invalid hex uint256 %q", hexData)
	}
	return val, nil
}

// DecodeInt64Hex parses a JSON-RPC quantity hex string (e.g. "0x64") into int64.
func DecodeInt64Hex(hexData string) (int64, error) {
	clean := strings.TrimSpace(hexData)
	clean = strings.TrimPrefix(clean, "0x")
	clean = strings.TrimPrefix(clean, "0X")
	if clean == "" {
		return 0, nil
	}
	u, err := strconv.ParseUint(clean, 16, 63)
	if err != nil {
		return 0, fmt.Errorf("invalid hex block/index quantity %q: %w", hexData, err)
	}
	return int64(u), nil
}

// FormatHexQuantity formats an int64 block number as an Ethereum JSON-RPC quantity string ("0x64").
func FormatHexQuantity(n int64) string {
	if n <= 0 {
		return "0x0"
	}
	return fmt.Sprintf("0x%x", n)
}

func decodeLooseAddressWord(word []byte) string {
	if len(word) < 20 {
		return "0x0000000000000000000000000000000000000000"
	}
	addrSlice := word[len(word)-20:]
	cs, err := EIP55Checksum("0x" + hex.EncodeToString(addrSlice))
	if err != nil {
		return "0x" + hex.EncodeToString(addrSlice)
	}
	return cs
}

func splitABIWords(dataHex string) [][]byte {
	clean := strings.TrimSpace(dataHex)
	clean = strings.TrimPrefix(clean, "0x")
	clean = strings.TrimPrefix(clean, "0X")
	if clean == "" {
		return nil
	}
	if len(clean)%2 == 1 {
		clean = "0" + clean
	}
	raw, err := hex.DecodeString(clean)
	if err != nil || len(raw) == 0 {
		return nil
	}
	var words [][]byte
	for offset := 0; offset < len(raw); offset += 32 {
		end := offset + 32
		word := make([]byte, 32)
		if end <= len(raw) {
			copy(word, raw[offset:end])
		} else {
			copy(word[32-(len(raw)-offset):], raw[offset:])
		}
		words = append(words, word)
	}
	return words
}

// DecodeEventLog decodes Transfer(address,address,uint256) (ERC-20 & ERC-721) and generic static ABI event logs.
func DecodeEventLog(eventSig string, topics []string, dataHex string) map[string]any {
	out := map[string]any{}
	evName, paramTypes, canonical, err := CanonicalizeABISignature(eventSig)
	if err == nil {
		out["event"] = evName
		out["signature"] = canonical
	}

	isTransfer := canonical == "Transfer(address,address,uint256)" ||
		(len(topics) > 0 && strings.EqualFold(strings.TrimSpace(topics[0]), TopicTransfer))

	dataWords := splitABIWords(dataHex)

	if isTransfer {
		out["event"] = "Transfer"
		out["signature"] = "Transfer(address,address,uint256)"
		switch {
		case len(topics) >= 4:
			// ERC-721 Transfer(address indexed from, address indexed to, uint256 indexed tokenId)
			if t1 := splitABIWords(topics[1]); len(t1) > 0 {
				out["from"] = decodeLooseAddressWord(t1[0])
			}
			if t2 := splitABIWords(topics[2]); len(t2) > 0 {
				out["to"] = decodeLooseAddressWord(t2[0])
			}
			if idVal, err := DecodeUint256Hex(topics[3]); err == nil {
				out["tokenId"] = idVal.String()
				out["value"] = idVal.String()
			}
			out["standard"] = "erc721"
			return out

		case len(topics) == 3:
			// ERC-20 Transfer(address indexed from, address indexed to, uint256 value)
			if t1 := splitABIWords(topics[1]); len(t1) > 0 {
				out["from"] = decodeLooseAddressWord(t1[0])
			}
			if t2 := splitABIWords(topics[2]); len(t2) > 0 {
				out["to"] = decodeLooseAddressWord(t2[0])
			}
			if len(dataWords) >= 1 {
				out["value"] = new(big.Int).SetBytes(dataWords[0]).String()
			} else {
				out["value"] = "0"
			}
			out["standard"] = "erc20"
			return out

		case len(topics) == 1 && len(dataWords) >= 3:
			// Unindexed Transfer(address,address,uint256)
			out["from"] = decodeLooseAddressWord(dataWords[0])
			out["to"] = decodeLooseAddressWord(dataWords[1])
			out["value"] = new(big.Int).SetBytes(dataWords[2]).String()
			return out
		}
	}

	// Generic ABI best-effort decoder across indexed topics[1:] followed by non-indexed data words
	if err == nil && len(paramTypes) > 0 {
		var words [][]byte
		for i := 1; i < len(topics); i++ {
			if tw := splitABIWords(topics[i]); len(tw) > 0 {
				words = append(words, tw[0])
			}
		}
		words = append(words, dataWords...)
		args := make([]any, 0, len(paramTypes))
		for i, pt := range paramTypes {
			if i >= len(words) {
				break
			}
			w := words[i]
			switch {
			case pt == "address":
				args = append(args, decodeLooseAddressWord(w))
			case strings.HasPrefix(pt, "uint"):
				args = append(args, new(big.Int).SetBytes(w).String())
			case pt == "bool":
				args = append(args, w[31] != 0)
			case strings.HasPrefix(pt, "bytes"):
				args = append(args, "0x"+hex.EncodeToString(w))
			default:
				args = append(args, "0x"+hex.EncodeToString(w))
			}
		}
		out["args"] = args
	}
	return out
}
