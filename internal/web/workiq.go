package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"m365-copilot2api/internal/auth"
	"m365-copilot2api/internal/outbound"

	"github.com/google/uuid"
)

// Work IQ REST production contract (Microsoft Learn, work-iq/rest):
//
//	POST https://workiq.svc.cloud.microsoft/rest/conversations            -> 201 {id}
//	POST https://workiq.svc.cloud.microsoft/rest/conversations/{id}/chat   -> 200 {messages:[...]}
//
// Delegated permission: api://workiq.svc.cloud.microsoft/WorkIQAgent.Ask
// (admin consent required, no application-only permission).
const (
	workIQBaseURL             = "https://workiq.svc.cloud.microsoft"
	defaultWorkIQRedirectURI  = "http://localhost:4141/api/auth/callback"
	workIQAccessTokenAudience = "api://workiq.svc.cloud.microsoft"
	workIQRequiredScope       = "WorkIQAgent.Ask"
	// workIQPermissionScope is the documented delegated permission. The token
	// request adds offline_access so the separate Work IQ client can renew its
	// own credential without touching the ChatHub refresh token.
	workIQPermissionScope = workIQAccessTokenAudience + "/" + workIQRequiredScope
	workIQScope           = workIQPermissionScope + " offline_access"
)

// workIQEndpoint is a test seam for the fixed production base URL.
var workIQEndpoint = workIQBaseURL

type workIQConfig struct {
	ClientID string
	BaseURL  string
	Scope    string
}

type workIQRequestError struct {
	status  int
	code    string
	message string
}

func (e *workIQRequestError) Error() string { return e.message }

func workIQMissingClientID() error {
	return &workIQRequestError{
		status:  http.StatusServiceUnavailable,
		code:    "workiq_not_configured",
		message: "Work IQ is enabled but no Work IQ app registration client ID is configured; set workIQClientId (or M365_WORKIQ_CLIENT_ID)",
	}
}

func workIQConsentRequired(accountID string) error {
	return &workIQRequestError{
		status:  http.StatusServiceUnavailable,
		code:    "workiq_consent_required",
		message: "no delegated Work IQ credential is linked for account " + accountID + "; link it from the console after a Global Administrator enables Work IQ and grants admin consent for WorkIQAgent.Ask",
	}
}

func workIQLinkedAccountRequired() error {
	return &workIQRequestError{
		status:  http.StatusServiceUnavailable,
		code:    "workiq_consent_required",
		message: "no delegated Work IQ credential is linked for any account; link one from the console after a Global Administrator enables Work IQ and grants admin consent for WorkIQAgent.Ask",
	}
}

func (s *Server) workIQConfig() (workIQConfig, error) {
	cfg := s.settings.get()
	if !cfg.EnableWorkIQ {
		return workIQConfig{}, &workIQRequestError{
			status:  http.StatusBadRequest,
			code:    "workiq_disabled",
			message: "Work IQ grounding is not enabled; set enableWorkIQ and configure a Work IQ app registration client ID",
		}
	}
	clientID := strings.TrimSpace(cfg.WorkIQClientID)
	if !workIQClientIDPattern.MatchString(clientID) {
		return workIQConfig{}, workIQMissingClientID()
	}
	if !auth.EncryptionKeyConfigured() {
		return workIQConfig{}, &workIQRequestError{
			status:  http.StatusServiceUnavailable,
			code:    "workiq_encryption_key_required",
			message: "Work IQ requires M365_MASTER_KEY or M365_TOKEN_ENCRYPTION_KEY before delegated credentials can be stored or used",
		}
	}
	return workIQConfig{ClientID: clientID, BaseURL: workIQEndpoint, Scope: workIQScope}, nil
}

