package web

import (
	"encoding/json"
	"fmt"
	"strings"

	"m365-copilot2api/internal/chathub"
)

type responsesText struct {
	Format json.RawMessage `json:"format,omitempty"`
}

// responsesRequest is the OpenAI Responses API request subset supported by the gateway.
type responsesRequest struct {
	Model              string           `json:"model"`
	AccountID          string           `json:"accountId,omitempty"`
	Instructions       string           `json:"instructions,omitempty"`
	Input              any              `json:"input"`
	Text               *responsesText   `json:"text,omitempty"`
	Tools              []map[string]any `json:"tools,omitempty"`
	ToolChoice         any              `json:"tool_choice,omitempty"`
	ResponseFormat     *responseFormat  `json:"response_format,omitempty"`
	Stream             bool             `json:"stream,omitempty"`
	User               string           `json:"user,omitempty"`
	Reasoning          *reasoningConfig `json:"reasoning,omitempty"`
	PreviousResponseID string           `json:"previous_response_id,omitempty"`
	Conversation       string           `json:"conversation,omitempty"`
	NewConversation    bool             `json:"new_conversation,omitempty"`
	Temperature        *float64         `json:"temperature,omitempty"`
	TopP               *float64         `json:"top_p,omitempty"`
	MaxOutputTokens    *int             `json:"max_output_tokens,omitempty"`
	Metadata           *oaiMetadata     `json:"metadata,omitempty"`
}

const customExecWorkspaceInstruction = `You are operating through the caller's local Codex/OpenCode execution bridge. Never use, request, or mention Microsoft 365/Copilot native tools. The only permitted local execution tool is the caller-provided custom exec tool. Explicitly declared multi_agent_v1 or collaboration tools may be used for child-agent coordination; do not use them to bypass the local execution restrictions. The executor already starts in the caller-selected project workspace. Use relative paths only; never guess, cd to, or write under /root, /workspace, /tmp, or any other absolute project path. Inspect pwd and ls before changes. Do not create files outside the current working directory. A successful custom exec result (including exit code 0 with empty stdout) means that the command ran; empty stdout is not evidence that the command was unavailable or failed. Never claim a file was created, modified, or verified from model text alone: after every write, run a separate custom exec verification such as pwd, ls -l, stat, or a bounded read, then report the observed result. If verification was not run, say that verification is pending rather than saying the write failed.`

