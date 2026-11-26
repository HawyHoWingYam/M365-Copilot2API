package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"m365-copilot2api/internal/auth"
)

type selectorTestTransport func(*http.Request) (*http.Response, error)

func (f selectorTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFetchModelSelectorFromSignedInAccount(t *testing.T) {
	const selector = `{"response":{"store":{
		"sections":[{"futureSurface":{"clientPreferences":{"modelSelectorMetadata":{"availableModelSelectionOptions":[
			{"type":"group","itemGroup":[{"type":"itemGroup","itemGroup":[
				{"id":"Vendor_Next_42","menuItemTitle":"Vendor 42.1","status":"creditNotInUse","serviceMeterName":"PremiumModelsInM365Chat"},
				{"id":"Other_Model","shortTitle":"Other Model","type":"item","status":"creditInUse"},
				{"id":"Disabled_Model","type":"item","isDisabled":true}
			]}]}
		]}}},
		"anotherSurface":{"clientPreferences":{"modelSelectorMetadata":{"availableModelSelectionOptions":[{"id":"Other_Model","title":"Other Model"}]}}}}],
		"conversationPageHistoryList":{"chats":[{"id":"private-chat-id","type":"item"}]},
		"unrelatedStoreValue":[]
	}}}`
	for _, tc := range []struct {
		name, contentType, body, wantError string
		status                             int
	}{
		{"selector", "application/json; charset=utf-8", selector, "", 200},
		{"html", "text/html", "<html>sign in</html>", "non-JSON", 200},
		{"no selector", "application/json", `{"store":{"notebooks":{}}}`, "did not return a model selector", 200},
		{"oversized", "application/json", strings.Repeat("x", maxModelSelectorBytes+1), "size limit", 200},
		{"redirect", "text/html", "", "HTTP 302", 302},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloud := NewM365CloudClient("synthetic-client", "synthetic-tenant", "synthetic-refresh")
			cloud.httpClient.Transport = selectorTestTransport(func(r *http.Request) (*http.Response, error) {
				if r.Body == nil {
					t.Fatalf("unexpected %s request to %s", r.Method, r.URL.Host)
				}
				payload, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				if r.URL.Host == "login.microsoftonline.com" && r.URL.Path == "/synthetic-tenant/oauth2/v2.0/token" {
					form, _ := url.ParseQuery(string(payload))
					if r.Method != http.MethodPost || form.Get("scope") != "https://m365.cloud.microsoft/v2/.default" || form.Get("refresh_token") != "synthetic-refresh" {
						t.Fatal("unexpected web API token request")
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"access_token":"synthetic-web-access","expires_in":3600}`))}, nil
				}
				if r.URL.String() != modelSelectorURL || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer synthetic-web-access" || r.Header.Get("Accept") != "application/json" || string(payload) != `{"action":"RefreshNavPane"}` {
					t.Fatalf("unexpected model selector request %s %s", r.Method, r.URL)
				}
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": {tc.contentType}, "Location": {"https://login.microsoftonline.com/"}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			got, err := cloud.fetchModelSelectorModels(context.Background())
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("got %v, want %q", err, tc.wantError)
				}
				return
			}
			if err != nil || len(got) != 2 || got[0] != (selectorModel{Tone: "Other_Model", Title: "Other Model", CreditStatus: "creditInUse", UsesCredits: true}) || got[1] != (selectorModel{Tone: "Vendor_Next_42", Title: "Vendor 42.1", CreditStatus: "creditNotInUse", ServiceMeterName: "PremiumModelsInM365Chat"}) {
				t.Fatalf("unexpected picker result %+v: %v", got, err)
			}
		})
	}
}

func TestModelSelectorRefreshRotationPersistsWithCAS(t *testing.T) {
	store, err := auth.OpenStore(filepath.Join(t.TempDir(), "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	account, err := store.Upsert(auth.TokenSet{AccessToken: "synthetic-chat-access", RefreshToken: "refresh-old", ExpiresAt: time.Now().Add(time.Hour), HomeOID: "selector-account", TenantID: "synthetic-tenant"})
	if err != nil {
		t.Fatal(err)
	}
	cloud := NewM365CloudClientWithRefresh("synthetic-client", account.TID, account.RefreshToken, func(oldToken, newToken string) error {
		return store.UpdateRefreshToken(account.ID, newToken, oldToken)
	})
	cloud.httpClient.Transport = selectorTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "login.microsoftonline.com" {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"access_token":"synthetic-web-access","refresh_token":"refresh-new","expires_in":3600}`))}, nil
		}
		body := `{"store":{"futureSurface":{"clientPreferences":{"modelSelectorMetadata":{"availableModelSelectionOptions":[{"id":"Future_Tone","title":"Future Model","type":"item"}]}}}}}`
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	if _, err := cloud.fetchModelSelectorModels(context.Background()); err != nil {
		t.Fatal(err)
	}
	stored, ok := store.Get(account.ID)
	if !ok || stored.RefreshToken != "refresh-new" {
		t.Fatalf("refresh rotation not persisted: found=%t", ok)
	}
	if err := store.UpdateRefreshToken(account.ID, "refresh-stale", "refresh-old"); err != nil {
		t.Fatal(err)
	}
	stored, _ = store.Get(account.ID)
	if stored.RefreshToken != "refresh-new" {
		t.Fatal("stale refresh token overwrote the persisted rotation")
	}
}

func TestModelSyncPublishesAccountUnionAndSurvivesModelRotation(t *testing.T) {
	server := newConversationRecoveryServer(t, &recoveryFake{})
	settings := server.settings
	settings.path = filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(settings.path+".tones", []byte(`["Legacy_Tone"]`), 0600); err != nil {
		t.Fatal(err)
	}
	manual := modelMapping{PublicModel: "custom", UpstreamTone: "Legacy_Tone", DisplayName: "My model", DefaultReasoningLevel: "low"}
	cfg := settings.get()
	cfg.ModelMappings = []modelMapping{manual}
	if err := settings.save(cfg); err != nil {
		t.Fatal(err)
	}
	accounts := server.tokens.List()
	const primary = "recovery-primary"
	const secondary = "recovery-secondary"
	fetch := func(_ context.Context, account auth.AccountToken) ([]selectorModel, error) {
		models := []selectorModel{{Tone: "Shared_Revision", Title: "Vendor 42.1"}}
		if account.ID == secondary {
			models = append(models, selectorModel{Tone: "Only_Secondary", Title: "Other Model", UsesCredits: true})
		}
		return models, nil
	}
	result, err := settings.syncModelSelectors(context.Background(), accounts, fetch)
	if err != nil || result.SyncedAccounts != 2 || result.PublishedModels != 2 {
		t.Fatalf("sync %+v: %v", result, err)
	}
	if len(settings.get().ModelMappings) != 1 || settings.get().ModelMappings[0].PublicModel != manual.PublicModel || settings.get().ModelMappings[0].UpstreamTone != manual.UpstreamTone || settings.get().ModelMappings[0].DisplayName != manual.DisplayName {
		t.Fatal("sync modified the manual mapping")
	}
	models := fetchTestModelCatalog(t, server)
	if models["vendor-42.1"]["display_name"] != "Vendor 42.1" || models["other-model"]["display_name"] != "Other Model (Uses credits)" {
		t.Fatalf("missing new models or credits label: %v %v", models["vendor-42.1"], models["other-model"])
	}
	if meta, _ := models["other-model"]["m365"].(map[string]any); meta["account_count"] != float64(1) || meta["uses_credits"] != true {
		t.Fatalf("catalog metadata = %v", meta)
	}
	server.settings = &settingsStore{path: settings.path, v: settings.get()}
	_, scope, err := server.requestModelRoute("vendor-42.1", "high")
	if err != nil || !scope[primary] || !scope[secondary] {
		t.Fatalf("reloaded account union %v: %v", scope, err)
	}
	result, err = server.settings.syncModelSelectors(context.Background(), accounts, func(_ context.Context, account auth.AccountToken) ([]selectorModel, error) {
		if account.ID == primary {
			return nil, errors.New("temporary selector failure")
		}
		return []selectorModel{{Tone: "Shared_Revision", Title: "Renamed Vendor"}, {Tone: "Replacement_Revision", Title: "Third Model"}, {Tone: "Different_Tone", Title: "Other Model"}}, nil
	})
	if err != nil || result.SyncedAccounts != 1 || result.FailedAccounts != 1 || result.Conflicts != 1 || result.PublishedModels != 2 {
		t.Fatalf("partial rotation %+v: %v", result, err)
	}
	models = fetchTestModelCatalog(t, server)
	if models["vendor-42.1"] == nil || models["third-model"] == nil || models["other-model"] != nil {
		t.Fatal("refresh did not preserve ID, publish additions, and retire removed models")
	}
	if _, _, err = server.requestModelRoute("other-model", ""); !errors.Is(err, errModelAccountUnavailable) {
		t.Fatalf("retired model must not fall back: %v", err)
	}
	if err := server.tokens.SetScheduleEnabled(secondary, false); err != nil {
		t.Fatal(err)
	}
	models = fetchTestModelCatalog(t, server)
	if models["vendor-42.1"] == nil || models["third-model"] != nil {
		t.Fatal("disabled account still contributes models or failed account lost last-good picker")
	}
}

func TestModelSyncPublishesNothingOnUnrecognizedSelector(t *testing.T) {
	tone := t.Name()
	modelID := strings.ToLower(tone)
	for _, tc := range []struct {
		name, options, otherOptions string
		empty                       bool
	}{
		{"unknown and malformed entries", `[{"type":"futureOption","id":"` + tone + `"},{"type":"item","id":null},{"type":"group","itemGroup":{}},null]`, "", false},
		{"valid plus unknown entry", `[{"type":"item","id":"` + tone + `"},{"type":"futureOption","id":"Future_Unknown"}]`, "", false},
		{"compact plus unknown typed surface", `[{"id":"` + tone + `","title":"Compact Model"}]`, `[{"type":"futureOption","id":"Future_Unknown","title":"Unknown Model"}]`, false},
		{"explicit null type with compact fields", `[{"type":null,"id":"` + tone + `","title":"Compact Model"}]`, "", false},
		{"compact without title", `[{"id":"` + tone + `","title":42,"name":"Not a Compact Title"}]`, "", false},
		{"compact without string id", `[{"id":42,"tone":"` + tone + `","title":"Compact Model"}]`, "", false},
		{"empty plus unknown nonempty surface", `[]`, `[{"type":"futureOption","id":"Future_Unknown"}]`, false},
		{"wrong options type despite another empty surface", `null`, `[]`, false},
		{"explicitly empty options", `[]`, "", true},
		{"only disabled valid item", `[{"type":"item","id":"Disabled_Tone","title":"Disabled Model","disabled":true}]`, "", true},
		{"only disabled compact item", `[{"id":"Disabled_Tone","displayName":"Disabled Model","disabled":true}]`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newConversationRecoveryServer(t, &recoveryFake{})
			server.settings.path = filepath.Join(t.TempDir(), "settings.json")
			const accountID = "recovery-primary"
			if err := server.tokens.SetScheduleEnabled("recovery-secondary", false); err != nil {
				t.Fatal(err)
			}
			accounts := server.tokens.List()
			options := `[{"type":"item","id":"` + tone + `"}]`
			otherOptions := ""
			cloud := NewM365CloudClient("", "", "")
			cloud.accessToken, cloud.expiresAt = "synthetic-web-access", time.Now().Add(time.Hour)
			cloud.httpClient.Transport = selectorTestTransport(func(*http.Request) (*http.Response, error) {
				body := `{"response":{"store":{"surface":{"clientPreferences":{"modelSelectorMetadata":{"availableModelSelectionOptions":` + options + `}}}`
				if otherOptions != "" {
					body += `,"otherSurface":{"clientPreferences":{"modelSelectorMetadata":{"availableModelSelectionOptions":` + otherOptions + `}}}`
				}
				body += `}}}`
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			fetch := func(ctx context.Context, _ auth.AccountToken) ([]selectorModel, error) {
				return cloud.fetchModelSelectorModels(ctx)
			}
			result, err := server.settings.syncModelSelectors(context.Background(), accounts, fetch)
			if err != nil || result.SyncedAccounts != 1 || result.PublishedModels != 1 {
				t.Fatalf("initial sync %+v: %v", result, err)
			}
			options = tc.options
			otherOptions = tc.otherOptions
			result, err = server.settings.syncModelSelectors(context.Background(), accounts, fetch)
			if tc.empty {
				if err != nil || result.SyncedAccounts != 1 || result.PublishedModels != 0 {
					t.Fatalf("valid empty selector sync %+v: %v", result, err)
				}
				if got := server.settings.modelSelectorSnapshot().Accounts[accountID]; len(got) != 0 {
					t.Fatalf("valid empty selector did not remove cached models: %+v", got)
				}
				if model := fetchTestModelCatalog(t, server)[modelID]; model != nil {
					t.Fatalf("valid empty selector left model published: %v", model)
				}
				return
			}
			if err == nil || result != (modelSyncResult{FailedAccounts: 1}) {
				t.Errorf("bad selector sync %+v: %v; want one failure and no published models", result, err)
			}
			cached := server.settings.modelSelectorSnapshot().Accounts[accountID]
			if len(cached) != 1 || cached[0] != (selectorModel{Tone: tone, Title: tone}) {
				t.Errorf("last-good picker was not retained: %+v", cached)
			}
			if model := fetchTestModelCatalog(t, server)[modelID]; model == nil || model["display_name"] != tone {
				t.Errorf("last-good model missing from /v1/models: %v", model)
			}
		})
	}
}

func TestAssignDiscoveredIDsSkipsCollisions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		models   []selectorModel
		mappings []modelMapping
		want     int
	}{
		{
			name: "same slug across tones",
			models: []selectorModel{
				{Tone: "Tone_A", Title: "Shared Model"},
				{Tone: "Tone_B", Title: "Shared Model"},
			},
			want: 2,
		},
		{
			name:   "builtin ID reserved for another tone",
			models: []selectorModel{{Tone: "Future_Tone", Title: "GPT 5.2"}},
			want:   1,
		},
		{
			name:     "manual ID reserved for another tone",
			models:   []selectorModel{{Tone: "Future_Tone", Title: "Manual Model"}},
			mappings: []modelMapping{{PublicModel: "manual-model", UpstreamTone: "Other_Tone"}},
			want:     1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := modelSelectorSnapshot{Accounts: map[string][]selectorModel{"account": tc.models}}
			conflicts := assignDiscoveredIDs(&snapshot, tc.mappings, []auth.AccountToken{{ID: "account"}})
			if conflicts != tc.want {
				t.Fatalf("conflicts=%d, want %d; ids=%v", conflicts, tc.want, snapshot.PublicIDs)
			}
			if len(snapshot.PublicIDs) != 0 {
				t.Fatalf("colliding IDs were published: %v", snapshot.PublicIDs)
			}
		})
	}
}

