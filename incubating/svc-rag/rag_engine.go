package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
)

const (
	LocalEmbedDim    = 256
	EmbedModeLocal   = "local-hash"
	EmbedModeOpenAI  = "openai"
	DefaultChunkSize = 500
	DefaultOverlap   = 80
	rrfConstantK     = 60.0
)

// ── Multi-Tenant GORM Models ────────────────────────────────────────

type RagCollection struct {
	ID           int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID     int       `gorm:"column:tenant_id;not null;default:0;index" json:"tenantId"`
	Name         string    `gorm:"column:name;not null" json:"name"`
	Description  string    `gorm:"column:description;not null;default:''" json:"description"`
	ChunkSize    int       `gorm:"column:chunk_size;not null;default:500" json:"chunkSize"`
	ChunkOverlap int       `gorm:"column:chunk_overlap;not null;default:80" json:"chunkOverlap"`
	EmbedMode    string    `gorm:"column:embed_mode;not null;default:'local-hash'" json:"embedMode"`
	DocCount     int       `gorm:"column:doc_count;not null;default:0" json:"docCount"`
	ChunkCount   int       `gorm:"column:chunk_count;not null;default:0" json:"chunkCount"`
	CreatedAt    time.Time `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
}

func (RagCollection) TableName() string { return pform.TableName("rag_collections") }

type RagDocument struct {
	ID           int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID     int       `gorm:"column:tenant_id;not null;default:0;index" json:"tenantId"`
	CollectionID int64     `gorm:"column:collection_id;not null;index" json:"collectionId"`
	Title        string    `gorm:"column:title;not null" json:"title"`
	SourceURL    string    `gorm:"column:source_url;not null;default:''" json:"sourceUrl"`
	RawChars     int       `gorm:"column:raw_chars;not null;default:0" json:"rawChars"`
	ChunkCount   int       `gorm:"column:chunk_count;not null;default:0" json:"chunkCount"`
	CreatedAt    time.Time `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
}

func (RagDocument) TableName() string { return pform.TableName("rag_documents") }