func (s *Server) workIQStatus() map[string]any {
	if s == nil || s.settings == nil {
		return map[string]any{"enabled": false, "mode": "sydney_websocket", "clientIdConfigured": false, "scope": workIQPermissionScope}
	}
	cfg := s.settings.get()
	return map[string]any{
		"enabled":            cfg.EnableWorkIQ,
		"mode":               "sydney_websocket",
		"clientIdConfigured": workIQClientIDPattern.MatchString(strings.TrimSpace(cfg.WorkIQClientID)),
		"scope":              workIQPermissionScope,
		"responseMode":       "native Sydney WebSocket (agent=work, scenario=officeweb); applies to all models when enabled",
		// Legacy external REST Work IQ fields preserved for reference (REST interception is commented out):
		// "consentRequired": "A Global Administrator must enable Work IQ for the tenant and grant admin consent for WorkIQAgent.Ask; then link each account via /api/accounts/workiq/link.",
		// "linkEndpoint":    "/api/accounts/workiq/link",
	}
}

func workIQRedirectURI() string {
	if redirectURI := strings.TrimSpace(os.Getenv("M365_WORKIQ_REDIRECT_URI")); redirectURI != "" {
		return redirectURI
	}
	return defaultWorkIQRedirectURI
}

// isWorkIQAutoModel recognizes the provider-prefixed and bare auto model IDs
// used by Pi/Magpie (copilot-365/auto) and OpenAI-compatible clients.
func isWorkIQAutoModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	m = strings.TrimPrefix(m, "copilot-365/")
	return m == "auto"
}

// workIQRouteEnabled reports whether the explicit Work IQ feature gate and
// model route apply to this request.
func (s *Server) workIQRouteEnabled(model string) bool {
	if s == nil || s.settings == nil {
		return false
	}
	return s.settings.get().EnableWorkIQ && isWorkIQAutoModel(model)
}

// maybeHandleWorkIQ routes auto-model requests to the documented Work IQ REST
// API before any ChatHub routing when the operator has explicitly enabled it.
// Any other model keeps the existing ChatHub path unchanged.
func (s *Server) workIQLinkedScope() modelAccountScope {
	scope := modelAccountScope{}
	now := time.Now()
	for _, account := range s.tokens.List() {
		if strings.TrimSpace(account.WorkIQRefreshToken) != "" ||
			(strings.TrimSpace(account.WorkIQAccessToken) != "" && now.Before(account.WorkIQExpiresAt.Add(-30*time.Second))) {
			scope[account.ID] = true
		}
	}
	return scope
}

func (s *Server) maybeHandleWorkIQ(w http.ResponseWriter, r *http.Request, body *oaiReq, requestID string, startedAt time.Time) bool {
	if !s.workIQRouteEnabled(body.Model) {
		return false
	}
	if rejectWorkIQUnsupportedRequest(w, body) {
		return true
	}
	scope := modelAccountScope(nil)
	if strings.TrimSpace(body.AccountID) == "" {
		scope = s.workIQLinkedScope()
		if len(scope) == 0 {
			writeWorkIQError(w, workIQLinkedAccountRequired())
			return true
		}
	}
	acc, err := s.resolveModelAccount(r.Context(), body.AccountID, scope)
	if err != nil {
		writeWorkIQError(w, &workIQRequestError{
			status:  http.StatusServiceUnavailable,
			code:    "workiq_account_unavailable",
			message: "no usable account is available for Work IQ grounding: " + err.Error(),
		})
		return true
	}
	s.handleWorkIQChat(w, r, body, acc, requestID, startedAt)
	return true
}

func workIQExplicitToolChoice(choice any) bool {
	switch value := choice.(type) {
	case nil:
		return false
	case string:
		choice := strings.ToLower(strings.TrimSpace(value))
		return choice != "auto" && choice != "none"
	case map[string]any:
		choice, _ := value["type"].(string)
		choice = strings.ToLower(strings.TrimSpace(choice))
		return choice != "auto" && choice != "none"
	default:
		return true
	}
}

