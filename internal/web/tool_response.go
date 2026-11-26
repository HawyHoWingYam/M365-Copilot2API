package web

import (
	"errors"
	"fmt"
	"log"
	"m365-copilot2api/internal/chathub"
	"net/http"
	"time"
	"unicode/utf8"
)

type strictModelMismatchError struct {
	requested string
	upstream  string
}

func (e strictModelMismatchError) Error() string {
	return fmt.Sprintf("requested model %q but upstream confirmed %q", e.requested, e.upstream)
}

func writeToolOutcomeUnconfirmed(w http.ResponseWriter) {
	writeOpenAIError(w, http.StatusConflict, "tool_outcome_unconfirmed", "a previously delivered tool call has no verified matching result; its outcome is unconfirmed. Return the result for the same call ID before retrying")
}

func writeToolCallDeliveryError(w http.ResponseWriter, stream *sseWriter, err error) {
	if errors.Is(err, errPendingToolCallExists) {
		writeToolOutcomeUnconfirmed(w)
		return
	}
	var mismatch strictModelMismatchError
	if errors.As(err, &mismatch) {
		writeOpenAIError(w, http.StatusBadGateway, "model_mismatch", mismatch.Error())
		return
	}
	writePendingToolCallPersistenceError(w, stream, err)
}

func writePendingToolCallPersistenceError(w http.ResponseWriter, stream *sseWriter, err error) {
	log.Printf("[tool-call] pending persistence failed; withholding delivery: %v", err)
	message := "pending tool call could not be durably recorded; tool call was withheld"
	if stream == nil || !stream.isCommitted() {
		writeOpenAIError(w, http.StatusInternalServerError, "storage_error", message)
		return
	}
	_ = stream.data(mustJSON(map[string]any{"error": map[string]any{"type": "storage_error", "code": "storage_error", "message": message}}))
	_ = stream.data("[DONE]")
}

func writeToolResponse(w http.ResponseWriter, id, model string, stream bool, sendUsage bool, calls []detectedToolCall, res chathub.Result, route ...modelRouteInfo) error {
	if strictModelMode() && len(route) > 0 && route[0].Verification == "mismatch" {
		writeOpenAIError(w, http.StatusBadGateway, "model_mismatch", "requested model "+route[0].RequestedModel+" but upstream confirmed "+route[0].UpstreamModel)
		return nil
	}
	toolCalls := toolCallMaps(calls)
	msg := map[string]any{"role": "assistant", "content": nil, "tool_calls": toolCalls}
	if res.Reasoning != "" {
		if reasoning := sanitizePublicReasoningText(res.Reasoning); reasoning != "" {
			msg["reasoning_content"] = reasoning
		}
	}
	pt := EstimateTokens(res.Text)
	for _, tc := range calls {
		pt += EstimateTokens(string(tc.Arguments))
	}
	ct := EstimateTokens(res.Text)
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		flusher, _ := w.(http.Flusher)
		emit := func(v any) {
			if err := sseDataRaw(w, flusher, mustJSON(v)); err != nil {
				return
			}
		}
		base := func(delta map[string]any, finish any) map[string]any {
			chunk := map[string]any{"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model, "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
			if finish != nil && len(route) > 0 {
				chunk["m365"] = compatM365Metadata(res, route...)
			}
			return chunk
		}
		firstDelta := map[string]any{"role": "assistant", "content": nil}
		if reasoning := sanitizePublicReasoningText(res.Reasoning); reasoning != "" {
			firstDelta["reasoning_content"] = reasoning
		}
		emit(base(firstDelta, nil))
		const chunkSize = 512
		for i, tc := range calls {
			typ := tc.Type
			if typ == "" {
				typ = "function"
			}
			isLast := i == len(calls)-1
			emit(base(map[string]any{"tool_calls": []any{map[string]any{"index": i, "id": tc.ID, "type": typ, "function": map[string]any{"name": tc.Name, "arguments": ""}}}}, nil))
			args := string(tc.Arguments)
			for off := 0; off < len(args); off += chunkSize {
				end := off + chunkSize
				if end > len(args) {
					end = len(args)
				}
				for end < len(args) && !utf8.RuneStart(args[end]) {
					end++
				}
				argChunk := args[off:end]
				isLastArgChunk := off+chunkSize >= len(args)
				var finish any
				if isLast && isLastArgChunk {
					finish = "tool_calls"
				}
				emit(base(map[string]any{"tool_calls": []any{map[string]any{"index": i, "function": map[string]any{"arguments": argChunk}}}}, finish))
			}
			if len(args) == 0 && isLast {
				emit(base(map[string]any{}, "tool_calls"))
			}
		}
		if sendUsage {
			usageChunk := map[string]any{"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model, "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": nil}}, "usage": map[string]any{"prompt_tokens": pt, "completion_tokens": ct, "total_tokens": pt + ct}}
			_ = sseSafeRaw(w, flusher, "data: "+mustJSON(usageChunk)+"\n\n")
		}
		_ = sseSafeRaw(w, flusher, "data: [DONE]\n\n")
		return nil
	}
	jsonOut(w, map[string]any{"id": id, "object": "chat.completion", "created": time.Now().Unix(), "model": model, "choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": "tool_calls"}}, "m365": compatM365Metadata(res, route...), "usage": map[string]any{"prompt_tokens": pt, "completion_tokens": ct, "total_tokens": pt + ct}})
	return nil
}
