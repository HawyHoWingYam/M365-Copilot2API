package web

import (
	"errors"
	"strings"
)

const maxStrictModelRouteBuffer = 16 << 20

type bufferedModelDelta struct {
	Field string
	Text  string
}

type modelRouteBuffer struct {
	limit  int
	bytes  int
	chunks []bufferedModelDelta
}

func newModelRouteBuffer(limit int) modelRouteBuffer {
	return modelRouteBuffer{limit: limit}
}

func (b *modelRouteBuffer) Add(field, text string) error {
	if b.bytes+len(text) > b.limit {
		return errors.New("strict model route buffer limit exceeded")
	}
	b.bytes += len(text)
	b.chunks = append(b.chunks, bufferedModelDelta{Field: field, Text: text})
	return nil
}

func (b *modelRouteBuffer) Flush(write func(string, string) error) error {
	for _, chunk := range b.chunks {
		if err := write(chunk.Field, chunk.Text); err != nil {
			return err
		}
	}
	b.Reset()
	return nil
}

func (b *modelRouteBuffer) Reset() {
	b.bytes = 0
	b.chunks = nil
}

type modelRouteInfo struct {
	RequestedModel string `json:"requested_model"`
	UpstreamTone   string `json:"upstream_tone"`
	UpstreamModel  string `json:"upstream_model,omitempty"`
	Verification   string `json:"verification"`
}

// confirmedModel must be normalized from authoritative upstream response data;
// the requested ID and tone are never sufficient evidence.
func modelRoute(requestedModel, tone, confirmedModel string) modelRouteInfo {
	info := modelRouteInfo{
		RequestedModel: strings.TrimSpace(requestedModel),
		UpstreamTone:   strings.TrimSpace(tone),
		Verification:   "unverified",
	}
	if confirmedModel != "" {
		info.UpstreamModel = confirmedModel
		requestedCanon, _ := normalizeRequestedModel(info.RequestedModel)
		if strings.EqualFold(strings.TrimSpace(confirmedModel), info.RequestedModel) ||
			strings.EqualFold(strings.TrimSpace(confirmedModel), requestedCanon) ||
			strings.EqualFold(info.UpstreamTone, "Magic") {
			info.Verification = "verified"
		} else {
			info.Verification = "mismatch"
		}
	}
	return info
}

func (m modelRouteInfo) metadata() map[string]any {
	out := map[string]any{
		"requested_model": m.RequestedModel,
		"upstream_tone":   m.UpstreamTone,
		"verification":    m.Verification,
	}
	if m.UpstreamModel != "" {
		out["upstream_model"] = m.UpstreamModel
	}
	return out
}

func modelRouteFromMetadata(value any) (modelRouteInfo, bool) {
	m, ok := value.(map[string]any)
	if !ok {
		return modelRouteInfo{}, false
	}
	requested, _ := m["requested_model"].(string)
	tone, _ := m["upstream_tone"].(string)
	verification, _ := m["verification"].(string)
	upstream, _ := m["upstream_model"].(string)
	if requested == "" || verification == "" {
		return modelRouteInfo{}, false
	}
	return modelRouteInfo{RequestedModel: requested, UpstreamTone: tone, UpstreamModel: upstream, Verification: verification}, true
}

func modelRouteFromOpenAIResult(result map[string]any) (modelRouteInfo, bool) {
	metadata, _ := result["m365"].(map[string]any)
	return modelRouteFromMetadata(metadata["model_route"])
}
