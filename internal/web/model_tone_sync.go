package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"m365-copilot2api/internal/auth"
)

const (
	maxModelSelectorBytes = 4 << 20
	modelSelectorURL      = "https://copilot.cloud.microsoft/resources/app-shell-action"
	modelSelectorInterval = 24 * time.Hour
)

var (
	upstreamToneID             = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	modelSlugSeparator         = regexp.MustCompile(`[^a-z0-9.]+`)
	errModelAccountUnavailable = errors.New("no eligible account can serve the requested Copilot model")
)

type selectorModel struct {
	Tone             string `json:"tone"`
	Title            string `json:"title"`
	CreditStatus     string `json:"creditStatus,omitempty"`
	UsesCredits      bool   `json:"usesCredits,omitempty"`
	ServiceMeterName string `json:"serviceMeterName,omitempty"`
}

type modelSelectorSnapshot struct {
	Accounts    map[string][]selectorModel `json:"accounts"`
	PublicIDs   map[string]string          `json:"publicIds"`
	Tombstones  map[string]bool            `json:"tombstones,omitempty"`
	LegacyTones []string                   `json:"-"`
}

type modelAccountScope map[string]bool

func (scope modelAccountScope) allows(id string) bool { return scope == nil || scope[id] }

type discoveredModelRoute struct {
	selectorModel
	Tone     string
	Accounts modelAccountScope
}

type modelSyncResult struct {
	SyncedAccounts  int `json:"synced_accounts"`
	FailedAccounts  int `json:"failed_accounts"`
	PublishedModels int `json:"published_models"`
	Conflicts       int `json:"conflicts,omitempty"`
}

func cloneSelectorSnapshot(src modelSelectorSnapshot) modelSelectorSnapshot {
	dst := modelSelectorSnapshot{
		Accounts:    make(map[string][]selectorModel, len(src.Accounts)),
		PublicIDs:   make(map[string]string, len(src.PublicIDs)),
		Tombstones:  make(map[string]bool, len(src.Tombstones)),
		LegacyTones: append([]string(nil), src.LegacyTones...),
	}
	for id, models := range src.Accounts {
		dst.Accounts[id] = append([]selectorModel(nil), models...)
	}
	for tone, id := range src.PublicIDs {
		dst.PublicIDs[tone] = id
	}
	for id, reserved := range src.Tombstones {
		dst.Tombstones[id] = reserved
	}
	return dst
}

func (s *settingsStore) modelSelectorSnapshot() modelSelectorSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.selectorLoaded {
		s.selectorLoaded = true
		if s.path != "" {
			if data, err := os.ReadFile(s.path + ".tones"); err == nil {
				if err := json.Unmarshal(data, &s.selector); err != nil {
					s.selector = modelSelectorSnapshot{}
					_ = json.Unmarshal(data, &s.selector.LegacyTones)
				}
			}
		}
	}
	return cloneSelectorSnapshot(s.selector)
}

func (s *settingsStore) upstreamTones() []string {
	snapshot := s.modelSelectorSnapshot()
	var tones []string
	for _, models := range snapshot.Accounts {
		for _, model := range models {
			tones = append(tones, model.Tone)
		}
	}
	if len(tones) == 0 {
		for _, tone := range snapshot.LegacyTones {
			if upstreamToneID.MatchString(tone) {
				tones = append(tones, tone)
			}
		}
	}
	if len(tones) == 0 {
		tones = knownUpstreamTones()
	}
	for _, mapping := range s.get().ModelMappings {
		if tone := strings.TrimSpace(mapping.UpstreamTone); upstreamToneID.MatchString(tone) {
			tones = append(tones, tone)
		}
	}
	slices.Sort(tones)
	return slices.Compact(tones)
}

func accountIDsForModel(model string, mappings []modelMapping) modelAccountScope {
	for _, mapping := range mappings {
		if strings.EqualFold(strings.TrimSpace(mapping.PublicModel), strings.TrimSpace(model)) && mapping.AccountScoped {
			ids := make(modelAccountScope, len(mapping.AccountIDs))
			for _, id := range mapping.AccountIDs {
				ids[id] = true
			}
			return ids
		}
	}
	return nil
}