func rejectWorkIQUnsupportedRequest(w http.ResponseWriter, body *oaiReq) bool {
	if body.ResponseFormat != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "Work IQ REST grounding does not support response_format")
		return true
	}
	if workIQExplicitToolChoice(body.ToolChoice) || workIQExplicitToolChoice(body.FunctionCall) {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "Work IQ REST grounding cannot honor a required or named tool/function choice")
		return true
	}
	for _, message := range body.Messages {
		if strings.EqualFold(strings.TrimSpace(message.Role), "tool") || message.ToolCallID != "" || len(message.ToolCalls) > 0 {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "Work IQ REST grounding does not support tool/function messages")
			return true
		}
		if _, attachments := parseContent(message.Content); len(attachments) > 0 {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "Work IQ REST grounding does not support attachments on the auto model")
			return true
		}
		if parts, ok := message.Content.([]any); ok {
			for _, part := range parts {
				if item, ok := part.(map[string]any); ok {
					switch item["type"] {
					case "image_url", "input_image", "image", "input_file", "file", "input_audio", "audio":
						writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "Work IQ REST grounding does not support attachments on the auto model")
						return true
					}
				}
			}
		}
	}
	if len(body.Attachments) > 0 {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "Work IQ REST grounding does not support attachments on the auto model")
		return true
	}
	return false
}

func (s *Server) handleWorkIQChat(w http.ResponseWriter, r *http.Request, body *oaiReq, acc auth.AccountToken, requestID string, startedAt time.Time) {
	if rejectWorkIQUnsupportedRequest(w, body) {
		return
	}
	cfg, err := s.workIQConfig()
	if err != nil {
		writeWorkIQError(w, err)
		return
	}
	prompt, _ := flattenPromptMessages(body.Messages, nil)
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "messages required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(s.settings.get().ChatTimeoutSeconds)*time.Second)
	defer cancel()

	token, err := s.workIQAccessToken(acc, cfg)
	if err != nil {
		writeWorkIQError(w, err)
		return
	}
	client := newWorkIQClient(cfg)
	conversationID, err := client.createConversation(ctx, token)
	if err != nil {
		writeWorkIQError(w, err)
		return
	}
	conversation, err := client.chat(ctx, token, conversationID, prompt, parseLocaleFromHeaders(r).TimeZone)
	if err != nil {
		writeWorkIQError(w, err)
		return
	}
	answer, attributions := conversation.answer()
	if strings.TrimSpace(answer) == "" {
		writeWorkIQError(w, &workIQRequestError{status: http.StatusBadGateway, code: "workiq_empty_response", message: "Work IQ returned no assistant text"})
		return
	}
	answer = sanitizePublicAssistantText(answer)
	log.Printf("[workiq] request=%s account=%s conversation=%s answer_bytes=%d elapsed_ms=%d", requestID, acc.ID, conversationID, len(answer), time.Since(startedAt).Milliseconds())

	model := firstNonEmpty(body.Model, "auto")
	id := "chatcmpl-" + uuid.NewString()
	created := time.Now().Unix()
	route := modelRoute(model, "workiq-rest", "")
	metadata := map[string]any{
		"workiq": map[string]any{
			"conversationId": conversationID,
			"scope":          workIQPermissionScope,
			"responseMode":   "text-only; optional tools were not invoked",
			"attributions":   attributions,
		},
		"model_route":  route.metadata(),
		"usage_source": "unavailable_from_workiq",
	}
	if len(attributions) > 0 {
		metadata["citations"] = attributions
	}
	pt, ct := EstimateTokens(prompt), EstimateTokens(answer)
	usage := map[string]any{"prompt_tokens": pt, "completion_tokens": ct, "total_tokens": pt + ct}
	recordUsage := func() {
		if s.usage == nil || r.URL.Path != "/v1/chat/completions" {
			return
		}
		s.usage.record(UsageRecord{
			Time:              time.Now(),
			APIKeyPrefix:      extractAPIKey(r),
			AccountEmail:      acc.Email,
			Model:             model,
			ModelVerification: route.Verification,
			UpstreamTone:      route.UpstreamTone,
			UpstreamModel:     route.UpstreamModel,
			Endpoint:          "/v1/chat/completions",
			Stream:            body.Stream,
			InputTokens:       int64(pt),
			OutputTokens:      int64(ct),
			DurationMs:        time.Since(startedAt).Milliseconds(),
			Status:            http.StatusOK,
		})
	}

	if body.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeOpenAIError(w, http.StatusInternalServerError, "server_error", "stream unsupported")
			return
		}
		sw := newSSEWriter(w, flusher)
		chunk := map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{"role": "assistant", "content": answer}}},
		}
		_ = sw.data(mustJSON(chunk))
		_ = sw.data(mustJSON(map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
			"usage":   usage, "m365": metadata,
		}))
		_ = sw.data("[DONE]")
		recordUsage()
		return
	}

	jsonOut(w, map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": created,
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": answer},
			"finish_reason": "stop",
		}},
		"m365":  metadata,
		"usage": usage,
	})
	recordUsage()
}

