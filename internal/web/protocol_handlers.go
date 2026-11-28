package web

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// responseNamespace builds the dual isolation key tenant\x00session so a
// tenant can never read another tenant's response, and even within the same
// tenant two explicit sessions (X-M365-Session-Id) cannot cross-read. The
// scheme matches session_resolver.explicitKey and userSessionStore.userKey.
func responseNamespace(tenant, sessionID string) string { return tenant + "\x00" + sessionID }

func responseSessionID(r *http.Request) string {
	return strings.TrimSpace(r.Header.Get(sessionHeaderName))
}

func tenantHashPrefix(tenant string) string {
	if len(tenant) >= 8 {
		return tenant[:8]
	}
	return tenant
}

func extractResponsesToolOutputIDs(input any) []string {
	arr, ok := input.([]any)
	if !ok {
		return nil
	}
	ids := make([]string, 0, len(arr))
	for _, raw := range arr {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := m["type"].(string)
		if typ != "function_call_output" && typ != "custom_tool_call_output" {
			continue
		}
		if id, _ := m["call_id"].(string); strings.TrimSpace(id) != "" {
			ids = append(ids, strings.TrimSpace(id))
		}
	}
	return ids
}

func buildRespToolCallsMap(toolCalls []map[string]any) map[string]*ToolCallRecord {
	if len(toolCalls) == 0 {
		return map[string]*ToolCallRecord{}
	}
	m := make(map[string]*ToolCallRecord, len(toolCalls))
	for _, tc := range toolCalls {
		id, _ := tc["id"].(string)
		if id == "" {
			continue
		}
		fn, _ := tc["function"].(map[string]any)
		name, _ := fn["name"].(string)
		args, _ := fn["arguments"].(string)
		typ, _ := tc["type"].(string)
		if typ == "" {
			typ = "function"
		}
		m[id] = &ToolCallRecord{CallID: id, Name: name, Arguments: args, Type: typ}
	}
	return m
}

func sessionHashPrefix(s string) string {
	if s == "" {
		return "-"
	}
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])[:8]
}

type pipeResponseWriter struct {
	h      http.Header
	w      *io.PipeWriter
	status int
	body   bytes.Buffer
}

func (p *pipeResponseWriter) Header() http.Header { return p.h }
func (p *pipeResponseWriter) WriteHeader(n int) {
	if p.status == 0 {
		p.status = n
	}
}
func (p *pipeResponseWriter) Write(b []byte) (int, error) {
	if p.status == 0 {
		p.status = 200
	}
	if remaining := (64 << 10) - p.body.Len(); remaining > 0 {
		if remaining > len(b) {
			remaining = len(b)
		}
		_, _ = p.body.Write(b[:remaining])
	}
	return p.w.Write(b)
}
func (p *pipeResponseWriter) Flush() {}

