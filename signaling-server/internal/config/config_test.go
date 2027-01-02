package config

import (
	"os"
	"testing"
	"time"
)

func TestLoad_Defaults(t *testing.T) {
	// Unset any env vars that might interfere
	os.Unsetenv("DEFAULT_QUOTA_GB")
	os.Unsetenv("RELAY_PENDING_WAIT_WINDOW")

	cfg := Load()

	if cfg.DefaultQuotaGB != 50.0 {
		t.Errorf("DefaultQuotaGB = %v, want 50.0", cfg.DefaultQuotaGB)
	}
	if cfg.RelayPendingWaitWindow != 45*time.Second {
		t.Errorf("RelayPendingWaitWindow = %v, want 45s", cfg.RelayPendingWaitWindow)
	}
	if cfg.STUNURL != "stun:stun.cloudflare.com:3478" {
		t.Errorf("STUNURL = %q, want %q", cfg.STUNURL, "stun:stun.cloudflare.com:3478")
	}
}

func TestLoad_QuotaOverride(t *testing.T) {
	os.Setenv("DEFAULT_QUOTA_GB", "100")
	defer func() {
		os.Unsetenv("DEFAULT_QUOTA_GB")
	}()

	cfg := Load()

	if cfg.DefaultQuotaGB != 100.0 {
		t.Errorf("DefaultQuotaGB = %v, want 100.0", cfg.DefaultQuotaGB)
	}
}

func TestLoadAuthSignInConfig(t *testing.T) {
	for value, want := range map[string]bool{"": true, "false": false, "FALSE": false, "0": false, "true": true, "1": true, "yes": true, "anything": true} {
		t.Setenv("AUTH_PASSWORD_ENABLED", value)
		if Load().AuthPasswordEnabled != want {
			t.Errorf("AUTH_PASSWORD_ENABLED=%q: want %v", value, want)
		}
	}
	t.Setenv("GOOGLE_CLIENT_ID", "google")
	t.Setenv("GITHUB_CLIENT_ID", "github")
	t.Setenv("GOOGLE_CLIENT_SECRET", "test-google")
	t.Setenv("GITHUB_CLIENT_SECRET", "test-github")
	cfg := Load()
	if cfg.GoogleClientID != "google" || cfg.GoogleClientSecret != "test-google" ||
		cfg.GitHubClientID != "github" || cfg.GitHubClientSecret != "test-github" {
		t.Error("provider configuration was not loaded")
	}
}

func TestLoad_BlankRelaySecretDisablesRelay(t *testing.T) {
	t.Setenv("RELAY_JWT_SECRET", " \t ")
	if got := Load().RelayJWTSecret; got != "" {
		t.Errorf("RelayJWTSecret = %q, want empty", got)
	}
}
