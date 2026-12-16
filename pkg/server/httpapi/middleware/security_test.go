package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestSecurityHeadersProtectBrowserResponses(t *testing.T) {
	t.Parallel()

	router := gin.New()
	router.Use(SecurityHeaders())
	router.GET("/api/v1/healthz", func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})
	router.GET("/assets/app.js", func(c *gin.Context) {
		c.Header("Cache-Control", "public, max-age=31536000, immutable")
		c.Status(http.StatusNoContent)
	})

	apiResponse := httptest.NewRecorder()
	router.ServeHTTP(
		apiResponse,
		httptest.NewRequest(http.MethodGet, "/api/v1/healthz", nil),
	)
	headers := apiResponse.Header()
	for name, expected := range map[string]string{
		"X-Content-Type-Options":       "nosniff",
		"X-Frame-Options":              "DENY",
		"Referrer-Policy":              "no-referrer",
		"Cross-Origin-Opener-Policy":   "same-origin",
		"Cross-Origin-Resource-Policy": "same-origin",
		"Cache-Control":                "no-store",
	} {
		if actual := headers.Get(name); actual != expected {
			t.Errorf("%s = %q, want %q", name, actual, expected)
		}
	}
	if policy := headers.Get("Content-Security-Policy"); policy == "" ||
		!containsAll(policy, "frame-ancestors 'none'", "base-uri 'self'",
			"form-action 'self'", "object-src 'none'") {
		t.Errorf("Content-Security-Policy = %q", policy)
	}
	if headers.Get("Strict-Transport-Security") != "" {
		t.Error("plaintext response carries HSTS")
	}

	assetResponse := httptest.NewRecorder()
	router.ServeHTTP(
		assetResponse,
		httptest.NewRequest(http.MethodGet, "/assets/app.js", nil),
	)
	if actual := assetResponse.Header().Get("Cache-Control"); actual !=
		"public, max-age=31536000, immutable" {
		t.Fatalf("asset Cache-Control = %q", actual)
	}
}

func TestSecurityHeadersSetHSTSOnlyForHTTPS(t *testing.T) {
	t.Parallel()

	router := gin.New()
	router.Use(SecurityHeaders())
	router.GET("/healthz", func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})

	request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	request.Header.Set("X-Forwarded-Proto", "https, http")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if actual := response.Header().Get("Strict-Transport-Security"); actual !=
		"max-age=31536000" {
		t.Fatalf("HSTS = %q, want max-age", actual)
	}
}

func containsAll(value string, parts ...string) bool {
	for _, part := range parts {
		if !strings.Contains(value, part) {
			return false
		}
	}
	return true
}