func (r responsesRequest) openAI() (oaiReq, error) {
	registry, tools, hasCustomExec, err := normalizeResponseTools(r)
	if err != nil {
		return oaiReq{}, err
	}
	choice, err := registry.normalizeChoice(r.ToolChoice)
	if err != nil {
		return oaiReq{}, err
	}
	o := oaiReq{Model: r.Model, AccountID: r.AccountID, Stream: r.Stream, ToolChoice: choice, ResponseFormat: r.ResponseFormat, User: r.User, Tools: tools, responseTools: registry}
	// Forward request metadata so /v1/responses clients can use
	// metadata.copilot_temp_session, and treat new_conversation as an explicit
	// request to avoid reusing the cached conversation (issue #79).
	if r.Metadata != nil || r.NewConversation {
		m := oaiMetadata{}
		if r.Metadata != nil {
			m = *r.Metadata
		}
		if r.NewConversation {
			m.CopilotTempSession = true
		}
		o.Metadata = &m
	}
	if r.Temperature != nil {
		o.Temperature = r.Temperature
	}
	if r.TopP != nil {
		o.TopP = r.TopP
	}
	if r.MaxOutputTokens != nil {
		o.MaxCompletionTokens = r.MaxOutputTokens
	}
	if instructions := strings.TrimSpace(r.Instructions); instructions != "" {
		o.Messages = append(o.Messages, oaiMsg{Role: "system", Content: instructions})
	}
	if r.Reasoning != nil {
		o.Reasoning = r.Reasoning
		o.ReasoningEffort = r.Reasoning.Effort
	}
	replayed := map[string]*ToolCallRecord{}
	switch v := r.Input.(type) {
	case string:
		if v == "" {
			return o, fmt.Errorf("input required")
		}
		o.Messages = append(o.Messages, oaiMsg{Role: "user", Content: v})
	case []any:
		for _, raw := range v {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := m["type"].(string)
			switch typ {
			case "additional_tools":
				continue
			case "function_call_progress":
				// Progress is deliberately not converted into an assistant/tool
				// message. It is transport metadata from a long-running client-side
				// executor and must not trigger a model turn or tool completion.
				if _, ok := parseToolProgress(m); !ok {
					return o, fmt.Errorf("invalid function_call_progress")
				}
				continue
			case "function_call_output":
				id, _ := m["call_id"].(string)
				if strings.TrimSpace(id) == "" {
					return o, fmt.Errorf("function_call_output missing call_id")
				}
				o.Messages = append(o.Messages, oaiMsg{Role: "tool", ToolCallID: strings.TrimSpace(id), Content: m["output"]})
			case "custom_tool_call_output":
				id, _ := m["call_id"].(string)
				if strings.TrimSpace(id) == "" {
					return o, fmt.Errorf("custom_tool_call_output missing call_id")
				}
				o.Messages = append(o.Messages, oaiMsg{Role: "tool", ToolCallID: strings.TrimSpace(id), Content: m["output"]})
			case "function_call", "custom_tool_call":
				id, _ := m["call_id"].(string)
				name, _ := m["name"].(string)
				namespace, _ := m["namespace"].(string)
				callType := "function"
				arguments, ok := m["arguments"].(string)
				if !ok {
					arguments = mustJSON(m["arguments"])
				}
				if typ == "custom_tool_call" {
					callType = "custom"
					input, _ := m["input"].(string)
					arguments = mustJSON(map[string]any{"input": input})
				}
				if strings.TrimSpace(id) == "" || replayed[id] != nil {
					return o, fmt.Errorf("missing or duplicate replayed call_id")
				}
				alias, err := registry.bind(responseToolIdentity{Namespace: namespace, Name: name, Type: callType})
				if err != nil {
					return o, err
				}
				call := map[string]any{"id": id, "type": callType, "function": map[string]any{"name": alias, "arguments": arguments}}
				if last := len(o.Messages) - 1; last >= 0 && o.Messages[last].Role == "assistant" && len(o.Messages[last].ToolCalls) > 0 {
					o.Messages[last].ToolCalls = append(o.Messages[last].ToolCalls, call)
				} else {
					o.Messages = append(o.Messages, oaiMsg{Role: "assistant", ToolCalls: []map[string]any{call}})
				}
				replayed[id] = &ToolCallRecord{CallID: id, Name: name, Namespace: namespace, Type: callType, InternalName: alias}
			default:
				role, _ := m["role"].(string)
				if role == "" {
					role = "user"
				}
				// Responses input items use input_text/input_image/input_file/
				// input_audio blocks. Keep the blocks intact so flattenPromptMessages
				// can extract every attachment into the ChatHub payload.
				content := m["content"]
				if content == nil {
					content = []any{m}
				}
				o.Messages = append(o.Messages, oaiMsg{Role: role, Content: content})
			}
		}
	default:
		return o, fmt.Errorf("input must be string or array")
	}
	if err := validateResponseOutputItems(r.Input, replayed, false); err != nil {
		return o, err
	}
	if hasCustomExec {
		o.Messages = append([]oaiMsg{{Role: "system", Content: customExecWorkspaceInstruction}}, o.Messages...)
	}
	return o, nil
}

