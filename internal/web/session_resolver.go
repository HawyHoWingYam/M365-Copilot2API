package web

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// sessionBinding 璁板綍涓€娆″唴瀹归敭澶嶇敤鐨勪細璇濄€侷dentity 瀛楁锛圛P/user锛変粎浣?
// 璇婃柇鍏冩暟鎹繚鐣欙紝鍖归厤鍒ゅ畾鍙緷璧栦笂涓嬫枃鍐呭锛岃 Resolve 鐨勫唴瀹归敭閫昏緫銆?
type pendingToolCall struct {
	CallID    string `json:"callId"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type sessionBinding struct {
	SessionID      string    `json:"sessionId"`
	ConversationID string    `json:"conversationId"`
	AccountID      string    `json:"accountId"`
	CreatedAt      time.Time `json:"createdAt"`
	LastUsedAt     time.Time `json:"lastUsedAt"`
	IPFingerprint  string    `json:"ipFingerprint,omitempty"`
	UserField      string    `json:"userField,omitempty"`
	ContextFinger  string    `json:"contextFinger,omitempty"`
	// ContextHistory 鎸佷箙鍖栦繚瀛樻渶杩戜竴娆″崗璁殑瀹屾暣娑堟伅锛屼緵閲嶅惎鍚庣户缁仛
	// 鍐呭鍓嶇紑鍖归厤锛岄伩鍏嶈繘绋嬮噸鍚鑷存墍鏈変細璇濋敭鍏ㄩ儴澶辨晥銆?
	ContextHistory   []oaiMsg          `json:"contextHistory,omitempty"`
	PendingToolCalls []pendingToolCall `json:"pendingToolCalls,omitempty"`
	// Tenant isolates a binding to the API key that created it. Every read,
	// match, resume, and delete is scoped to the caller's tenant so one key can
	// never touch another key's conversations. An empty tenant marks a legacy
	// binding (created before this field existed): it is treated as unowned and
	// is never returned to a keyed caller.
	Tenant string `json:"tenant,omitempty"`
	// ExplicitID is the client-supplied X-M365-Session-Id. It is namespaced per
	// tenant via byExplicit so two tenants may use the same id without colliding.
	ExplicitID          string `json:"explicitId,omitempty"`
	SessionKey          string `json:"sessionKey,omitempty"`
	WorkIQ              bool   `json:"workIQ,omitempty"`
	PendingWorkIQCreate bool   `json:"pendingWorkIQCreate,omitempty"`
}

type sessionResolver struct {
	mu          sync.Mutex
	path        string
	sessions    map[string]sessionBinding
	inFlight    map[string]struct{}
	byExplicit  map[string]string // explicitID -> sessionID
	byUserField map[string]string // userField -> sessionID
	byIPFinger  map[string]string // ipFingerprint -> sessionID
	byContext   map[string]string // contextFingerprint -> sessionID
	ttl         time.Duration
	contextTTL  time.Duration
	maxSessions int
	persist     *persistStore
}

const defaultMaxSessions = 1000

// maxRetainedBytes caps the serialized size of every history-bearing store
// (sessions.json, conversations.json). Long requests share the same few
// hundred KB slices, so without a byte budget a burst of long-context calls
// makes the next flush (every M365_PERSIST_INTERVAL) re-marshal gigabytes.
const maxRetainedBytes = 32 << 20

// historyBytes approximates the retained size of one session's stored request
// history. It reuses the same JSON encoding the flush path writes, so the
// eviction budget tracks what the disk actually receives.

func openSessionResolver() *sessionResolver {
	// 闂茬疆 2 灏忔椂鍗宠涓鸿繃鏈燂紙鐢ㄦ埛锛? 灏忔椂涓嶆椿璺冨凡缁忕畻涔咃級銆備細璇濊繃鏈熷悗
	// 浠?sessions.json 鍓旈櫎锛屼簯绔璇濅氦缁?auto_cleanup 鎸夌浉鍚岀獥鍙ｅ洖鏀躲€?
	ttl := 2 * time.Hour
	if v := os.Getenv("M365_SESSION_TTL_MINUTES"); v != "" {
		if d, err := time.ParseDuration(v + "m"); err == nil {
			ttl = d
		}
	}
	contextTTL := 2 * time.Hour
	if v := os.Getenv("M365_CONTEXT_TTL_MINUTES"); v != "" {
		if d, err := time.ParseDuration(v + "m"); err == nil {
			contextTTL = d
		}
	}
	path := strings.TrimSpace(os.Getenv("M365_SESSION_CACHE"))
	if path == "" {
		if dir := strings.TrimSpace(os.Getenv("M365_DATA_DIR")); dir != "" {
			path = filepath.Join(dir, "sessions.json")
		} else {
			path = "sessions.json"
		}
	}
	sr := &sessionResolver{
		path:        path,
		sessions:    map[string]sessionBinding{},
		inFlight:    map[string]struct{}{},
		byExplicit:  map[string]string{},
		byUserField: map[string]string{},
		byIPFinger:  map[string]string{},
		byContext:   map[string]string{},
		ttl:         ttl,
		contextTTL:  contextTTL,
		maxSessions: defaultMaxSessions,
	}
	sr.persist = &persistStore{flush: sr.flush}
	sr.loadLocked()
	return sr
}

func (sr *sessionResolver) loadLocked() {
	if b, err := os.ReadFile(sr.path); err == nil {
		var list []sessionBinding
		if err := json.Unmarshal(b, &list); err == nil {
			now := time.Now().UTC()
			for _, s := range list {
				if now.Sub(s.LastUsedAt) > sr.ttl {
					continue
				}
				sr.reindexLocked(s)
			}
		}
	}
}

// flush 在锁内生成快照，锁外写盘。
func (sr *sessionResolver) flush() error {
	sr.mu.Lock()
	list := make([]sessionBinding, 0, len(sr.sessions))
	for _, s := range sr.sessions {
		list = append(list, s)
	}
	b, err := json.MarshalIndent(list, "", "  ")
	sr.mu.Unlock()
	if err != nil {
		return err
	}
	return writeFileAtomic(sr.path, b, 0o600)
}

func (sr *sessionResolver) reindexLocked(s sessionBinding) {
	sr.sessions[s.SessionID] = s
	if s.ExplicitID != "" {
		sr.byExplicit[explicitKey(s.Tenant, s.ExplicitID)] = s.SessionID
	}
	if s.UserField != "" {
		sr.byUserField[s.UserField] = s.SessionID
	}
	if s.IPFingerprint != "" {
		sr.byIPFinger[s.IPFingerprint] = s.SessionID
	}
	if s.ContextFinger != "" {
		sr.byContext[s.ContextFinger] = s.SessionID
	}
}

func (sr *sessionResolver) evictLocked() {
	now := time.Now().UTC()
	for id, s := range sr.sessions {
		if now.Sub(s.LastUsedAt) > sr.ttl {
			sr.dropLocked(id, s)
		}
	}
	if len(sr.sessions) > sr.maxSessions {
		// Bound memory by dropping the least recently used sessions.
		ids := make([]string, 0, len(sr.sessions))
		last := make(map[string]time.Time, len(sr.sessions))
		for id, s := range sr.sessions {
			ids = append(ids, id)
			last[id] = s.LastUsedAt
		}
		sort.Slice(ids, func(i, j int) bool { return last[ids[i]].Before(last[ids[j]]) })
		for _, id := range ids[:len(sr.sessions)-sr.maxSessions] {
			sr.dropLocked(id, sr.sessions[id])
		}
	}
	sr.evictBytesLocked()
}

// evictBytesLocked drops the least recently used sessions until the stored
// request history fits the byte budget. Count caps alone cannot bound memory
// when each session may hold hundreds of KB of context.
func (sr *sessionResolver) evictBytesLocked() {
	for {
		total := int64(0)
		oldest := ""
		var oldestAt time.Time
		for id, s := range sr.sessions {
			total += int64(historyBytes(s.ContextHistory))
			if oldest == "" || s.LastUsedAt.Before(oldestAt) {
				oldest, oldestAt = id, s.LastUsedAt
			}
		}
		if total <= maxRetainedBytes || oldest == "" {
			return
		}
		sr.dropLocked(oldest, sr.sessions[oldest])
	}
}

// historyBytes approximates the JSON cost of one stored request history.
func historyBytes(msgs []oaiMsg) int {
	n := 16
	for _, m := range msgs {
		n += 32 + len(m.Role) + len(m.Name) + len(m.ToolCallID) + len(m.ReasoningContent)
		n += contentBytes(m.Content)
		for _, call := range m.ToolCalls {
			if b, err := json.Marshal(call); err == nil {
				n += len(b)
			}
		}
	}
	return n
}

// contentBytes sizes message content without allocating: plain strings are
// measured directly, multipart payloads reuse the same flattening the request
// pipeline uses.
func contentBytes(c any) int {
	switch v := c.(type) {
	case nil:
		return 0
	case string:
		return len(v)
	case []byte:
		return len(v)
	case []any:
		n := 0
		for _, part := range v {
			if m, ok := part.(map[string]any); ok {
				n += contentBytes(m["text"]) + contentBytes(m["input_text"]) + contentBytes(m["image_url"]) + contentBytes(m["file_url"])
			}
		}
		return n
	default:
		if b, err := json.Marshal(v); err == nil {
			return len(b)
		}
		text := strings.Join(strings.Fields(contentToString(v)), " ")
		return len(text)
	}
}

func (sr *sessionResolver) dropLocked(id string, s sessionBinding) {
	delete(sr.sessions, id)
	if s.ExplicitID != "" {
		delete(sr.byExplicit, explicitKey(s.Tenant, s.ExplicitID))
	}
	if sr.byUserField[s.UserField] == id {
		delete(sr.byUserField, s.UserField)
	}
	if sr.byIPFinger[s.IPFingerprint] == id {
		delete(sr.byIPFinger, s.IPFingerprint)
	}
	if sr.byContext[s.ContextFinger] == id {
		delete(sr.byContext, s.ContextFinger)
	}
}

type ResolveResult struct {
	SessionID      string
	ConversationID string
	AccountID      string
	MatchedBy      string
	IsNew          bool
	// HistoryLen 鏄鐢ㄥ懡涓椂"浜戠瀵硅瘽宸插寘鍚殑娑堟伅鏉℃暟"锛?
	// 鍗冲閲忓彂閫佺殑璧风偣涓嬫爣锛坆ody.Messages[HistoryLen:] 鍙彂鏂板閮ㄥ垎锛夈€?
	HistoryLen          int
	PendingWorkIQCreate bool
}

func clientIPFingerprint(r *http.Request) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	ua := r.Header.Get("User-Agent")
	data := host + "|" + ua
	h := sha256.Sum256([]byte(data))
	return hex.EncodeToString(h[:16])
}

func contextFingerprint(messages []oaiMsg) string {
	if len(messages) == 0 {
		return ""
	}
	var parts []string
	limit := len(messages)
	if limit > 3 {
		limit = 3
	}
	for i := len(messages) - limit; i < len(messages); i++ {
		m := messages[i]
		parts = append(parts, m.Role+":"+contentToString(m.Content))
	}
	data := strings.Join(parts, "||")
	h := sha256.Sum256([]byte(data))
	return hex.EncodeToString(h[:16])
}

func (sr *sessionResolver) Resolve(r *http.Request, body *oaiReq) ResolveResult {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	sr.evictLocked()

	tenant := tenantFromRequest(r)
	explicitID := r.Header.Get("X-M365-Session-Id")

	// 瀹㈡埛绔樉寮忔寚瀹氱殑浼氳瘽 ID 鏄渶楂樹紭鍏堢殑缁帴璇箟锛氫笉鍙備笌浠讳綍韬唤鍒ゅ畾锛?
	// 鐢辫皟鐢ㄦ柟涓诲姩鍐冲畾瑕佺户缁摢涓簯绔璇濄€?
	if explicitID != "" {
		if sessID, ok := sr.byExplicit[explicitKey(tenant, explicitID)]; ok {
			if sess, ok := sr.sessions[sessID]; ok && sess.Tenant == tenant {
				sess.LastUsedAt = time.Now().UTC()
				sr.sessions[sessID] = sess
				sr.persist.markDirty()
				return ResolveResult{
					SessionID:           sess.SessionID,
					ConversationID:      sess.ConversationID,
					AccountID:           sess.AccountID,
					MatchedBy:           "explicit",
					IsNew:               false,
					HistoryLen:          len(sess.ContextHistory),
					PendingWorkIQCreate: sess.PendingWorkIQCreate,
				}
			}
		}
		// An explicit client chat id is authoritative. An unbound id starts a
		// new chat and must not fall through to an implicit content match.
		return ResolveResult{IsNew: true}
	}

	// 鍐呭閿細鍗忚娑堟伅鍚嶅簭鍒椾弗鏍肩瓑浜庢煇涓凡璁板綍浼氳瘽鐨勫巻鍙叉椂鐩存帴澶嶇敤杩欎釜
	// 浜戠瀵硅瘽锛屼絾鍙湪鍚屼竴 IP/UA 鎸囩汗涓嬶紝閬垮厤鐭秷鎭湪涓嶅悓鐢ㄦ埛闂翠簰绔?
	// HistoryLen 杩斿洖璇ュ墠缂€闀垮害锛屼笂灞傛嵁姝ゅ彧鍙戦€?messages[HistoryLen:] 澧為噺銆?
	ipFinger := clientIPFingerprint(r)
	if bestID, n := sr.matchContextLocked(tenant, ipFinger, body.workIQ, body.Messages); bestID != "" {
		sess := sr.sessions[bestID]
		sess.LastUsedAt = time.Now().UTC()
		sr.sessions[bestID] = sess
		sr.persist.markDirty()
		return ResolveResult{
			SessionID:           sess.SessionID,
			ConversationID:      sess.ConversationID,
			AccountID:           sess.AccountID,
			MatchedBy:           fmt.Sprintf("context_prefix_%d", n),
			IsNew:               false,
			HistoryLen:          n,
			PendingWorkIQCreate: sess.PendingWorkIQCreate,
		}
	}

	// 寮辩害鏉熷厹搴曪細鍐呭涓嶆瀯鎴愪弗鏍煎墠缂€锛屼絾涓庢煇涓巻鍙查珮搴︾浉浼硷紙濡傚鎴风
	// 鏈湴鎴柇浜嗗巻鍙诧級锛屼粛澶嶇敤璇ヤ細璇濄€傛鏃跺閲忚竟鐣屾湭鐭ワ紝涓婂眰鍙戦€佸叏閲忋€?
	suffixID, suffixN := sr.matchSuffixLocked(tenant, ipFinger, body.workIQ, body.Messages)
	if suffixID != "" {
		sess := sr.sessions[suffixID]
		sess.LastUsedAt = time.Now().UTC()
		sr.sessions[suffixID] = sess
		sr.persist.markDirty()
		return ResolveResult{
			SessionID:           sess.SessionID,
			ConversationID:      sess.ConversationID,
			AccountID:           sess.AccountID,
			MatchedBy:           fmt.Sprintf("context_suffix_%d", suffixN),
			IsNew:               false,
			HistoryLen:          suffixN,
			PendingWorkIQCreate: sess.PendingWorkIQCreate,
		}
	}

	return ResolveResult{IsNew: true}
}

func (sr *sessionResolver) matchSuffixLocked(tenant, ipFinger string, workIQ bool, messages []oaiMsg) (string, int) {
	if len(messages) < 2 {
		return "", 0
	}
	type match struct {
		id     string
		n      int
		recent time.Time
	}
	best := match{}
	minSuffix := 2
	for id, sess := range sr.sessions {
		if time.Since(sess.LastUsedAt) > sr.contextTTL {
			continue
		}
		if sess.Tenant != tenant {
			continue
		}
		if sess.IPFingerprint != ipFinger {
			continue
		}
		if sess.WorkIQ != workIQ {
			continue
		}
		hist := sess.ContextHistory
		if len(hist) < minSuffix {
			continue
		}
		n := suffixMatchLen(hist, messages)
		if n >= minSuffix && (n > best.n || (n == best.n && sess.LastUsedAt.After(best.recent))) {
			best = match{id: id, n: n, recent: sess.LastUsedAt}
		}
	}
	return best.id, best.n
}

func suffixMatchLen(hist, msgs []oaiMsg) int {
	maxN := len(hist)
	if maxN > len(msgs) {
		maxN = len(msgs)
	}
	n := 0
	for i := 1; i <= maxN; i++ {
		if messagesEqual(hist[len(hist)-i], msgs[len(msgs)-i]) {
			n = i
		} else {
			break
		}
	}
	return n
}

// matchContextLocked 浠庡叏閮ㄤ細璇濅腑鎵惧埌鍏?contextHistory 涓ユ牸浣滀负娑堟伅鍓嶇紑鐨?
// 閭ｄ釜浼氳瘽锛涘彧閫夊墠缂€鏈€闀跨殑涓€涓紝閬垮厤鐭墠缂€鍦ㄤ笉鍚屼細璇濋棿浜掓挒銆傝繑鍥?
// (sessionID, 鍖归厤鍒扮殑娑堟伅鏉℃暟)銆?
func (sr *sessionResolver) matchContextLocked(tenant, ipFinger string, workIQ bool, messages []oaiMsg) (string, int) {
	if len(messages) == 0 {
		return "", 0
	}
	type match struct {
		id     string
		n      int
		recent time.Time
	}
	best := match{}
	for id, sess := range sr.sessions {
		if time.Since(sess.LastUsedAt) > sr.contextTTL {
			continue
		}
		if sess.Tenant != tenant {
			continue
		}
		if sess.IPFingerprint != ipFinger {
			continue
		}
		if sess.WorkIQ != workIQ {
			continue
		}
		n := contextPrefixLen(sess.ContextHistory, messages)
		if n >= 1 && (n > best.n || (n == best.n && sess.LastUsedAt.After(best.recent))) {
			best = match{id: id, n: n, recent: sess.LastUsedAt}
		}
	}
	return best.id, best.n
}

// contextPrefixLen 杩斿洖 hist 鏄惁涓ユ牸鏄?msgs 鐨勫墠缂€銆俬ist 涓虹┖鎴栦笉鏄墠缂€
// 鏃惰繑鍥?0锛涘懡涓椂杩斿洖 len(hist)锛屽嵆澧為噺鍙戦€佽捣鐐广€?
// atom 杈圭晫妫€鏌ワ細hist 蹇呴』鍦?msgs 鐨勫師瀛愯竟鐣屼笂缁撴潫锛屽惁鍒欒涓洪潪鍘熷瓙鍒囧壊鑰岃繑鍥?0銆?
func contextPrefixLen(hist, msgs []oaiMsg) int {
	if len(hist) == 0 || len(msgs) < len(hist) {
		return 0
	}
	for i := range hist {
		if !messagesEqual(hist[i], msgs[i]) {
			return 0
		}
	}
	atoms := buildAtoms(msgs)
	boundary := false
	for _, a := range atoms {
		if a.End == len(hist) {
			boundary = true
			break
		}
		if a.End > len(hist) {
			break
		}
	}
	if !boundary && len(msgs) > len(hist) {
		last, next := hist[len(hist)-1], msgs[len(hist)]
		if last.Role == "assistant" && len(last.ToolCalls) > 0 && next.Role == "tool" {
			for _, call := range last.ToolCalls {
				if id, _ := call["id"].(string); id != "" && id == next.ToolCallID {
					boundary = true
					break
				}
			}
		}
	}
	if !boundary {
		return 0
	}
	return len(hist)
}

// messagesEqual 鍒ゅ畾涓ゆ潯娑堟伅鍦ㄤ細璇濋敭鎰忎箟涓婄瓑浠凤細role 涓庢枃鏈唴瀹逛竴鑷淬€?
// 蹇界暐 tool_calls 鐨?ID 缁嗚妭锛堜細璇濋敭鍙叧蹇冨唴瀹瑰浣曡妯″瀷娑堝寲锛夈€?
func messagesEqual(a, b oaiMsg) bool {
	if a.Role != b.Role {
		return false
	}
	ta := contentToString(a.Content)
	tb := contentToString(b.Content)
	if ta != tb {
		return false
	}
	if (a.ToolCalls == nil) != (b.ToolCalls == nil) {
		return false
	}
	for i := range a.ToolCalls {
		if i >= len(b.ToolCalls) {
			return false
		}
		if toolCallEqual(a.ToolCalls[i], b.ToolCalls[i]) {
			continue
		}
		return false
	}
	return len(a.ToolCalls) == len(b.ToolCalls)
}

// toolCallEqual ignores replay-generated IDs and canonicalizes unambiguous JSON
// object arguments; all other argument text must match byte-for-byte.
func toolCallEqual(x, y map[string]any) bool {
	xFunc, _ := x["function"].(map[string]any)
	yFunc, _ := y["function"].(map[string]any)
	xn, _ := xFunc["name"].(string)
	yn, _ := yFunc["name"].(string)
	if xn != yn {
		return false
	}
	xa, _ := xFunc["arguments"].(string)
	ya, _ := yFunc["arguments"].(string)
	if xa == ya {
		return true
	}
	return toolArgumentsEqual(xa, ya, true)
}

// shortcut: arguments over 64 KiB remain byte-exact in resolver matching and pending reconciliation; raise only if large reformatted calls must match.
const maxToolArgumentNormalizationBytes = 64 << 10

func toolArgumentsEqual(a, b string, objectOnly bool) bool {
	if len(a) > maxToolArgumentNormalizationBytes || len(b) > maxToolArgumentNormalizationBytes {
		return false
	}
	x, xOK := decodeSafeToolArgument(a)
	y, yOK := decodeSafeToolArgument(b)
	if !xOK || !yOK {
		return false
	}
	if objectOnly {
		if _, ok := x.(map[string]any); !ok {
			return false
		}
		if _, ok := y.(map[string]any); !ok {
			return false
		}
	}
	return structuredJSONValuesEqual(x, y)
}

func decodeSafeToolArgument(raw string) (any, bool) {
	if !json.Valid([]byte(raw)) || hasUnpairedEscapedSurrogate(raw) {
		return nil, false
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	return decodeUniqueJSONValue(decoder)
}

func structuredJSONValuesEqual(a, b any) bool {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for key, value := range x {
			other, exists := y[key]
			if !exists || !structuredJSONValuesEqual(value, other) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !structuredJSONValuesEqual(x[i], y[i]) {
				return false
			}
		}
		return true
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		xCanonical, xOK := canonicalExactJSONNumber(string(x))
		yCanonical, yOK := canonicalExactJSONNumber(string(y))
		return xOK && yOK && xCanonical == yCanonical
	default:
		return reflect.DeepEqual(a, b)
	}
}

func canonicalExactJSONNumber(raw string) (string, bool) {
	mantissa := raw
	exponentText := ""
	if index := strings.IndexAny(raw, "eE"); index >= 0 {
		mantissa, exponentText = raw[:index], raw[index+1:]
	}
	negative := strings.HasPrefix(mantissa, "-")
	if negative {
		mantissa = mantissa[1:]
	}
	fractionDigits := 0
	if index := strings.IndexByte(mantissa, '.'); index >= 0 {
		fractionDigits = len(mantissa) - index - 1
		mantissa = mantissa[:index] + mantissa[index+1:]
	}
	digits := strings.TrimLeft(mantissa, "0")
	if digits == "" {
		return "0", true
	}
	trailingZeros := len(digits) - len(strings.TrimRight(digits, "0"))
	digits = digits[:len(digits)-trailingZeros]

	// Keep the exponent input-sized; never expand powers of ten.
	var exponent, adjustment big.Int
	if exponentText != "" {
		if _, ok := exponent.SetString(exponentText, 10); !ok {
			return "", false
		}
	}
	adjustment.SetInt64(int64(fractionDigits))
	exponent.Sub(&exponent, &adjustment)
	adjustment.SetInt64(int64(trailingZeros))
	exponent.Add(&exponent, &adjustment)
	if negative {
		digits = "-" + digits
	}
	return digits + "e" + exponent.String(), true
}

func hasUnpairedEscapedSurrogate(raw string) bool {
	for i := 0; i < len(raw); {
		if raw[i] != '"' {
			i++
			continue
		}
		i++
		for i < len(raw) && raw[i] != '"' {
			if raw[i] != '\\' {
				i++
				continue
			}
			if raw[i+1] != 'u' {
				i += 2
				continue
			}
			code := escapedCodeUnit(raw[i+2 : i+6])
			if code >= 0xd800 && code <= 0xdbff {
				if i+12 > len(raw) || raw[i+6] != '\\' || raw[i+7] != 'u' {
					return true
				}
				low := escapedCodeUnit(raw[i+8 : i+12])
				if low < 0xdc00 || low > 0xdfff {
					return true
				}
				i += 12
				continue
			}
			if code >= 0xdc00 && code <= 0xdfff {
				return true
			}
			i += 6
		}
		i++
	}
	return false
}

func escapedCodeUnit(raw string) uint16 {
	var value uint16
	for i := 0; i < len(raw); i++ {
		value <<= 4
		switch c := raw[i]; {
		case c >= '0' && c <= '9':
			value |= uint16(c - '0')
		case c >= 'a' && c <= 'f':
			value |= uint16(c-'a') + 10
		default:
			value |= uint16(c-'A') + 10
		}
	}
	return value
}

func decodeUniqueJSONValue(decoder *json.Decoder) (any, bool) {
	token, err := decoder.Token()
	if err != nil {
		return nil, false
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		return token, true
	}
	switch delimiter {
	case '{':
		value := make(map[string]any)
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return nil, false
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, false
			}
			if _, exists := value[key]; exists {
				return nil, false
			}
			child, ok := decodeUniqueJSONValue(decoder)
			if !ok {
				return nil, false
			}
			value[key] = child
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim('}') {
			return nil, false
		}
		return value, true
	case '[':
		value := make([]any, 0)
		for decoder.More() {
			child, ok := decodeUniqueJSONValue(decoder)
			if !ok {
				return nil, false
			}
			value = append(value, child)
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim(']') {
			return nil, false
		}
		return value, true
	default:
		return nil, false
	}
}

var (
	errPendingToolCallExists         = fmt.Errorf("chat already has an unresolved pending tool call")
	errPendingToolOutcomeUnconfirmed = fmt.Errorf("pending tool outcome is unconfirmed")
)

// BeginRequestChat reserves all tenant-scoped aliases for one request atomically.
// Bindings are revalidated under sr.mu; request-supplied IDs alone never grant access
// to a binding, but can still serialize retries using that same unowned identifier.
func (sr *sessionResolver) BeginRequestChat(tenant, explicitID, conversationID, sessionID, sessionKey, user string, bindings ...sessionBinding) (func(), bool) {
	if tenant == "" {
		return func() {}, true
	}
	sr.mu.Lock()
	keys := make(map[string]struct{})
	add := func(kind, value string) {
		if value != "" {
			keys[chatFlightKey(tenant, kind, value)] = struct{}{}
		}
	}
	add("explicit", explicitID)
	add("conversation", conversationID)
	add("session", sessionID)
	add("session-key", sessionKey)
	if explicitID == "" {
		add("user", user)
	}
	if explicitID != "" {
		if id, ok := sr.byExplicit[explicitKey(tenant, explicitID)]; ok {
			if sess, ok := sr.sessions[id]; ok && sess.Tenant == tenant {
				bindings = append(bindings, sess)
			}
		}
	}
	for _, candidate := range bindings {
		sess, ok := sr.sessions[candidate.SessionID]
		if !ok || sess.Tenant != tenant {
			continue
		}
		add("session", sess.SessionID)
		add("conversation", sess.ConversationID)
		add("explicit", sess.ExplicitID)
		add("session-key", sess.SessionKey)
		if sess.ExplicitID == "" {
			add("user", sess.UserField)
		}
	}
	if len(keys) == 0 {
		sr.mu.Unlock()
		return func() {}, true
	}
	if sr.inFlight == nil {
		sr.inFlight = make(map[string]struct{})
	}
	if len(sr.inFlight)+len(keys) > defaultMaxSessions*5 {
		sr.mu.Unlock()
		return nil, false
	}
	for key := range keys {
		if _, exists := sr.inFlight[key]; exists {
			sr.mu.Unlock()
			return nil, false
		}
	}
	for key := range keys {
		sr.inFlight[key] = struct{}{}
	}
	sr.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			sr.mu.Lock()
			for key := range keys {
				delete(sr.inFlight, key)
			}
			sr.mu.Unlock()
		})
	}, true
}

func chatFlightKey(tenant, kind, id string) string {
	return tenant + "\x00" + kind + ":" + id
}

// BeginExplicitChat is retained for callers that only have an explicit chat id.
func (sr *sessionResolver) BeginExplicitChat(tenant, explicitID string) (func(), bool) {
	return sr.BeginRequestChat(tenant, explicitID, "", "", "", "")
}

func (sr *sessionResolver) Bind(sessionID, conversationID, accountID string, body *oaiReq, assistantText string, r *http.Request) {
	_ = sr.bind(sessionID, conversationID, accountID, body, assistantText, nil, r)
}

func (sr *sessionResolver) BindPendingToolCalls(sessionID, conversationID, accountID string, body *oaiReq, calls []detectedToolCall, r *http.Request) error {
	if len(calls) == 0 {
		return nil
	}
	pending := make([]pendingToolCall, 0, len(calls))
	for _, call := range calls {
		pending = append(pending, pendingToolCall{
			CallID:    call.ID,
			Name:      call.Name,
			Arguments: string(call.Arguments),
		})
	}
	sr.persist.writeMu.Lock()
	defer sr.persist.writeMu.Unlock()
	return sr.bind(sessionID, conversationID, accountID, body, "", pending, r)
}

func (sr *sessionResolver) bind(sessionID, conversationID, accountID string, body *oaiReq, assistantText string, pending []pendingToolCall, r *http.Request) error {
	sr.mu.Lock()
	sr.evictLocked()

	tenant := tenantFromRequest(r)
	now := time.Now().UTC()
	history := cloneMessages(body.Messages)
	if strings.TrimSpace(assistantText) != "" {
		history = append(history, oaiMsg{Role: "assistant", Content: assistantText})
	}
	explicitID := r.Header.Get("X-M365-Session-Id")

	// Locate an existing binding to update in place, scoped to this tenant:
	// prefer the tenant-namespaced explicit id, then any binding this tenant
	// already holds for the same cloud conversation. This keeps one record per
	// conversation instead of growing sessions.json on every incremental turn,
	// and never merges into another tenant's binding.
	targetKey := ""
	if explicitID != "" {
		if k, ok := sr.byExplicit[explicitKey(tenant, explicitID)]; ok {
			if sess, ok := sr.sessions[k]; ok && sess.Tenant == tenant {
				targetKey = k
			}
		}
	}
	if targetKey == "" && body.replaceSessionID != "" {
		if sess, ok := sr.sessions[body.replaceSessionID]; ok && sess.Tenant == tenant {
			targetKey = body.replaceSessionID
		}
	}
	if targetKey == "" && conversationID != "" {
		for k, sess := range sr.sessions {
			if sess.Tenant == tenant && sess.ConversationID == conversationID {
				targetKey = k
				break
			}
		}
	}
	if targetKey != "" {
		sess := sr.sessions[targetKey]
		if pending != nil && len(sess.PendingToolCalls) > 0 {
			sr.mu.Unlock()
			return errPendingToolCallExists
		}
		if pending == nil && len(sess.PendingToolCalls) > 0 {
			sess.LastUsedAt = now
			if body.User != "" {
				sess.UserField = body.User
			}
			if body.SessionKey != "" {
				sess.SessionKey = body.SessionKey
			}
			sess.IPFingerprint = clientIPFingerprint(r)
			sess.ContextFinger = contextFingerprint(history)
			sess.ContextHistory = history
			sr.sessions[targetKey] = sess
			sr.reindexLocked(sess)
			sr.persist.markDirty()
			sr.mu.Unlock()
			return nil
		}
		var before *sessionBinding
		if pending != nil {
			previous := cloneSessionBinding(sess)
			before = &previous
		}
		upgradingPlaceholder := body.replaceSessionID != "" && targetKey == body.replaceSessionID && pending == nil
		oldSess := sess
		sess.ConversationID = conversationID
		sess.AccountID = accountID
		sess.LastUsedAt = now
		if body.User != "" {
			sess.UserField = body.User
		}
		if body.SessionKey != "" {
			sess.SessionKey = body.SessionKey
		}
		sess.IPFingerprint = clientIPFingerprint(r)
		sess.ContextFinger = contextFingerprint(history)
		sess.ContextHistory = history
		sess.Tenant = tenant
		sess.WorkIQ = body.workIQ
		sess.PendingWorkIQCreate = body.pendingWorkIQCreate
		if explicitID != "" {
			sess.ExplicitID = explicitID
		}
		sess.PendingToolCalls = append(sess.PendingToolCalls, pending...)
		if upgradingPlaceholder && sessionID != "" && sessionID != targetKey {
			sr.dropLocked(targetKey, oldSess)
			sess.SessionID = sessionID
		} else {
			sr.sessions[targetKey] = sess
		}
		sr.reindexLocked(sess)
		if pending == nil {
			sr.persist.markDirty()
			sr.mu.Unlock()
			return nil
		}
		after := cloneSessionBinding(sess)
		sr.mu.Unlock()
		return sr.flushPendingLocked(func() {
			sr.rollbackPendingToolCalls(targetKey, before, after, pending)
		})
	}
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	sess := sessionBinding{
		SessionID:           sessionID,
		ConversationID:      conversationID,
		AccountID:           accountID,
		CreatedAt:           now,
		LastUsedAt:          now,
		IPFingerprint:       clientIPFingerprint(r),
		UserField:           body.User,
		ContextFinger:       contextFingerprint(history),
		ContextHistory:      history,
		PendingToolCalls:    pending,
		Tenant:              tenant,
		ExplicitID:          explicitID,
		WorkIQ:              body.workIQ,
		PendingWorkIQCreate: body.pendingWorkIQCreate,
		SessionKey:          body.SessionKey,
	}
	sr.reindexLocked(sess)
	if pending == nil {
		sr.persist.markDirty()
		sr.mu.Unlock()
		return nil
	}
	after := cloneSessionBinding(sess)
	sr.mu.Unlock()
	return sr.flushPendingLocked(func() {
		sr.rollbackPendingToolCalls(sessionID, nil, after, pending)
	})
}

// flushPendingLocked runs while persist.writeMu is held so no background flush
// can make an undelivered reservation durable before rollback completes.
func (sr *sessionResolver) flushPendingLocked(rollback func()) error {
	if sr.persist.flush == nil {
		return nil
	}
	if err := sr.persist.flush(); err != nil {
		sr.persist.dirtyMu.Lock()
		sr.persist.dirty = true
		sr.persist.dirtyMu.Unlock()
		rollback()
		return err
	}
	return nil
}

func cloneSessionBinding(sess sessionBinding) sessionBinding {
	sess.ContextHistory = cloneMessages(sess.ContextHistory)
	sess.PendingToolCalls = append([]pendingToolCall(nil), sess.PendingToolCalls...)
	return sess
}

func (sr *sessionResolver) rollbackPendingToolCalls(key string, before *sessionBinding, after sessionBinding, reserved []pendingToolCall) {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	current, ok := sr.sessions[key]
	if !ok || current.SessionID != after.SessionID || current.Tenant != after.Tenant {
		return
	}
	if reflect.DeepEqual(current, after) {
		sr.dropLocked(key, current)
		if before != nil {
			sr.reindexLocked(*before)
		}
		return
	}
	current.PendingToolCalls = removePendingToolCalls(current.PendingToolCalls, reserved)
	sr.sessions[key] = current
}

func removePendingToolCalls(current, reserved []pendingToolCall) []pendingToolCall {
	out := append([]pendingToolCall(nil), current...)
	for _, remove := range reserved {
		for i, candidate := range out {
			if candidate == remove {
				copy(out[i:], out[i+1:])
				out = out[:len(out)-1]
				break
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func pendingEchoMissingResult(binding sessionBinding, messages []oaiMsg) bool {
	if len(binding.PendingToolCalls) == 0 {
		return false
	}
	pendingIDs := make(map[string]bool, len(binding.PendingToolCalls))
	for _, call := range binding.PendingToolCalls {
		pendingIDs[call.CallID] = true
	}
	results := make(map[string]bool)
	for _, msg := range messages {
		if msg.Role == "tool" {
			results[msg.ToolCallID] = true
		}
	}
	for _, msg := range messages {
		if msg.Role != "assistant" {
			continue
		}
		for _, call := range msg.ToolCalls {
			id, _ := call["id"].(string)
			if pendingIDs[id] && !results[id] {
				return true
			}
		}
	}
	return false
}

func pendingToolArgumentsEqual(a, b string) bool {
	if a == b {
		return true
	}
	return toolArgumentsEqual(a, b, false)
}

// ReconcileExplicitPendingToolCalls clears only calls whose exact ID, tool identity,
// arguments, and matching client result are present in the same owned explicit chat.
// Unresolved calls remain durable and stop the request before model planning.
func (sr *sessionResolver) ReconcileExplicitPendingToolCalls(tenant, explicitID string, messages []oaiMsg) error {
	return sr.reconcilePendingToolCalls(tenant, explicitID, true, messages)
}

func (sr *sessionResolver) ReconcileResolvedPendingToolCalls(tenant, sessionID string, messages []oaiMsg) error {
	return sr.reconcilePendingToolCalls(tenant, sessionID, false, messages)
}

func (sr *sessionResolver) reconcilePendingToolCalls(tenant, chatID string, explicit bool, messages []oaiMsg) error {
	if tenant == "" || chatID == "" {
		return nil
	}
	sr.persist.writeMu.Lock()
	defer sr.persist.writeMu.Unlock()

	sr.mu.Lock()
	var key string
	var sess sessionBinding
	var ok bool
	if explicit {
		key, ok = sr.byExplicit[explicitKey(tenant, chatID)]
		if ok {
			sess, ok = sr.sessions[key]
			ok = ok && sess.Tenant == tenant && sess.ExplicitID == chatID
		}
	} else {
		sess, ok = sr.lookupForTenantLocked(tenant, chatID)
		key = sess.SessionID
	}
	if !ok || len(sess.PendingToolCalls) == 0 {
		sr.mu.Unlock()
		return nil
	}
	echoes := make(map[string]pendingToolCall)
	results := make(map[string]string)
	for _, msg := range messages {
		if msg.Role == "assistant" {
			for _, raw := range msg.ToolCalls {
				id, _ := raw["id"].(string)
				fn, _ := raw["function"].(map[string]any)
				name, _ := fn["name"].(string)
				args, _ := fn["arguments"].(string)
				if id != "" {
					echoes[id] = pendingToolCall{CallID: id, Name: name, Arguments: args}
				}
			}
		} else if msg.Role == "tool" && msg.ToolCallID != "" {
			results[msg.ToolCallID] = msg.Name
		}
	}
	resolved := make([]pendingToolCall, 0, len(sess.PendingToolCalls))
	unresolved := make([]pendingToolCall, 0, len(sess.PendingToolCalls))
	for _, pending := range sess.PendingToolCalls {
		echo, echoed := echoes[pending.CallID]
		toolName, hasResult := results[pending.CallID]
		if echoed && hasResult && echo.Name == pending.Name && pendingToolArgumentsEqual(echo.Arguments, pending.Arguments) && (toolName == "" || toolName == pending.Name) {
			resolved = append(resolved, pending)
		} else {
			unresolved = append(unresolved, pending)
		}
	}
	if len(resolved) == 0 {
		sr.mu.Unlock()
		return errPendingToolOutcomeUnconfirmed
	}
	before := append([]pendingToolCall(nil), sess.PendingToolCalls...)
	sess.PendingToolCalls = unresolved
	sr.sessions[key] = sess
	sr.mu.Unlock()

	if sr.persist.flush != nil {
		if err := sr.persist.flush(); err != nil {
			sr.persist.dirtyMu.Lock()
			sr.persist.dirty = true
			sr.persist.dirtyMu.Unlock()
			sr.mu.Lock()
			if current, exists := sr.sessions[key]; exists && current.SessionID == sess.SessionID && current.Tenant == tenant {
				current.PendingToolCalls = before
				sr.sessions[key] = current
			}
			sr.mu.Unlock()
			return err
		}
	}
	if len(unresolved) > 0 {
		return errPendingToolOutcomeUnconfirmed
	}
	return nil
}

func (sr *sessionResolver) GetSession(tenant, sessionID string) (sessionBinding, bool) {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	return sr.lookupForTenantLocked(tenant, sessionID)
}

func (sr *sessionResolver) GetConversationForTenant(tenant, conversationID string) (sessionBinding, bool) {
	if tenant == "" || conversationID == "" {
		return sessionBinding{}, false
	}
	sr.mu.Lock()
	defer sr.mu.Unlock()
	for _, sess := range sr.sessions {
		if sess.Tenant == tenant && sess.ConversationID == conversationID {
			return cloneSessionBinding(sess), true
		}
	}
	return sessionBinding{}, false
}

func (sr *sessionResolver) GetSessionKeyForTenant(tenant, key string) (sessionBinding, bool) {
	if tenant == "" || key == "" {
		return sessionBinding{}, false
	}
	sr.mu.Lock()
	defer sr.mu.Unlock()
	var match sessionBinding
	for _, sess := range sr.sessions {
		if sess.Tenant == tenant && sess.SessionKey == key && (match.SessionID == "" || sess.LastUsedAt.After(match.LastUsedAt)) {
			match = sess
		}
	}
	if match.SessionID == "" {
		return sessionBinding{}, false
	}
	return cloneSessionBinding(match), true
}

// lookupForTenantLocked resolves a client-facing id (either the raw SessionID
// or the tenant's explicit X-M365-Session-Id) to a binding this tenant owns.
func (sr *sessionResolver) lookupForTenantLocked(tenant, id string) (sessionBinding, bool) {
	if tenant == "" || id == "" {
		return sessionBinding{}, false
	}
	if s, ok := sr.sessions[id]; ok && s.Tenant == tenant {
		return s, true
	}
	if k, ok := sr.byExplicit[explicitKey(tenant, id)]; ok {
		if s, ok := sr.sessions[k]; ok && s.Tenant == tenant {
			return s, true
		}
	}
	return sessionBinding{}, false
}

func (sr *sessionResolver) GetConversation(conversationID string) (sessionBinding, bool) {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	for _, session := range sr.sessions {
		if session.ConversationID == conversationID {
			session.ContextHistory = cloneMessages(session.ContextHistory)
			return session, true
		}
	}
	return sessionBinding{}, false
}

func (sr *sessionResolver) ListSessions() []sessionBinding {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	out := make([]sessionBinding, 0, len(sr.sessions))
	for _, s := range sr.sessions {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].LastUsedAt.After(out[j].LastUsedAt)
	})
	return out
}

func (sr *sessionResolver) DeleteSession(tenant, sessionID string) bool {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	sess, ok := sr.lookupForTenantLocked(tenant, sessionID)
	if !ok {
		return false
	}
	sr.dropLocked(sess.SessionID, sess)
	sr.persist.markDirty()
	return true
}

// UnbindByConversation drops every session bound to the given conversation.
// Called after an automatic cleanup deletes the cloud conversation, so the
// anti-CrossID resolver never reuses a dead conversation.
func (sr *sessionResolver) UnbindByConversation(conversationID string) int {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	removed := 0
	for sid, s := range sr.sessions {
		if s.ConversationID != conversationID {
			continue
		}
		// dropLocked removes the binding and every derived index entry
		// (including the tenant-namespaced byExplicit key). This is a global
		// maintenance path: a deleted cloud conversation is unbound for every
		// tenant, so no tenant filter is applied here.
		sr.dropLocked(sid, s)
		removed++
	}
	if removed > 0 {
		sr.persist.markDirty()
	}
	return removed
}

func cloneMessages(msgs []oaiMsg) []oaiMsg {
	if len(msgs) <= 512 {
		out := make([]oaiMsg, len(msgs))
		copy(out, msgs)
		return out
	}
	atoms := buildAtoms(msgs)
	if len(atoms) == 0 {
		msgs = msgs[len(msgs)-512:]
		out := make([]oaiMsg, len(msgs))
		copy(out, msgs)
		return out
	}
	count := 0
	startIdx := len(msgs)
	for i := len(atoms) - 1; i >= 0; i-- {
		c := atoms[i].End - atoms[i].Start
		if count+c > 512 {
			break
		}
		count += c
		startIdx = atoms[i].Start
	}
	if count == 0 {
		startIdx = atoms[len(atoms)-1].Start
	}
	sliced := msgs[startIdx:]
	out := make([]oaiMsg, len(sliced))
	copy(out, sliced)
	return out
}

func explicitKey(tenant, id string) string { return tenant + "\x00" + id }

// tenantFromRequest derives a stable, non-reversible tenant identifier from the
// caller's API key so per-caller session state is isolated. Returns "" when no
// key is present; an empty tenant never matches a stored (keyed) binding.
func tenantFromRequest(r *http.Request) string {
	raw := rawAPIKey(r)
	if raw == "" {
		return ""
	}
	return keyHash(raw)
}

// ListSessionsForTenant returns only the bindings owned by the given tenant,
// most-recently-used first. Used by the API-key-authenticated /v1/sessions
// endpoint; the global ListSessions is reserved for admin/maintenance paths.
func (sr *sessionResolver) ListSessionsForTenant(tenant string) []sessionBinding {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	out := make([]sessionBinding, 0)
	if tenant == "" {
		return out
	}
	for _, s := range sr.sessions {
		if s.Tenant == tenant {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastUsedAt.After(out[j].LastUsedAt) })
	return out
}