func TestAssignDiscoveredIDsAutoOwnershipIsDeterministic(t *testing.T) {
	for _, mappings := range [][]modelMapping{
		{{PublicModel: "shared-public", UpstreamTone: "Tone_B", AutoDiscovered: true}, {PublicModel: "shared-public", UpstreamTone: "Tone_A", AutoDiscovered: true}},
		{{PublicModel: "shared-public", UpstreamTone: "Tone_A", AutoDiscovered: true}, {PublicModel: "shared-public", UpstreamTone: "Tone_B", AutoDiscovered: true}},
	} {
		snapshot := modelSelectorSnapshot{}
		conflicts := assignDiscoveredIDs(&snapshot, mappings, nil)
		if conflicts != 1 || snapshot.PublicIDs["Tone_A"] != "shared-public" || snapshot.PublicIDs["Tone_B"] != "" {
			t.Fatalf("auto ownership conflicts=%d ids=%v", conflicts, snapshot.PublicIDs)
		}
	}
	snapshot := modelSelectorSnapshot{Tombstones: map[string]bool{"retired-public": true}}
	mappings := []modelMapping{{PublicModel: "retired-public", UpstreamTone: "New_Tone", AutoDiscovered: true}}
	if conflicts := assignDiscoveredIDs(&snapshot, mappings, nil); conflicts != 1 || len(snapshot.PublicIDs) != 0 {
		t.Fatalf("tombstoned auto mapping was imported: conflicts=%d ids=%v", conflicts, snapshot.PublicIDs)
	}
	for _, publicIDs := range []map[string]string{
		{"Persistent_A": "shared-persistent", "Persistent_B": "shared-persistent"},
		{"Persistent_B": "shared-persistent", "Persistent_A": "shared-persistent"},
	} {
		snapshot := modelSelectorSnapshot{PublicIDs: publicIDs}
		if conflicts := assignDiscoveredIDs(&snapshot, nil, nil); conflicts != 1 || snapshot.PublicIDs["Persistent_A"] != "shared-persistent" || snapshot.PublicIDs["Persistent_B"] != "" {
			t.Fatalf("persistent ownership depends on map order: conflicts=%d ids=%v", conflicts, snapshot.PublicIDs)
		}
	}
	existing := modelSelectorSnapshot{PublicIDs: map[string]string{"Persistent_Tone": "owned-public"}}
	mappings = []modelMapping{{PublicModel: "owned-public", UpstreamTone: "Stale_Tone", AutoDiscovered: true}}
	if conflicts := assignDiscoveredIDs(&existing, mappings, nil); conflicts != 1 || existing.PublicIDs["Persistent_Tone"] != "owned-public" || existing.PublicIDs["Stale_Tone"] != "" {
		t.Fatalf("persistent ID owner changed: conflicts=%d ids=%v", conflicts, existing.PublicIDs)
	}
}