// flattenAdditionalTools normalises the tool list Codex sends inside an
// additional_tools item. Codex groups its tools under a namespace entry such as
// {"type":"namespace","name":"functions","tools":[...]}, so the leaf tools have
// to be lifted out before the gateway can declare them upstream.
func flattenAdditionalTools(list any) []map[string]any {
	items, ok := list.([]any)
	if !ok {
		return nil
	}
	var out []map[string]any
	for _, item := range items {
		t, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if typ, _ := t["type"].(string); typ == "namespace" {
			out = append(out, flattenAdditionalTools(t["tools"])...)
			continue
		}
		out = append(out, t)
	}
	return out
}

type anthropicMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}
type anthropicTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"input_schema"`
}
type anthropicRequest struct {
	Model         string             `json:"model"`
	System        any                `json:"system,omitempty"`
	Messages      []anthropicMessage `json:"messages"`
	Tools         []anthropicTool    `json:"tools,omitempty"`
	ToolChoice    any                `json:"tool_choice,omitempty"`
	Stream        bool               `json:"stream,omitempty"`
	MaxTokens     int                `json:"max_tokens,omitempty"`
	StopSequences []string           `json:"stop_sequences,omitempty"`
	Metadata      *oaiMetadata       `json:"metadata,omitempty"`
}

func (r anthropicRequest) openAI() (oaiReq, error) {
	o := oaiReq{Model: r.Model, Stream: r.Stream, Metadata: r.Metadata}
	if r.MaxTokens > 0 {
		mt := r.MaxTokens
		o.MaxCompletionTokens = &mt
	}
	if len(r.StopSequences) > 0 {
		o.Stop = r.StopSequences
	}
	if r.System != nil {
		o.Messages = append(o.Messages, oaiMsg{Role: "system", Content: r.System})
	}
	for _, m := range r.Messages {
		if s, ok := m.Content.(string); ok {
			o.Messages = append(o.Messages, oaiMsg{Role: m.Role, Content: s})
			continue
		}
		blocks, ok := m.Content.([]any)
		if !ok {
			return o, fmt.Errorf("invalid anthropic content")
		}
		var text []any
		var calls []map[string]any
		for _, raw := range blocks {
			b, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := b["type"].(string)
			switch typ {
			case "text":
				text = append(text, b)
			case "image":
				source, _ := b["source"].(map[string]any)
				if source != nil {
					srcType, _ := source["type"].(string)
					switch srcType {
					case "base64":
						data, _ := source["data"].(string)
						media, _ := source["media_type"].(string)
						if data != "" {
							if media == "" {
								media = "application/octet-stream"
							}
							text = append(text, map[string]any{
								"type":      "input_image",
								"image_url": "data:" + media + ";base64," + data,
							})
						}
					case "url":
						url, _ := source["url"].(string)
						if url != "" {
							text = append(text, map[string]any{
								"type":      "input_image",
								"image_url": url,
							})
						}
					}
				}
			case "tool_use":
				calls = append(calls, map[string]any{"id": b["id"], "type": "function", "function": map[string]any{"name": b["name"], "arguments": mustJSON(b["input"])}})
			case "tool_result":
				id, _ := b["tool_use_id"].(string)
				o.Messages = append(o.Messages, oaiMsg{Role: "tool", ToolCallID: id, Content: b["content"]})
			}
		}
		if len(text) > 0 || len(calls) > 0 {
			o.Messages = append(o.Messages, oaiMsg{Role: m.Role, Content: text, ToolCalls: calls})
		}
	}
	for _, t := range r.Tools {
		f := map[string]any{"name": t.Name, "description": t.Description, "parameters": t.InputSchema}
		b, _ := json.Marshal(f)
		o.Tools = append(o.Tools, chathub.Tool{Type: "function", Function: b})
	}
	if c, ok := r.ToolChoice.(map[string]any); ok {
		switch c["type"] {
		case "auto":
			o.ToolChoice = "auto"
		case "any":
			o.ToolChoice = "required"
		case "none":
			o.ToolChoice = "none"
		case "tool":
			o.ToolChoice = map[string]any{"type": "function", "function": map[string]any{"name": c["name"]}}
		}
	}
	return o, nil
}
