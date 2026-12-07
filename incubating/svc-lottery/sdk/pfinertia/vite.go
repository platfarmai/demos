package pfinertia

import (
	"encoding/json"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"
)

type viteManifestEntry struct {
	File    string   `json:"file"`
	Name    string   `json:"name"`
	Src     string   `json:"src"`
	IsEntry bool     `json:"isEntry"`
	CSS     []string `json:"css"`
	Imports []string `json:"imports"`
}

func (e *Engine) readManifestBytes() ([]byte, error) {
	if e.cfg.DistDir != "" {
		candidates := []string{
			filepath.Join(e.cfg.DistDir, ".vite", "manifest.json"),
			filepath.Join(e.cfg.DistDir, "manifest.json"),
		}
		for _, p := range candidates {
			if raw, err := os.ReadFile(p); err == nil {
				return raw, nil
			}
		}
	}
	if e.cfg.DistFS != nil {
		candidates := []string{
			".vite/manifest.json",
			"manifest.json",
			"dist/.vite/manifest.json",
			"dist/manifest.json",
		}
		for _, p := range candidates {
			if raw, err := fs.ReadFile(e.cfg.DistFS, p); err == nil {
				return raw, nil
			}
		}
	}
	return nil, fs.ErrNotExist
}

func (e *Engine) resolveViteTags() string {
	raw, err := e.readManifestBytes()
	if err != nil || len(raw) == 0 {
		return ""
	}
	var manifest map[string]viteManifestEntry
	if err := json.Unmarshal(raw, &manifest); err != nil || len(manifest) == 0 {
		return ""
	}

	entry, ok := findManifestEntry(manifest, e.cfg.EntryName)
	if !ok || entry.File == "" {
		return ""
	}

	var cssFiles []string
	seenCSS := make(map[string]bool)
	visited := make(map[string]bool)

	var collectImportsCSS func(key string)
	collectImportsCSS = func(key string) {
		if visited[key] {
			return
		}
		visited[key] = true
		chunk, exists := manifest[key]
		if !exists {
			return
		}
		for _, imp := range chunk.Imports {
			collectImportsCSS(imp)
		}
		for _, css := range chunk.CSS {
			if css != "" && !seenCSS[css] {
				seenCSS[css] = true
				cssFiles = append(cssFiles, css)
			}
		}
	}

	for _, imp := range entry.Imports {
		collectImportsCSS(imp)
	}
	for _, css := range entry.CSS {
		if css != "" && !seenCSS[css] {
			seenCSS[css] = true
			cssFiles = append(cssFiles, css)
		}
	}

	var sb strings.Builder
	for _, css := range cssFiles {
		href := escapeHTMLAttr(e.assetPublicURL(css))
		sb.WriteString("  <link rel=\"stylesheet\" href=\"" + href + "\">\n")
	}
	src := escapeHTMLAttr(e.assetPublicURL(entry.File))
	sb.WriteString("  <script type=\"module\" src=\"" + src + "\"></script>\n")
	return sb.String()
}

func findManifestEntry(manifest map[string]viteManifestEntry, preferred string) (viteManifestEntry, bool) {
	candidates := []string{
		preferred,
		strings.TrimPrefix(preferred, "/"),
		"src/main.ts",
		"src/main.js",
		"src/app.ts",
		"src/app.js",
		"index.html",
	}
	for _, key := range candidates {
		if key == "" {
			continue
		}
		if entry, ok := manifest[key]; ok && entry.File != "" {
			return entry, true
		}
	}

	// Deterministic fallback: first lexicographic entry with IsEntry == true
	keys := make([]string, 0, len(manifest))
	for k := range manifest {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if manifest[k].IsEntry && manifest[k].File != "" {
			return manifest[k], true
		}
	}
	return viteManifestEntry{}, false
}

func (e *Engine) assetPublicURL(rel string) string {
	clean := strings.TrimLeft(rel, "/")
	if e.cfg.BasePath == "" {
		return "/" + clean
	}
	return e.cfg.BasePath + "/" + clean
}

// MountStatic mounts GET/HEAD handlers to serve Vite hashed build assets under BasePath + "/assets/*filepath".
// It safely detects if r is already a gin.RouterGroup rooted at BasePath to avoid duplicate prefixes.
func (e *Engine) MountStatic(r gin.IRouter) {
	routePattern := e.cfg.BasePath + "/assets/*filepath"
	if bpProvider, ok := r.(interface{ BasePath() string }); ok {
		groupBase := normalizeBasePath(bpProvider.BasePath())
		if e.cfg.BasePath != "" && groupBase == e.cfg.BasePath {
			routePattern = "/assets/*filepath"
		}
	}

	handler := func(c *gin.Context) {
		rawParam := c.Param("filepath")
		cleaned := path.Clean("/" + strings.ReplaceAll(rawParam, "\\", "/"))
		rel := strings.TrimPrefix(cleaned, "/")
		if rel == "" || strings.Contains(rel, "..") {
			c.Status(http.StatusNotFound)
			return
		}

		contentType := detectAssetContentType(rel)

		// 1. Prefer DistDir disk override if present
		if e.cfg.DistDir != "" {
			diskPath := filepath.Join(e.cfg.DistDir, "assets", filepath.FromSlash(rel))
			if info, err := os.Stat(diskPath); err == nil && !info.IsDir() {
				if data, readErr := os.ReadFile(diskPath); readErr == nil {
					c.Header("Cache-Control", "public, max-age=31536000, immutable")
					c.Data(http.StatusOK, contentType, data)
					return
				}
			}
		}

		// 2. Fallback to embedded DistFS
		if e.cfg.DistFS != nil {
			for _, prefix := range []string{"assets/", "dist/assets/"} {
				if data, err := fs.ReadFile(e.cfg.DistFS, prefix+rel); err == nil {
					c.Header("Cache-Control", "public, max-age=31536000, immutable")
					c.Data(http.StatusOK, contentType, data)
					return
				}
			}
		}

		c.Status(http.StatusNotFound)
	}

	r.GET(routePattern, handler)
	r.HEAD(routePattern, handler)
}

func detectAssetContentType(filename string) string {
	ext := strings.ToLower(path.Ext(filename))
	switch ext {
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json", ".map":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".woff2":
		return "font/woff2"
	case ".woff":
		return "font/woff"
	case ".ttf":
		return "font/ttf"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".ico":
		return "image/x-icon"
	case ".wasm":
		return "application/wasm"
	}
	if ct := mime.TypeByExtension(ext); ct != "" {
		return ct
	}
	return "application/octet-stream"
}
