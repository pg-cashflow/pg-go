package api

import (
	"crypto/subtle"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/gin-gonic/gin"
)

// redactingLogFormatter is a gin log formatter that replaces /p/<token> paths
// with /p/[REDACTED] and redacts sensitive query parameters (such as ?token=...)
// to prevent credentials appearing in server logs or downstream log aggregators. (ADR-2, M3)
var redactingLogFormatter = func(p gin.LogFormatterParams) string {
	path := redactLogPath(p.Path)
	reqID := ""
	if p.Request != nil {
		reqID = RequestIDFromContext(p.Request.Context())
	}
	if reqID == "" && p.Keys != nil {
		if v, ok := p.Keys[string(requestIDCtxKey)].(string); ok {
			reqID = v
		}
	}
	if reqID != "" {
		return fmt.Sprintf("[GIN] %s | %3d | %13v | %-7s %s | req_id=%s\n",
			p.TimeStamp.Format("2006/01/02 - 15:04:05"),
			p.StatusCode,
			p.Latency,
			p.Method,
			path,
			reqID,
		)
	}
	return fmt.Sprintf("[GIN] %s | %3d | %13v | %-7s %s\n",
		p.TimeStamp.Format("2006/01/02 - 15:04:05"),
		p.StatusCode,
		p.Latency,
		p.Method,
		path,
	)
}

func redactLogPath(rawPath string) string {
	basePath, rawQuery, hasQuery := strings.Cut(rawPath, "?")
	if len(basePath) > 3 && basePath[:3] == "/p/" {
		basePath = "/p/[REDACTED]"
	}
	if !hasQuery || rawQuery == "" {
		return basePath
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return basePath + "?[REDACTED]"
	}
	for k := range vals {
		switch strings.ToLower(k) {
		case "token", "code", "secret", "key", "access_token", "refresh_token", "id_token":
			vals.Set(k, "[REDACTED]")
		}
	}
	return basePath + "?" + vals.Encode()
}

// metricsAuth is the only gate for GET /metrics.
func metricsAuth(metricsSecret string) gin.HandlerFunc {
	return metricsAuthForEnv(os.Getenv("APP_ENV"), metricsSecret)
}

func metricsAuthForEnv(appEnv, metricsSecret string) gin.HandlerFunc {
	isRestrictedEnv := strings.EqualFold(strings.TrimSpace(appEnv), "production") ||
		strings.EqualFold(strings.TrimSpace(appEnv), "staging")
	return func(c *gin.Context) {
		allowOpen := !isRestrictedEnv && strings.EqualFold(os.Getenv("METRICS_ALLOW_OPEN"), "true")
		if metricsSecret != "" {
			tok := c.GetHeader("X-Metrics-Token")
			if subtle.ConstantTimeCompare([]byte(tok), []byte(metricsSecret)) == 1 {
				c.Next()
				return
			}
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "metrics endpoint requires X-Metrics-Token"})
			return
		}
		if allowOpen {
			c.Next()
			return
		}
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "metrics endpoint requires authentication"})
	}
}

