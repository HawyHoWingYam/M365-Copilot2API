package chathub

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
)

var (
	imageExtPattern    = regexp.MustCompile(`\.(png|jpe?g|webp|gif)([&?]|$)`)
	nonImageExtPattern = regexp.MustCompile(`\.(xlsx|docx|pptx|pdf|csv|zip|svg|artifactvalidatepass)([&?]|$)`)
)

func imageURLs(raw []json.RawMessage) []string {
	seen := map[string]bool{}
	out := []string{}
	add := func(s string, imageHint bool) {
		if isImageURLWithHint(s, imageHint) && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	var walk func(any, bool)
	walk = func(v any, imageHint bool) {
		switch x := v.(type) {
		case []any:
			for _, e := range x {
				walk(e, imageHint)
			}
		case string:
			trimmed := strings.TrimSpace(x)
			if len(trimmed) > 2 && ((trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}') || (trimmed[0] == '[' && trimmed[len(trimmed)-1] == ']')) {
				var nested any
				if json.Unmarshal([]byte(trimmed), &nested) == nil {
					walk(nested, imageHint)
				}
			}
		case map[string]any:
			localHint := imageHint || mapIndicatesImage(x)
			for k, e := range x {
				lk := strings.ToLower(k)
				if s, ok := e.(string); ok {
					if lk == "url" || lk == "imageurl" || lk == "thumbnailurl" || lk == "downloadurl" || lk == "src" || lk == "value" || lk == "data" {
						add(s, localHint || lk == "imageurl")
						continue
					}
					if lk == "text" || lk == "content" || lk == "invocation" {
						walk(s, localHint)
					}
					continue
				}
				// ImageReferenceUrls and similar fields hold image URLs as a
				// flat string array keyed by a *Urls name.
				if arr, ok := e.([]any); ok && strings.Contains(lk, "url") {
					arrHint := localHint || strings.Contains(lk, "image")
					for _, item := range arr {
						if s, ok := item.(string); ok {
							add(s, arrHint)
						}
					}
					continue
				}
				walk(e, localHint || lk == "image" || lk == "images" || lk == "contentgenerationprogresslist")
			}
		}
	}
	for _, r := range raw {
		var v any
		if json.Unmarshal(r, &v) == nil {
			walk(v, false)
		}
	}
	return out
}

func mapIndicatesImage(m map[string]any) bool {
	if ct, ok := m["contentType"].(string); ok {
		lct := strings.ToLower(ct)
		if lct == "image" || lct == "graphicart" || strings.HasPrefix(lct, "image/") {
			return true
		}
	}
	if typ, ok := m["type"].(string); ok && strings.EqualFold(typ, "Image") {
		return true
	}
	if mt, ok := m["messageType"].(string); ok && strings.EqualFold(mt, "GenerateGraphicArt") {
		return true
	}
	if co, ok := m["contentOrigin"].(string); ok && strings.EqualFold(co, "ImageGeneration") {
		return true
	}
	return false
}

func isImageURL(s string) bool {
	return isImageURLWithHint(s, false)
}

func isImageURLWithHint(s string, imageHint bool) bool {
	if strings.HasPrefix(s, "data:image/") {
		parts := strings.SplitN(s, ",", 2)
		if len(parts) != 2 {
			return false
		}
		_, err := base64.StdEncoding.DecodeString(parts[1])
		return err == nil
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	// Exclude static UI icon CDN assets.
	if host == "res.cdn.office.net" || strings.HasSuffix(host, ".cdn.office.net") {
		return false
	}
	p := strings.ToLower(u.Path + "?" + u.RawQuery)
	if nonImageExtPattern.MatchString(p) {
		return false
	}
	// Teams AsyncGW object URLs are only treated as images when the URL carries
	// an explicit image extension or image context hint (never .xlsx/.pptx).
	if strings.HasSuffix(host, ".asyncgw.teams.microsoft.com") {
		return imageExtPattern.MatchString(p) || (imageHint && strings.Contains(p, "/v1/objects/"))
	}
	// Designer-hosted generation URLs carry the extension in the query
	// (?path=.../dalle-xxx.png&dcHint=...); check path and query for markers.
	if strings.Contains(p, "image") {
		return true
	}
	return imageExtPattern.MatchString(p)
}
