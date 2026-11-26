package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type M365CloudClient struct {
	mu                  sync.Mutex
	clientID            string
	tenantID            string
	refreshToken        string
	refreshTokenChanged func(oldToken, newToken string) error
	accessToken         string
	expiresAt           time.Time
	httpClient          *http.Client
}

func NewM365CloudClient(clientID, tenantID, refreshToken string) *M365CloudClient {
	return NewM365CloudClientWithRefresh(clientID, tenantID, refreshToken, nil)
}

func NewM365CloudClientWithRefresh(clientID, tenantID, refreshToken string, changed func(oldToken, newToken string) error) *M365CloudClient {
	return &M365CloudClient{
		clientID:            clientID,
		tenantID:            tenantID,
		refreshToken:        refreshToken,
		refreshTokenChanged: changed,
		httpClient:          &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *M365CloudClient) updateRefreshToken(newToken string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if newToken != "" && newToken != c.refreshToken {
		c.refreshToken = newToken
	}
}

func (c *M365CloudClient) getAccessToken() (string, error) {
	return c.getAccessTokenContext(context.Background())
}

func (c *M365CloudClient) getAccessTokenContext(ctx context.Context) (string, error) {
	c.mu.Lock()
	if c.accessToken != "" && time.Now().Before(c.expiresAt.Add(-2*time.Minute)) {
		token := c.accessToken
		c.mu.Unlock()
		return token, nil
	}
	c.mu.Unlock()

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.accessToken != "" && time.Now().Before(c.expiresAt.Add(-2*time.Minute)) {
		return c.accessToken, nil
	}
	v := url.Values{}
	v.Set("client_id", c.clientID)
	v.Set("refresh_token", c.refreshToken)
	v.Set("grant_type", "refresh_token")
	v.Set("scope", "https://m365.cloud.microsoft/v2/.default")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("https://login.microsoftonline.com/%s/oauth2/v2.0/token", url.PathEscape(c.tenantID)), strings.NewReader(v.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := *c.httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("token refresh: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read token response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("token refresh returned HTTP %d", resp.StatusCode)
	}
	var result struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		Error        string `json:"error"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("parse token response: %w", err)
	}
	if result.Error != "" {
		return "", fmt.Errorf("token refresh rejected (%s)", result.Error)
	}
	if strings.TrimSpace(result.AccessToken) == "" || result.ExpiresIn <= 0 {
		return "", errors.New("token refresh returned an invalid access token response")
	}
	oldRefreshToken := c.refreshToken
	if result.RefreshToken != "" && result.RefreshToken != oldRefreshToken && c.refreshTokenChanged != nil {
		if err := c.refreshTokenChanged(oldRefreshToken, result.RefreshToken); err != nil {
			return "", fmt.Errorf("persist rotated refresh token: %w", err)
		}
	}
	c.accessToken = result.AccessToken
	c.expiresAt = time.Now().Add(time.Duration(result.ExpiresIn) * time.Second)
	if result.RefreshToken != "" {
		c.refreshToken = result.RefreshToken
	}
	log.Printf("[m365-cloud] token refreshed, expires in %ds", result.ExpiresIn)
	return c.accessToken, nil
}

func (c *M365CloudClient) doAPI(action string, payload map[string]any) (map[string]any, error) {
	token, err := c.getAccessToken()
	if err != nil {
		return nil, err
	}
	reqBody := map[string]any{"action": action, "state": payload}
	for k, v := range payload {
		if k != "state" {
			reqBody[k] = v
		}
	}
	jsonBody, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	req, err := http.NewRequest(http.MethodPost, "https://m365.cloud.microsoft/chat", io.NopCloser(stringReader(string(jsonBody))))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("User-Agent", chromeUA)
	req.Header.Set("Origin", "https://m365.cloud.microsoft")
	req.Header.Set("Referer", "https://m365.cloud.microsoft/")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("do request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		retryAfter, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		bodySnippet := ""
		if b, rerr := io.ReadAll(io.LimitReader(resp.Body, 512)); rerr == nil {
			bodySnippet = string(b)
		}
		return nil, &UpstreamHTTPError{Status: resp.StatusCode, RetryAfter: retryAfter, Body: bodySnippet}
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	ct := resp.Header.Get("Content-Type")
	if ct != "" && !strings.HasPrefix(ct, "application/json") {
		return nil, fmt.Errorf("unexpected content type from m365 endpoint: %s", ct)
	}
	var result map[string]any
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("parse m365 response: %w", err)
	}
	return result, nil
}

func (c *M365CloudClient) DeleteConversation(conversationID string) error {
	log.Printf("[m365-cloud] deleting conversation %s", conversationID)
	_, err := c.doAPI("DeleteConversation", map[string]any{"conversationId": conversationID, "state": map[string]any{"conversationPageHistoryList": map[string]any{"chats": []any{}}}})
	return err
}

func (c *M365CloudClient) ListConversations() ([]map[string]any, error) {
	result, err := c.doAPI("RefreshNavPane", map[string]any{})
	if err != nil {
		return nil, err
	}
	store, ok := result["store"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("unexpected response format")
	}
	historyList, ok := store["conversationPageHistoryList"].(map[string]any)
	if !ok {
		return []map[string]any{}, nil
	}
	chatsRaw, ok := historyList["chats"].([]any)
	if !ok {
		return nil, fmt.Errorf("no chats")
	}
	chats := make([]map[string]any, 0, len(chatsRaw))
	for _, raw := range chatsRaw {
		switch v := raw.(type) {
		case string:
			var chat map[string]any
			if err := json.Unmarshal([]byte(v), &chat); err == nil {
				chats = append(chats, chat)
			}
		case map[string]any:
			chats = append(chats, v)
		}
	}
	return chats, nil
}

func (c *M365CloudClient) CleanupOldConversations(maxAge time.Duration, keepN int) (int, error) {
	// 微软历史列表是"滑动式"的：RefreshNavPane 一次只返回一屏对话，
	// 删除后进行到的对话会顶上来成为新一批。因此循环拉取删除，直到列表清空。
	now := time.Now().UnixMilli()
	deleted := 0
	kept := 0
	for round := 0; round < 100; round++ {
		chats, err := c.ListConversations()
		if err != nil {
			return deleted, err
		}
		if len(chats) == 0 {
			break
		}
		anyDeleted := false
		for _, chat := range chats {
			convID, _ := chat["conversationId"].(string)
			createTime, ok := chat["createTimeUtc"].(float64)
			if convID == "" {
				continue
			}
			if !ok {
				continue
			}

			age := time.Duration(now-int64(createTime)) * time.Millisecond
			if age > maxAge {
				if err := c.DeleteConversation(convID); err != nil {
					log.Printf("[m365-cloud] failed to delete %s: %v", convID, err)
					continue
				}
				deleted++
				anyDeleted = true
			} else {
				if kept >= keepN {
					if err := c.DeleteConversation(convID); err != nil {
						log.Printf("[m365-cloud] failed to delete %s: %v", convID, err)
						continue
					}
					deleted++
					anyDeleted = true
				} else {
					kept++
				}
			}
		}
		// 本轮没有任何删除（剩余的都是保留项），列表不会再变化，停止循环。
		if !anyDeleted {
			break
		}
	}

	log.Printf("[m365-cloud] cleanup: deleted %d, kept %d", deleted, kept)
	return deleted, nil
}

func (c *M365CloudClient) fetchModelSelectorModels(ctx context.Context) ([]selectorModel, error) {
	return c.fetchModelSelectorModelsContext(ctx)
}

func (c *M365CloudClient) fetchModelSelectorModelsContext(ctx context.Context) ([]selectorModel, error) {
	accessToken, err := c.getAccessTokenContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("selector token unavailable: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, modelSelectorURL, strings.NewReader(`{"action":"RefreshNavPane"}`))
	if err != nil {
		return nil, fmt.Errorf("create selector request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Origin", "https://copilot.cloud.microsoft")
	req.Header.Set("Referer", "https://copilot.cloud.microsoft/")
	req.Header.Set("User-Agent", chromeUA)
	client := *c.httpClient
	client.Timeout = 45 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("selector request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("selector endpoint returned HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxModelSelectorBytes {
		return nil, fmt.Errorf("selector response exceeds %d-byte size limit", maxModelSelectorBytes)
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return nil, errors.New("selector endpoint returned non-JSON content type")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxModelSelectorBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read selector response: %w", err)
	}
	if len(body) > maxModelSelectorBytes {
		return nil, fmt.Errorf("selector response exceeds %d-byte size limit", maxModelSelectorBytes)
	}
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, errors.New("selector response JSON is invalid")
	}
	models, found := parseSelectorPayload(root)
	if !found {
		return nil, errors.New("selector response did not return a model selector schema")
	}
	return models, nil
}

func parseSelectorPayload(root map[string]any) ([]selectorModel, bool) {
	var optionSets [][]any
	invalidOptions := false
	var walk func(any)
	walk = func(value any) {
		switch node := value.(type) {
		case map[string]any:
			for key, child := range node {
				if key == "availableModelSelectionOptions" {
					if options, ok := child.([]any); ok {
						optionSets = append(optionSets, options)
					} else {
						invalidOptions = true
					}
					continue
				}
				walk(child)
			}
		case []any:
			for _, child := range node {
				walk(child)
			}
		}
	}
	walk(root)
	if invalidOptions || len(optionSets) == 0 {
		return nil, false
	}
	byTone := make(map[string]selectorModel)
	recognized := false
	invalid := false
	allEmpty := true
	var visit func([]any) bool
	visit = func(options []any) bool {
		valid := false
		for _, raw := range options {
			item, ok := raw.(map[string]any)
			if !ok {
				invalid = true
				continue
			}
			typeName, _ := item["type"].(string)
			group, hasGroup := item["itemGroup"].([]any)
			if (strings.EqualFold(typeName, "group") || strings.EqualFold(typeName, "itemGroup")) && hasGroup {
				if len(group) == 0 || visit(group) {
					valid = true
				} else {
					invalid = true
				}
				continue
			}
			title := selectorString(item, "menuItemTitle", "shortTitle", "displayName", "title")
			var tone string
			// Compact RefreshNavPane options have an ID and title but no type.
			if _, hasType := item["type"]; !hasType && title != "" {
				tone = selectorString(item, "id")
			} else if strings.EqualFold(typeName, "item") {
				tone = selectorString(item, "id", "tone", "toneId", "modelId")
			}
			if !upstreamToneID.MatchString(tone) {
				invalid = true
				continue
			}
			valid = true
			recognized = true
			if disabledSelectorItem(item) {
				continue
			}
			if title == "" {
				title = selectorString(item, "name")
			}
			if title == "" {
				title = tone
			}
			status := strings.ToLower(selectorString(item, "status"))
			marked, _ := item["usesCredits"].(bool)
			usesCredits := marked || status == "creditinuse" || status == "credit_in_use" || status == "credit in use"
			meter := selectorString(item, "serviceMeterName")
			model := selectorModel{Tone: tone, Title: title, CreditStatus: selectorString(item, "status"), UsesCredits: usesCredits, ServiceMeterName: meter}
			if old, exists := byTone[tone]; exists {
				mergeSelectorModel(&old, model)
				byTone[tone] = old
			} else {
				byTone[tone] = model
			}
		}
		return valid
	}
	for _, options := range optionSets {
		if len(options) != 0 {
			allEmpty = false
		}
		if visit(options) {
			recognized = true
		}
	}
	if invalid {
		return nil, false
	}
	if !recognized && !allEmpty {
		return nil, false
	}
	if allEmpty {
		recognized = true
	}
	if !recognized {
		return nil, false
	}
	tones := make([]string, 0, len(byTone))
	for tone := range byTone {
		tones = append(tones, tone)
	}
	slices.Sort(tones)
	models := make([]selectorModel, 0, len(tones))
	for _, tone := range tones {
		models = append(models, byTone[tone])
	}
	return models, true
}

func selectorString(item map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := item[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func disabledSelectorItem(item map[string]any) bool {
	for _, key := range []string{"isDisabled", "disabled"} {
		if value, ok := item[key].(bool); ok && value {
			return true
		}
	}
	if value, ok := item["enabled"].(bool); ok && !value {
		return true
	}
	status := strings.ToLower(selectorString(item, "status"))
	return strings.Contains(status, "disabled") || strings.Contains(status, "unavailable")
}

type stringReader string

func (s stringReader) Read(p []byte) (int, error) {
	n := copy(p, s)
	if n >= len(s) {
		return n, io.EOF
	}
	return n, nil
}

var m365CloudClient *M365CloudClient

func InitM365CloudClient(clientID, tenantID, refreshToken string) {
	m365CloudClient = NewM365CloudClient(clientID, tenantID, refreshToken)
}
func GetM365CloudClient() *M365CloudClient { return m365CloudClient }
