package config

import "testing"

func TestResolveHTTPAddr(t *testing.T) {
	t.Run("defaults to :8080", func(t *testing.T) {
		t.Setenv("HTTP_ADDR", "")
		t.Setenv("PORT", "")
		if got := resolveHTTPAddr(); got != ":8080" {
			t.Fatalf("got %q, want :8080", got)
		}
	})

	t.Run("binds 0.0.0.0:PORT when HTTP_ADDR unset", func(t *testing.T) {
		t.Setenv("HTTP_ADDR", "")
		t.Setenv("PORT", "10000")
		if got := resolveHTTPAddr(); got != "0.0.0.0:10000" {
			t.Fatalf("got %q, want 0.0.0.0:10000", got)
		}
	})

	t.Run("HTTP_ADDR takes precedence over PORT", func(t *testing.T) {
		t.Setenv("HTTP_ADDR", "127.0.0.1:9090")
		t.Setenv("PORT", "10000")
		if got := resolveHTTPAddr(); got != "127.0.0.1:9090" {
			t.Fatalf("got %q, want 127.0.0.1:9090", got)
		}
	})
}

func TestFirebaseCredentialsFilePrecedence(t *testing.T) {
	t.Setenv("FIREBASE_CREDENTIALS_FILE", "/etc/secrets/firebase-sa.json")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "./secrets/firebase-sa.json")
	if got := envFirst("FIREBASE_CREDENTIALS_FILE", "GOOGLE_APPLICATION_CREDENTIALS"); got != "/etc/secrets/firebase-sa.json" {
		t.Fatalf("got %q, want /etc/secrets/firebase-sa.json", got)
	}

	t.Setenv("FIREBASE_CREDENTIALS_FILE", "")
	if got := envFirst("FIREBASE_CREDENTIALS_FILE", "GOOGLE_APPLICATION_CREDENTIALS"); got != "./secrets/firebase-sa.json" {
		t.Fatalf("got %q, want ./secrets/firebase-sa.json", got)
	}
}
