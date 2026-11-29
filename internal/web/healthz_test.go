package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHealthzUnauthenticatedAndMethodGuard(t *testing.T) {
	s := &Server{
		adminPassword: "hashed-admin-password",
		adminSessions: map[string]time.Time{},
	}
	handler := s.Routes()

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("GET /healthz Content-Type = %q, want application/json", ct)
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal /healthz response: %v", err)
	}
	if len(payload) != 1 || payload["status"] != "ok" {
		t.Fatalf("GET /healthz payload = %#v, want exact {\"status\":\"ok\"}", payload)
	}

	postReq := httptest.NewRequest(http.MethodPost, "/healthz", nil)
	postRec := httptest.NewRecorder()
	handler.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /healthz status = %d, want 405", postRec.Code)
	}
}

func TestAPIHealthRemainsAdminProtected(t *testing.T) {
	sConfigured := &Server{
		adminPassword: "hashed-admin-password",
		adminSessions: map[string]time.Time{},
	}
	rec := httptest.NewRecorder()
	sConfigured.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/health with admin password = %d, want 401", rec.Code)
	}

	sUnconfigured := &Server{
		adminSessions: map[string]time.Time{},
	}
	rec2 := httptest.NewRecorder()
	sUnconfigured.Routes().ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if rec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("unauthenticated GET /api/health without admin password = %d, want 503", rec2.Code)
	}
}