func TestAutoDiscoveredMappingCannotRouteWithoutPersistedSelectorID(t *testing.T) {
	server := newConversationRecoveryServer(t, &recoveryFake{})
	server.settings.path = filepath.Join(t.TempDir(), "settings.json")
	cfg := server.settings.get()
	cfg.ModelMappings = []modelMapping{{PublicModel: "stale-auto", UpstreamTone: "Magic", DisplayName: "Stale Auto", DefaultReasoningLevel: "medium", AutoDiscovered: true}}
	if err := server.settings.save(cfg); err != nil {
		t.Fatal(err)
	}
	server.settings.selector = modelSelectorSnapshot{
		Accounts: map[string][]selectorModel{"recovery-primary": {{Tone: "Other_Tone", Title: "Other"}}},
	}
	server.settings.selectorLoaded = true

	models := fetchTestModelCatalog(t, server)
	if models["stale-auto"] != nil {
		t.Fatalf("stale auto-discovered ID was advertised: %v", models["stale-auto"])
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"stale-auto","messages":[{"role":"user","content":"hello"}]}`))
	response := httptest.NewRecorder()
	server.openaiChat(response, request)
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "model_account_unavailable") {
		t.Fatalf("stale auto-discovered ID response: %d %s", response.Code, response.Body.String())
	}
}

func TestBuiltinModelCatalogMatchesSelectorAccountAvailability(t *testing.T) {
	server := newConversationRecoveryServer(t, &recoveryFake{})
	server.settings.selector = modelSelectorSnapshot{
		Accounts: map[string][]selectorModel{"recovery-primary": {{Tone: "Other_Tone", Title: "Other"}}},
	}
	server.settings.selectorLoaded = true
	if models := fetchTestModelCatalog(t, server); models["gpt-5.5"] != nil {
		t.Fatal("unavailable built-in was advertised")
	}
	if _, _, err := server.requestModelRoute("gpt-5.5", "medium"); !errors.Is(err, errModelAccountUnavailable) {
		t.Fatalf("unavailable built-in route error = %v", err)
	}
}

func TestLegacyCloudChatDoesNotReplayRedirects(t *testing.T) {
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			cloud := NewM365CloudClient("", "", "")
			cloud.accessToken, cloud.expiresAt = "synthetic-web-access", time.Now().Add(time.Hour)
			calls := 0
			cloud.httpClient.Transport = selectorTestTransport(func(request *http.Request) (*http.Response, error) {
				calls++
				if request.GetBody != nil {
					t.Fatal("legacy request unexpectedly has a replayable body")
				}
				return &http.Response{
					StatusCode: status,
					Header:     http.Header{"Location": {"https://m365.cloud.microsoft/chat-redirect"}},
					Body:       io.NopCloser(strings.NewReader("redirect")),
				}, nil
			})
			_, err := cloud.doAPI("RefreshNavPane", map[string]any{})
			var upstreamErr *UpstreamHTTPError
			if !errors.As(err, &upstreamErr) || upstreamErr.Status != status || calls != 1 {
				t.Fatalf("redirect status=%d calls=%d err=%v", status, calls, err)
			}
		})
	}
}

func TestBuiltinReasoningRouteUsesExactToneAccountScope(t *testing.T) {
	server := newConversationRecoveryServer(t, &recoveryFake{})
	snapshot := modelSelectorSnapshot{
		Accounts: map[string][]selectorModel{
			"recovery-primary":   {{Tone: "Gpt_5_5_Chat", Title: "GPT 5.5 Chat"}},
			"recovery-secondary": {{Tone: "Gpt_5_5_Reasoning", Title: "GPT 5.5 Reasoning"}},
		},
		PublicIDs: map[string]string{"Gpt_5_5_Chat": "gpt-5.5"},
	}
	server.settings.selector = snapshot
	server.settings.selectorLoaded = true
	tone, scope, err := server.requestModelRoute("gpt-5.5", "medium")
	if err != nil || tone != "Gpt_5_5_Reasoning" || len(scope) != 1 || !scope["recovery-secondary"] || scope["recovery-primary"] {
		t.Fatalf("reasoning route tone=%q scope=%v err=%v", tone, scope, err)
	}
}

func TestDiscoveredModelRequestsKeepAccountScope(t *testing.T) {
	for _, tc := range []struct {
		name, path      string
		stream, limited bool
	}{
		{"chat", "/v1/chat/completions", false, false},
		{"stream", "/v1/chat/completions", true, true},
		{"responses", "/v1/responses", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &recoveryFake{}
			if tc.limited {
				fake.failures = map[int]string{1: "rate_limit"}
			}
			server := newConversationRecoveryServer(t, fake)
			t.Setenv("M365_STRICT_MODEL", "1")
			server.settings.path = filepath.Join(t.TempDir(), "settings.json")
			_, err := server.settings.syncModelSelectors(context.Background(), server.tokens.List(), func(_ context.Context, account auth.AccountToken) ([]selectorModel, error) {
				if account.ID == "recovery-secondary" {
					return []selectorModel{{Tone: "Future_Exact_Tone", Title: "Future 9.2"}}, nil
				}
				return []selectorModel{}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			body := `{"model":"future-9.2","messages":[{"role":"user","content":"Say hello"}],"input":"Say hello"`
			if tc.stream {
				body += `,"stream":true`
			}
			request := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(body+"}"))
			response := httptest.NewRecorder()
			if tc.path == "/v1/responses" {
				server.responses(response, request)
			} else {
				server.openaiChat(response, request)
			}
			if !tc.limited && (response.Code != 200 || !strings.Contains(response.Body.String(), "Future_Exact_Tone")) {
				t.Fatalf("request failed: %d %s", response.Code, response.Body.String())
			}
			attempts := fake.snapshotAttempts()
			if len(attempts) != 1 || attempts[0].accountToken != "secondary-token" {
				t.Fatalf("request or failover used an ineligible account: %+v", attempts)
			}
			request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body+`,"accountId":"recovery-primary"}`))
			response = httptest.NewRecorder()
			server.openaiChat(response, request)
			if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "model_account_unavailable") || len(fake.snapshotAttempts()) != 1 {
				t.Fatalf("explicit ineligible account was not refused: %d %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestDiscoveredModelCannotMoveBoundChatToAnotherAccount(t *testing.T) {
	fake := &recoveryFake{}
	s := newConversationRecoveryServer(t, fake)
	s.settings.path = filepath.Join(t.TempDir(), "settings.json")
	const chatID = "pinned-discovery-regression"
	ask := func(model string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"Say hello"}]}`))
		r.Header.Set(sessionHeaderName, chatID)
		w := httptest.NewRecorder()
		s.openaiChat(w, r)
		return w
	}
	catalog := func(owner string) {
		_, err := s.settings.syncModelSelectors(context.Background(), s.tokens.List(), func(_ context.Context, acc auth.AccountToken) ([]selectorModel, error) {
			if acc.ID == owner {
				return []selectorModel{{Tone: "Turn_Model", Title: "Turn Model"}}, nil
			}
			return nil, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	catalog("recovery-primary")
	if w := ask("turn-model"); w.Code != http.StatusOK {
		t.Fatalf("initial turn: %d %s", w.Code, w.Body.String())
	}
	catalog("recovery-secondary")
	if w := ask("turn-model"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "conversation_account_mismatch") {
		t.Fatalf("pinned turn: %d %s", w.Code, w.Body.String())
	}
	if got := len(fake.snapshotAttempts()); got != 1 {
		t.Fatalf("pinned request reached another account, attempts=%d", got)
	}
}

func fetchTestModelCatalog(t *testing.T, server *Server) map[string]map[string]any {
	t.Helper()
	response := httptest.NewRecorder()
	server.openaiModels(response, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	var list struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	models := make(map[string]map[string]any)
	for _, model := range list.Data {
		id := model["id"].(string)
		if models[id] != nil {
			t.Fatalf("duplicate catalog ID %q", id)
		}
		models[id] = model
	}
	return models
}
