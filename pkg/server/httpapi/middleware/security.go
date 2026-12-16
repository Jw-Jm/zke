package middleware

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	apiresponse "yce/pkg/server/httpapi/response"
)

// SecurityHeaders sets the response headers every YCE browser surface needs.
//
// It is deliberately not a Content-Security-Policy that restricts scripts. The
// Console entrypoint carries a small inline theme bootstrap, and a policy with
// 'unsafe-inline' would not stop an injected script while one without it would
// break first paint. What is set here are the directives that have no such
// trade-off: no framing, no <base> rewriting, forms only back to YCE, no plugin
// content, and no caching of API responses.
func SecurityHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		header := c.Writer.Header()
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("X-Frame-Options", "DENY")
		header.Set("Content-Security-Policy",
			"frame-ancestors 'none'; base-uri 'self'; form-action 'self'; object-src 'none'")
		header.Set("Referrer-Policy", "no-referrer")
		header.Set("Permissions-Policy",
			"camera=(), microphone=(), geolocation=(), payment=(), usb=()")
		header.Set("Cross-Origin-Opener-Policy", "same-origin")
		header.Set("Cross-Origin-Resource-Policy", "same-origin")
		// An API response can carry cluster state, a session or a model answer.
		// A shared cache must not keep any of it; static Console assets keep the
		// cache headers the console handler sets for them.
		if strings.HasPrefix(c.Request.URL.Path, "/api/") {
			header.Set("Cache-Control", "no-store")
		}
		// HSTS is only meaningful when the browser reached this Server over
		// HTTPS. Behind a TLS-terminating gateway RequestIsHTTPS reads the
		// forwarded scheme; a plaintext request must not be told to remember a
		// policy the deployment does not enforce.
		if RequestIsHTTPS(c.Request) {
			header.Set("Strict-Transport-Security", "max-age=31536000")
		}
		c.Next()
	}
}

func CrossOriginProtection() gin.HandlerFunc {
	protection := http.NewCrossOriginProtection()
	return func(c *gin.Context) {
		if err := protection.Check(c.Request); err != nil {
			apiresponse.WriteError(
				c,
				http.StatusForbidden,
				"cross_origin_forbidden",
				"cross-origin request forbidden",
				RequestID(c),
			)
			c.Abort()
			return
		}
		c.Next()
	}
}
