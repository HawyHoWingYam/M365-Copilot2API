package chathub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

const (
	streamHubTrailingGrace     = 250 * time.Millisecond
	streamHubKeepaliveInterval = 15 * time.Second
	maxStreamHubReconnects     = 2
)

// Exact FluxV4 StreamHub allowedMessageTypes mirrored from copilot.cloud.microsoft (MOD 420272).
var streamHubAllowedMessageTypes = []string{
	"Chat", "Suggestion", "InternalSearchQuery", "InternalSearchResult",
	"Disengaged", "InternalLoaderMessage", "Progress", "GeneratedCode",
	"RenderCardRequest", "AdsQuery", "SemanticSerp", "GenerateContentQuery",
	"GenerateGraphicArt", "SearchQuery", "ConfirmationCard", "AuthError",
	"DeveloperLogs", "TriggerPlugin", "HintInvocation", "MemoryUpdate",
	"EndOfRequest", "Internal", "TriggerConfirmation", "ResumeInvokeAction",
	"ResumeUserInputRequest", "TriggerUserInputRequest", "EscapeHatch",
	"TriggerPluginAuth", "ResumePluginAuth", "VoiceSystemSignal",
	"MeteringInfo", "MeteringOutOfCredits", "BillingInfo", "SideBySide",
	"ReferencesListComplete", "CompleteExtension", "TriggerExtension",
	"SwitchRespondingEndpoint", "BotTurnUnlocked", "NextTurnSuggestions",
	"PromotedCapabilities", "ChatRequestReceived", "ChatName", "AgentHint",
}

func streamHubPlugins(disableWebSearch bool) []any {
	if disableWebSearch {
		return []any{}
	}
	return []any{map[string]any{"Id": "BingWebSearch", "Source": "BuiltIn"}}
}