// streamResponsesAdapter converts the internal OpenAI SSE incrementally instead
// of buffering the entire completion in httptest.ResponseRecorder.
func (s *Server) streamResponsesAdapter(w http.ResponseWriter, r *http.Request, o oaiReq, model string, handlers ...http.HandlerFunc) {
	// streamStartedAt := time.Now()
	o.Stream = true
	b, _ := json.Marshal(o)
	r2 := r.Clone(r.Context())
	r2.Method = http.MethodPost
	r2.Body = io.NopCloser(bytes.NewReader(b))
	r2.ContentLength = int64(len(b))
	pr, pw := io.Pipe()
	defer pr.Close()
	stopCancellation := context.AfterFunc(r.Context(), func() { _ = pr.CloseWithError(r.Context().Err()) })
	defer stopCancellation()
	irw := &pipeResponseWriter{h: make(http.Header), w: pw}
	innerDone := make(chan struct{})
	var innerErr error
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				innerErr = fmt.Errorf("inner chat handler panicked")
				log.Printf("[responses] inner goroutine panic: %v", recovered)
			}
			_ = pw.Close()
			close(innerDone)
		}()
		if len(handlers) > 0 {
			handlers[0](irw, r2)
		} else {
			s.openaiChat(irw, r2)
		}
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher, _ := w.(http.Flusher)
	var writeErr, streamErr error
	var streamFailure map[string]any
	emit := func(name string, v any) error {
		if writeErr == nil {
			writeErr = writeSSE(r, w, flusher, name, v)
		}
		return writeErr
	}
	id := "resp_" + uuid.NewString()
	created := time.Now().Unix()
	emit("response.created", map[string]any{"type": "response.created", "response": map[string]any{"id": id, "object": "response", "status": "in_progress", "model": model, "output": []any{}}})

	var text strings.Builder
	var routeMetadata map[string]any
	var workIQMetadata map[string]any
	messageID := "msg_" + uuid.NewString()
	contentID := "txt_" + uuid.NewString()
	textStarted := false
	sawDone := false
	type tcState struct {
		ID, Name, Args, Type string
		ItemID               string
	}
	calls := map[int]*tcState{}
	scanner := bufio.NewScanner(pr)
	scanner.Buffer(make([]byte, 4096), 2<<20)
	for scanner.Scan() {
		if r.Context().Err() != nil {
			return
		}
		line := scanner.Text()
		if line == "data: [DONE]" {
			sawDone = true
			continue
		}
		if sawDone || !strings.HasPrefix(line, "data: ") {
			continue
		}
		var chunk map[string]any
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &chunk) != nil {
			continue
		}
		if chunk["error"] != nil {
			streamFailure = safeResponseFailure(irw.status, chunk["error"])
			streamErr = fmt.Errorf("inner chat stream reported an error")
			continue
		}
		if m365, ok := chunk["m365"].(map[string]any); ok {
			if route, ok := m365["model_route"].(map[string]any); ok {
				routeMetadata = route
			}
			workIQMetadata = m365
		}
		choices, _ := chunk["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		choice, _ := choices[0].(map[string]any)
		delta, _ := choice["delta"].(map[string]any)
		if content, ok := delta["content"].(string); ok && content != "" {
			text.WriteString(content)
			if !textStarted {
				textStarted = true
				emit("response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"type": "message", "id": messageID, "role": "assistant", "status": "in_progress", "content": []any{map[string]any{"type": "output_text", "id": contentID, "text": "", "annotations": []any{}}}}})
			}
			emit("response.output_text.delta", map[string]any{"type": "response.output_text.delta", "output_index": 0, "content_index": 0, "item_id": messageID, "delta": content})
		}
		if rawCalls, ok := delta["tool_calls"].([]any); ok {
			for _, raw := range rawCalls {
				tc, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				idxFloat, ok := tc["index"].(float64)
				if !ok {
					continue
				}
				idx := int(idxFloat)
				st := calls[idx]
				typ := "function"
				if v, ok := tc["type"].(string); ok && v == "custom" {
					typ = "custom"
				}
				// Resolve call identity before emitting the added frame so
				// Responses clients receive a usable function_call item with
				// call_id/name already set (issue #77).
				callID, _ := tc["id"].(string)
				fn, _ := tc["function"].(map[string]any)
				name, _ := fn["name"].(string)
				args, _ := fn["arguments"].(string)
				if st == nil {
					item, err := o.responseTools.outputItem(callID, "", name, typ, "", "in_progress")
					if err != nil {
						streamErr = err
						continue
					}
					if item["type"] == "custom_tool_call" {
						typ = "custom"
					} else {
						typ = "function"
					}
					st = &tcState{ItemID: item["id"].(string), Type: typ, ID: callID, Name: name}
					calls[idx] = st
					emit("response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": idx, "item": item})
				} else {
					if callID != "" {
						st.ID = callID
					}
					if name != "" {
						st.Name += name
					}
				}
				if args != "" {
					st.Args += args
					if st.Type != "custom" {
						emit("response.function_call_arguments.delta", map[string]any{"type": "response.function_call_arguments.delta", "output_index": idx, "item_id": st.ItemID, "delta": args})
					}
				}
			}
		}
	}
	select {
	case <-r.Context().Done():
		return
	case <-innerDone:
	}
	if r.Context().Err() != nil || writeErr != nil {
		return
	}
	if scanner.Err() != nil || irw.status >= http.StatusBadRequest || innerErr != nil || streamErr != nil || !sawDone {
		status := irw.status
		if status < http.StatusBadRequest {
			status = http.StatusBadGateway
		}
		failure := map[string]any{"code": "upstream_incomplete_stream", "message": "upstream stream ended before completion"}
		if streamFailure != nil {
			failure = streamFailure
		} else if streamErr != nil {
			failure = safeResponseFailure(status, map[string]any{"message": streamErr.Error()})
		} else if irw.status >= http.StatusBadRequest {
			failure = responseFailureFromBody(status, irw.body.Bytes())
		}
		emit("response.failed", map[string]any{
			"type": "response.failed",
			"response": map[string]any{
				"id": id, "object": "response", "status": "failed", "model": model,
				"error": failure,
			},
		})
		return
	}
	if len(calls) == 0 && strings.TrimSpace(text.String()) == "" {
		// Never leave a Responses stream after response.created without a
		// terminal event: clients otherwise render this as a successful blank
		// answer and may reuse an incomplete response on the next turn.
		emit("response.failed", map[string]any{
			"type": "response.failed",
			"response": map[string]any{
				"id": id, "object": "response", "status": "failed", "model": model,
				"error": map[string]any{"code": "empty_upstream_response", "message": "ChatHub returned no text or tool call"},
			},
		})
		return
	}
	output := []any{}
	assistant := oaiMsg{Role: "assistant", Content: text.String()}
	if len(calls) > 0 {
		keys := make([]int, 0, len(calls))
		for k := range calls {
			keys = append(keys, k)
		}
		sort.Ints(keys)
		for _, i := range keys {
			st := calls[i]
			if st == nil {
				continue
			}
			item, err := o.responseTools.outputItem(st.ID, st.ItemID, st.Name, st.Type, st.Args, "completed")
			if err != nil {
				emit("response.failed", map[string]any{"type": "response.failed", "response": map[string]any{"id": id, "status": "failed", "error": map[string]any{"code": "invalid_tool_call", "message": err.Error()}}})
				return
			}
			assistant.ToolCalls = append(assistant.ToolCalls, map[string]any{"id": st.ID, "type": st.Type, "function": map[string]any{"name": st.Name, "arguments": st.Args}})
			if st.Type == "custom" {
				input := customToolInput(st.Args)
				output = append(output, item)
				emit("response.custom_tool_call_input.delta", map[string]any{"type": "response.custom_tool_call_input.delta", "output_index": i, "item_id": item["id"], "delta": input})
				emit("response.custom_tool_call_input.done", map[string]any{"type": "response.custom_tool_call_input.done", "output_index": i, "item_id": item["id"], "input": input})
				emit("response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": i, "item": item})
				continue
			}
			output = append(output, item)
			emit("response.function_call_arguments.done", map[string]any{"type": "response.function_call_arguments.done", "output_index": i, "item_id": st.ItemID, "arguments": st.Args})
			emit("response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": i, "item": item})
		}
	} else {
		item := map[string]any{"type": "message", "id": messageID, "role": "assistant", "status": "in_progress", "content": []any{map[string]any{"type": "output_text", "id": contentID, "text": "", "annotations": []any{}}}}
		output = append(output, item)
		if !textStarted {
			emit("response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": 0, "item": item})
			emit("response.output_text.delta", map[string]any{"type": "response.output_text.delta", "output_index": 0, "content_index": 0, "item_id": messageID, "delta": text.String()})
		}
		emit("response.output_text.done", map[string]any{"type": "response.output_text.done", "output_index": 0, "content_index": 0, "item_id": messageID, "text": text.String()})
		item["status"] = "completed"
		item["content"] = []any{map[string]any{"type": "output_text", "id": contentID, "text": text.String(), "annotations": []any{}}}
		emit("response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item})
	}
	usageOutput := text.String()
	for _, call := range calls {
		usageOutput += call.Name + call.Args
	}
	estimate := estimateResponsesUsage(model, o.Messages, o.Tools, o.ToolChoice, usageOutput)
	if writeErr != nil || r.Context().Err() != nil {
		return
	}
	if err := s.retainResponse(r, o, id, assistant); err != nil {
		emit("response.failed", map[string]any{"type": "response.failed", "response": map[string]any{"id": id, "status": "failed", "error": map[string]any{"code": "response_history_error", "message": err.Error()}}})
		return
	}
	m365 := localUsageMetadata(estimate.Source)
	if routeMetadata != nil {
		m365["model_route"] = routeMetadata
	}
	if workIQMetadata != nil {
		copyWorkIQResponseMetadata(m365, workIQMetadata)
	}
	resp := map[string]any{"id": id, "object": "response", "created_at": created, "status": "completed", "model": model, "output": output, "usage": estimate.Values, "m365": m365}
	if err := emit("response.completed", map[string]any{"type": "response.completed", "response": resp}); err != nil {
		s.discardUnsentResponse(r, id)
		return
	}
	// Commented out: workIQMetadata previously matched every ChatHub stream's m365 object,
	// causing duplicate /v1/responses usage records alongside openaiChat's bindConversation usage.
	// Only external Work IQ REST responses (which bypass ChatHub/bindConversation) needed this.
	// if workIQMetadata != nil && workIQMetadata["workiq"] != nil && s.usage != nil {
	// 	route, _ := modelRouteFromOpenAIResult(map[string]any{"m365": workIQMetadata})
	// 	s.usage.record(UsageRecord{
	// 		Time:              time.Now(),
	// 		APIKeyPrefix:      extractAPIKey(r),
	// 		Model:             model,
	// 		ModelVerification: route.Verification,
	// 		UpstreamTone:      route.UpstreamTone,
	// 		UpstreamModel:     route.UpstreamModel,
	// 		Endpoint:          "/v1/responses",
	// 		Stream:            true,
	// 		InputTokens:       int64(estimate.Values["input_tokens"].(int)),
	// 		OutputTokens:      int64(estimate.Values["output_tokens"].(int)),
	// 		DurationMs:        time.Since(streamStartedAt).Milliseconds(),
	// 		Status:            http.StatusOK,
	// 	})
	// }
}