func (s *Server) modelMappings() []modelMapping {
	if s != nil && s.settings != nil {
		return s.settings.get().ModelMappings
	}
	return currentSettings().ModelMappings
}

func (s *Server) requestModelRoute(model, effort string) (string, modelAccountScope, error) {
	mappings := s.modelMappings()
	canonical, _ := normalizeRequestedModel(model)
	if strings.TrimSpace(canonical) != "" {
		if mapping, ok := configuredModelMapping(canonical, mappings); ok && !mapping.AutoDiscovered {
			if _, err := normalizeReasoningEffort(effort); err != nil {
				return "", nil, err
			}
			if mapping.AccountScoped && len(mapping.AccountIDs) == 0 {
				return "", nil, errModelAccountUnavailable
			}
			return mapping.UpstreamTone, accountIDsForModel(canonical, mappings), nil
		}
		if mapping, ok := configuredModelMapping(canonical, mappings); ok && mapping.AutoDiscovered {
			snapshot := modelSelectorSnapshot{}
			if s != nil && s.settings != nil {
				snapshot = s.settings.modelSelectorSnapshot()
			}
			if id, found := snapshot.PublicIDs[strings.TrimSpace(mapping.UpstreamTone)]; !found || !strings.EqualFold(id, mapping.PublicModel) {
				return "", nil, errModelAccountUnavailable
			}
			route, found := s.discoveredRoutes(mappings)[strings.ToLower(strings.TrimSpace(canonical))]
			if !found || len(route.Accounts) == 0 {
				return "", nil, errModelAccountUnavailable
			}
			if _, err := normalizeReasoningEffort(effort); err != nil {
				return "", nil, err
			}
			return route.Tone, route.Accounts, nil
		}
		if isBuiltinPublicModel(canonical) {
			reasoningMappings := make([]modelMapping, 0, len(mappings))
			for _, mapping := range mappings {
				if !mapping.AutoDiscovered {
					reasoningMappings = append(reasoningMappings, mapping)
				}
			}
			tone, err := configuredReasoningTone(canonical, effort, reasoningMappings)
			if err != nil {
				return "", nil, err
			}
			scope := modelToneAccountScope(s, tone)
			if strings.EqualFold(canonical, "auto") && scope != nil && len(scope) == 0 {
				scope = nil
			}
			if scope != nil && len(scope) == 0 {
				return "", nil, errModelAccountUnavailable
			}
			return tone, scope, nil
		}
		if route, ok := s.discoveredRoutes(mappings)[strings.ToLower(strings.TrimSpace(canonical))]; ok {
			if _, err := normalizeReasoningEffort(effort); err != nil {
				return "", nil, err
			}
			if len(route.Accounts) == 0 {
				return "", nil, errModelAccountUnavailable
			}
			return route.Tone, route.Accounts, nil
		}
	}
	if strictModelMode() && !knownConfiguredModel(canonical, mappings) {
		return "", nil, fmt.Errorf("unknown model: %s", model)
	}
	tone, err := configuredReasoningTone(canonical, effort, mappings)
	return tone, nil, err
}

func isBuiltinPublicModel(model string) bool {
	canonical, _ := normalizeRequestedModel(model)
	id := strings.ToLower(strings.TrimSpace(canonical))
	for _, spec := range gatewayModels {
		if strings.ToLower(spec.ID) == id {
			return true
		}
	}
	switch id {
	case "auto", "claude", "gpt-5.4-quick", "gpt-5.3-think-deeper", "gpt_61_sol_reasoning":
		return true
	}
	return false
}

func modelToneAccountScope(s *Server, tone string) modelAccountScope {
	if s == nil || s.settings == nil || s.tokens == nil {
		return nil
	}
	snapshot := s.settings.modelSelectorSnapshot()
	scope := make(modelAccountScope)
	hasSelectorModels := false
	for _, account := range s.tokens.List() {
		if account.ScheduleDisabled {
			continue
		}
		models := snapshot.Accounts[account.ID]
		_, hasSelectorSnapshot := snapshot.Accounts[account.ID]
		hasSelectorModels = hasSelectorModels || hasSelectorSnapshot
		for _, model := range models {
			if model.Tone == tone {
				scope[account.ID] = true
				break
			}
		}
	}
	if !hasSelectorModels {
		return nil
	}
	return scope
}

