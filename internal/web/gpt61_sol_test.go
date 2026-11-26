package web

import (
	"testing"

	"m365-copilot2api/internal/chathub"
)

func TestGPT61SolCatalogAndRouting(t *testing.T) {
	found := false
	for _, model := range modelCatalog() {
		if model["id"] == "gpt-6.1-sol" {
			found = true
			if model["slug"] != "gpt-6.1-sol" || model["supports_tools"] != true {
				t.Errorf("invalid GPT-6.1 Sol catalog entry: %#v", model)
			}
		}
	}
	if !found {
		t.Error("gpt-6.1-sol missing from advertised model catalog")
	}
	for _, model := range []string{"gpt-6.1-sol", "Gpt_61_Sol_Reasoning"} {
		if !isKnownPublicModel(model) {
			t.Errorf("model %q rejected in strict mode", model)
		}
		for _, effort := range []string{"", "none", "low", "medium", "high", "xhigh"} {
			tone, err := reasoningTone(model, effort)
			if err != nil || tone != gpt61SolTone {
				t.Errorf("model=%q effort=%q: tone=%q err=%v; want %s", model, effort, tone, err, gpt61SolTone)
			}
		}
	}
}

func TestStrictModelModeDisablesMagicToneFallback(t *testing.T) {
	t.Setenv("M365_STRICT_MODEL", "1")
	if shouldRetryMagicTone(gpt61SolTone, chathub.ErrEmptyCompletion) {
		t.Fatal("strict model mode retried an empty GPT-6.1 Sol response with Magic")
	}
}

func TestLegacyModeRetainsMagicToneFallback(t *testing.T) {
	t.Setenv("M365_STRICT_MODEL", "")
	if !shouldRetryMagicTone(gpt61SolTone, chathub.ErrEmptyCompletion) {
		t.Fatal("legacy mode no longer retries an empty model response with Magic")
	}
}
