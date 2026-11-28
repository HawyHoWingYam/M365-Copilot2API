package web

import (
	"net/http"
	"strings"

	"m365-copilot2api/internal/chathub"
)

const workIQHeaderName = "X-M365-Work-IQ"

// normalizeRequestedModel strips optional "copilot-365/" provider prefix and
// "-workiq" suffix (mapping bare "workiq" -> "auto"), returning the canonical
// model ID and whether the model name explicitly requested Work IQ.
func normalizeRequestedModel(raw string) (canonical string, explicitWorkIQ bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "copilot-365/") {
		s = strings.TrimSpace(s[len("copilot-365/"):])
		low = strings.ToLower(s)
	}
	if low == "workiq" {
		return "auto", true
	}
	if strings.HasSuffix(low, "-workiq") {
		base := strings.TrimSpace(s[:len(s)-len("-workiq")])
		if base == "" {
			return "auto", true
		}
		return base, true
	}
	return s, false
}

func parseBoolHeader(v string) (val bool, ok bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	default:
		return false, false
	}
}

// resolveWorkIQEnabled determines whether native Sydney Work IQ (agent=work)
// should be enabled for a request, in priority order:
//  1. X-M365-Work-IQ header (1/true/yes/on -> true, 0/false/no/off -> false)
//  2. metadata.work_iq boolean in the request body
//  3. Explicit "-workiq" model suffix or "workiq" model alias
//  4. Global cfg.EnableWorkIQ (applies to ALL models when enabled)
func resolveWorkIQEnabled(r *http.Request, body *oaiReq, cfg runtimeSettings) bool {
	if r != nil {
		if v, ok := parseBoolHeader(r.Header.Get(workIQHeaderName)); ok {
			return v
		}
	}
	if body != nil && body.Metadata != nil && body.Metadata.WorkIQ != nil {
		return *body.Metadata.WorkIQ
	}
	if body != nil {
		if _, explicit := normalizeRequestedModel(body.Model); explicit {
			return true
		}
	}
	return cfg.EnableWorkIQ
}

func (s *Server) runtimeConfig() runtimeSettings {
	if s != nil && s.settings != nil {
		return s.settings.get()
	}
	return defaultRuntimeSettings()
}

func (s *Server) featureFlagsWithWorkIQ(workIQ bool) chathub.FeatureFlags {
	flags := s.featureFlags()
	flags.WorkIQ = workIQ
	return flags
}