func writeModelRouteError(w http.ResponseWriter, err error) {
	if errors.Is(err, errModelAccountUnavailable) {
		writeOpenAIError(w, http.StatusServiceUnavailable, "model_account_unavailable", err.Error())
		return
	}
	writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
}

func (s *Server) discoveredRoutes(mappings []modelMapping) map[string]discoveredModelRoute {
	if s == nil || s.settings == nil || s.tokens == nil {
		return nil
	}
	return discoveredRoutes(s.settings.modelSelectorSnapshot(), s.tokens.List(), mappings)
}

func discoveredRoutes(snapshot modelSelectorSnapshot, accounts []auth.AccountToken, mappings []modelMapping) map[string]discoveredModelRoute {
	if len(snapshot.PublicIDs) == 0 {
		return nil
	}
	byTone := make(map[string]discoveredModelRoute, len(snapshot.PublicIDs))
	for _, account := range accounts {
		if account.ScheduleDisabled {
			continue
		}
		for _, model := range snapshot.Accounts[account.ID] {
			route := byTone[model.Tone]
			if route.Accounts == nil {
				route.Tone = model.Tone
				route.Accounts = make(modelAccountScope)
			}
			route.Accounts[account.ID] = true
			mergeSelectorModel(&route.selectorModel, model)
			byTone[model.Tone] = route
		}
	}
	routes := make(map[string]discoveredModelRoute, len(snapshot.PublicIDs))
	for tone, id := range snapshot.PublicIDs {
		if !publicModelID.MatchString(id) || !upstreamToneID.MatchString(tone) {
			continue
		}
		if mapping, ok := configuredModelMapping(id, mappings); ok && !mapping.AutoDiscovered {
			continue
		}
		if knownConfiguredModel(id, mappings) && modelTone(id) != tone {
			continue
		}
		route := byTone[tone]
		route.Tone = tone
		routes[strings.ToLower(id)] = route
	}
	return routes
}

func mergeSelectorModel(dst *selectorModel, src selectorModel) {
	if src.Title != "" && (dst.Title == "" || src.Title < dst.Title) {
		dst.Title = src.Title
	}
	if src.CreditStatus != "" && (dst.CreditStatus == "" || src.UsesCredits) {
		dst.CreditStatus = src.CreditStatus
	}
	dst.UsesCredits = dst.UsesCredits || src.UsesCredits
	if src.ServiceMeterName != "" && dst.ServiceMeterName == "" {
		dst.ServiceMeterName = src.ServiceMeterName
	}
}

