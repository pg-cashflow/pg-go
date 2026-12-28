package web

import (
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func init() {
	gin.SetMode(gin.TestMode)
}

func TestEmbeddedIndexPresent(t *testing.T) {
	f, err := distFS.Open("dist/index.html")
	if err != nil {
		t.Fatalf("failed to open embedded dist/index.html: %v", err)
	}
	defer f.Close()

	content, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("failed to read embedded index.html: %v", err)
	}
	if len(content) == 0 {
		t.Fatal("embedded index.html is empty")
	}
	lower := strings.ToLower(string(content))
	if !strings.Contains(lower, "<html") && !strings.Contains(lower, "<!doctype") {
		t.Errorf("embedded index.html does not look like valid HTML: %s", string(content))
	}
}

func TestClientRouteFallback(t *testing.T) {
	r := gin.New()
	r.Use(Handler())

	req := httptest.NewRequest(http.MethodGet, "/dashboard/leases/active", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200 OK for SPA fallback route, got %d", w.Code)
	}

	body := strings.ToLower(w.Body.String())
	if !strings.Contains(body, "<html") && !strings.Contains(body, "<!doctype") {
		t.Errorf("expected fallback to return index.html content, got: %s", w.Body.String())
	}
}

func TestDirectoryTraversal_StaysInsideDist(t *testing.T) {
	r := gin.New()
	r.Use(Handler())

	traversalPaths := []string{
		"/../../etc/passwd",
		"/assets/../../go.mod",
		"/..%2F..%2F..%2F.env",
	}

	for _, p := range traversalPaths {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		// After the cache-header fix, paths containing a dot (e.g. go.mod, .env)
		// that do not exist in the embed return 404 — a strictly better outcome
		// than a 200 index.html fallback. Both 200 and 404 are acceptable here;
		// the invariant is that no repository file content must leak.
		if w.Code != http.StatusOK && w.Code != http.StatusNotFound {
			t.Errorf("path %q: expected 200 or 404, got %d", p, w.Code)
		}
		if w.Code == http.StatusOK {
			body := w.Body.String()
			if strings.Contains(body, "module github.com/pg-cashflow/pg-go") {
				t.Errorf("path %q leaked repository go.mod!", p)
			}
			if strings.Contains(body, "DATABASE_URL=") {
				t.Errorf("path %q leaked .env file!", p)
			}
		}
	}
}

func TestAPIRouteFallback_Returns404JSON(t *testing.T) {
	r := gin.New()
	r.Use(Handler())

	cases := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/owner/floors/bulk"},
		{http.MethodGet, "/api/unknown"},
		{http.MethodPost, "/non-api-post"},
	}

	for _, c := range cases {
		req := httptest.NewRequest(c.method, c.path, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusNotFound {
			t.Errorf("%s %s: expected 404, got %d", c.method, c.path, w.Code)
		}
		contentType := w.Header().Get("Content-Type")
		if !strings.Contains(contentType, "application/json") {
			t.Errorf("%s %s: expected JSON content-type, got %s", c.method, c.path, contentType)
		}
	}
}

func TestHashedAssetRE(t *testing.T) {
	positives := []string{
		"assets/ActiveSessionsCard-QpflnB9r.js",
		"assets/OtpInput-0Lmij3-_.js",
		"assets/query-BJas__-u.js",
		"assets/context-D3_YHPUS.js",
		"assets/dues-Uzc8t-Em.js",
		"assets/reconciliation--9T1NjzD.js",
		"assets/sliders-vertical--nGP1mNm.js",
		"assets/users--Cq63lO7.js",
		"assets/finance-D-dpLbU-.js",
		"assets/smartphone-7jpT-j-_.js",
		"assets/shield-alert-Btu2yc2-.js",
		"assets/index-BVn7UMoU.css",
		"assets/index-D9P2rA_Q.js",
	}

	for _, p := range positives {
		if !hashedAssetRE.MatchString(p) {
			t.Errorf("expected positive match for %q, but regex did not match", p)
		}
	}

	negatives := []string{
		"favicon.svg",
		"icons.svg",
		"index.html",
		"landing.html",
		"manifest.webmanifest",
		"pwa-192x192.png",
		"pwa-512x512.png",
		"registerSW.js",
		"sw.js",
		"assets/logo.png",
		"assets/apple-touch-icon.png",
		"assets/icon-1234.png",                 // too short
		"other/ActiveSessionsCard-QpflnB9r.js", // not under assets/
	}

	for _, n := range negatives {
		if hashedAssetRE.MatchString(n) {
			t.Errorf("expected negative match for %q, but regex unexpectedly matched", n)
		}
	}
}

func TestPrerenderedCleanURLs_ServeWithoutRedirect(t *testing.T) {
	r := gin.New()
	r.Use(Handler())

	cleanPaths := []string{
		"/terms",
		"/privacy",
		"/landing",
	}

	for _, p := range cleanPaths {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("path %q: expected 200 OK (no 301 redirect), got %d", p, w.Code)
		}
		cc := w.Header().Get("Cache-Control")
		if cc != "no-cache, must-revalidate" {
			t.Errorf("path %q: expected Cache-Control 'no-cache, must-revalidate', got %q", p, cc)
		}
	}
}

func TestCacheControlHeaders(t *testing.T) {
	r := gin.New()
	r.Use(Handler())
	asset := ""
	_ = fs.WalkDir(distFS, "dist/assets", func(name string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && hashedAssetRE.MatchString(strings.TrimPrefix(name, "dist/")) {
			asset = "/" + strings.TrimPrefix(name, "dist/")
		}
		return nil
	})
	if asset == "" {
		t.Log("warning: no hashed assets in dist/assets; building frontend dist is required for full asset cache contract")
	}

	fontAsset := ""
	_ = fs.WalkDir(distFS, "dist/fonts", func(name string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasSuffix(entry.Name(), ".woff2") && fontAsset == "" {
			fontAsset = "/" + strings.TrimPrefix(name, "dist/")
		}
		return nil
	})
	if fontAsset == "" {
		t.Fatal("expected at least one embedded .woff2 font under dist/fonts")
	}

	cases := []struct {
		path            string
		expectedCode    int
		expectedCacheCC string
	}{
		{"/index.html", http.StatusOK, "no-cache, must-revalidate"},
		{"/landing.html", http.StatusOK, "no-cache, must-revalidate"},
		{"/terms.html", http.StatusOK, "no-cache, must-revalidate"},
		{"/terms/index.html", http.StatusOK, "no-cache, must-revalidate"},
		{"/terms/", http.StatusOK, "no-cache, must-revalidate"},
		{"/terms", http.StatusOK, "no-cache, must-revalidate"},
		{"/sw.js", http.StatusOK, "no-cache, must-revalidate"},
		{fontAsset, http.StatusOK, "public, max-age=31536000, immutable"},
		{"/dashboard/active", http.StatusOK, "no-cache, must-revalidate"}, // SPA route fallback
	}
	if asset != "" {
		cases = append(cases, struct {
			path            string
			expectedCode    int
			expectedCacheCC string
		}{asset, http.StatusOK, "public, max-age=31536000, immutable"})
	}

	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != tc.expectedCode {
			t.Errorf("path %s: expected status %d, got %d", tc.path, tc.expectedCode, w.Code)
		}
		cc := w.Header().Get("Cache-Control")
		if cc != tc.expectedCacheCC {
			t.Errorf("path %s: expected Cache-Control %q, got %q", tc.path, tc.expectedCacheCC, cc)
		}
	}
}
