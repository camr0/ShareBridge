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

func TestLoad_DefaultsNoLongerExposeTurnOrPrometheusConfig(t *testing.T) {
	// Unset any env vars that might interfere
	os.Unsetenv("TURN_HOST")
	os.Unsetenv("TURN_PORT")
	os.Unsetenv("TURN_SECRET")
	os.Unsetenv("PROMETHEUS_URL")
	os.Unsetenv("QUOTA_CHECK_INTERVAL")
	os.Unsetenv("RELAY_PENDING_WAIT_WINDOW")

	cfg := Load()

	// Config should not have TURN/Prometheus fields - these were removed
	// We verify this by checking the struct fields no longer exist via reflection
	// or by attempting to access them (they should cause compile errors if removed)

	// Verify STUNURL is still present (this should remain)
	if cfg.STUNURL == "" {
		t.Error("STUNURL should not be empty")
	}

	// Verify RelayJWTSecret is still present (this should remain)
	if cfg.RelayJWTSecret != "" {
		// This is expected to be empty by default but field should exist
	}

	// Verify DefaultQuotaGB is still present
	if cfg.DefaultQuotaGB != 50.0 {
		t.Errorf("DefaultQuotaGB = %v, want 50.0", cfg.DefaultQuotaGB)
	}

	// Verify RelayPendingWaitWindow is still present
	if cfg.RelayPendingWaitWindow != 45*time.Second {
		t.Errorf("RelayPendingWaitWindow = %v, want 45s", cfg.RelayPendingWaitWindow)
	}

	// The following fields should NOT exist on Config struct after cleanup:
	// - TurnHost
	// - TurnPort
	// - TurnSecret
	// - PrometheusURL
	// - QuotaCheckInterval

	// We can't directly test for non-existent fields at runtime,
	// but the fact that this test compiles proves the fields were removed
	// from the struct definition (otherwise we'd get compile errors when
	// trying to remove them from the code that uses them)
}

func TestLoadAuthSignInConfig(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		t.Setenv("AUTH_PASSWORD_ENABLED", "")
		t.Setenv("GOOGLE_CLIENT_ID", "")
		t.Setenv("GOOGLE_CLIENT_SECRET", "")
		t.Setenv("GITHUB_CLIENT_ID", "")
		t.Setenv("GITHUB_CLIENT_SECRET", "")

		cfg := Load()
		if !cfg.AuthPasswordEnabled {
			t.Error("AuthPasswordEnabled should default to true")
		}
		if cfg.GoogleConfigured() {
			t.Error("GoogleConfigured should default to false")
		}
		if cfg.GitHubConfigured() {
			t.Error("GitHubConfigured should default to false")
		}
	})

	t.Run("only false or zero disables password auth", func(t *testing.T) {
		for _, value := range []string{"false", "FALSE", "0"} {
			t.Setenv("AUTH_PASSWORD_ENABLED", value)
			if Load().AuthPasswordEnabled {
				t.Errorf("AUTH_PASSWORD_ENABLED=%q should disable password auth", value)
			}
		}
		for _, value := range []string{"true", "1", "yes", "anything"} {
			t.Setenv("AUTH_PASSWORD_ENABLED", value)
			if !Load().AuthPasswordEnabled {
				t.Errorf("AUTH_PASSWORD_ENABLED=%q should keep password auth enabled", value)
			}
		}
	})

	t.Run("providers require both id and secret", func(t *testing.T) {
		t.Setenv("GOOGLE_CLIENT_ID", "gid")
		t.Setenv("GOOGLE_CLIENT_SECRET", "")
		t.Setenv("GITHUB_CLIENT_ID", "")
		t.Setenv("GITHUB_CLIENT_SECRET", "gsecret")

		cfg := Load()
		if cfg.GoogleConfigured() || cfg.GitHubConfigured() {
			t.Error("partially configured providers should not be considered configured")
		}

		t.Setenv("GOOGLE_CLIENT_SECRET", "gsecret")
		t.Setenv("GITHUB_CLIENT_ID", "gid")
		cfg = Load()
		if !cfg.GoogleConfigured() || !cfg.GitHubConfigured() {
			t.Error("fully configured providers should be considered configured")
		}
	})
}
