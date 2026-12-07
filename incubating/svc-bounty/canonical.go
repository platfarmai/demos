package main

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/platfarmai/sdk/go/pfnet"
)

var (
	reYouTubeID = regexp.MustCompile(`^[A-Za-z0-9_-]{6,32}$`)
	reNumericID = regexp.MustCompile(`^[0-9]{4,32}$`)
	reShortCode = regexp.MustCompile(`^[A-Za-z0-9_-]{4,64}$`)

	trackingQueryParams = map[string]bool{
		"utm_source":   true,
		"utm_medium":   true,
		"utm_campaign": true,
		"utm_term":     true,
		"utm_content":  true,
		"fbclid":       true,
		"gclid":        true,
		"msclkid":      true,
		"si":           true,
		"feature":      true,
		"spm_id_from":  true,
		"vd_source":    true,
		"ref":          true,
		"s":            true,
		"t":            true,
	}
)

// ParseAndCanonicalizeVideoURL validates rawURL via pfnet.ValidateExternalURL (blocking loopback,
// RFC1918, link-local/metadata IPs, single-label internal hosts, and non-http/https schemes),
// detects the social video platform, and extracts a deterministic canonical_video_key so
// duplicate submissions across shortlinks/longlinks or different users are strictly prevented.
func ParseAndCanonicalizeVideoURL(rawURL string) (cleanURL string, platform string, canonicalKey string, err error) {
	trimmed := strings.TrimSpace(rawURL)
	if err := pfnet.ValidateExternalURL(trimmed); err != nil {
		return "", "", "", fmt.Errorf("invalid or blocked video_url: %w", err)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", "", "", fmt.Errorf("malformed video_url: %w", err)
	}

	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
	hostNoWWW := strings.TrimPrefix(host, "www.")
	hostNoMobile := strings.TrimPrefix(strings.TrimPrefix(hostNoWWW, "m."), "mobile.")

	segments := splitCleanSegments(u.Path)
	q := u.Query()

	switch {
	// ── YouTube (youtube.com/watch?v=, youtu.be/, youtube.com/shorts/, /embed/, /live/) ──
	case hostNoWWW == "youtu.be":
		if len(segments) == 0 || !reYouTubeID.MatchString(segments[0]) {
			return "", "", "", errors.New("youtu.be URL must include a valid video ID")
		}
		return u.String(), "youtube", "youtube:" + segments[0], nil

	case hostNoMobile == "youtube.com" || hostNoWWW == "music.youtube.com" || hostNoWWW == "youtube-nocookie.com":
		var vid string
		if len(segments) >= 1 && strings.EqualFold(segments[0], "watch") {
			vid = strings.TrimSpace(q.Get("v"))
		} else if len(segments) >= 2 && (strings.EqualFold(segments[0], "shorts") ||
			strings.EqualFold(segments[0], "embed") ||
			strings.EqualFold(segments[0], "live") ||
			strings.EqualFold(segments[0], "v")) {
			vid = segments[1]
		}
		if !reYouTubeID.MatchString(vid) {
			return "", "", "", errors.New("YouTube URL must point to a specific video or Short (missing valid video ID)")
		}
		return u.String(), "youtube", "youtube:" + vid, nil

	// ── TikTok (tiktok.com/@handle/video/<id>, vm.tiktok.com/<code>, vt.tiktok.com/<code>) ──
	case hostNoWWW == "vm.tiktok.com" || hostNoWWW == "vt.tiktok.com":
		if len(segments) == 0 || !reShortCode.MatchString(segments[0]) {
			return "", "", "", errors.New("TikTok shortlink must include a valid video code")
		}
		return u.String(), "tiktok", "tiktok:short:" + segments[0], nil

	case hostNoMobile == "tiktok.com":
		///@user/video/7341234567890123456 or /@user/photo/734...
		for i := 0; i+1 < len(segments); i++ {
			if strings.EqualFold(segments[i], "video") || strings.EqualFold(segments[i], "photo") || strings.EqualFold(segments[i], "v") {
				cand := strings.TrimSuffix(segments[i+1], ".html")
				if reNumericID.MatchString(cand) || reShortCode.MatchString(cand) {
					return u.String(), "tiktok", "tiktok:" + cand, nil
				}
			}
			if strings.EqualFold(segments[i], "t") && reShortCode.MatchString(segments[i+1]) {
				return u.String(), "tiktok", "tiktok:short:" + segments[i+1], nil
			}
		}
		return "", "", "", errors.New("TikTok URL must point to a specific video (/video/<id>)")

	// ── X / Twitter (x.com/<user>/status/<id>, twitter.com/<user>/status/<id>) ──
	case hostNoMobile == "x.com" || hostNoMobile == "twitter.com":
		for i := 0; i+1 < len(segments); i++ {
			if strings.EqualFold(segments[i], "status") || strings.EqualFold(segments[i], "statuses") {
				sid := segments[i+1]
				if reNumericID.MatchString(sid) {
					return u.String(), "x", "x:" + sid, nil
				}
			}
		}
		return "", "", "", errors.New("X/Twitter URL must point to a specific post (/status/<id>)")

	// ── Facebook (facebook.com/.../videos/<id>, fb.watch/<code>, facebook.com/reel/<id>, /watch/?v=<id>) ──
	case hostNoWWW == "fb.watch":
		if len(segments) == 0 || !reShortCode.MatchString(segments[0]) {
			return "", "", "", errors.New("fb.watch URL must include a valid video code")
		}
		return u.String(), "facebook", "facebook:watch:" + segments[0], nil

	case hostNoMobile == "facebook.com" || hostNoWWW == "web.facebook.com":
		if v := strings.TrimSpace(q.Get("v")); reNumericID.MatchString(v) || reShortCode.MatchString(v) {
			return u.String(), "facebook", "facebook:" + v, nil
		}
		for i := 0; i+1 < len(segments); i++ {
			seg := strings.ToLower(segments[i])
			if seg == "videos" {
				// Supports /<page>/videos/<id> and /<page>/videos/<slug>/<id>
				last := segments[len(segments)-1]
				if reNumericID.MatchString(last) || reShortCode.MatchString(last) {
					return u.String(), "facebook", "facebook:" + last, nil
				}
			}
			if seg == "reel" && reShortCode.MatchString(segments[i+1]) {
				return u.String(), "facebook", "facebook:" + segments[i+1], nil
			}
			if seg == "share" && i+2 < len(segments) {
				kind := strings.ToLower(segments[i+1])
				if (kind == "v" || kind == "r") && reShortCode.MatchString(segments[i+2]) {
					return u.String(), "facebook", "facebook:share:" + segments[i+2], nil
				}
			}
		}
		return "", "", "", errors.New("Facebook URL must point to a specific video or reel")

	// ── Instagram (instagram.com/reel/<code>, /reels/<code>, /p/<code>, /tv/<code>) ──
	case hostNoMobile == "instagram.com":
		for i := 0; i+1 < len(segments); i++ {
			seg := strings.ToLower(segments[i])
			if (seg == "reel" || seg == "reels" || seg == "p" || seg == "tv") && reShortCode.MatchString(segments[i+1]) {
				return u.String(), "instagram", "instagram:" + segments[i+1], nil
			}
		}
		return "", "", "", errors.New("Instagram URL must point to a specific reel or video post (/reel/<code>)")
	}

	// ── Other Valid Public Video URL ──
	cleanPath := "/" + strings.Join(segments, "/")
	if cleanPath == "/" && u.RawQuery == "" {
		return "", "", "", errors.New("video_url must point to a specific video resource path, not a site root")
	}
	keptKeys := make([]string, 0, len(q))
	for k := range q {
		if !trackingQueryParams[strings.ToLower(k)] {
			keptKeys = append(keptKeys, k)
		}
	}
	sort.Strings(keptKeys)
	cleanVals := url.Values{}
	for _, k := range keptKeys {
		vals := q[k]
		sort.Strings(vals)
		for _, v := range vals {
			cleanVals.Add(k, v)
		}
	}
	key := "other:" + hostNoWWW + cleanPath
	if enc := cleanVals.Encode(); enc != "" {
		key += "?" + enc
	}
	return u.String(), "other", key, nil
}

func splitCleanSegments(rawPath string) []string {
	parts := strings.Split(rawPath, "/")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