func assignDiscoveredIDs(snapshot *modelSelectorSnapshot, mappings []modelMapping, enabled []auth.AccountToken) int {
	if snapshot.PublicIDs == nil {
		snapshot.PublicIDs = make(map[string]string)
	}
	if snapshot.Tombstones == nil {
		snapshot.Tombstones = make(map[string]bool)
	}
	usedIDs := make(map[string]string)
	manualTones := make(map[string]string)
	for _, spec := range gatewayModels {
		usedIDs[strings.ToLower(spec.ID)] = "builtin:" + spec.ID
	}
	for _, mapping := range mappings {
		id, tone := strings.TrimSpace(mapping.PublicModel), strings.TrimSpace(mapping.UpstreamTone)
		if id == "" || tone == "" {
			continue
		}
		if !mapping.AutoDiscovered {
			usedIDs[strings.ToLower(id)] = tone
			manualTones[tone] = id
		}
	}
	// Existing snapshot assignments are persistent ownership; sort to resolve any
	// pre-existing duplicate IDs consistently rather than depending on map order.
	tones := make([]string, 0, len(snapshot.PublicIDs))
	for tone := range snapshot.PublicIDs {
		tones = append(tones, tone)
	}
	slices.Sort(tones)
	conflicts := 0
	persistentOwners := make(map[string]string)
	for _, tone := range tones {
		id := snapshot.PublicIDs[tone]
		if id == "" {
			continue
		}
		key := strings.ToLower(id)
		if owner := persistentOwners[key]; owner != "" && owner != tone {
			delete(snapshot.PublicIDs, tone)
			conflicts++
			continue
		}
		persistentOwners[key] = tone
		usedIDs[key] = tone
	}
	// Auto mappings are only imported when neither a persistent owner nor a
	// tombstone reserves their public ID. Sorting makes competing autos stable.
	autos := make([]modelMapping, 0, len(mappings))
	for _, mapping := range mappings {
		if mapping.AutoDiscovered {
			autos = append(autos, mapping)
		}
	}
	slices.SortFunc(autos, func(a, b modelMapping) int {
		if c := strings.Compare(strings.ToLower(strings.TrimSpace(a.PublicModel)), strings.ToLower(strings.TrimSpace(b.PublicModel))); c != 0 {
			return c
		}
		return strings.Compare(strings.TrimSpace(a.UpstreamTone), strings.TrimSpace(b.UpstreamTone))
	})
	for _, mapping := range autos {
		id, tone := strings.TrimSpace(mapping.PublicModel), strings.TrimSpace(mapping.UpstreamTone)
		if id == "" || tone == "" {
			continue
		}
		if existing := snapshot.PublicIDs[tone]; existing != "" {
			if !strings.EqualFold(existing, id) {
				conflicts++
			}
			continue
		}
		key := strings.ToLower(id)
		if snapshot.Tombstones[key] || (usedIDs[key] != "" && usedIDs[key] != tone) {
			conflicts++
			continue
		}
		snapshot.PublicIDs[tone] = id
		usedIDs[key] = tone
	}
	activeTones := make(map[string]selectorModel)
	for _, account := range enabled {
		if account.ScheduleDisabled {
			continue
		}
		for _, model := range snapshot.Accounts[account.ID] {
			if upstreamToneID.MatchString(model.Tone) {
				item := activeTones[model.Tone]
				item.Tone = model.Tone
				mergeSelectorModel(&item, model)
				activeTones[model.Tone] = item
			}
		}
	}
	// Built-in IDs are preferred only for an exact discovered tone route.
	for _, spec := range gatewayModels {
		tone := modelTone(spec.ID)
		if activeTones[tone].Tone != "" && snapshot.PublicIDs[tone] == "" && manualTones[tone] == "" && (usedIDs[strings.ToLower(spec.ID)] == "builtin:"+spec.ID) {
			snapshot.PublicIDs[tone] = spec.ID
			usedIDs[strings.ToLower(spec.ID)] = tone
		}
	}
	bySlug := make(map[string][]string)
	for tone, model := range activeTones {
		if snapshot.PublicIDs[tone] != "" || manualTones[tone] != "" {
			continue
		}
		base := stableModelID(model.Title, tone)
		bySlug[base] = append(bySlug[base], tone)
	}
	for id, tones := range bySlug {
		if len(tones) != 1 || usedIDs[id] != "" || snapshot.Tombstones[id] || knownConfiguredModel(id, mappings) || !publicModelID.MatchString(id) {
			conflicts += len(tones)
			continue
		}
		snapshot.PublicIDs[tones[0]] = id
	}
	return conflicts
}

func stableModelID(title, tone string) string {
	base := strings.Trim(modelSlugSeparator.ReplaceAllString(strings.ToLower(strings.TrimSpace(title)), "-"), "-.")
	if base == "" {
		base = strings.Trim(modelSlugSeparator.ReplaceAllString(strings.ToLower(strings.TrimSpace(tone)), "-"), "-.")
	}
	if len(base) > 128 {
		base = base[:128]
	}
	return base
}

func (s *settingsStore) saveModelSelectorSnapshot(snapshot modelSelectorSnapshot) error {
	if s.path == "" {
		return errors.New("settings path is empty")
	}
	b, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(s.path+".tones", b, 0o600); err != nil {
		return err
	}
	s.mu.Lock()
	s.selector = cloneSelectorSnapshot(snapshot)
	s.selectorLoaded = true
	s.mu.Unlock()
	return nil
}

