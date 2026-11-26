package web

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

func responseOwner(r *http.Request) (string, string) {
	tenant := tenantFromRequest(r)
	if tenant == "" {
		if prefix := extractAPIKey(r); prefix != "" {
			h := sha256.Sum256([]byte(prefix))
			tenant = hex.EncodeToString(h[:])
		} else {
			tenant = "anonymous"
		}
	}
	return tenant, responseSessionID(r)
}

func cloneResponseMessages(messages []oaiMsg) []oaiMsg {
	result := make([]oaiMsg, len(messages))
	for i, message := range messages {
		result[i] = message
		result[i].Content = cloneResponseValue(message.Content)
		if message.ToolCalls != nil {
			result[i].ToolCalls = make([]map[string]any, len(message.ToolCalls))
			for j, call := range message.ToolCalls {
				result[i].ToolCalls[j] = cloneResponseValue(call).(map[string]any)
			}
		}
	}
	return result
}

func validateResponseOutputItems(input any, calls map[string]*ToolCallRecord, strict bool) error {
	items, _ := input.([]any)
	seen := map[string]bool{}
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok || (item["type"] != "function_call_output" && item["type"] != "custom_tool_call_output") {
			continue
		}
		id, _ := item["call_id"].(string)
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return fmt.Errorf("missing or duplicate tool output call_id")
		}
		seen[id] = true
		call, exists := calls[id]
		if !exists {
			if strict {
				return fmt.Errorf("call_id not in parent pending set: %s", id)
			}
			continue
		}
		typ := "function_call_output"
		if call.Type == "custom" {
			typ = "custom_tool_call_output"
		}
		if item["type"] != typ {
			return fmt.Errorf("tool output type does not match pending call")
		}
		for key, expected := range map[string]string{"name": call.Name, "namespace": call.Namespace} {
			if value, supplied := item[key]; supplied && value != nil {
				if text, ok := value.(string); !ok || text != expected {
					return fmt.Errorf("tool output %s does not match pending call", key)
				}
			}
		}
	}
	if strict && len(seen) != len(calls) {
		return fmt.Errorf("previous_response_id expects tool outputs for pending calls")
	}
	return nil
}

func (s *Server) resumeResponse(r *http.Request, o *oaiReq, input any, previous string) (int, error) {
	tenant, session := responseOwner(r)
	key := responseNamespace(tenant, session)
	s.responseMu.Lock()
	defer s.responseMu.Unlock()
	s.pruneResponseHistoryLocked(time.Now())
	prior := s.responseMessages[key][previous]
	if prior == nil || len(prior.Messages) == 0 {
		return http.StatusBadRequest, fmt.Errorf("unknown previous_response_id")
	}
	if prior.Tenant != "" && prior.Tenant != tenant {
		return http.StatusBadRequest, fmt.Errorf("previous_response_id tenant mismatch")
	}
	if prior.SessionID != session {
		return http.StatusBadRequest, fmt.Errorf("previous_response_id session mismatch")
	}
	if prior.Consumed {
		return http.StatusConflict, fmt.Errorf("previous_response_id already consumed")
	}
	if err := validateResponseOutputItems(input, prior.ToolCalls, true); err != nil {
		return http.StatusBadRequest, err
	}
	for alias, identity := range prior.ToolBindings {
		bound, err := o.responseTools.bind(identity)
		if err != nil || bound != alias {
			return http.StatusBadRequest, fmt.Errorf("historical tool identity conflicts with current tools")
		}
	}
	messages := append(cloneResponseMessages(prior.Messages), o.Messages...)
	if err := validateToolConversation(messages); err != nil {
		return http.StatusBadRequest, err
	}
	prior.Version++
	prior.Consumed = true
	o.Messages = messages
	return 0, nil
}