func (s *Server) workIQAccessToken(acc auth.AccountToken, cfg workIQConfig) (string, error) {
	if acc.WorkIQAccessToken != "" && time.Now().Before(acc.WorkIQExpiresAt.Add(-30*time.Second)) {
		if err := validateWorkIQAccessToken(acc.WorkIQAccessToken, acc); err != nil {
			return "", &workIQRequestError{status: http.StatusBadGateway, code: "workiq_token_error", message: "stored Work IQ token claims rejected: " + err.Error()}
		}
		return acc.WorkIQAccessToken, nil
	}
	if strings.TrimSpace(acc.WorkIQRefreshToken) == "" {
		return "", workIQConsentRequired(acc.ID)
	}
	tok, err := auth.RefreshWithScope(acc.WorkIQRefreshToken, cfg.ClientID, cfg.Scope)
	if err != nil {
		return "", &workIQRequestError{status: http.StatusBadGateway, code: "workiq_token_error", message: "Work IQ delegated token exchange failed: " + err.Error()}
	}
	if err := validateWorkIQAccessToken(tok.AccessToken, acc); err != nil {
		return "", &workIQRequestError{status: http.StatusBadGateway, code: "workiq_token_error", message: "refreshed Work IQ token claims rejected: " + err.Error()}
	}
	if err := s.tokens.SetWorkIQToken(acc.ID, tok.AccessToken, tok.RefreshToken, tok.ExpiresAt); err != nil {
		return "", &workIQRequestError{status: http.StatusBadGateway, code: "workiq_token_persistence_error", message: "Work IQ token rotation could not be persisted: " + err.Error()}
	}
	return tok.AccessToken, nil
}

func validateWorkIQAccessToken(token string, account auth.AccountToken) error {
	if strings.TrimSpace(account.OID) == "" || strings.TrimSpace(account.TID) == "" {
		return errors.New("target account has no OID or TID")
	}
	identity, err := auth.ValidateAccessTokenClaims(token, workIQAccessTokenAudience, workIQRequiredScope)
	if err != nil {
		return err
	}
	if identity.OID != account.OID || identity.TenantID != account.TID {
		return errors.New("access token OID/TID do not match the target account")
	}
	return nil
}

func writeWorkIQError(w http.ResponseWriter, err error) {
	var requestErr *workIQRequestError
	if errors.As(err, &requestErr) {
		writeOpenAIError(w, requestErr.status, requestErr.code, requestErr.message)
		return
	}
	writeOpenAIError(w, http.StatusBadGateway, "workiq_error", err.Error())
}

type workIQClient struct {
	baseURL    string
	httpClient *http.Client
}

func newWorkIQClient(cfg workIQConfig) *workIQClient {
	return &workIQClient{baseURL: cfg.BaseURL, httpClient: outbound.HTTPClient()}
}

type workIQMessage struct {
	Type         string           `json:"@odata.type"`
	Text         string           `json:"text"`
	Attributions []map[string]any `json:"attributions"`
}

type workIQConversation struct {
	ID       string          `json:"id"`
	Messages []workIQMessage `json:"messages"`
}