func (s *Server) runOpenAIAdapter(r *http.Request, o oaiReq, handlers ...http.HandlerFunc) (map[string]any, []byte, int, error) {
	o.Stream = false
	b, _ := json.Marshal(o)
	r2 := r.Clone(r.Context())
	r2.Method = http.MethodPost
	r2.Body = io.NopCloser(bytes.NewReader(b))
	r2.ContentLength = int64(len(b))
	rr := httptest.NewRecorder()
	if len(handlers) > 0 {
		handlers[0](rr, r2)
	} else {
		s.openaiChat(rr, r2)
	}
	var out map[string]any
	err := json.Unmarshal(rr.Body.Bytes(), &out)
	return out, rr.Body.Bytes(), rr.Code, err
}

func (s *Server) responses(w http.ResponseWriter, r *http.Request) {
	s.responsesWithChatHandler(w, r, s.openaiChat)
}

func (s *Server) responsesWithChatHandler(w http.ResponseWriter, r *http.Request, chat http.HandlerFunc) {
	startedAt := time.Now()
	if r.Method != http.MethodPost {
		writeResponsesError(w, 405, "invalid_request_error", "method not allowed")
		return
	}
	var body responsesRequest
	if json.NewDecoder(r.Body).Decode(&body) != nil {
		writeResponsesError(w, 400, "invalid_request_error", "bad json")
		return
	}
	if strictModelMode() && !knownConfiguredModel(body.Model, s.modelMappings()) {
		if _, _, err := s.requestModelRoute(body.Model, ""); err != nil {
			if errors.Is(err, errModelAccountUnavailable) {
				writeResponsesError(w, http.StatusServiceUnavailable, "model_account_unavailable", err.Error())
			} else {
				writeResponsesError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			}
			return
		}
	}
	// External Work IQ REST restriction commented out; native Sydney Work IQ supports text.format, tools, and attachments.
	// if s.workIQRouteEnabled(body.Model) && body.Text != nil {
	// 	format := strings.TrimSpace(string(body.Text.Format))
	// 	if format != "" && format != "null" {
	// 		writeResponsesError(w, http.StatusBadRequest, "invalid_request_error", "Work IQ REST grounding does not support text.format")
	// 		return
	// 	}
	// }
	o, err := body.openAI()
	if err != nil {
		writeResponsesError(w, 400, "invalid_request_error", err.Error())
		return
	}
	log.Printf("[responses-trace] id=%s stage=normalized stream=%t input_kind=%T messages=%d tools=%d callable_tools=%d previous=%t", requestIDFrom(r), body.Stream, body.Input, len(o.Messages), len(o.Tools), responseCallableToolCount(o.responseTools), body.PreviousResponseID != "")
	o.responseParentID = body.PreviousResponseID
	if body.PreviousResponseID != "" {
		if status, err := s.resumeResponse(r, &o, body.Input, body.PreviousResponseID); err != nil {
			kind := "invalid_request_error"
			if status == http.StatusConflict {
				kind = "conflict"
			}
			writeResponsesError(w, status, kind, err.Error())
			return
		}
	}
	r = withResponsePrivateTools(r, o.responseTools)
	if body.Stream {
		s.streamResponsesAdapter(w, r, o, firstNonEmpty(body.Model, "m365-copilot"), chat)
		return
	}
	out, raw, status, err := s.runOpenAIAdapter(r, o, chat)
	if status >= 400 {
		writeResponsesError(w, status, "upstream_error", errorMessage(raw, "upstream protocol error"))
		return
	}
	if err != nil {
		writeResponsesError(w, http.StatusBadGateway, "upstream_error", "upstream protocol error: "+err.Error())
		return
	}
	if !responsesOutputHasContent(out) {
		writeResponsesError(w, http.StatusBadGateway, "upstream_error", "ChatHub returned an empty response; no reusable message was created")
		return
	}
	msg, _ := openAIChoice(out)
	outputForUsage := ""
	if msg != nil {
		outputForUsage = fmt.Sprint(msg["content"])
		if calls, ok := msg["tool_calls"].([]any); ok {
			outputForUsage += fmt.Sprint(calls)
		}
	}
	estimate := estimateResponsesUsage(firstNonEmpty(body.Model, "m365-copilot"), o.Messages, o.Tools, o.ToolChoice, outputForUsage)
	out["usage"] = estimate.Values
	out["m365_usage_source"] = estimate.Source
	route, _ := modelRouteFromOpenAIResult(out)
	s.usage.record(UsageRecord{
		Time:              time.Now(),
		APIKeyPrefix:      extractAPIKey(r),
		Model:             firstNonEmpty(body.Model, "m365-copilot"),
		ModelVerification: route.Verification,
		UpstreamTone:      route.UpstreamTone,
		UpstreamModel:     route.UpstreamModel,
		Endpoint:          "/v1/responses",
		InputTokens:       int64(estimate.Values["input_tokens"].(int)),
		OutputTokens:      int64(estimate.Values["output_tokens"].(int)),
		DurationMs:        time.Since(startedAt).Milliseconds(),
		Status:            200,
	})
	publicID := "resp_" + uuid.NewString()
	out["m365_response_id"] = publicID
	assistant := oaiMsg{Role: "assistant", Content: msg["content"]}
	if calls, ok := msg["tool_calls"].([]any); ok {
		for _, raw := range calls {
			if call, ok := raw.(map[string]any); ok {
				assistant.ToolCalls = append(assistant.ToolCalls, call)
			}
		}
	}
	if err := s.retainResponse(r, o, publicID, assistant); err != nil {
		writeResponsesError(w, http.StatusBadGateway, "response_history_error", err.Error())
		return
	}
	writeResponsesResult(w, firstNonEmpty(body.Model, "m365-copilot"), body.Stream, out, o.responseTools)
}