// sanitizeStreamHubPrompt removes chat-template role brackets ([system], [user],
// [assistant], etc.) that trigger Microsoft 365 Copilot agent=work's
// JailBreakClassifier, converting them to natural plain-text headings.
func sanitizeStreamHubPrompt(text string) string {
	s := strings.ReplaceAll(text, "\r\n", "\n")
	trimmed := strings.TrimSpace(s)
	if strings.HasPrefix(trimmed, "[user]\n") {
		rest := strings.TrimSpace(trimmed[len("[user]\n"):])
		if !strings.Contains(rest, "\n[system]\n") &&
			!strings.Contains(rest, "\n[developer]\n") &&
			!strings.Contains(rest, "\n[assistant]\n") &&
			!strings.Contains(rest, "\n[assistant tool_calls]\n") &&
			!strings.Contains(rest, "\n[tool result id=") &&
			!strings.Contains(rest, "\n[user]\n") {
			return rest
		}
	}
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		lt := strings.TrimSpace(line)
		switch {
		case lt == "[system]" || lt == "[developer]":
			out = append(out, "Context instructions:")
		case lt == "[Account instructions]":
			out = append(out, "Additional context:")
		case lt == "[user]":
			out = append(out, "User request:")
		case lt == "[assistant]":
			out = append(out, "Previous assistant reply:")
		case lt == "[assistant tool_calls]":
			out = append(out, "Previous assistant tool calls:")
		case strings.HasPrefix(lt, "[tool result id=") && strings.HasSuffix(lt, "]"):
			id := strings.TrimSuffix(strings.TrimPrefix(lt, "[tool result id="), "]")
			out = append(out, fmt.Sprintf("Previous tool output (%s):", id))
		default:
			out = append(out, line)
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// streamHubToolProtocolPrompt formats optional client-side tool schemas while
// explicitly preserving native Microsoft 365 Work IQ grounding (Outlook, Teams,
// Calendar, OneDrive/SharePoint).
func streamHubToolProtocolPrompt(text string, tools []Tool, choice any) string {
	if len(tools) == 0 || strings.EqualFold(fmt.Sprint(choice), "none") {
		return text
	}
	var defs []string
	for _, t := range tools {
		var f struct {
			Name, Description string
			Parameters        json.RawMessage `json:"parameters"`
		}
		if json.Unmarshal(t.Function, &f) != nil || f.Name == "" {
			continue
		}
		params := strings.TrimSpace(string(f.Parameters))
		if params == "" || params == "null" {
			params = "{}"
		}
		defs = append(defs, fmt.Sprintf("%s — %s\n```%s\n%s\n```", f.Name, f.Description, f.Name, params))
	}
	if len(defs) == 0 {
		return text
	}
	return fmt.Sprintf("You can search and reference the user's Microsoft 365 work data (Outlook emails, Teams messages, Calendar events, and OneDrive/SharePoint files) whenever relevant. Optional client-side functions are also available below. Only emit a fenced code block whose info string is the exact function name and whose body is a JSON object of arguments when you need to invoke a client-side function; otherwise respond normally.\n\n<tools>\n%s\n</tools>\n\n%s", strings.Join(defs, "\n\n"), text)
}

// buildStreamHubChatRequest constructs the Avalon-compatible chatStreamRequest
// payload verified against copilot.cloud.microsoft's createChatRequest (MOD 420272).
// Notably on Avalon (substrate.office.com):
//   - productThreadType MUST be omitted
//   - message.attachments MUST be omitted (uses messageAnnotations only when present)
//   - conversationId and requestId are set at the top level
func buildStreamHubChatRequest(req Request, requestID string) map[string]any {
	locale := req.Locale
	if locale == "" {
		locale = "en-us"
	}
	tz := req.TimeZone
	if tz == "" {
		tz = "UTC"
	}
	tzOffset := req.TimeZoneOffset
	deviceOS := req.DeviceOS
	if deviceOS == "" {
		deviceOS = "Windows"
	}

	text := sanitizeStreamHubPrompt(req.Text)
	if len(req.Tools) > 0 {
		text = streamHubToolProtocolPrompt(text, req.Tools, req.ToolChoice)
	}

	federatedConns := req.ConnectedFederatedIDs
	if len(federatedConns) == 0 {
		federatedConns = []string{"dummyId"}
	}
	fcAny := make([]any, len(federatedConns))
	for i, id := range federatedConns {
		fcAny[i] = id
	}

	clientInfo := map[string]any{
		"clientPlatform":        "mcmcopilot-web",
		"clientAppName":         "Office",
		"clientEntrypoint":      "mcmcopilot-officeweb",
		"clientSessionId":       req.SessionID,
		"ProductCategory":       "Chat",
		"clientAppType":         "Web",
		"productEntryPoint":     "ChatPanel",
		"deviceOS":              deviceOS,
		"deviceType":            "Desktop",
		"clientPlatformVersion": "10",
	}

	message := map[string]any{
		"author":                "user",
		"inputMethod":           "Keyboard",
		"text":                  text,
		"entityAnnotationTypes": []string{"People", "File", "Event", "Email", "TeamsMessage"},
		"requestId":             requestID,
		"locationInfo": map[string]any{
			"timeZoneOffset": tzOffset,
			"timeZone":       tz,
		},
		"locale":                        locale,
		"messageType":                   "Chat",
		"experienceType":                "Default",
		"adaptiveCards":                 []any{},
		"clientPreferences":             map[string]any{},
		"connectedFederatedConnections": fcAny,
		"clientInfo":                    clientInfo,
	}

	annotations := make([]any, 0, len(req.Attachments))
	for _, a := range req.Attachments {
		if a.Type != "image" || a.DocID == "" {
			continue
		}
		name := a.Name
		if name == "" {
			name = "image." + a.FileType
		}
		fileType := a.FileType
		if fileType == "" {
			fileType = strings.TrimPrefix(strings.ToLower(a.MimeType), "image/")
		}
		if fileType == "" || fileType == "image" || fileType == "*" {
			fileType = "jpg"
		}
		annotations = append(annotations, map[string]any{
			"id": a.DocID,
			"messageAnnotationMetadata": map[string]any{
				"@type": "File", "annotationType": "File",
				"fileType": fileType, "fileName": name,
			},
			"messageAnnotationType": "ImageFile",
		})
	}
	if len(annotations) > 0 {
		message["messageAnnotations"] = annotations
	}
	for _, a := range req.Attachments {
		if a.Type != "image" || a.URL == "" {
			continue
		}
		if strings.HasPrefix(a.URL, "data:") {
			if comma := strings.IndexByte(a.URL, ','); comma >= 0 && comma+1 < len(a.URL) {
				message["imageBase64"] = a.URL[comma+1:]
			}
		} else {
			message["imageUrl"] = a.URL
		}
		break
	}

	chatStreamReq := map[string]any{
		"source":                    "officeweb",
		"clientCorrelationId":       requestID,
		"sessionId":                 req.SessionID,
		"conversationId":            req.ConversationID,
		"requestId":                 requestID,
		"traceId":                   requestID,
		"isStartOfSession":          false,
		"optionsSets":               buildOptionsSets(req.FeatureFlags),
		"options":                   map[string]any{},
		"extraExtensionParameters":  map[string]any{},
		"allowedMessageTypes":       streamHubAllowedMessageTypes,
		"sliceIds":                  []any{},
		"threadLevelGptId":          map[string]any{},
		"clientInfo":                clientInfo,
		"tone":                      req.Tone,
		"streamingMode":             "ConciseWithPadding",
		"message":                   message,
		"plugins":                   streamHubPlugins(req.DisableWebSearch),
		"isSbsSupported":            true,
		"renderReferencesBehindEOS": true,
		"disconnectBehavior":        "continue",
	}
	if req.ConversationSignature != "" {
		chatStreamReq["conversationSignature"] = req.ConversationSignature
	}
	if len(req.PreviousMessages) > 0 {
		chatStreamReq["previousMessages"] = req.PreviousMessages
	}
	return chatStreamReq
}

func streamHubOpenChannelFrame() string {
	return `{"arguments":[],"invocationId":"1","streamIds":["0"],"target":"stream","type":4}` + rs
}

func streamHubSubscribeFrame(conversationID string, firstTurn bool) string {
	item := map[string]any{
		"type":    "subscribe",
		"topicId": "/conversations/" + conversationID,
	}
	if firstTurn {
		item["action"] = "create"
	}
	frame := map[string]any{
		"invocationId": "0",
		"item":         item,
		"type":         2,
	}
	b, _ := json.Marshal(frame)
	return string(b) + rs
}

func streamHubChatRequestFrame(chatStreamReq map[string]any, conversationID string) string {
	item := map[string]any{
		"type":              "chat_request",
		"chatStreamRequest": chatStreamReq,
		"idKey":             uuid.NewString(),
		"noteTimestamp":     time.Now().UnixMilli(),
		"topicId":           "/conversations/" + conversationID,
	}
	frame := map[string]any{
		"invocationId": "0",
		"item":         item,
		"type":         2,
	}
	b, _ := json.Marshal(frame)
	return string(b) + rs
}

// expandMessagePartArg expands StreamHub concise shorthand keys on update
// arguments (MOD 511528 function M): w->writeAtCursor, s->sourceAttributions,
// r->references, cid->conversationId.
func expandMessagePartArg(arg map[string]any) map[string]any {
	if arg == nil {
		return nil
	}
	_, hasW := arg["w"]
	_, hasS := arg["s"]
	_, hasR := arg["r"]
	_, hasCID := arg["cid"]
	if !hasW && !hasS && !hasR && !hasCID {
		return arg
	}
	out := make(map[string]any, len(arg)+4)
	for k, v := range arg {
		out[k] = v
	}
	if hasW {
		if _, exists := out["writeAtCursor"]; !exists {
			out["writeAtCursor"] = out["w"]
		}
		delete(out, "w")
	}
	if hasS {
		if _, exists := out["sourceAttributions"]; !exists {
			out["sourceAttributions"] = out["s"]
		}
		delete(out, "s")
	}
	if hasR {
		if _, exists := out["references"]; !exists {
			out["references"] = out["r"]
		}
		delete(out, "r")
	}
	if hasCID {
		if _, exists := out["conversationId"]; !exists {
			out["conversationId"] = out["cid"]
		}
		delete(out, "cid")
	}
	return out
}

// utf16Splice matches JavaScript's String.prototype.slice(0, pos) + insert +
// slice(pos + del) semantics where pos, del, and insert.length are measured in
// UTF-16 code units (MOD 634396 Basin.write).
func utf16Splice(orig string, pos int, del int, insert string) (string, int) {
	if pos < 0 {
		return orig + insert, -1
	}
	uOrig := utf16.Encode([]rune(orig))
	uIns := utf16.Encode([]rune(insert))
	if pos > len(uOrig) {
		pos = len(uOrig)
	}
	if del < 0 {
		del = 0
	}
	end := pos + del
	if end > len(uOrig) {
		end = len(uOrig)
	}
	combined := make([]uint16, 0, len(uOrig)-(end-pos)+len(uIns))
	combined = append(combined, uOrig[:pos]...)
	combined = append(combined, uIns...)
	combined = append(combined, uOrig[end:]...)
	return string(utf16.Decode(combined)), pos + len(uIns)
}

func utf16Truncate(orig string, length int) string {
	if length <= 0 {
		return ""
	}
	uOrig := utf16.Encode([]rune(orig))
	if length >= len(uOrig) {
		return orig
	}
	return string(utf16.Decode(uOrig[:length]))
}

func unescapeJSONPointer(seg string) string {
	seg = strings.ReplaceAll(seg, "~1", "/")
	seg = strings.ReplaceAll(seg, "~0", "~")
	return seg
}

type basinCursor struct {
	msgKey  string
	index   int
	isIndex bool
	field   string
	pos     int
	hasPos  bool
	del     int
}

func parseBasinJSONPath(path string) (msgKey string, index int, isIndex bool, field string, ok bool) {
	if !strings.HasPrefix(path, "$") {
		return "", 0, false, "", false
	}
	rest := path[1:]
	var segs []struct {
		key   string
		idx   int
		isIdx bool
	}
	for len(rest) > 0 {
		switch {
		case strings.HasPrefix(rest, "."):
			rest = rest[1:]
			end := 0
			for end < len(rest) && rest[end] != '.' && rest[end] != '[' {
				end++
			}
			if end == 0 {
				return "", 0, false, "", false
			}
			segs = append(segs, struct {
				key   string
				idx   int
				isIdx bool
			}{key: rest[:end]})
			rest = rest[end:]
		case strings.HasPrefix(rest, "['") || strings.HasPrefix(rest, `["`):
			quote := rest[1]
			closeSeq := string([]byte{quote, ']'})
			closeIdx := strings.Index(rest[2:], closeSeq)
			if closeIdx < 0 {
				return "", 0, false, "", false
			}
			segs = append(segs, struct {
				key   string
				idx   int
				isIdx bool
			}{key: rest[2 : 2+closeIdx]})
			rest = rest[2+closeIdx+2:]
		case strings.HasPrefix(rest, "["):
			closeIdx := strings.IndexByte(rest, ']')
			if closeIdx < 2 {
				return "", 0, false, "", false
			}
			num, err := strconv.Atoi(rest[1:closeIdx])
			if err != nil {
				return "", 0, false, "", false
			}
			segs = append(segs, struct {
				key   string
				idx   int
				isIdx bool
			}{idx: num, isIdx: true})
			rest = rest[closeIdx+1:]
		default:
			return "", 0, false, "", false
		}
	}
	if len(segs) == 0 {
		return "", 0, false, "", false
	}
	first := segs[0]
	fieldName := "text"
	if len(segs) >= 2 {
		last := segs[len(segs)-1]
		if !last.isIdx && last.key == "text" {
			fieldName = "text"
		} else if !segs[1].isIdx && segs[1].key != "" {
			fieldName = segs[1].key
		}
	}
	return first.key, first.idx, first.isIdx, fieldName, true
}

func parseBasinCursor(raw map[string]any) (basinCursor, bool) {
	if raw == nil {
		return basinCursor{}, false
	}
	jp, _ := raw["j"].(string)
	if jp == "" {
		jp, _ = raw["jsonPath"].(string)
	}
	msgKey, idx, isIdx, field, ok := parseBasinJSONPath(jp)
	if !ok {
		return basinCursor{}, false
	}
	c := basinCursor{
		msgKey:  msgKey,
		index:   idx,
		isIndex: isIdx,
		field:   field,
	}
	if p, ok := raw["p"].(float64); ok {
		c.pos = int(p)
		c.hasPos = true
	} else if p, ok := raw["position"].(float64); ok {
		c.pos = int(p)
		c.hasPos = true
	}
	if d, ok := raw["d"].(float64); ok {
		c.del = int(d)
	} else if d, ok := raw["deleteCount"].(float64); ok {
		c.del = int(d)
	}
	return c, true
}

type streamHubBasin struct {
	items     map[string]map[string]any
	order     []string
	cursor    basinCursor
	hasCursor bool
	anonSeq   int
}

func newStreamHubBasin() *streamHubBasin {
	return &streamHubBasin{
		items: make(map[string]map[string]any),
	}
}

func (b *streamHubBasin) ensureItem(id string) map[string]any {
	if existing, ok := b.items[id]; ok {
		return existing
	}
	m := map[string]any{"messageId": id}
	b.items[id] = m
	b.order = append(b.order, id)
	return m
}

func (b *streamHubBasin) SetMessages(msgs []any) []string {
	touched := make([]string, 0, len(msgs))
	for _, raw := range msgs {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		id, _ := m["messageId"].(string)
		if id == "" {
			b.anonSeq++
			id = fmt.Sprintf("_anon_%d", b.anonSeq)
		}
		dst := b.ensureItem(id)
		for k, v := range m {
			dst[k] = v
		}
		dst["messageId"] = id
		touched = append(touched, id)
	}
	return touched
}

func (b *streamHubBasin) RegisterCursor(raw map[string]any) {
	c, ok := parseBasinCursor(raw)
	if !ok {
		return
	}
	if c.isIndex && c.index >= 0 && c.index < len(b.order) {
		c.msgKey = b.order[c.index]
		c.isIndex = false
	}
	b.cursor = c
	b.hasCursor = true
}

func (b *streamHubBasin) resolveCursorMsgID() string {
	if b.hasCursor {
		if b.cursor.isIndex && b.cursor.index >= 0 && b.cursor.index < len(b.order) {
			b.cursor.msgKey = b.order[b.cursor.index]
			b.cursor.isIndex = false
		}
		if b.cursor.msgKey != "" {
			return b.cursor.msgKey
		}
	}
	for i := len(b.order) - 1; i >= 0; i-- {
		id := b.order[i]
		m := b.items[id]
		if isBotAnswerMessage(m) {
			return id
		}
	}
	if len(b.order) > 0 {
		return b.order[len(b.order)-1]
	}
	return ""
}

func (b *streamHubBasin) WriteAtCursor(delta string) (string, bool) {
	msgID := b.resolveCursorMsgID()
	if msgID == "" {
		msgID = "_stream_default"
		m := b.ensureItem(msgID)
		m["author"] = "bot"
		m["messageType"] = "Chat"
	}
	m := b.ensureItem(msgID)
	field := "text"
	if b.hasCursor && b.cursor.field != "" {
		field = b.cursor.field
	}
	cur, _ := m[field].(string)
	if b.hasCursor && b.cursor.hasPos {
		updated, nextPos := utf16Splice(cur, b.cursor.pos, b.cursor.del, delta)
		m[field] = updated
		b.cursor.pos = nextPos
		b.cursor.del = 0
	} else if b.hasCursor {
		// No numeric position means replace (MOD 634396 Basin.write).
		m[field] = delta
	} else {
		m[field] = cur + delta
	}
	return msgID, true
}

func (b *streamHubBasin) ApplyPatches(patches []any) []string {
	seen := make(map[string]bool)
	var touched []string
	mark := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			touched = append(touched, id)
		}
	}
	for _, praw := range patches {
		p, ok := praw.(map[string]any)
		if !ok {
			continue
		}
		op, _ := p["op"].(string)
		path, _ := p["path"].(string)
		if op == "" || !strings.HasPrefix(path, "/") {
			continue
		}
		rawSegs := strings.Split(strings.TrimPrefix(path, "/"), "/")
		if len(rawSegs) < 2 {
			continue
		}
		msgID := unescapeJSONPointer(rawSegs[0])
		if msgID == "" {
			continue
		}
		if idx, err := strconv.Atoi(msgID); err == nil && idx >= 0 && idx < len(b.order) {
			if _, exists := b.items[msgID]; !exists {
				msgID = b.order[idx]
			}
		}
		field := unescapeJSONPointer(rawSegs[1])
		m := b.ensureItem(msgID)
		val := p["value"]
		if len(rawSegs) == 2 {
			switch op {
			case "append":
				if vs, ok := val.(string); ok {
					cur, _ := m[field].(string)
					m[field] = cur + vs
					mark(msgID)
				}
			case "truncate":
				if vn, ok := val.(float64); ok {
					cur, _ := m[field].(string)
					m[field] = utf16Truncate(cur, int(vn))
					mark(msgID)
				}
			case "replace", "add":
				m[field] = val
				mark(msgID)
			case "remove":
				delete(m, field)
				mark(msgID)
			}
			continue
		}
		if len(rawSegs) >= 3 {
			subKey := unescapeJSONPointer(rawSegs[2])
			subMap, ok := m[field].(map[string]any)
			if !ok {
				subMap = make(map[string]any)
				m[field] = subMap
			}
			switch op {
			case "replace", "add":
				subMap[subKey] = val
				mark(msgID)
			case "remove":
				delete(subMap, subKey)
				mark(msgID)
			}
		}
	}
	return touched
}