type RagChunk struct {
	ID            int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID      int       `gorm:"column:tenant_id;not null;default:0;index" json:"tenantId"`
	CollectionID  int64     `gorm:"column:collection_id;not null;index" json:"collectionId"`
	DocumentID    int64     `gorm:"column:document_id;not null;index" json:"documentId"`
	DocTitle      string    `gorm:"column:doc_title;not null;default:''" json:"docTitle"`
	Seq           int       `gorm:"column:seq;not null;default:0" json:"seq"`
	Content       string    `gorm:"column:content;not null" json:"content"`
	TokensText    string    `gorm:"column:tokens_text;not null;default:''" json:"-"`
	EmbeddingJSON string    `gorm:"column:embedding_json;not null;default:'[]'" json:"-"`
	CreatedAt     time.Time `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
}

func (RagChunk) TableName() string { return pform.TableName("rag_chunks") }

// ── Smart Markdown / Paragraph Overlapping Chunker ──────────────────

func NormalizeChunkParams(chunkSize, overlap int) (int, int) {
	if chunkSize <= 0 {
		chunkSize = DefaultChunkSize
	}
	if chunkSize < 64 {
		chunkSize = 64
	}
	if chunkSize > 4000 {
		chunkSize = 4000
	}
	if overlap < 0 {
		overlap = DefaultOverlap
	}
	if overlap >= chunkSize/2 {
		overlap = chunkSize / 5
	}
	return chunkSize, overlap
}

func NormalizeEmbedMode(mode string) string {
	m := strings.ToLower(strings.TrimSpace(mode))
	if m == "" {
		m = strings.ToLower(strings.TrimSpace(os.Getenv("EMBEDDING_MODE")))
	}
	if m == EmbedModeOpenAI {
		return EmbedModeOpenAI
	}
	return EmbedModeLocal
}

// ChunkText splits Markdown or plain text into overlapping semantic chunks bounded by chunkSize runes.
func ChunkText(text string, chunkSize, overlap int) []string {
	clean := strings.ReplaceAll(text, "\r\n", "\n")
	clean = strings.ReplaceAll(clean, "\r", "\n")
	clean = strings.TrimSpace(clean)
	if clean == "" {
		return nil
	}
	chunkSize, overlap = NormalizeChunkParams(chunkSize, overlap)

	blocks := splitMarkdownBlocks(clean)
	var segments []string
	for _, b := range blocks {
		if runeLen(b) <= chunkSize {
			segments = append(segments, b)
		} else {
			segments = append(segments, splitOversizedBlock(b, chunkSize, overlap)...)
		}
	}

	var chunks []string
	var cur string
	for _, seg := range segments {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		if cur == "" {
			cur = seg
			continue
		}
		candidate := cur + "\n\n" + seg
		if runeLen(candidate) <= chunkSize {
			cur = candidate
			continue
		}
		chunks = append(chunks, cur)
		tail := extractOverlapTail(cur, overlap)
		if tail != "" && runeLen(tail+"\n"+seg) <= chunkSize {
			cur = tail + "\n" + seg
		} else {
			cur = seg
		}
	}
	if strings.TrimSpace(cur) != "" {
		chunks = append(chunks, strings.TrimSpace(cur))
	}
	return chunks
}

func splitMarkdownBlocks(text string) []string {
	lines := strings.Split(text, "\n")
	var rawBlocks []string
	var buf []string

	flush := func() {
		if len(buf) == 0 {
			return
		}
		joined := strings.TrimSpace(strings.Join(buf, "\n"))
		buf = buf[:0]
		if joined != "" {
			rawBlocks = append(rawBlocks, joined)
		}
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			flush()
			continue
		}
		if strings.HasPrefix(trimmed, "#") && len(buf) > 0 {
			flush()
		}
		buf = append(buf, line)
	}
	flush()

	// Attach standalone Markdown headings directly to their following body paragraph.
	var merged []string
	for i := 0; i < len(rawBlocks); i++ {
		b := rawBlocks[i]
		if isSingleHeadingBlock(b) && i+1 < len(rawBlocks) {
			merged = append(merged, b+"\n"+rawBlocks[i+1])
			i++
			continue
		}
		merged = append(merged, b)
	}
	return merged
}

func isSingleHeadingBlock(s string) bool {
	return strings.HasPrefix(strings.TrimSpace(s), "#") && !strings.Contains(s, "\n")
}

func splitOversizedBlock(block string, chunkSize, overlap int) []string {
	sentences := splitSentences(block)
	var out []string
	var cur string
	step := chunkSize - overlap
	if step < 16 {
		step = chunkSize / 2
		if step < 1 {
			step = 1
		}
	}

	for _, sent := range sentences {
		sent = strings.TrimSpace(sent)
		if sent == "" {
			continue
		}
		if runeLen(sent) > chunkSize {
			if cur != "" {
				out = append(out, cur)
				cur = ""
			}
			runes := []rune(sent)
			for start := 0; start < len(runes); start += step {
				end := start + chunkSize
				if end > len(runes) {
					end = len(runes)
				}
				piece := strings.TrimSpace(string(runes[start:end]))
				if piece != "" {
					out = append(out, piece)
				}
				if end == len(runes) {
					break
				}
			}
			continue
		}
		if cur == "" {
			cur = sent
			continue
		}
		sep := " "
		if hasCJK(cur) || hasCJK(sent) {
			sep = ""
		}
		if runeLen(cur+sep+sent) <= chunkSize {
			cur = cur + sep + sent
		} else {
			out = append(out, cur)
			tail := extractOverlapTail(cur, overlap)
			if tail != "" && runeLen(tail+sep+sent) <= chunkSize {
				cur = tail + sep + sent
			} else {
				cur = sent
			}
		}
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

func splitSentences(s string) []string {
	var out []string
	var buf strings.Builder
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		buf.WriteRune(r)
		isSentEnd := r == '。' || r == '！' || r == '？' || r == '；' || r == '\n' ||
			((r == '.' || r == '!' || r == '?' || r == ';') && (i+1 == len(runes) || unicode.IsSpace(runes[i+1])))
		if isSentEnd {
			seg := strings.TrimSpace(buf.String())
			buf.Reset()
			if seg != "" {
				out = append(out, seg)
			}
		}
	}
	if rem := strings.TrimSpace(buf.String()); rem != "" {
		out = append(out, rem)
	}
	return out
}

func extractOverlapTail(s string, overlap int) string {
	if overlap <= 0 {
		return ""
	}
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= overlap {
		return string(runes)
	}
	tail := runes[len(runes)-overlap:]
	// Prefer starting on a clean boundary (newline, space, or CJK punctuation) within the first third.
	limit := len(tail) / 3
	for i := 0; i < limit; i++ {
		r := tail[i]
		if r == '\n' || r == ' ' || r == '。' || r == '，' || r == '；' || r == '：' {
			return strings.TrimSpace(string(tail[i+1:]))
		}
	}
	return strings.TrimSpace(string(tail))
}

func runeLen(s string) int {
	return len([]rune(s))
}

func hasCJK(s string) bool {
	for _, r := range s {
		if isCJKRune(r) {
			return true
		}
	}
	return false
}

// ── Bilingual CJK Bigram + ASCII Lexical Tokenizer ──────────────────

var englishStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "that": true,
	"this": true, "from": true, "are": true, "was": true, "were": true,
	"have": true, "has": true, "had": true, "into": true, "will": true,
	"is": true, "in": true, "to": true, "of": true, "on": true, "at": true,
	"by": true, "an": true, "as": true, "or": true, "be": true, "it": true,
}

var cjkStopRunes = map[rune]bool{
	'的': true, '了': true, '在': true, '是': true, '和': true, '与': true,
	'及': true, '或': true, '把': true, '被': true, '将': true, '也': true,
	'都': true, '就': true, '而': true, '着': true, '吗': true, '呢': true,
}

func isCJKRune(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) ||
		(r >= 0x3400 && r <= 0x4DBF) ||
		(r >= 0x3040 && r <= 0x30FF) ||
		(r >= 0xAC00 && r <= 0xD7AF)
}

func isASCIIWordConnector(r rune) bool {
	return r == '_' || r == '-'
}

// TokenizeRAG extracts lowercased ASCII words (plus snake/kebab sub-tokens) and CJK character bigrams.
func TokenizeRAG(text string) []string {
	lower := strings.ToLower(text)
	runes := []rune(lower)
	var tokens []string
	var fallback []string

	i := 0
	for i < len(runes) {
		r := runes[i]
		if isCJKRune(r) {
			start := i
			for i < len(runes) && isCJKRune(runes[i]) {
				i++
			}
			cjkSeq := runes[start:i]
			if len(cjkSeq) == 1 {
				if !cjkStopRunes[cjkSeq[0]] {
					tokens = append(tokens, string(cjkSeq))
				} else {
					fallback = append(fallback, string(cjkSeq))
				}
			} else {
				for j := 0; j+1 < len(cjkSeq); j++ {
					tokens = append(tokens, string(cjkSeq[j:j+2]))
				}
				for _, cr := range cjkSeq {
					if !cjkStopRunes[cr] {
						tokens = append(tokens, string(cr))
					}
				}
			}
			continue
		}

		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			start := i
			for i < len(runes) && (unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i]) || isASCIIWordConnector(runes[i])) {
				i++
			}
			word := strings.Trim(string(runes[start:i]), "_-")
			if word == "" {
				continue
			}
			if englishStopwords[word] {
				fallback = append(fallback, word)
				continue
			}
			tokens = append(tokens, word)
			if strings.ContainsAny(word, "_-") {
				parts := strings.FieldsFunc(word, func(c rune) bool { return c == '_' || c == '-' })
				for _, p := range parts {
					if len(p) >= 2 && !englishStopwords[p] {
						tokens = append(tokens, p)
					}
				}
			}
			continue
		}
		i++
	}

	if len(tokens) == 0 && len(fallback) > 0 {
		return fallback
	}
	return tokens
}

// ── Dual Embedder: 256-Dim Local Feature Hash + OpenAI Compatible ───

// LocalHashEmbed builds a deterministic L2-normalized 256-dim vector over CJK bigrams/unigrams
// and ASCII words/character-trigrams using signed dual-hash feature projection.
func LocalHashEmbed(text string) []float32 {
	vec := make([]float64, LocalEmbedDim)
	feats := make(map[string]float64, 64)

	lower := strings.ToLower(text)
	runes := []rune(lower)
	i := 0
	for i < len(runes) {
		r := runes[i]
		if isCJKRune(r) {
			start := i
			for i < len(runes) && isCJKRune(runes[i]) {
				i++
			}
			seq := runes[start:i]
			for j := 0; j+1 < len(seq); j++ {
				feats["c2:"+string(seq[j:j+2])] += 2.0
			}
			for _, cr := range seq {
				if !cjkStopRunes[cr] {
					feats["c1:"+string(cr)] += 0.55
				}
			}
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			start := i
			for i < len(runes) && (unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i]) || isASCIIWordConnector(runes[i])) {
				i++
			}
			word := strings.Trim(string(runes[start:i]), "_-")
			if word == "" || englishStopwords[word] {
				continue
			}
			feats["w:"+word] += 1.8
			if strings.ContainsAny(word, "_-") {
				for _, part := range strings.FieldsFunc(word, func(c rune) bool { return c == '_' || c == '-' }) {
					if len(part) >= 2 && !englishStopwords[part] {
						feats["w:"+part] += 1.2
					}
				}
			}
			wRunes := []rune("^" + word + "$")
			if len(wRunes) >= 5 {
				for j := 0; j+3 <= len(wRunes); j++ {
					feats["g3:"+string(wRunes[j:j+3])] += 0.55
				}
			}
			continue
		}
		i++
	}

	for feat, rawTF := range feats {
		weight := 1.0 + math.Log1p(rawTF)
		projectFeature(vec, "p1:"+feat, weight)
		projectFeature(vec, "p2:"+feat, weight*0.7)
	}

	var normSq float64
	for _, v := range vec {
		normSq += v * v
	}
	out := make([]float32, LocalEmbedDim)
	if normSq > 0 {
		invNorm := 1.0 / math.Sqrt(normSq)
		for idx, v := range vec {
			scaled := v * invNorm
			out[idx] = float32(math.Round(scaled*1e6) / 1e6)
		}
	}
	return out
}

func projectFeature(vec []float64, key string, weight float64) {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	sum := h.Sum64()
	idx := int(sum & uint64(LocalEmbedDim-1))
	if (sum>>8)&1 == 0 {
		vec[idx] += weight
	} else {
		vec[idx] -= weight
	}
}

var embedHTTPClient = &http.Client{Timeout: 20 * time.Second}

type openAIEmbeddingReq struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type openAIEmbeddingResp struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
}

// EmbedTexts computes vectors for texts using either "openai" (with automatic fallback to "local-hash") or "local-hash".
func EmbedTexts(ctx context.Context, mode string, texts []string) ([][]float32, string) {
	if len(texts) == 0 {
		return nil, NormalizeEmbedMode(mode)
	}
	if NormalizeEmbedMode(mode) == EmbedModeOpenAI {
		if vecs, err := tryOpenAIEmbed(ctx, texts); err == nil && len(vecs) == len(texts) {
			return vecs, EmbedModeOpenAI
		} else if err != nil {
			log.Printf("svc-rag: openai embedding unavailable (%v), falling back to local-hash", err)
		}
	}
	vecs := make([][]float32, len(texts))
	for i, t := range texts {
		vecs[i] = LocalHashEmbed(t)
	}
	return vecs, EmbedModeLocal
}

func tryOpenAIEmbed(ctx context.Context, texts []string) ([][]float32, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("EMBEDDING_BASE_URL")), "/")
	apiKey := strings.TrimSpace(os.Getenv("EMBEDDING_API_KEY"))
	model := strings.TrimSpace(os.Getenv("EMBEDDING_MODEL"))
	if model == "" {
		model = "text-embedding-3-small"
	}

	reqBody := openAIEmbeddingReq{Model: model, Input: texts}
	var respBody openAIEmbeddingResp

	switch {
	case apiKey != "" || baseURL != "":
		if baseURL == "" {
			baseURL = "https://api.openai.com/v1"
		}
		payload, err := json.Marshal(reqBody)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/embeddings", bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		resp, err := embedHTTPClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("upstream embeddings HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		if err := json.Unmarshal(raw, &respBody); err != nil {
			return nil, err
		}

	case strings.TrimSpace(os.Getenv("GATEWAY_URL")) != "" &&
		(strings.TrimSpace(os.Getenv("PF_CLIENT_ID")) != "" || strings.TrimSpace(os.Getenv("PF_SERVICE_TOKEN")) != ""):
		cli := pfclient.New(pfclient.Config{
			GatewayURL:   os.Getenv("GATEWAY_URL"),
			AuthURL:      os.Getenv("AUTH_URL"),
			ClientID:     os.Getenv("PF_CLIENT_ID"),
			ClientSecret: os.Getenv("PF_CLIENT_SECRET"),
			StaticToken:  os.Getenv("PF_SERVICE_TOKEN"),
			HTTPClient:   embedHTTPClient,
		})
		aiCtx, aiCancel := context.WithTimeout(ctx, 5*time.Second)
		defer aiCancel()
		if err := cli.DoJSON(aiCtx, http.MethodPost, "/api/ai/v1/embeddings", reqBody, &respBody); err != nil {
			return nil, err
		}

	default:
		return nil, fmt.Errorf("no EMBEDDING_API_KEY, EMBEDDING_BASE_URL, or svc-ai service credentials configured")
	}

	if len(respBody.Data) != len(texts) {
		return nil, fmt.Errorf("expected %d embeddings, got %d", len(texts), len(respBody.Data))
	}
	out := make([][]float32, len(texts))
	for _, item := range respBody.Data {
		if item.Index < 0 || item.Index >= len(texts) || len(item.Embedding) == 0 {
			return nil, fmt.Errorf("invalid embedding index %d", item.Index)
		}
		out[item.Index] = normalizeFloat32Vec(item.Embedding)
	}
	return out, nil
}

func normalizeFloat32Vec(in []float32) []float32 {
	var sum float64
	for _, v := range in {
		sum += float64(v) * float64(v)
	}
	if sum <= 0 {
		return in
	}
	inv := float32(1.0 / math.Sqrt(sum))
	out := make([]float32, len(in))
	for i, v := range in {
		out[i] = v * inv
	}
	return out
}

func CosineSimilarity(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		va, vb := float64(a[i]), float64(b[i])
		dot += va * vb
		normA += va * va
		normB += vb * vb
	}
	if normA <= 0 || normB <= 0 {
		return 0
	}
	sim := dot / (math.Sqrt(normA) * math.Sqrt(normB))
	if sim < 0 {
		return 0
	}
	if sim > 1 {
		return 1
	}
	return sim
}

// ── Hybrid Retrieval: BM25 × Vector Cosine × RRF Fusion ─────────────

type QueryHit struct {
	ChunkID     int64   `json:"chunkId"`
	DocumentID  int64   `json:"documentId"`
	DocTitle    string  `json:"docTitle"`
	Seq         int     `json:"seq"`
	Content     string  `json:"content"`
	BM25Score   float64 `json:"bm25Score"`
	VectorScore float64 `json:"vectorScore"`
	RRFScore    float64 `json:"rrfScore"`
}

type HybridSearchResult struct {
	Hits          []QueryHit `json:"hits"`
	ContextPrompt string     `json:"contextPrompt"`
	EmbedModeUsed string     `json:"embedModeUsed"`
	TotalChunks   int        `json:"totalChunks"`
}

func HybridSearch(ctx context.Context, query string, embedMode string, chunks []RagChunk, topK int, alpha float64) HybridSearchResult {
	if topK <= 0 {
		topK = 5
	}
	if topK > 20 {
		topK = 20
	}
	if alpha < 0 {
		alpha = 0
	}
	if alpha > 1 {
		alpha = 1
	}

	if len(chunks) == 0 {
		return HybridSearchResult{
			Hits:          []QueryHit{},
			ContextPrompt: buildRAGContextPrompt(query, nil),
			EmbedModeUsed: NormalizeEmbedMode(embedMode),
			TotalChunks:   0,
		}
	}

	// 1. Parse chunk tokens + embeddings
	n := len(chunks)
	chunkTermFreqs := make([]map[string]int, n)
	chunkLengths := make([]int, n)
	docFreq := make(map[string]int)
	chunkVecs := make([][]float32, n)
	var totalTokens int
	expectedDim := LocalEmbedDim

	for i, ch := range chunks {
		var toks []string
		if strings.TrimSpace(ch.TokensText) != "" {
			toks = strings.Fields(ch.TokensText)
		} else {
			toks = TokenizeRAG(ch.Content)
		}
		chunkLengths[i] = len(toks)
		totalTokens += len(toks)

		tf := make(map[string]int, len(toks))
		for _, t := range toks {
			tf[t]++
		}
		chunkTermFreqs[i] = tf
		for term := range tf {
			docFreq[term]++
		}

		var vec []float32
		if strings.TrimSpace(ch.EmbeddingJSON) != "" {
			_ = json.Unmarshal([]byte(ch.EmbeddingJSON), &vec)
		}
		if len(vec) == 0 {
			vec = LocalHashEmbed(ch.Content)
		} else {
			expectedDim = len(vec)
		}
		chunkVecs[i] = vec
	}

	avgDL := float64(totalTokens) / float64(n)
	if avgDL <= 0 {
		avgDL = 1
	}

	// 2. BM25 Lexical Scoring (k1=1.5, b=0.75)
	const k1 = 1.5
	const b = 0.75
	queryTokens := TokenizeRAG(query)
	qTF := make(map[string]int, len(queryTokens))
	for _, qt := range queryTokens {
		qTF[qt]++
	}

	bm25Scores := make([]float64, n)
	var maxBM25 float64
	for i := 0; i < n; i++ {
		tfMap := chunkTermFreqs[i]
		dl := float64(chunkLengths[i])
		var score float64
		for term, qCount := range qTF {
			tf := float64(tfMap[term])
			if tf <= 0 {
				continue
			}
			df := float64(docFreq[term])
			idf := math.Log(1.0 + (float64(n)-df+0.5)/(df+0.5))
			denom := tf + k1*(1.0-b+b*(dl/avgDL))
			score += idf * ((tf * (k1 + 1.0)) / denom) * (1.0 + 0.2*float64(qCount-1))
		}
		bm25Scores[i] = score
		if score > maxBM25 {
			maxBM25 = score
		}
	}

	// 3. Query Vector Embedding + Cosine Similarity
	qVecs, usedMode := EmbedTexts(ctx, embedMode, []string{query})
	var qVec []float32
	if len(qVecs) > 0 {
		qVec = qVecs[0]
	}
	if len(qVec) != expectedDim {
		qVec = LocalHashEmbed(query)
		usedMode = EmbedModeLocal
	}

	vecScores := make([]float64, n)
	var maxVec float64
	for i := 0; i < n; i++ {
		sim := CosineSimilarity(qVec, chunkVecs[i])
		vecScores[i] = sim
		if sim > maxVec {
			maxVec = sim
		}
	}

	// 4. Reciprocal Rank Fusion (RRF, k=60) + Min-Max Normalized Weighted Score
	bm25Order := make([]int, n)
	vecOrder := make([]int, n)
	for i := 0; i < n; i++ {
		bm25Order[i] = i
		vecOrder[i] = i
	}
	slices.SortFunc(bm25Order, func(a, b int) int {
		if c := cmp.Compare(bm25Scores[b], bm25Scores[a]); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	slices.SortFunc(vecOrder, func(a, b int) int {
		if c := cmp.Compare(vecScores[b], vecScores[a]); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})

	bm25Rank := make([]int, n)
	vecRank := make([]int, n)
	for rankIdx, docIdx := range bm25Order {
		bm25Rank[docIdx] = rankIdx + 1
	}
	for rankIdx, docIdx := range vecOrder {
		vecRank[docIdx] = rankIdx + 1
	}

	hits := make([]QueryHit, 0, n)
	for i, ch := range chunks {
		bScore := bm25Scores[i]
		vScore := vecScores[i]
		if bScore <= 0 && vScore <= 1e-6 {
			continue
		}

		var rrfLex, rrfVec float64
		if bScore > 0 {
			rrfLex = 1.0 / (rrfConstantK + float64(bm25Rank[i]))
		}
		if vScore > 1e-6 {
			rrfVec = 1.0 / (rrfConstantK + float64(vecRank[i]))
		}
		// Scale RRF by (rrfConstantK + 1) so rank #1 achieves 1.0, and blend with normalized score.
		rrfScaled := ((1.0-alpha)*rrfLex + alpha*rrfVec) * (rrfConstantK + 1.0)

		var normBM25, normVec float64
		if maxBM25 > 0 {
			normBM25 = bScore / maxBM25
		}
		if maxVec > 0 {
			normVec = vScore / maxVec
		}
		normWeighted := (1.0-alpha)*normBM25 + alpha*normVec

		fused := 0.6*rrfScaled + 0.4*normWeighted
		hits = append(hits, QueryHit{
			ChunkID:     ch.ID,
			DocumentID:  ch.DocumentID,
			DocTitle:    ch.DocTitle,
			Seq:         ch.Seq,
			Content:     ch.Content,
			BM25Score:   round4(bScore),
			VectorScore: round4(vScore),
			RRFScore:    round4(fused),
		})
	}

	slices.SortFunc(hits, func(a, b QueryHit) int {
		if c := cmp.Compare(b.RRFScore, a.RRFScore); c != 0 {
			return c
		}
		if c := cmp.Compare(b.BM25Score, a.BM25Score); c != 0 {
			return c
		}
		return cmp.Compare(b.VectorScore, a.VectorScore)
	})
	if len(hits) > topK {
		hits = hits[:topK]
	}

	return HybridSearchResult{
		Hits:          hits,
		ContextPrompt: buildRAGContextPrompt(query, hits),
		EmbedModeUsed: usedMode,
		TotalChunks:   n,
	}
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}

func buildRAGContextPrompt(query string, hits []QueryHit) string {
	var sb strings.Builder
	sb.WriteString("请严格基于以下检索到的知识库参考片段回答用户问题。若参考片段未包含足够依据，请如实说明，切勿编造事实。\n\n")
	sb.WriteString("【知识库召回片段】\n")
	if len(hits) == 0 {
		sb.WriteString("（未检索到相关知识切片）\n")
	} else {
		for idx, h := range hits {
			sb.WriteString(fmt.Sprintf(
				"[%d] 来源：《%s》 (切片 #%d | RRF=%.4f | BM25=%.4f | Vector=%.4f)\n%s\n\n",
				idx+1, h.DocTitle, h.Seq, h.RRFScore, h.BM25Score, h.VectorScore, h.Content,
			))
		}
	}
	sb.WriteString("【用户问题】\n")
	sb.WriteString(strings.TrimSpace(query))
	return sb.String()
}