func responsesOutputHasContent(src map[string]any) bool {
	msg, _ := openAIChoice(src)
	if msg == nil {
		return false
	}
	if calls, ok := msg["tool_calls"].([]any); ok && len(calls) > 0 {
		return true
	}
	text, _ := msg["content"].(string)
	return strings.TrimSpace(text) != ""
}

func (s *Server) anthropicMessages(w http.ResponseWriter, r *http.Request) {
	startedAt := time.Now()
	if r.Method != http.MethodPost {
		writeAnthropicError(w, 405, "invalid_request_error", "method not allowed")
		return
	}
	var body anthropicRequest
	if json.NewDecoder(r.Body).Decode(&body) != nil {
		writeAnthropicError(w, 400, "invalid_request_error", "bad json")
		return
	}
	o, err := body.openAI()
	if err != nil {
		writeAnthropicError(w, 400, "invalid_request_error", err.Error())
		return
	}
	out, raw, status, err := s.runOpenAIAdapter(r, o)
	if status >= 400 {
		writeAnthropicError(w, status, "api_error", errorMessage(raw, "upstream protocol error"))
		return
	}
	if err != nil {
		writeAnthropicError(w, http.StatusBadGateway, "api_error", "upstream protocol error: "+err.Error())
		return
	}
	estimate := estimateResponsesUsage(firstNonEmpty(body.Model, "m365-copilot"), o.Messages, o.Tools, o.ToolChoice, "")
	route, _ := modelRouteFromOpenAIResult(out)
	s.usage.record(UsageRecord{
		Time:              time.Now(),
		APIKeyPrefix:      extractAPIKey(r),
		Model:             firstNonEmpty(body.Model, "m365-copilot"),
		ModelVerification: route.Verification,
		UpstreamTone:      route.UpstreamTone,
		UpstreamModel:     route.UpstreamModel,
		Endpoint:          "/v1/messages",
		InputTokens:       int64(estimate.Values["input_tokens"].(int)),
		OutputTokens:      int64(estimate.Values["output_tokens"].(int)),
		DurationMs:        time.Since(startedAt).Milliseconds(),
		Status:            200,
	})
	writeAnthropicResult(w, firstNonEmpty(body.Model, "m365-copilot"), body.Stream, out)
}