// answer selects the last documented copilotConversationResponseMessage, or
// falls back to the last non-empty non-request text, and preserves
// attributions as sources.
func (c workIQConversation) answer() (string, []map[string]any) {
	var responseText string
	var responseAttributions []map[string]any
	var fallbackText string
	var fallbackAttributions []map[string]any
	for _, message := range c.Messages {
		switch {
		case strings.HasSuffix(message.Type, "copilotConversationResponseMessage"):
			if strings.TrimSpace(message.Text) != "" {
				responseText = message.Text
				responseAttributions = message.Attributions
			}
		case strings.HasSuffix(message.Type, "copilotConversationRequestMessage"):
			continue
		case strings.TrimSpace(message.Text) != "":
			fallbackText = message.Text
			fallbackAttributions = message.Attributions
		}
	}
	if responseText != "" {
		return responseText, responseAttributions
	}
	return fallbackText, fallbackAttributions
}

func (c *workIQClient) do(ctx context.Context, token, method, path string, body any) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.baseURL, "/")+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, &workIQRequestError{status: http.StatusBadGateway, code: "workiq_transport_error", message: "Work IQ request failed: " + err.Error()}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
		message := errorMessage(raw, http.StatusText(resp.StatusCode))
		return nil, &workIQRequestError{
			status:  http.StatusBadGateway,
			code:    "workiq_upstream_error",
			message: fmt.Sprintf("Work IQ HTTP %d: %s", resp.StatusCode, message),
		}
	}
	return resp, nil
}

func (c *workIQClient) createConversation(ctx context.Context, token string) (string, error) {
	resp, err := c.do(ctx, token, http.MethodPost, "/rest/conversations", map[string]any{})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var conversation workIQConversation
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&conversation); err != nil {
		return "", &workIQRequestError{status: http.StatusBadGateway, code: "workiq_response_error", message: "decode Work IQ conversation: " + err.Error()}
	}
	if strings.TrimSpace(conversation.ID) == "" {
		return "", &workIQRequestError{status: http.StatusBadGateway, code: "workiq_response_error", message: "Work IQ returned a conversation without an id"}
	}
	return conversation.ID, nil
}

type workIQChatRequest struct {
	Message      workIQChatMessage `json:"message"`
	LocationHint workIQLocation    `json:"locationHint"`
}

type workIQChatMessage struct {
	Text string `json:"text"`
}

type workIQLocation struct {
	TimeZone string `json:"timeZone"`
}

func (c *workIQClient) chat(ctx context.Context, token, conversationID, text, timeZone string) (workIQConversation, error) {
	if strings.TrimSpace(timeZone) == "" {
		timeZone = "UTC"
	}
	payload := workIQChatRequest{
		Message:      workIQChatMessage{Text: text},
		LocationHint: workIQLocation{TimeZone: timeZone},
	}
	resp, err := c.do(ctx, token, http.MethodPost, "/rest/conversations/"+conversationID+"/chat", payload)
	if err != nil {
		return workIQConversation{}, err
	}
	defer resp.Body.Close()
	var conversation workIQConversation
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&conversation); err != nil {
		return workIQConversation{}, &workIQRequestError{status: http.StatusBadGateway, code: "workiq_response_error", message: "decode Work IQ chat response: " + err.Error()}
	}
	return conversation, nil
}