// SecurityHeaders adds baseline HTTP security headers (nosniff, frame denial, referrer policy, CSP, HSTS).
func SecurityHeaders(appEnv string) gin.HandlerFunc {
	isProd := strings.EqualFold(appEnv, "production")
	isStaging := strings.EqualFold(appEnv, "staging")
	var csp string
	if isProd {
		csp = "default-src 'self'; script-src 'self' https://sdk.cashfree.com https://apis.google.com https://www.google.com/recaptcha/ https://www.gstatic.com/recaptcha/; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob: https:; font-src 'self' data:; connect-src 'self' https://api.cashfree.com https://identitytoolkit.googleapis.com https://securetoken.googleapis.com https://firebaseappcheck.googleapis.com https://*.googleapis.com; frame-src 'self' https://sdk.cashfree.com https://api.cashfree.com https://payments.cashfree.com https://www.google.com/recaptcha/ https://recaptcha.google.com https://*.firebaseapp.com; object-src 'none'; base-uri 'self'; frame-ancestors 'none';"
	} else {
		csp = "default-src 'self'; script-src 'self' https://sdk.cashfree.com https://apis.google.com https://www.google.com/recaptcha/ https://www.gstatic.com/recaptcha/; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob: https:; font-src 'self' data:; connect-src 'self' https://sandbox.cashfree.com https://api.cashfree.com https://identitytoolkit.googleapis.com https://securetoken.googleapis.com https://firebaseappcheck.googleapis.com https://*.googleapis.com; frame-src 'self' https://sdk.cashfree.com https://api.cashfree.com https://sandbox.cashfree.com https://payments.cashfree.com https://payments-test.cashfree.com https://www.google.com/recaptcha/ https://recaptcha.google.com https://*.firebaseapp.com; object-src 'none'; base-uri 'self'; frame-ancestors 'none';"
	}
	return func(c *gin.Context) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("X-Frame-Options", "DENY")
		c.Header("Referrer-Policy", "strict-origin-when-cross-origin")
		c.Header("Permissions-Policy", "camera=(self), microphone=(), geolocation=()")
		c.Header("Content-Security-Policy", csp)

		if isProd || isStaging {
			c.Header("Strict-Transport-Security", "max-age=31536000")
		}
		c.Next()
	}
}

// MaxBodyBytes limits the incoming request body size to prevent memory exhaustion / DoS attacks.
func MaxBodyBytes(maxBytes int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Body != nil {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
		}
		c.Next()
	}
}

func legacyAppShellEnabled(d Deps) bool {
	if strings.EqualFold(d.AppEnv, "production") {
		return false
	}
	return true
}

// CloudflareRealIP reads the CF-Connecting-IP header only when the peer matches
// one of the trusted proxies (or loopback). This prevents direct-to-port-8080 callers
// from forging client IP addresses and bypassing rate limits or audit logs.
func CloudflareRealIP(trustedProxies []string) gin.HandlerFunc {
	return func(c *gin.Context) {
		trusted := isTrustedProxyPeer(c.Request.RemoteAddr, trustedProxies)
		if trusted {
			c.Set("proxy.trusted_peer", true)
		}
		cfIP := strings.TrimSpace(c.GetHeader("CF-Connecting-IP"))
		if cfIP != "" && trusted {
			if ip := net.ParseIP(cfIP); ip != nil {
				// Use net.JoinHostPort so IPv6 addresses are properly bracketed for net.SplitHostPort.
				c.Request.RemoteAddr = net.JoinHostPort(ip.String(), "0")
			}
		}
		c.Next()
	}
}

func isTrustedProxyPeer(remoteAddr string, trusted []string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	if ip == nil {
		return false
	}
	if len(trusted) == 0 {
		return ip.IsLoopback()
	}
	for _, t := range trusted {
		t = strings.TrimSpace(t)
		if strings.Contains(t, "/") {
			_, ipNet, err := net.ParseCIDR(t)
			if err == nil && ipNet.Contains(ip) {
				return true
			}
		} else {
			if parsed := net.ParseIP(t); parsed != nil && parsed.Equal(ip) {
				return true
			}
		}
	}
	return false
}

// NoStoreAPI sets Cache-Control: no-store on every response from the /api
// group, including error responses. This prevents browsers, CDNs, and shared
// proxies from caching private API payloads. It is applied at the router-group
// level so individual handlers do not need to set cache headers themselves.
//
// Setting no-cache and must-revalidate in addition to no-store is belt-and-
// braces for older user agents and intermediate caches that may interpret
// no-store loosely. Pragma and Expires are included for HTTP/1.0 compat.
func NoStoreAPI() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store, no-cache, must-revalidate, private, max-age=0")
		c.Header("Pragma", "no-cache")
		c.Header("Expires", "0")
		c.Next()
	}
}

