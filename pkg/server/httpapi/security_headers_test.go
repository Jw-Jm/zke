package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRouterAppliesSecurityHeaders(t *testing.T) {
	t.Parallel()

	router := New(discardLogger(), Dependencies{}, Config{})

	health := httptest.NewRecorder()
	router.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if actual := health.Header().Get("X-Content-Type-Options"); actual != "nosniff" {
		t.Errorf("health X-Content-Type-Options = %q", actual)
	}
	if actual := health.Header().Get("X-Frame-Options"); actual != "DENY" {
		t.Errorf("health X-Frame-Options = %q", actual)
	}
	if actual := health.Header().Get("Content-Security-Policy"); actual == "" {
		t.Error("health Content-Security-Policy is empty")
	}

	api := httptest.NewRecorder()
	router.ServeHTTP(
		api,
		httptest.NewRequest(http.MethodGet, "/api/v1/missing", nil),
	)
	if actual := api.Header().Get("Cache-Control"); actual != "no-store" {
		t.Errorf("API Cache-Control = %q, want no-store", actual)
	}

	httpsRequest := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	httpsRequest.Header.Set("X-Forwarded-Proto", "https")
	https := httptest.NewRecorder()
	router.ServeHTTP(https, httpsRequest)
	if actual := https.Header().Get("Strict-Transport-Security"); actual == "" {
		t.Error("HTTPS response has no HSTS")
	}
}