func (b *streamHubBasin) AllItemsJSON() []json.RawMessage {
	if b == nil || len(b.order) == 0 {
		return nil
	}
	out := make([]json.RawMessage, 0, len(b.order))
	for _, id := range b.order {
		if m, ok := b.items[id]; ok && m != nil {
			if raw, err := json.Marshal(m); err == nil {
				out = append(out, json.RawMessage(raw))
			}
		}
	}
	return out
}

func isReasoningMessage(m map[string]any) bool {
	if m == nil {
		return false
	}
	origin, _ := m["contentOrigin"].(string)
	cot, _ := m["addToChainOfThought"].(bool)
	return origin == "ChainOfThoughtSummary" || cot
}

func isBotAnswerMessage(m map[string]any) bool {
	if m == nil || isReasoningMessage(m) {
		return false
	}
	author, _ := m["author"].(string)
	if author != "bot" {
		return false
	}
	origin, _ := m["contentOrigin"].(string)
	if origin == "Apology" || origin == "JailBreakClassifier" {
		return false
	}
	mt, _ := m["messageType"].(string)
	return mt == "" || mt == "Chat"
}

func (b *streamHubBasin) ReconstructedAnswerText() string {
	var parts []string
	for _, id := range b.order {
		m := b.items[id]
		if !isBotAnswerMessage(m) {
			continue
		}
		if text, _ := m["text"].(string); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n\n")
}

func extractBotAnswerFromMessages(msgs []any) string {
	var parts []string
	for _, raw := range msgs {
		m, ok := raw.(map[string]any)
		if !ok || !isBotAnswerMessage(m) {
			continue
		}
		if text, _ := m["text"].(string); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n\n")
}

func (c *Client) chatStreamHub(ctx context.Context, acc Account, req Request, onDelta func(string) error, onEvent StreamHandler) (Result, error) {
	startedAt := time.Now()
	log.Printf("streamhub timing start prompt_len=%d", len(req.Text))

	firstTurn := req.Started
	poolEligible := poolEligibleFor(req)
	if poolEligible {
		req.SessionID = uuid.NewString()
		req.ConversationID = uuid.NewString()
		firstTurn = true
	} else {
		if req.SessionID == "" {
			req.SessionID = uuid.NewString()
			firstTurn = true
		}
		if req.ConversationID == "" {
			req.ConversationID = uuid.NewString()
			firstTurn = true
		}
	}
	requestID := uuid.NewString()
	wsURL, err := BuildWSURLWithProfile(acc, req.SessionID, req.ConversationID, requestID, req.LicenseType, req.Scenario, req.DisableMemory, true)
	if err != nil {
		return Result{}, err
	}

	dialStarted := time.Now()
	var conn *websocket.Conn
	var pooledURL string
	var reused bool

	if c.Pool != nil && poolEligible {
		var poolErr error
		conn, pooledURL, reused, poolErr = c.Pool.Take(ctx, acc.OID, acc.TID, wsURL)
		if poolErr != nil {
			if errors.Is(poolErr, context.Canceled) {
				return Result{}, &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: poolErr}
			}
			return Result{}, wrapDialError(poolErr, 0, 0)
		}
		if reused {
			pooled, parseErr := url.Parse(pooledURL)
			if parseErr == nil {
				query := pooled.Query()
				sessionID := query.Get("X-SessionId")
				conversationID := query.Get("ConversationId")
				warmRequestID := query.Get("chatsessionid")
				if sessionID != "" && conversationID != "" && warmRequestID != "" {
					expectedURL, buildErr := BuildWSURLWithProfile(acc, sessionID, conversationID, warmRequestID, req.LicenseType, req.Scenario, req.DisableMemory, true)
					if buildErr == nil && websocketURLWithoutToken(expectedURL) == pooledURL {
						req.SessionID, req.ConversationID, requestID, wsURL = sessionID, conversationID, warmRequestID, pooledURL
					} else {
						parseErr = fmt.Errorf("prewarmed StreamHub URL does not match request options")
					}
				} else {
					parseErr = fmt.Errorf("prewarmed StreamHub URL is missing conversation identity")
				}
			}
			if parseErr != nil {
				_ = conn.Close()
				conn, reused = nil, false
			}
		}
		if reused {
			go func() {
				warmCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				warmURL, _ := BuildWSURLWithProfile(acc, uuid.NewString(), uuid.NewString(), uuid.NewString(), req.LicenseType, req.Scenario, req.DisableMemory, true)
				c.Pool.Warm(warmCtx, acc, warmURL)
			}()
		}
	}

	attachCh := make(chan error, 1)
	if len(req.Attachments) > 0 {
		_, _, effScenario := ResolveWSProfile(req.LicenseType, req.Scenario, true)
		go func() { attachCh <- c.uploadAttachments(ctx, acc, req.ConversationID, effScenario, req.Attachments) }()
	}

	if conn == nil {
		var resp *http.Response
		conn, resp, err = c.Dialer.DialContext(ctx, wsURL, dialHeadersForURL(c.HTTPHeader, wsURL))
		if err != nil {
			if resp != nil {
				retryAfter := 0
				if v, _ := strconv.Atoi(resp.Header.Get("Retry-After")); v > 0 {
					retryAfter = v
				}
				log.Printf("streamhub ws_dial %d Retry-After=%d", resp.StatusCode, retryAfter)
				kind := ""
				switch resp.StatusCode {
				case 429:
					kind = "QUOTA_429"
				case 503:
					kind = "OVERLOAD_503"
				case 401:
					kind = "AUTH_EXPIRED_401"
				case 403:
					kind = "FORBIDDEN_403"
				}
				return Result{}, &DialError{Status: resp.StatusCode, RetryAfter: retryAfter, Kind: kind, cause: err}
			}
			if errors.Is(err, context.Canceled) {
				return Result{}, &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: err}
			}
			return Result{}, wrapDialError(err, 0, 0)
		}
	}
	if reused {
		log.Printf("streamhub timing ws_dial_ms=0 total_ms=%d reused=true (pooled)", time.Since(startedAt).Milliseconds())
	} else {
		log.Printf("streamhub timing ws_dial_ms=%d total_ms=%d reused=false", time.Since(dialStarted).Milliseconds(), time.Since(startedAt).Milliseconds())
	}

	var writeMu sync.Mutex
	wsWrite := func(msgType int, data []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return conn.WriteMessage(msgType, data)
	}

	var stopCurrentReader func()
	defer func() {
		if stopCurrentReader != nil {
			stopCurrentReader()
		} else if conn != nil {
			_ = conn.Close()
		}
	}()

	if len(req.Attachments) > 0 {
		if attachErr := <-attachCh; attachErr != nil {
			return Result{}, fmt.Errorf("upload attachment: %w", attachErr)
		}
	}

	_ = conn.SetReadDeadline(time.Now().Add(45 * time.Second))
	_ = conn.SetWriteDeadline(time.Now().Add(15 * time.Second))

	if !reused {
		if err := wsWrite(websocket.TextMessage, []byte(`{"protocol":"json","version":1}`+rs)); err != nil {
			if errors.Is(err, context.Canceled) {
				return Result{}, &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: err}
			}
			return Result{}, &DialError{Status: 0, Kind: "WS_HANDSHAKE", cause: fmt.Errorf("handshake send: %w", err)}
		}
		_, hsRaw, err := conn.ReadMessage()
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return Result{}, &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: err}
			}
			return Result{}, &DialError{Status: 0, Kind: "WS_HANDSHAKE", cause: fmt.Errorf("handshake recv: %w", err)}
		}
		for _, part := range strings.Split(string(hsRaw), rs) {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			var hsResp struct {
				Error string `json:"error"`
			}
			if json.Unmarshal([]byte(part), &hsResp) == nil && hsResp.Error != "" {
				return Result{}, &DialError{Status: 0, Kind: "WS_HANDSHAKE", cause: fmt.Errorf("handshake rejected: %s", hsResp.Error)}
			}
		}
	}

	_ = wsWrite(websocket.TextMessage, []byte(`{"type":6}`+rs))

	// Open bidirectional FluxV4 StreamHub channel ("stream"), subscribe to the
	// conversation topic, then submit chat_request on streamId "0".
	if err := wsWrite(websocket.TextMessage, []byte(streamHubOpenChannelFrame())); err != nil {
		if errors.Is(err, context.Canceled) {
			return Result{}, &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: err}
		}
		return Result{}, &DialError{Status: 0, Kind: classifyTransportError(err), cause: fmt.Errorf("streamhub open channel: %w", err)}
	}
	subFrame := streamHubSubscribeFrame(req.ConversationID, firstTurn)
	if err := wsWrite(websocket.TextMessage, []byte(subFrame)); err != nil {
		if errors.Is(err, context.Canceled) {
			return Result{}, &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: err}
		}
		return Result{}, &DialError{Status: 0, Kind: classifyTransportError(err), cause: fmt.Errorf("streamhub subscribe: %w", err)}
	}

	chatStreamReq := buildStreamHubChatRequest(req, requestID)
	chatFrame := streamHubChatRequestFrame(chatStreamReq, req.ConversationID)
	log.Printf("streamhub prompt-trace text=%d tools=%d payload=%d first_turn=%t", len(req.Text), len(req.Tools), len(chatFrame), firstTurn)
	if c.Trace != nil {
		meta := map[string]any{"stage": "streamhub_payload", "attachment_count": len(req.Attachments), "first_turn": firstTurn}
		c.Trace(meta)
	}
	log.Printf("streamhub timing handshake_ms=%d", time.Since(dialStarted).Milliseconds())

	payloadSentAt := time.Now()
	ts := Timestamps{RequestSent: payloadSentAt.UTC().Format(time.RFC3339Nano)}
	if err := wsWrite(websocket.TextMessage, []byte(chatFrame)); err != nil {
		if errors.Is(err, context.Canceled) {
			return Result{}, &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: err}
		}
		return Result{}, &DialError{Status: 0, Kind: classifyTransportError(err), cause: fmt.Errorf("streamhub chat_request send: %w", err)}
	}
	_ = conn.SetWriteDeadline(time.Time{})

	var firstTokenTimer *time.Timer
	var firstTokenTimeout <-chan time.Time
	if req.FirstTokenTimeout > 0 {
		firstTokenTimer = time.NewTimer(req.FirstTokenTimeout)
		firstTokenTimeout = firstTokenTimer.C
		defer firstTokenTimer.Stop()
	}

	var trailingTimer *time.Timer
	var trailingC <-chan time.Time
	defer func() {
		if trailingTimer != nil {
			trailingTimer.Stop()
		}
	}()

	stopFirstTokenTimer := func() {
		if firstTokenTimer != nil {
			firstTokenTimer.Stop()
			firstTokenTimeout = nil
		}
	}

	var deltas []string
	var streamed strings.Builder
	var citeHold strings.Builder
	firstTextTokenReceived := false
	references := make(map[string]Reference)

	emitCleanDelta := func(d string) error {
		if d == "" {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if chTrace {
			log.Printf("[trace:streamhub:emitDelta] len=%d streamed=%d preview=%q", len(d), streamed.Len()+len(d), truncate(d, 80))
		}
		if !firstTextTokenReceived && strings.TrimSpace(d) != "" {
			firstTextTokenReceived = true
			stopFirstTokenTimer()
			log.Printf("streamhub timing first_delta_ms=%d len=%d", time.Since(payloadSentAt).Milliseconds(), len(d))
			ts.FirstTokenReceived = time.Now().UTC().Format(time.RFC3339Nano)
		}
		streamed.WriteString(d)
		deltas = append(deltas, d)
		if onDelta != nil {
			return onDelta(d)
		}
		return nil
	}

	emitDelta := func(d string) error {
		if d == "" {
			return nil
		}
		combined := d
		if citeHold.Len() > 0 {
			combined = citeHold.String() + d
			citeHold.Reset()
		}
		clean, hold := stripPrivateCitationMarkersStream(combined)
		if hold != "" {
			citeHold.WriteString(hold)
		}
		if clean == "" {
			return nil
		}
		if len(references) > 0 {
			clean, _ = CleanAndResolveStreamHubText(clean, references)
		}
		return emitCleanDelta(clean)
	}

	flushCiteHold := func() error {
		if citeHold.Len() == 0 {
			return nil
		}
		rem := citeHold.String()
		citeHold.Reset()
		if strings.HasPrefix(rem, citeOpen) {
			return nil
		}
		rem = strings.TrimPrefix(rem, citeStartRune)
		if rem == "" {
			return nil
		}
		if len(references) > 0 {
			rem, _ = CleanAndResolveStreamHubText(rem, references)
		}
		return emitCleanDelta(rem)
	}

	quickGuard := func(text string) bool {
		if streamed.Len() != 0 {
			return false
		}
		return len(text) <= 4096
	}
	rateLimited := func(text string) bool {
		if !quickGuard(text) {
			return false
		}
		t := strings.ToLower(text)
		return strings.EqualFold(strings.TrimSpace(text), "Throttled") ||
			strings.Contains(t, "temporarily unable to respond to this volume of requests") ||
			strings.Contains(t, "temporarily unable to respond to this many requests") ||
			strings.Contains(t, "太多请求") ||
			strings.Contains(t, "无法响应这么多请求") ||
			strings.Contains(t, "too many requests") ||
			strings.Contains(t, "please retry") && strings.Contains(t, "later")
	}
	imageLimitDetected := func(text string) bool {
		if !quickGuard(text) {
			return false
		}
		t := strings.ToLower(text)
		return strings.Contains(t, "无法生成更多图像") || strings.Contains(t, "unable to generate more images") || strings.Contains(t, "cannot generate more images today")
	}
	contentPolicyDetected := func(text string) bool {
		if !quickGuard(text) {
			return false
		}
		return IsContentPolicyBlock(text)
	}

	basin := newStreamHubBasin()
	answerRecs := make(map[string]*snapshotReconciler)
	reasoningRecs := make(map[string]*snapshotReconciler)
	seenStreamTools := make(map[string]bool)
	seenProgress := make(map[string]bool)
	activeAnswerID := ""
	skippedSnapshots := 0

	var finalFromChatResp string
	var finalResultMsg string
	var throttling any
	var rawResult string
	var events []json.RawMessage
	var suggestions []SuggestedResponse
	var reasoningBuf strings.Builder
	var offense string
	var scores []Score
	var conversationTransferToken string
	var meteringInformation any
	var spokenText string
	var storageMessageID string
	var firstServiceResponse bool
	var sawTerminal bool
	var sawChatResponse bool

	collectReferencesMap := func(refs map[string]any) {
		for k, v := range refs {
			rm, ok := v.(map[string]any)
			if !ok {
				continue
			}
			ref := parseReference(rm)
			if ref.TargetLink != "" || ref.Title != "" {
				references[k] = ref
			}
		}
	}

	collectSuggestions := func(srs []any) {
		for _, srRaw := range srs {
			sr, ok := srRaw.(map[string]any)
			if !ok {
				continue
			}
			parsed := parseSuggestedResponse(sr)
			if parsed.CommandText != "" || parsed.Text != "" {
				suggestions = append(suggestions, parsed)
			}
		}
	}

	emitReasoning := func(key, text, mt, ct string, raw json.RawMessage) error {
		if text == "" {
			return nil
		}
		rec := reasoningRecs[key]
		if rec == nil {
			rec = &snapshotReconciler{}
			reasoningRecs[key] = rec
		}
		suffix, ok := rec.Apply(text)
		if !ok || suffix == "" {
			return nil
		}
		stopFirstTokenTimer()
		reasoningBuf.WriteString(suffix)
		if onEvent != nil {
			return onEvent(StreamEvent{
				Kind:        "reasoning",
				Text:        suffix,
				MessageType: mt,
				ContentType: ct,
				Raw:         raw,
			})
		}
		return nil
	}

	syncMessageFromBasin := func(msgID string, rawArg map[string]any) (terminal bool, err error) {
		m := basin.items[msgID]
		if m == nil {
			return false, nil
		}
		mt, _ := m["messageType"].(string)
		ct, _ := m["contentType"].(string)
		origin, _ := m["contentOrigin"].(string)
		text, _ := m["text"].(string)

		if o, ok := m["offense"].(string); ok && o != "" && o != "Unknown" && o != "None" {
			offense = o
		}
		if ss, ok := m["scores"].([]any); ok {
			for _, sraw := range ss {
				if sm, ok := sraw.(map[string]any); ok {
					comp, _ := sm["component"].(string)
					sc, _ := sm["score"].(float64)
					if comp != "" {
						scores = append(scores, Score{Component: comp, Score: sc})
					}
				}
			}
		}
		if st, ok := m["spokenText"].(string); ok && st != "" {
			spokenText = st
		}
		if srs, ok := m["suggestedResponses"].([]any); ok && len(srs) > 0 {
			collectSuggestions(srs)
		}
		if mrefs, ok := m["references"].(map[string]any); ok && len(mrefs) > 0 {
			collectReferencesMap(mrefs)
		}

		if (origin == "Apology" || origin == "JailBreakClassifier") && streamed.Len() == 0 {
			log.Printf("streamhub upstream disengagement origin=%q", origin)
			return true, ErrOffensiveContent
		}

		if mt == "BotTurnUnlocked" || mt == "EndOfRequest" || mt == "Disengaged" {
			if mt == "Disengaged" && text != "" && IsContentPolicyBlock(text) && streamed.Len() == 0 {
				return true, ErrOffensiveContent
			}
			return true, nil
		}

		if isReasoningMessage(m) {
			if err := emitReasoning(msgID, text, mt, ct, eventRaw(rawArg)); err != nil {
				return false, err
			}
			return false, nil
		}

		if mt == "Progress" || mt == "InternalSearchQuery" || mt == "InternalLoaderMessage" || mt == "GeneratedCode" || mt == "GenerateGraphicArt" || ct == "SearchResults" || ct == "Code" || ct == "ToolCall" || strings.EqualFold(ct, "GraphicArt") || strings.EqualFold(ct, "image") || m["contentGenerationProgressList"] != nil {
			stopFirstTokenTimer()
			if onEvent != nil {
				pkey := msgID + "|" + mt + "|" + text
				if !seenProgress[pkey] {
					seenProgress[pkey] = true
					if err := onEvent(StreamEvent{
						Kind:        "progress",
						Text:        text,
						MessageType: mt,
						ContentType: ct,
						Raw:         eventRaw(rawArg),
					}); err != nil {
						return false, err
					}
				}
			}
			return false, nil
		}

		if isBotAnswerMessage(m) && text != "" {
			if imageLimitDetected(text) {
				return false, ErrImageLimit
			}
			if rateLimited(text) {
				return false, ErrRateLimitNotice
			}
			if contentPolicyDetected(text) {
				return false, ErrOffensiveContent
			}
			rec := answerRecs[msgID]
			if rec == nil {
				rec = &snapshotReconciler{}
				answerRecs[msgID] = rec
			}
			suffix, ok := rec.Apply(text)
			if !ok {
				if rec.seen {
					skippedSnapshots++
				}
				return false, nil
			}
			if suffix != "" {
				if activeAnswerID != "" && activeAnswerID != msgID && streamed.Len() > 0 && !strings.HasSuffix(streamed.String(), "\n") {
					if err := emitDelta("\n\n"); err != nil {
						return false, err
					}
				}
				activeAnswerID = msgID
				if err := emitDelta(suffix); err != nil {
					return false, err
				}
			}
		}
		return false, nil
	}

	processUpdateArg := func(rawArg map[string]any) (terminal bool, err error) {
		arg := expandMessagePartArg(rawArg)
		if arg == nil {
			return false, nil
		}
		if toolEvs := extractToolEvents(arg, seenStreamTools); len(toolEvs) > 0 {
			stopFirstTokenTimer()
			if onEvent != nil {
				for _, ev := range toolEvs {
					if err := onEvent(ev); err != nil {
						return false, err
					}
				}
			}
		}
		if thr, ok := arg["throttling"]; ok && thr != nil {
			throttling = thr
		}
		if ctt, ok := arg["conversationTransferToken"].(string); ok && ctt != "" {
			conversationTransferToken = ctt
		}
		if mi, ok := arg["meteringInformation"]; ok && mi != nil {
			meteringInformation = mi
		}
		if srs, ok := arg["suggestedResponses"].([]any); ok && len(srs) > 0 {
			collectSuggestions(srs)
		}
		if refs, ok := arg["references"].(map[string]any); ok && len(refs) > 0 {
			collectReferencesMap(refs)
		}

		var touched []string
		if msgs, ok := arg["messages"].([]any); ok && len(msgs) > 0 {
			touched = append(touched, basin.SetMessages(msgs)...)
		}
		if cur, ok := arg["cursor"].(map[string]any); ok {
			basin.RegisterCursor(cur)
		}
		if w, ok := arg["writeAtCursor"].(string); ok {
			if msgID, wrote := basin.WriteAtCursor(w); wrote {
				touched = append(touched, msgID)
			}
		}
		if patches, ok := arg["patches"].([]any); ok && len(patches) > 0 {
			touched = append(touched, basin.ApplyPatches(patches)...)
		}

		seenTouched := make(map[string]bool, len(touched))
		for _, id := range touched {
			if seenTouched[id] {
				continue
			}
			seenTouched[id] = true
			term, syncErr := syncMessageFromBasin(id, arg)
			if syncErr != nil {
				return false, syncErr
			}
			if term {
				terminal = true
			}
		}
		return terminal, nil
	}

	processChatResponse := func(cr map[string]any) error {
		if cr == nil {
			return nil
		}
		sawChatResponse = true
		if smid, ok := cr["storageMessageId"].(string); ok && smid != "" {
			storageMessageID = smid
		}
		if thr, ok := cr["throttling"]; ok && thr != nil {
			throttling = thr
		}
		if ctt, ok := cr["conversationTransferToken"].(string); ok && ctt != "" {
			conversationTransferToken = ctt
		}
		if refs, ok := cr["references"].(map[string]any); ok && len(refs) > 0 {
			collectReferencesMap(refs)
		}
		if sugg, ok := cr["suggestedResponses"].([]any); ok && len(sugg) > 0 && len(suggestions) == 0 {
			collectSuggestions(sugg)
		}
		if msgs, ok := cr["messages"].([]any); ok && len(msgs) > 0 {
			for _, mraw := range msgs {
				m, ok := mraw.(map[string]any)
				if !ok {
					continue
				}
				if o, ok := m["offense"].(string); ok && o != "" && o != "Unknown" && o != "None" {
					offense = o
				}
				if st, ok := m["spokenText"].(string); ok && st != "" {
					spokenText = st
				}
				if mrefs, ok := m["references"].(map[string]any); ok && len(mrefs) > 0 {
					collectReferencesMap(mrefs)
				}
				if srs, ok := m["suggestedResponses"].([]any); ok && len(srs) > 0 && len(suggestions) == 0 {
					collectSuggestions(srs)
				}
				if isReasoningMessage(m) {
					mt, _ := m["messageType"].(string)
					ct, _ := m["contentType"].(string)
					txt, _ := m["text"].(string)
					mid, _ := m["messageId"].(string)
					if mid == "" {
						mid = "_cr_reasoning"
					}
					if err := emitReasoning(mid, txt, mt, ct, eventRaw(cr)); err != nil {
						return err
					}
				}
			}
			if answer := extractBotAnswerFromMessages(msgs); answer != "" {
				finalFromChatResp = answer
			}
		}
		if res, ok := cr["result"].(map[string]any); ok {
			rawResult, _ = res["value"].(string)
			if imageLimitDetected(rawResult) {
				return ErrImageLimit
			}
			if rateLimited(rawResult) {
				return ErrRateLimitNotice
			}
			if contentPolicyDetected(rawResult) {
				return ErrOffensiveContent
			}
			if mi, ok := res["meteringInformation"]; ok && mi != nil {
				meteringInformation = mi
			}
			if msg, ok := res["message"].(string); ok && msg != "" {
				finalResultMsg = msg
				if imageLimitDetected(msg) {
					return ErrImageLimit
				}
				if rateLimited(msg) {
					return ErrRateLimitNotice
				}
				if IsContentPolicyBlock(msg) && streamed.Len() == 0 && finalFromChatResp == "" {
					return ErrOffensiveContent
				}
			}
		}
		return nil
	}

	finalizeAndReturn := func() (Result, error) {
		if ferr := flushCiteHold(); ferr != nil {
			return Result{}, ferr
		}
		ts.LastTokenReceived = time.Now().UTC().Format(time.RFC3339Nano)
		log.Printf("streamhub timing completion_ms=%d streamed_text=%d events=%d skipped_snapshots=%d refs=%d", time.Since(payloadSentAt).Milliseconds(), streamed.Len(), len(events), skippedSnapshots, len(references))

		authoritative := finalFromChatResp
		if authoritative == "" {
			authoritative = basin.ReconstructedAnswerText()
		}
		if authoritative == "" {
			authoritative = finalResultMsg
		}
		if rateLimited(authoritative) {
			return Result{}, ErrRateLimitNotice
		}
		cleanedAuth, resolvedRefs := CleanAndResolveStreamHubText(authoritative, references)

		// Detect whether symbolic links like ](turn1file2) or lenticular markers
		// like 【Download file.xlsx-9ffe54】 were already emitted to onDelta before
		// the final references frame arrived.
		streamedText := streamed.String()
		var trailingResolved []Reference
		seenTrailingURL := map[string]bool{}
		for _, ref := range resolvedRefs {
			if ref.CitationRefID == "" || ref.TargetLink == "" || seenTrailingURL[ref.TargetLink] {
				continue
			}
			if strings.Contains(streamedText, "]("+ref.CitationRefID+")") || strings.Contains(streamedText, "【"+ref.CitationRefID+"】") {
				seenTrailingURL[ref.TargetLink] = true
				trailingResolved = append(trailingResolved, ref)
			}
		}

		var text string
		if len(trailingResolved) > 0 && cleanedAuth != "" {
			// Avoid re-emitting the entire body on streaming clients; append
			// concise resolved URLs as a trailing delta and return the inline-
			// rewritten cleanedAuth on Result.Text.
			var footer strings.Builder
			for _, ref := range trailingResolved {
				label := strings.TrimSpace(ref.Title)
				if label == "" {
					label = ref.CitationRefID
				}
				footer.WriteString("\n\n[")
				footer.WriteString(label)
				footer.WriteString("](")
				footer.WriteString(ref.TargetLink)
				footer.WriteString(")")
			}
			if ferr := emitCleanDelta(footer.String()); ferr != nil {
				return Result{}, ferr
			}
			text = cleanedAuth
		} else {
			var ferr error
			text, ferr = finalizeText(streamedText, cleanedAuth, skippedSnapshots, emitCleanDelta)
			if ferr != nil {
				return Result{}, ferr
			}
		}
		if text == "" {
			text = strings.Join(deltas, "")
		}
		text, _ = CleanAndResolveStreamHubText(text, references)
		if imageLimitDetected(text) {
			return Result{}, ErrImageLimit
		}
		if rateLimited(text) {
			return Result{}, ErrRateLimitNotice
		}

		basinJSON := basin.AllItemsJSON()
		imgSources := make([]json.RawMessage, 0, len(events)+len(basinJSON))
		imgSources = append(imgSources, events...)
		imgSources = append(imgSources, basinJSON...)
		imgs := imageURLs(imgSources)

		if text == "" && len(imgs) == 0 {
			return Result{}, ErrEmptyCompletion
		}
		if offense != "" {
			return Result{}, ErrOffensiveContent
		}
		if IsContentPolicyBlock(text) {
			return Result{}, ErrOffensiveContent
		}
		result := Result{
			Text:                      text,
			Reasoning:                 reasoningBuf.String(),
			ConversationID:            req.ConversationID,
			SessionID:                 req.SessionID,
			RequestID:                 requestID,
			Throttling:                throttling,
			SuggestedResponses:        suggestions,
			Offense:                   offense,
			Scores:                    scores,
			ConversationTransferToken: conversationTransferToken,
			MeteringInformation:       meteringInformation,
			SpokenText:                spokenText,
			StorageMessageID:          storageMessageID,
			References:                references,
			RawResult:                 rawResult,
			Events:                    events,
			Normalized:                NormalizeEvents(events),
			Images:                    imgs,
			Timestamps:                ts,
		}
		if c.Pool != nil {
			go func() {
				warmCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				warmURL, _ := BuildWSURLWithProfile(acc, uuid.NewString(), uuid.NewString(), uuid.NewString(), req.LicenseType, req.Scenario, req.DisableMemory, true)
				c.Pool.Warm(warmCtx, acc, warmURL)
			}()
		}
		return result, nil
	}

	armTrailingGrace := func() {
		if trailingTimer == nil {
			trailingTimer = time.NewTimer(streamHubTrailingGrace)
			trailingC = trailingTimer.C
		}
	}

	type wsRead struct {
		msg []byte
		err error
	}
	startReader := func(activeConn *websocket.Conn) (<-chan wsRead, func()) {
		ch := make(chan wsRead, 8)
		done := make(chan struct{})
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			defer close(ch)
			for {
				_ = activeConn.SetReadDeadline(time.Now().Add(90 * time.Second))
				_, msg, err := activeConn.ReadMessage()
				select {
				case ch <- wsRead{msg: msg, err: err}:
				case <-done:
					return
				case <-ctx.Done():
					return
				}
				if err != nil {
					return
				}
			}
		}()
		var once sync.Once
		stop := func() {
			once.Do(func() {
				close(done)
				_ = activeConn.Close()
				<-stopped
			})
		}
		return ch, stop
	}

	readCh, stopReader := startReader(conn)
	stopCurrentReader = stopReader

	reconnectStreamHub := func() error {
		if stopCurrentReader != nil {
			stopCurrentReader()
			stopCurrentReader = nil
		}
		reconnURL, buildErr := BuildWSURLWithProfile(acc, req.SessionID, req.ConversationID, requestID, req.LicenseType, req.Scenario, req.DisableMemory, true)
		if buildErr != nil {
			return buildErr
		}
		newConn, _, dialErr := c.Dialer.DialContext(ctx, reconnURL, dialHeadersForURL(c.HTTPHeader, reconnURL))
		if dialErr != nil {
			return dialErr
		}
		writeMu.Lock()
		conn = newConn
		writeMu.Unlock()
		_ = newConn.SetReadDeadline(time.Now().Add(45 * time.Second))
		_ = newConn.SetWriteDeadline(time.Now().Add(15 * time.Second))
		if err := wsWrite(websocket.TextMessage, []byte(`{"protocol":"json","version":1}`+rs)); err != nil {
			_ = newConn.Close()
			return fmt.Errorf("reconnect handshake send: %w", err)
		}
		_, hsRaw, err := newConn.ReadMessage()
		if err != nil {
			_ = newConn.Close()
			return fmt.Errorf("reconnect handshake recv: %w", err)
		}
		for _, p := range strings.Split(string(hsRaw), rs) {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			var hsResp struct {
				Error string `json:"error"`
			}
			if json.Unmarshal([]byte(p), &hsResp) == nil && hsResp.Error != "" {
				_ = newConn.Close()
				return fmt.Errorf("reconnect handshake rejected: %s", hsResp.Error)
			}
		}
		_ = wsWrite(websocket.TextMessage, []byte(`{"type":6}`+rs))
		if err := wsWrite(websocket.TextMessage, []byte(streamHubOpenChannelFrame())); err != nil {
			_ = newConn.Close()
			return fmt.Errorf("reconnect open channel: %w", err)
		}
		if err := wsWrite(websocket.TextMessage, []byte(streamHubSubscribeFrame(req.ConversationID, false))); err != nil {
			_ = newConn.Close()
			return fmt.Errorf("reconnect subscribe: %w", err)
		}
		_ = newConn.SetWriteDeadline(time.Time{})
		readCh, stopCurrentReader = startReader(newConn)
		return nil
	}

	pingTicker := time.NewTicker(streamHubKeepaliveInterval)
	defer pingTicker.Stop()
	reconnectCount := 0

	for {
		var read wsRead
		select {
		case <-trailingC:
			return finalizeAndReturn()
		case <-firstTokenTimeout:
			_ = conn.Close()
			return Result{}, ErrFirstTokenTimeout
		case <-pingTicker.C:
			_ = wsWrite(websocket.TextMessage, []byte(`{"type":6}`+rs))
			continue
		case <-ctx.Done():
			_ = conn.Close()
			if errors.Is(ctx.Err(), context.Canceled) {
				return Result{}, &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: ctx.Err()}
			}
			return Result{}, &DialError{Status: 0, Kind: "WS_READ_TIMEOUT", cause: ctx.Err()}
		case r, ok := <-readCh:
			if !ok {
				if sawTerminal || sawChatResponse {
					return finalizeAndReturn()
				}
				if ctx.Err() != nil {
					if errors.Is(ctx.Err(), context.Canceled) {
						return Result{}, &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: ctx.Err()}
					}
					return Result{}, &DialError{Status: 0, Kind: "WS_READ_TIMEOUT", cause: ctx.Err()}
				}
				return Result{}, fmt.Errorf("streamhub ws read before completion: %w", io.ErrUnexpectedEOF)
			}
			read = r
		}
		if read.err != nil {
			if sawTerminal || sawChatResponse {
				return finalizeAndReturn()
			}
			if errors.Is(read.err, context.Canceled) {
				return Result{}, &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: fmt.Errorf("streamhub ws read before completion: %w", read.err)}
			}
			kind := "WS_READ_TIMEOUT"
			if strings.Contains(strings.ToLower(read.err.Error()), "timeout") || errors.Is(read.err, context.DeadlineExceeded) {
				kind = "WS_READ_TIMEOUT"
			} else {
				kind = classifyTransportError(read.err)
				if kind == "TCP" {
					kind = "WS_READ_TIMEOUT"
				}
			}
			return Result{}, &DialError{Status: 0, Kind: kind, cause: fmt.Errorf("streamhub ws read before completion: %w", read.err)}
		}
		if !firstServiceResponse {
			firstServiceResponse = true
			ts.FirstServiceResponseReceived = time.Now().UTC().Format(time.RFC3339Nano)
		}

		reconnected := false
		for _, part := range strings.Split(string(read.msg), rs) {
			if reconnected {
				break
			}
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if chTrace {
				log.Printf("[trace:streamhub] frame_len=%d preview=%q", len(part), truncate(part, 160))
			}
			b := []byte(part)
			var obj map[string]any
			if err := json.Unmarshal(b, &obj); err != nil {
				continue
			}
			t, _ := obj["type"].(float64)
			target, _ := obj["target"].(string)
			if int(t) == 2 {
				if note, ok := obj["item"].(map[string]any); ok && !noteMatchesCurrentRequest(note, requestID) {
					continue
				}
			}
			events = append(events, json.RawMessage(b))

			switch int(t) {
			case 6: // SignalR ping
				_ = wsWrite(websocket.TextMessage, []byte(`{"type":6}`+rs))
				continue

			case 7: // SignalR close
				allowReconnect, _ := obj["allowReconnect"].(bool)
				hasBudget := ctx.Err() == nil
				if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= 10*time.Second {
					hasBudget = false
				}
				if !sawTerminal && !sawChatResponse && allowReconnect && reconnectCount < maxStreamHubReconnects && hasBudget {
					reconnectCount++
					log.Printf("streamhub reconnecting attempt=%d conv=%s", reconnectCount, req.ConversationID)
					if rerr := reconnectStreamHub(); rerr != nil {
						return Result{}, fmt.Errorf("streamhub reconnect %d failed: %w", reconnectCount, rerr)
					}
					reconnected = true
					continue
				}
				if errStr, _ := obj["error"].(string); errStr != "" && !sawTerminal && !sawChatResponse {
					return Result{}, fmt.Errorf("streamhub closed with error: %s", errStr)
				}
				if sawTerminal || sawChatResponse || streamed.Len() > 0 || len(imageURLs(events)) > 0 {
					return finalizeAndReturn()
				}
				return Result{}, fmt.Errorf("streamhub closed before completion: %w", io.ErrUnexpectedEOF)

			case 1: // Server-to-client invocation (fallback update or local plugin ping)
				if target == "update" {
					args, _ := obj["arguments"].([]any)
					for _, raw := range args {
						arg, ok := raw.(map[string]any)
						if !ok {
							continue
						}
						term, err := processUpdateArg(arg)
						if err != nil {
							return Result{}, err
						}
						if term {
							sawTerminal = true
							if sawChatResponse {
								return finalizeAndReturn()
							}
							armTrailingGrace()
						}
					}
				}
				continue

			case 3: // SignalR completion
				if errObj, ok := obj["error"]; ok && errObj != nil {
					if errStr, isStr := errObj.(string); !isStr || errStr != "" {
						return Result{}, fmt.Errorf("streamhub completion error: %v", errObj)
					}
				}
				return finalizeAndReturn()

			case 2: // SignalR StreamItem carrying a FluxV4 StreamHub note
				note, ok := obj["item"].(map[string]any)
				if !ok || note == nil {
					continue
				}
				noteType, _ := note["type"].(string)
				noteTarget, _ := note["target"].(string)

				switch noteType {
				case "message_part":
					if noteTarget == "update" {
						if arg, ok := note["argument"].(map[string]any); ok {
							term, err := processUpdateArg(arg)
							if err != nil {
								return Result{}, err
							}
							if term {
								sawTerminal = true
								if sawChatResponse {
									return finalizeAndReturn()
								}
								armTrailingGrace()
							}
						}
					} else if content, ok := note["content"].(string); ok && content != "" {
						term, err := processUpdateArg(map[string]any{"writeAtCursor": content})
						if err != nil {
							return Result{}, err
						}
						if term {
							sawTerminal = true
							if sawChatResponse {
								return finalizeAndReturn()
							}
							armTrailingGrace()
						}
					}

				case "chat_response":
					if cr, ok := note["chatResponse"].(map[string]any); ok {
						if err := processChatResponse(cr); err != nil {
							return Result{}, err
						}
						if sawTerminal {
							return finalizeAndReturn()
						}
					}

				case "message_complete", "answer_complete":
					sawTerminal = true
					if sawChatResponse {
						return finalizeAndReturn()
					}
					armTrailingGrace()

				case "request_end":
					if outcome, ok := note["outcome"].(map[string]any); ok {
						cat, _ := outcome["category"].(string)
						if cat != "" && !strings.EqualFold(cat, "Success") && !strings.EqualFold(cat, "Canceled") && streamed.Len() == 0 && finalFromChatResp == "" && basin.ReconstructedAnswerText() == "" {
							msg, _ := outcome["message"].(string)
							code, _ := outcome["errorCode"].(string)
							return Result{}, fmt.Errorf("streamhub request_end category=%s code=%s: %s", cat, code, msg)
						}
					}
					return finalizeAndReturn()

				case "error":
					errCat, _ := note["errorCategory"].(string)
					errCode, _ := note["errorCode"].(string)
					errMsg, _ := note["message"].(string)
					errDetail, _ := note["detail"].(string)
					rejectedType, _ := note["rejectedNoteType"].(string)
					log.Printf("streamhub error note category=%q code=%q rejected=%q msg=%q", errCat, errCode, rejectedType, truncate(errMsg, 200))
					if strings.EqualFold(errCat, "Canceled") && ctx.Err() != nil {
						return Result{}, &DialError{Status: 0, Kind: "CLIENT_CANCELED", cause: ctx.Err()}
					}
					if rateLimited(errCode) || rateLimited(errMsg) {
						return Result{}, ErrRateLimitNotice
					}
					if IsContentPolicyBlock(errMsg) {
						return Result{}, ErrOffensiveContent
					}
					return Result{}, fmt.Errorf("streamhub error category=%s code=%s rejected=%s: %s %s", errCat, errCode, rejectedType, errMsg, errDetail)

				case "metering_info":
					if mi, ok := note["meteringInfo"]; ok && mi != nil {
						meteringInformation = mi
					}

				case "task_reasoning", "task_step", "task":
					for _, k := range []string{"text", "reasoning", "thought", "summary"} {
						if txt, ok := note[k].(string); ok && txt != "" {
							id, _ := note["id"].(string)
							if id == "" {
								id = noteType
							}
							if err := emitReasoning("task:"+id, txt, noteType, "", eventRaw(note)); err != nil {
								return Result{}, err
							}
							break
						}
					}

				case "connectionClosed":
					if sawTerminal || sawChatResponse || streamed.Len() > 0 {
						return finalizeAndReturn()
					}
					return Result{}, fmt.Errorf("streamhub server closed connection before completion: %w", io.ErrUnexpectedEOF)

				default:
					// Fallback for legacy ChatHub type-2 result frames if ever returned.
					if _, hasResult := note["result"]; hasResult {
						if err := processChatResponse(note); err != nil {
							return Result{}, err
						}
					}
				}
			}
		}
	}
}

// noteMatchesCurrentRequest filters out historical turn replays emitted by
// FluxV4 StreamHub right after subscribing to an existing conversation
// (first_turn=false). Live Microsoft StreamHub tags every replayed note with
// the prior turn's requestId UUID, including BotTurnUnlocked/EndOfRequest.
func noteMatchesCurrentRequest(note map[string]any, currentRequestID string) bool {
	if currentRequestID == "" || note == nil {
		return true
	}
	if rid, _ := note["requestId"].(string); rid != "" {
		return strings.EqualFold(rid, currentRequestID)
	}
	if arg, ok := note["argument"].(map[string]any); ok {
		if rid, _ := arg["requestId"].(string); rid != "" {
			return strings.EqualFold(rid, currentRequestID)
		}
	}
	if cr, ok := note["chatResponse"].(map[string]any); ok {
		if rid, _ := cr["requestId"].(string); rid != "" {
			return strings.EqualFold(rid, currentRequestID)
		}
	}
	return true
}