// not match the server's own host. It is a defense-in-depth layer behind
// SameSite=Strict cookies; it does not replace them.
//
// Rules (applied in order):
//  1. No Origin header AND no Sec-Fetch-Site header → pass through.
//     Native mobile apps and curl do not set either; blocking them here would
//     break legitimate non-browser clients.
//  2. Sec-Fetch-Site present → accept only "same-origin" or "none".
//     "same-site" is rejected; it allows cross-site navigation in some configs.
//  3. Origin present → its host must equal the request Host header host.
//     "null" origin (sandboxed iframe, local file) is always rejected.
//
// allowedOrigins is the same slice passed to the CORS middleware. When non-empty
// the Origin must be in that set regardless of rule 3. This prevents a spoofed
// Host header from widening the check on misconfigured reverse-proxy setups.
func RequireSameOrigin(allowedOrigins []string) gin.HandlerFunc {
	// Pre-parse allowed origins to normalized "scheme://host[:port]" tuples for fast lookup.
	allowed := make(map[string]struct{}, len(allowedOrigins))
	for _, o := range allowedOrigins {
		if u, err := url.Parse(strings.TrimSpace(o)); err == nil && u.Host != "" && (strings.EqualFold(u.Scheme, "https") || strings.EqualFold(u.Scheme, "http")) {
			allowed[strings.ToLower(u.Scheme+"://"+u.Host)] = struct{}{}
		}
	}

	return func(c *gin.Context) {
		sfs := c.GetHeader("Sec-Fetch-Site")
		origin := strings.TrimSpace(c.GetHeader("Origin"))

		// Rule 1: neither header is present → not a browser fetch, pass through.
		if sfs == "" && origin == "" {
			c.Next()
			return
		}

		// Rule 2: Sec-Fetch-Site is present and must be same-origin or none.
		if sfs != "" {
			if sfs != "same-origin" && sfs != "none" {
				slog.Warn("RequireSameOrigin: rejected cross-site request",
					"sec_fetch_site", sfs,
					"origin", origin,
					"path", c.Request.URL.Path,
					"remote_addr", c.Request.RemoteAddr,
				)
				c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "cross-origin request rejected"})
				return
			}
			// Sec-Fetch-Site is authoritative; skip Origin check.
			c.Next()
			return
		}

		// Rule 3: Origin header is present (Sec-Fetch-Site is absent, e.g. older Safari).
		if origin == "null" {
			slog.Warn("RequireSameOrigin: rejected null origin",
				"path", c.Request.URL.Path,
				"remote_addr", c.Request.RemoteAddr,
			)
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "cross-origin request rejected"})
			return
		}

		parsed, err := url.Parse(origin)
		if err != nil || parsed.Host == "" || (!strings.EqualFold(parsed.Scheme, "https") && !strings.EqualFold(parsed.Scheme, "http")) {
			slog.Warn("RequireSameOrigin: malformed Origin header",
				"origin", origin,
				"path", c.Request.URL.Path,
			)
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "cross-origin request rejected"})
			return
		}
		originSchemeHost := strings.ToLower(parsed.Scheme + "://" + parsed.Host)
		originHost := strings.ToLower(parsed.Host)

		// If an explicit allow-list is configured, the full scheme+host origin must be in it.
		if len(allowed) > 0 {
			if _, ok := allowed[originSchemeHost]; !ok {
				slog.Warn("RequireSameOrigin: Origin not in allowed list",
					"origin", origin,
					"path", c.Request.URL.Path,
					"remote_addr", c.Request.RemoteAddr,
				)
				c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "cross-origin request rejected"})
				return
			}
			c.Next()
			return
		}

		// Fall back to comparing against the Host header.
		requestHost := strings.ToLower(c.Request.Host)
		if requestHost == "" {
			// Host is required by HTTP/1.1; reject if absent.
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "cross-origin request rejected"})
			return
		}
		if originHost != requestHost {
			slog.Warn("RequireSameOrigin: Origin/Host mismatch",
				"origin_host", originHost,
				"request_host", requestHost,
				"path", c.Request.URL.Path,
				"remote_addr", c.Request.RemoteAddr,
			)
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "cross-origin request rejected"})
			return
		}
		c.Next()
	}
}