// workIQLinkAccount starts the separate delegated Work IQ consent flow for one
// existing account. It never reuses the ChatHub client or scope.
func (s *Server) workIQLinkAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	if !s.validAdminSession(r) {
		writeOpenAIError(w, http.StatusUnauthorized, "auth_error", "administrator login required")
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body) != nil || strings.TrimSpace(body.ID) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "account id required")
		return
	}
	acc, ok := s.tokens.Get(strings.TrimSpace(body.ID))
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "account not found")
		return
	}
	cfg, err := s.workIQConfig()
	if err != nil {
		writeWorkIQError(w, err)
		return
	}
	verifier, err := auth.Verifier()
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "internal_error", "pkce failure")
		return
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "internal_error", "state failure")
		return
	}
	state := hex.EncodeToString(b)
	redirectURI := workIQRedirectURI()
	s.mu.Lock()
	s.pkce[state] = pendingPKCE{Verifier: verifier, Created: time.Now(), Status: "pending", RedirectURI: redirectURI, Kind: "workiq", AccountID: acc.ID}
	s.mu.Unlock()
	jsonOut(w, map[string]any{
		"status":      "pkce_ready",
		"state":       state,
		"accountId":   acc.ID,
		"url":         auth.AuthorizationURL(auth.AuthorizeEndpoint(), cfg.ClientID, redirectURI, state, auth.Challenge(verifier), cfg.Scope),
		"redirectUri": redirectURI,
		"note":        "After a Global Administrator enables Work IQ and grants admin consent for WorkIQAgent.Ask, open this URL and sign in as the account owner.",
	})
}

func (s *Server) failWorkIQLink(w http.ResponseWriter, state string, p pendingPKCE, status int, code string, err error) {
	p.Status = "error"
	p.Error = err.Error()
	s.mu.Lock()
	if s.pkce == nil {
		s.pkce = make(map[string]pendingPKCE)
	}
	s.pkce[state] = p
	s.mu.Unlock()
	var requestErr *workIQRequestError
	if errors.As(err, &requestErr) {
		writeWorkIQError(w, err)
		return
	}
	writeOpenAIError(w, status, code, err.Error())
}

func (s *Server) callbackWorkIQLink(w http.ResponseWriter, state string, p pendingPKCE, code, redirectURI string) {
	acc, ok := s.tokens.Get(p.AccountID)
	if !ok {
		s.failWorkIQLink(w, state, p, http.StatusNotFound, "not_found", errors.New("account not found"))
		return
	}
	if strings.TrimSpace(acc.OID) == "" || strings.TrimSpace(acc.TID) == "" {
		s.failWorkIQLink(w, state, p, http.StatusBadRequest, "workiq_identity_unavailable", errors.New("target account has no OID or TID; Work IQ linking was not saved"))
		return
	}
	cfg, err := s.workIQConfig()
	if err != nil {
		s.failWorkIQLink(w, state, p, http.StatusBadRequest, "workiq_configuration_error", err)
		return
	}
	tok, err := auth.ExchangeCodeWithScope(code, p.Verifier, redirectURI, cfg.ClientID, cfg.Scope)
	if err != nil {
		logOAuthError("workiq_code_exchange", err)
		s.failWorkIQLink(w, state, p, http.StatusBadRequest, "auth_error", err)
		return
	}
	if err := validateWorkIQAccessToken(tok.AccessToken, acc); err != nil {
		s.failWorkIQLink(w, state, p, http.StatusBadRequest, "workiq_token_rejected", fmt.Errorf("Work IQ token rejected; identity, audience, or delegated scope did not match: %w", err))
		return
	}
	if err := s.tokens.SetWorkIQToken(acc.ID, tok.AccessToken, tok.RefreshToken, tok.ExpiresAt); err != nil {
		s.failWorkIQLink(w, state, p, http.StatusInternalServerError, "internal_error", err)
		return
	}
	s.mu.Lock()
	p.Status = "authenticated"
	p.Account = map[string]any{"id": acc.ID, "email": acc.Email, "workIQ": true}
	s.pkce[state] = p
	s.mu.Unlock()
	if strings.HasPrefix(redirectURI, "http://127.0.0.1:") || strings.HasPrefix(redirectURI, "http://localhost:") {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Work IQ 授权完成</title><style>body{font:16px system-ui;text-align:center;padding:15vh 20px;color:#242424}main{max-width:520px;margin:auto}h1{font-size:26px}</style><main><h1>Work IQ 授权完成</h1><p>此账号已可使用 Work IQ 工作数据 grounding，可以关闭此页面。</p></main>`)
		return
	}
	jsonOut(w, map[string]any{"status": "authenticated", "account": map[string]any{"id": acc.ID, "email": acc.Email}, "workIQ": true})
}
