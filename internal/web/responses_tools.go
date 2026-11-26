package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"m365-copilot2api/internal/chathub"

	"github.com/google/uuid"
)

type responseToolIdentity struct {
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	Type      string `json:"type"`
}

type responseToolRegistry struct {
	identities map[string]responseToolIdentity
	callable   map[string]bool
}

func newResponseToolRegistry() *responseToolRegistry {
	return &responseToolRegistry{identities: map[string]responseToolIdentity{}, callable: map[string]bool{}}
}

func responseToolAlias(identity responseToolIdentity) string {
	if identity.Namespace == "" {
		return identity.Name
	}
	encoded, _ := json.Marshal(identity)
	hash := sha256.Sum256(encoded)
	suffix := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, identity.Name)
	if len(suffix) > 20 {
		suffix = suffix[:20]
	}
	return "ns_" + hex.EncodeToString(hash[:])[:40] + "_" + suffix
}

func (r *responseToolRegistry) bind(identity responseToolIdentity) (string, error) {
	if strings.TrimSpace(identity.Name) == "" {
		return "", fmt.Errorf("tool name must not be empty")
	}
	alias := responseToolAlias(identity)
	if prior, ok := r.identities[alias]; ok && prior != identity {
		return "", fmt.Errorf("conflicting tool identity for %q", identity.Name)
	}
	r.identities[alias] = identity
	return alias, nil
}

func responseToolMaps(value any) []map[string]any {
	if items, ok := value.([]map[string]any); ok {
		return items
	}
	var result []map[string]any
	if items, ok := value.([]any); ok {
		for _, item := range items {
			if tool, ok := item.(map[string]any); ok {
				result = append(result, tool)
			}
		}
	}
	return result
}

func normalizeResponseTools(request responsesRequest) (*responseToolRegistry, []chathub.Tool, bool, error) {
	registry := newResponseToolRegistry()
	type declaration struct {
		identity responseToolIdentity
		tool     map[string]any
	}
	var declarations []declaration
	seen := map[[2]string]string{}
	var collect func([]map[string]any, string) error
	collect = func(tools []map[string]any, namespace string) error {
		for _, tool := range tools {
			typ, _ := tool["type"].(string)
			name, _ := tool["name"].(string)
			if typ == "namespace" {
				if namespace != "" || strings.TrimSpace(name) == "" {
					return fmt.Errorf("invalid or nested tool namespace")
				}
				if _, ok := tool["tools"].([]any); !ok {
					if _, ok := tool["tools"].([]map[string]any); !ok {
						return fmt.Errorf("namespace tools must be an array")
					}
				}
				if err := collect(responseToolMaps(tool["tools"]), name); err != nil {
					return err
				}
				continue
			}
			if typ != "function" && !(typ == "custom" && name == "exec") {
				continue
			}
			identity := responseToolIdentity{Namespace: namespace, Name: name, Type: typ}
			encoded, err := json.Marshal(tool)
			if err != nil {
				return fmt.Errorf("invalid tool definition: %w", err)
			}
			key := [2]string{namespace, name}
			if prior, ok := seen[key]; ok {
				if prior != string(encoded) {
					return fmt.Errorf("conflicting declarations for tool %q in namespace %q", name, namespace)
				}
				continue
			}
			seen[key] = string(encoded)
			declarations = append(declarations, declaration{identity, tool})
		}
		return nil
	}
	if input, ok := request.Input.([]any); ok {
		for _, raw := range input {
			if item, ok := raw.(map[string]any); ok && item["type"] == "additional_tools" {
				if err := collect(responseToolMaps(item["tools"]), ""); err != nil {
					return nil, nil, false, err
				}
			}
		}
	}
	if err := collect(request.Tools, ""); err != nil {
		return nil, nil, false, err
	}
	hasExec := false
	for _, declaration := range declarations {
		hasExec = hasExec || declaration.identity.Type == "custom" && declaration.identity.Name == "exec"
	}
	var tools []chathub.Tool
	for _, declaration := range declarations {
		identity := declaration.identity
		isExec := identity.Type == "custom" && identity.Name == "exec"
		isCollaboration := identity.Type == "function" && (identity.Namespace == "multi_agent_v1" || identity.Namespace == "collaboration")
		if hasExec && !isExec && !isCollaboration {
			continue
		}
		alias, err := registry.bind(identity)
		if err != nil {
			return nil, nil, false, err
		}
		registry.callable[alias] = true
		tool := declaration.tool
		description, _ := tool["description"].(string)
		if identity.Namespace != "" {
			description = "Client tool " + identity.Namespace + "." + identity.Name + ". " + description
		}
		function := map[string]any{"name": alias, "description": description, "parameters": tool["parameters"]}
		if isExec {
			function["parameters"] = map[string]any{"type": "object", "properties": map[string]any{"input": map[string]any{"type": "string"}}, "required": []string{"input"}, "additionalProperties": false}
		}
		encoded, err := json.Marshal(function)
		if err != nil {
			return nil, nil, false, err
		}
		tools = append(tools, chathub.Tool{Type: identity.Type, Function: encoded})
	}
	return registry, tools, hasExec, nil
}