func (s *Server) retainResponse(r *http.Request, o oaiReq, id string, assistant oaiMsg) error {
	if err := r.Context().Err(); err != nil {
		return err
	}
	assistant = cloneResponseMessages([]oaiMsg{assistant})[0]
	seenCalls := map[string]bool{}
	for _, call := range assistant.ToolCalls {
		callID, _ := call["id"].(string)
		if strings.TrimSpace(callID) == "" || seenCalls[callID] {
			return fmt.Errorf("upstream tool call has missing or duplicate call_id")
		}
		seenCalls[callID] = true
		function, _ := call["function"].(map[string]any)
		name, _ := function["name"].(string)
		typ, _ := call["type"].(string)
		identity, err := o.responseTools.outputIdentity(name, typ)
		if err != nil {
			return err
		}
		call["type"] = identity.Type
	}
	tenant, session := responseOwner(r)
	messages := append(cloneResponseMessages(o.Messages), assistant)
	pending := buildRespToolCallsMap(assistant.ToolCalls)
	for _, call := range pending {
		identity, err := o.responseTools.outputIdentity(call.Name, call.Type)
		if err != nil {
			return err
		}
		call.InternalName = call.Name
		call.Name, call.Namespace, call.Type = identity.Name, identity.Namespace, identity.Type
	}
	bindings := map[string]responseToolIdentity{}
	if o.responseTools != nil {
		for _, message := range messages {
			for _, call := range message.ToolCalls {
				function, _ := call["function"].(map[string]any)
				name, _ := function["name"].(string)
				if identity, ok := o.responseTools.identities[name]; ok {
					bindings[name] = identity
				}
			}
		}
	}
	node := &RespNode{At: time.Now(), Messages: messages, ToolCalls: pending, ToolBindings: bindings, Version: 1, ParentID: o.responseParentID, Tenant: tenant, SessionID: session}
	encoded, err := json.Marshal(node)
	if err != nil {
		return err
	}
	node.RetainedBytes = len(encoded)
	if node.RetainedBytes > maxRetainedBytes {
		return fmt.Errorf("response history exceeds retention capacity")
	}
	s.responseMu.Lock()
	defer s.responseMu.Unlock()
	if err := r.Context().Err(); err != nil {
		return err
	}
	if s.responseMessages == nil {
		s.responseMessages = map[string]map[string]*RespNode{}
	}
	s.pruneResponseHistoryLocked(node.At)
	key := responseNamespace(tenant, session)
	bucket := s.responseMessages[key]
	if bucket == nil {
		bucket = map[string]*RespNode{}
		s.responseMessages[key] = bucket
	}
	bucket[id] = node
	for len(bucket) > maxResponsesPerTenant {
		oldest := oldestResponseID(bucket, id)
		delete(bucket, oldest)
	}
	for {
		total := 0
		var oldest *RespNode
		var oldKey, oldID string
		for bucketKey, nodes := range s.responseMessages {
			for responseID, n := range nodes {
				total += n.RetainedBytes
				if responseID != id && (oldest == nil || responseOlder(n, responseID, oldest, oldID)) {
					oldest, oldKey, oldID = n, bucketKey, responseID
				}
			}
		}
		if total <= maxRetainedBytes || oldest == nil {
			break
		}
		delete(s.responseMessages[oldKey], oldID)
		if len(s.responseMessages[oldKey]) == 0 {
			delete(s.responseMessages, oldKey)
		}
	}
	return nil
}

func responseOlder(candidate *RespNode, candidateID string, current *RespNode, currentID string) bool {
	if candidate.At.Before(current.At) {
		return true
	}
	return candidate.At.Equal(current.At) && candidateID < currentID
}

func oldestResponseID(bucket map[string]*RespNode, keep string) string {
	var oldest *RespNode
	var id string
	for candidate, node := range bucket {
		if candidate != keep && (oldest == nil || responseOlder(node, candidate, oldest, id)) {
			oldest, id = node, candidate
		}
	}
	return id
}

func (s *Server) pruneResponseHistoryLocked(now time.Time) {
	for key, bucket := range s.responseMessages {
		for id, node := range bucket {
			if now.Sub(node.At) > time.Hour {
				delete(bucket, id)
			}
		}
		if len(bucket) == 0 {
			delete(s.responseMessages, key)
		}
	}
}

func (s *Server) discardUnsentResponse(r *http.Request, id string) {
	tenant, session := responseOwner(r)
	s.responseMu.Lock()
	defer s.responseMu.Unlock()
	bucket := s.responseMessages[responseNamespace(tenant, session)]
	if node := bucket[id]; node != nil && !node.Consumed {
		delete(bucket, id)
	}
}