func (s *settingsStore) syncModelSelectors(ctx context.Context, accounts []auth.AccountToken, fetch func(context.Context, auth.AccountToken) ([]selectorModel, error)) (modelSyncResult, error) {
	s.toneSyncMu.Lock()
	defer s.toneSyncMu.Unlock()
	previous := s.modelSelectorSnapshot()
	next := cloneSelectorSnapshot(previous)
	if next.Accounts == nil {
		next.Accounts = make(map[string][]selectorModel)
	}
	enabled := make([]auth.AccountToken, 0, len(accounts))
	for _, account := range accounts {
		if !account.ScheduleDisabled {
			enabled = append(enabled, account)
		}
	}
	var result modelSyncResult
	var firstErr error
	for _, account := range enabled {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		accountCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		models, err := fetch(accountCtx, account)
		cancel()
		if err != nil {
			result.FailedAccounts++
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		next.Accounts[account.ID] = append([]selectorModel(nil), models...)
		result.SyncedAccounts++
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if result.SyncedAccounts == 0 {
		if len(enabled) == 0 {
			return result, errors.New("no enabled accounts available for model selector sync")
		}
		return result, fmt.Errorf("model selector sync failed for all enabled accounts: %w", firstErr)
	}
	result.Conflicts = assignDiscoveredIDs(&next, s.get().ModelMappings, enabled)
	for tone, id := range previous.PublicIDs {
		stillActive := false
		for _, account := range enabled {
			for _, model := range next.Accounts[account.ID] {
				if model.Tone == tone {
					stillActive = true
					break
				}
			}
			if stillActive {
				break
			}
		}
		if !stillActive && id != "" {
			next.Tombstones[strings.ToLower(id)] = true
		}
	}
	if err := s.saveModelSelectorSnapshot(next); err != nil {
		return result, fmt.Errorf("persist model selector snapshot: %w", err)
	}
	for _, route := range discoveredRoutes(next, enabled, s.get().ModelMappings) {
		if len(route.Accounts) > 0 {
			result.PublishedModels++
		}
	}
	return result, nil
}

func (s *Server) syncModelSelectors(ctx context.Context) (modelSyncResult, error) {
	if s == nil || s.tokens == nil || s.settings == nil {
		return modelSyncResult{}, errors.New("model selector sync is not initialized")
	}
	accounts := s.tokens.List()
	fetch := func(fetchCtx context.Context, account auth.AccountToken) ([]selectorModel, error) {
		if account.RefreshToken == "" || account.TID == "" {
			return nil, errors.New("account needs Microsoft 365 authorization")
		}
		clientID := strings.TrimSpace(account.ClientID)
		if clientID == "" {
			clientID = strings.TrimSpace(os.Getenv("M365_CLIENT_ID"))
		}
		if clientID == "" {
			clientID = auth.DefaultClientID
		}
		client := NewM365CloudClientWithRefresh(clientID, account.TID, account.RefreshToken, func(oldToken, newToken string) error {
			return s.tokens.UpdateRefreshToken(account.ID, newToken, oldToken)
		})
		return client.fetchModelSelectorModelsContext(fetchCtx)
	}
	return s.settings.syncModelSelectors(ctx, accounts, fetch)
}

func (s *Server) StartModelSync(ctx context.Context) {
	go func() {
		// Startup sync is deliberately asynchronous so listener startup does not
		// wait on Microsoft or an unavailable account.
		run := func() {
			result, err := s.syncModelSelectors(ctx)
			if err != nil {
				log.Printf("[model-sync] selector sync failed: %v", err)
				return
			}
			log.Printf("[model-sync] synced_accounts=%d failed_accounts=%d published_models=%d skipped_conflicts=%d", result.SyncedAccounts, result.FailedAccounts, result.PublishedModels, result.Conflicts)
		}
		run()
		ticker := time.NewTicker(modelSelectorInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				run()
			}
		}
	}()
}