func (r *responseToolRegistry) normalizeChoice(choice any) (any, error) {
	value, ok := choice.(map[string]any)
	if !ok {
		return choice, nil
	}
	value = cloneResponseValue(value).(map[string]any)
	target := value
	if function, ok := value["function"].(map[string]any); ok {
		target = function
	}
	name, ok := target["name"].(string)
	if !ok {
		return value, nil
	}
	alias := ""
	requestedType, _ := value["type"].(string)
	for candidate, identity := range r.identities {
		if (requestedType == "function" || requestedType == "custom") && identity.Type != requestedType {
			continue
		}
		if r.callable[candidate] && identity.Name == name {
			if alias != "" {
				return nil, fmt.Errorf("ambiguous tool_choice name %q", name)
			}
			alias = candidate
		}
	}
	if alias == "" {
		return nil, fmt.Errorf("tool_choice selects undeclared tool %q", name)
	}
	target["name"] = alias
	return value, nil
}

func responseCallableToolCount(r *responseToolRegistry) int {
	if r == nil {
		return 0
	}
	return len(r.callable)
}

func (r *responseToolRegistry) outputIdentity(name, typ string) (responseToolIdentity, error) {
	if r == nil {
		if typ == "" {
			typ = "function"
		}
		return responseToolIdentity{Name: name, Type: typ}, nil
	}
	identity, ok := r.identities[name]
	if !ok || !r.callable[name] {
		return responseToolIdentity{}, fmt.Errorf("upstream selected an undeclared tool")
	}
	return identity, nil
}

func (r *responseToolRegistry) outputItem(callID, itemID, name, typ, arguments, status string) (map[string]any, error) {
	if strings.TrimSpace(callID) == "" {
		return nil, fmt.Errorf("upstream tool call is missing call_id")
	}
	identity, err := r.outputIdentity(name, typ)
	if err != nil {
		return nil, err
	}
	prefix, callType, field, value := "fc_", "function_call", "arguments", arguments
	if identity.Type == "custom" {
		prefix, callType, field, value = "ctc_", "custom_tool_call", "input", customToolInput(arguments)
	}
	if itemID == "" {
		itemID = prefix + uuid.NewString()
	}
	if status == "in_progress" {
		value = ""
	}
	item := map[string]any{"id": itemID, "call_id": callID, "type": callType, "name": identity.Name, field: value, "status": status}
	if identity.Namespace != "" {
		item["namespace"] = identity.Namespace
	}
	return item, nil
}

func cloneResponseValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = cloneResponseValue(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = cloneResponseValue(item)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(v))
		for i, item := range v {
			out[i] = cloneResponseValue(item).(map[string]any)
		}
		return out
	case json.RawMessage:
		return append(json.RawMessage(nil), v...)
	default:
		return value
	}
}

type responsePrivateToolsKey struct{}

func withResponsePrivateTools(request *http.Request, registry *responseToolRegistry) *http.Request {
	private := map[string]bool{}
	if registry != nil {
		for alias, identity := range registry.identities {
			if identity.Namespace != "" {
				private[alias] = true
			}
		}
	}
	return request.WithContext(context.WithValue(request.Context(), responsePrivateToolsKey{}, private))
}
