package web

import (
	"encoding/json"
	"net/http"
	"strings"
)

func safeResponseFailure(status int, value any) map[string]any {
	failure, _ := value.(map[string]any)
	code, _ := failure["code"].(string)
	message, _ := failure["message"].(string)
	if code == "" {
		switch {
		case strings.Contains(message, "WS_READ_TIMEOUT"), strings.Contains(message, "WS_WRITE_TIMEOUT"):
			code = "upstream_timeout"
		case strings.Contains(message, "WS_HANDSHAKE"):
			code = "upstream_connection_failed"
		case status == http.StatusTooManyRequests:
			code = "rate_limit_exceeded"
		case status == http.StatusServiceUnavailable:
			code = "upstream_overloaded"
		case status == http.StatusUnauthorized:
			code = "upstream_auth_expired"
		case status == http.StatusForbidden:
			code = "upstream_forbidden"
		default:
			code = "upstream_error"
		}
	}
	messages := map[string]string{
		"upstream_timeout":           "upstream response timed out; retry the request",
		"upstream_connection_failed": "upstream connection failed; retry the request",
		"upstream_overloaded":        "upstream route is temporarily unavailable; retry shortly",
		"rate_limit_exceeded":        "upstream is rate limiting; retry later",
		"upstream_auth_expired":      "upstream credentials need to be refreshed",
		"upstream_forbidden":         "upstream refused the request",
		"content_policy_violation":   "upstream content policy blocked this request",
		"upstream_empty_completion":  "upstream returned an empty completion",
		"invalid_tool_call":          "upstream returned an invalid tool call",
		"upstream_incomplete_stream": "upstream stream ended before completion",
		"upstream_error":             "upstream request failed",
	}
	public, known := messages[code]
	if !known {
		code, public = "upstream_error", messages["upstream_error"]
	}
	if strings.Contains(message, conversationBindingRetainedNotice) {
		public = continuationErrorMessage("")
	}
	return map[string]any{"code": code, "message": public}
}

func responseFailureFromBody(status int, raw []byte) map[string]any {
	var envelope map[string]any
	_ = json.Unmarshal(raw, &envelope)
	return safeResponseFailure(status, envelope["error"])
}
