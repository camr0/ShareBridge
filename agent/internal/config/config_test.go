package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTempConfigManager(t *testing.T) *Manager {
	t.Helper()

	tmpDir := t.TempDir()
	homeDir := filepath.Join(tmpDir, "home")
	if err := os.MkdirAll(homeDir, 0755); err != nil {
		t.Fatalf("MkdirAll home: %v", err)
	}
	t.Setenv("HOME", homeDir)

	mgr, err := NewManager()
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	return mgr
}

func TestNewManager_CreatesConfigDir(t *testing.T) {
	// Create a temp home directory
	tmpDir := t.TempDir()
	homeDir := filepath.Join(tmpDir, "home")
	if err := os.MkdirAll(homeDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Set HOME environment variable
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", homeDir)
	defer os.Setenv("HOME", origHome)

	m, err := NewManager()
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}

	// Check that config has defaults
	cfg := m.Get()
	if cfg.DefaultRelayOnly {
		t.Error("DefaultRelayOnly = true, want false")
	}
	if cfg.UIPort != 7878 {
		t.Errorf("UIPort = %d, want 7878", cfg.UIPort)
	}

	// First run saves config during NewManager(), creating the directory.
	configDir := filepath.Join(homeDir, ".sharebridge")
	if _, err := os.Stat(configDir); os.IsNotExist(err) {
		t.Error("config directory should be created during NewManager()")
	}
}

func TestConfigDefaultsImmichPollInterval(t *testing.T) {
	t.Setenv("IMMICH_POLL_INTERVAL", "")
	mgr := newTempConfigManager(t)

	if got := mgr.Get().ImmichPollInterval; got != 5 {
		t.Fatalf("ImmichPollInterval = %d, want 5", got)
	}
}

func TestConfigLoadsImmichEnv(t *testing.T) {
	t.Setenv("IMMICH_URL", "https://immich.lan:2283")
	t.Setenv("IMMICH_ALLOWED_HOST", "immich.lan")
	t.Setenv("IMMICH_API_KEY", "immich-api-key")
	t.Setenv("IMMICH_POLL_INTERVAL", "45")
	mgr := newTempConfigManager(t)

	cfg := mgr.Get()
	if cfg.ImmichURL != "https://immich.lan:2283" {
		t.Fatalf("ImmichURL = %q, want https://immich.lan:2283", cfg.ImmichURL)
	}
	if cfg.ImmichAllowedHost != "immich.lan" {
		t.Fatalf("ImmichAllowedHost = %q, want immich.lan", cfg.ImmichAllowedHost)
	}
	if cfg.ImmichAPIKey != "immich-api-key" {
		t.Fatalf("ImmichAPIKey = %q, want immich-api-key", cfg.ImmichAPIKey)
	}
	if cfg.ImmichPollInterval != 45 {
		t.Fatalf("ImmichPollInterval = %d, want 45", cfg.ImmichPollInterval)
	}
}

func TestNewManager_EnvImmichAPIKeyNotPersisted(t *testing.T) {
	t.Setenv("IMMICH_API_KEY", "immich-env-secret")
	mgr := newTempConfigManager(t)

	if mgr.Get().ImmichAPIKey != "immich-env-secret" {
		t.Fatalf("ImmichAPIKey = %q, want immich-env-secret", mgr.Get().ImmichAPIKey)
	}

	data, err := os.ReadFile(mgr.FilePath())
	if err != nil {
		t.Fatalf("read config file: %v", err)
	}
	if strings.Contains(string(data), "immich-env-secret") {
		t.Fatalf("config file contains env-provided Immich API key")
	}
	if strings.Contains(string(data), "immich_api_key") {
		t.Fatalf("config file contains immich_api_key field, should be omitted when from env")
	}
}

func TestLoad_EnvVarFallback(t *testing.T) {
	tmpDir := t.TempDir()
	homeDir := filepath.Join(tmpDir, "home")
	if err := os.MkdirAll(homeDir, 0755); err != nil {
		t.Fatal(err)
	}

	os.Setenv("HOME", homeDir)
	defer os.Unsetenv("HOME")

	// Set env vars
	os.Setenv("SIGNALING_SERVER", "ws://test.example.com:8080")
	os.Setenv("SHAREBRIDGE_API_KEY", "test-api-key")
	os.Setenv("UI_PORT", "9999")
	os.Setenv("UI_PASSWORD", "secret123")
	defer func() {
		os.Unsetenv("SIGNALING_SERVER")
		os.Unsetenv("SHAREBRIDGE_API_KEY")
		os.Unsetenv("UI_PORT")
		os.Unsetenv("UI_PASSWORD")
	}()

	m, err := NewManager()
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}

	cfg := m.Get()
	if cfg.SignalingURL != "ws://test.example.com:8080" {
		t.Errorf("SignalingURL = %q, want %q", cfg.SignalingURL, "ws://test.example.com:8080")
	}
	if cfg.APIKey != "test-api-key" {
		t.Errorf("APIKey = %q, want %q", cfg.APIKey, "test-api-key")
	}
	if cfg.UIPort != 9999 {
		t.Errorf("UIPort = %d, want 9999", cfg.UIPort)
	}
	if cfg.UIPassword != "secret123" {
		t.Errorf("UIPassword = %q, want %q", cfg.UIPassword, "secret123")
	}
}

func TestLoad_EnvOverridesFile(t *testing.T) {
	tmpDir := t.TempDir()
	homeDir := filepath.Join(tmpDir, "home")
	configDir := filepath.Join(homeDir, ".sharebridge")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatal(err)
	}

	os.Setenv("HOME", homeDir)
	defer os.Unsetenv("HOME")

	// Set env vars (these should override file values)
	os.Setenv("SIGNALING_SERVER", "ws://env.example.com")
	os.Setenv("SHAREBRIDGE_API_KEY", "env-api-key")
	os.Setenv("UI_PORT", "1111")
	defer func() {
		os.Unsetenv("SIGNALING_SERVER")
		os.Unsetenv("SHAREBRIDGE_API_KEY")
		os.Unsetenv("UI_PORT")
	}()

	// Write config file
	fileConfig := Config{
		SignalingURL: "ws://file.example.com:9090",
		APIKey:       "file-api-key",
		UIPort:       8888,
		UIPassword:   "file-password",
	}
	data, err := json.MarshalIndent(fileConfig, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(configDir, "config.json")
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		t.Fatal(err)
	}

	m, err := NewManager()
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}

	cfg := m.Get()
	// Env values should override the file
	if cfg.SignalingURL != "ws://env.example.com" {
		t.Errorf("SignalingURL = %q, want %q", cfg.SignalingURL, "ws://env.example.com")
	}
	if cfg.APIKey != "env-api-key" {
		t.Errorf("APIKey = %q, want %q", cfg.APIKey, "env-api-key")
	}
	// File-only values should still be kept
	if cfg.UIPassword != "file-password" {
		t.Errorf("UIPassword = %q, want %q", cfg.UIPassword, "file-password")
	}
	if cfg.UIPort != 1111 {
		t.Errorf("UIPort = %d, want 1111", cfg.UIPort)
	}
}

func TestLoad_PartialFileWithEnvFill(t *testing.T) {
	tmpDir := t.TempDir()
	homeDir := filepath.Join(tmpDir, "home")
	configDir := filepath.Join(homeDir, ".sharebridge")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatal(err)
	}

	os.Setenv("HOME", homeDir)
	defer os.Unsetenv("HOME")

	// Set env vars
	os.Setenv("SIGNALING_SERVER", "ws://env.example.com")
	os.Setenv("SHAREBRIDGE_API_KEY", "env-api-key")
	defer func() {
		os.Unsetenv("SIGNALING_SERVER")
		os.Unsetenv("SHAREBRIDGE_API_KEY")
	}()

	// Write partial config file (missing SignalingURL and APIKey) including removed legacy keys
	fileConfig := map[string]interface{}{
		"ui_port":               7777,
		"default_expiry":        12,
		"default_max_downloads": 5,
		"allowed_host":          "file.example.com",
		"nc_allowed_host":       "nc.example.com",
		"agent_api_key":         "sb_agent_legacy",
		"nextcloud_enabled":     false,
		"opencloud_enabled":     true,
	}
	data, err := json.MarshalIndent(fileConfig, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(configDir, "config.json")
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		t.Fatal(err)
	}

	m, err := NewManager()
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}

	cfg := m.Get()
	// File values should be used when there is no env override.
	if cfg.UIPort != 7777 {
		t.Errorf("UIPort = %d, want 7777", cfg.UIPort)
	}
	// Env vars should fill empty fields.
	if cfg.SignalingURL != "ws://env.example.com" {
		t.Errorf("SignalingURL = %q, want %q", cfg.SignalingURL, "ws://env.example.com")
	}
	if cfg.APIKey != "env-api-key" {
		t.Errorf("APIKey = %q, want %q", cfg.APIKey, "env-api-key")
	}
}

func TestNewManager_InstallDefaults(t *testing.T) {
	for name, tc := range map[string]struct {
		saved    string
		sessions bool
		want     bool
	}{
		"fresh install":          {},
		"sessions only":          {sessions: true, want: true},
		"missing mode":           {saved: `{}`, want: true},
		"relay":                  {saved: `{"config_version": 1, "default_relay_only": true}`, want: true},
		"direct":                 {saved: `{"config_version": 1, "default_relay_only": false}`},
		"direct without version": {saved: `{"default_relay_only": false}`},
	} {
		t.Run(name, func(t *testing.T) {
			homeDir := t.TempDir()
			t.Setenv("HOME", homeDir)
			t.Setenv("SHAREBRIDGE_DATA_DIR", t.TempDir())
			if tc.saved != "" {
				configDir := filepath.Join(homeDir, ".sharebridge")
				if err := os.MkdirAll(configDir, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(tc.saved), 0600); err != nil {
					t.Fatal(err)
				}
			}
			sessions := filepath.Join(os.Getenv("SHAREBRIDGE_DATA_DIR"), "sessions.json")
			for start := range 2 {
				if tc.sessions || start > 0 {
					if err := os.WriteFile(sessions, []byte("{}"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				mgr, err := NewManager()
				if err != nil {
					t.Fatal(err)
				}
				if want := tc.saved == "" && !tc.sessions; mgr.Get().SetupPending != want {
					t.Fatalf("start %d: SetupPending = %v, want %v", start+1, mgr.Get().SetupPending, want)
				}
				if got := mgr.Get().DefaultRelayOnly; got != tc.want {
					t.Fatalf("start %d: DefaultRelayOnly = %v, want %v", start+1, got, tc.want)
				}
			}
		})
	}
}

func TestSave(t *testing.T) {
	tmpDir := t.TempDir()
	homeDir := filepath.Join(tmpDir, "home")
	if err := os.MkdirAll(homeDir, 0755); err != nil {
		t.Fatal(err)
	}

	os.Setenv("HOME", homeDir)
	defer os.Unsetenv("HOME")

	m, err := NewManager()
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}

	// Save a new config
	newConfig := &Config{
		SignalingURL:     "ws://saved.example.com:8080",
		APIKey:           "saved-api-key",
		DefaultRelayOnly: true,
		UIPort:           9000,
		UIPassword:       "saved-password",
	}

	if err := m.Save(newConfig); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	// Load again and verify
	m2, err := NewManager()
	if err != nil {
		t.Fatalf("NewManager() second call error = %v", err)
	}

	loaded := m2.Get()
	if loaded.SignalingURL != newConfig.SignalingURL {
		t.Errorf("SignalingURL = %q, want %q", loaded.SignalingURL, newConfig.SignalingURL)
	}
	if loaded.APIKey != newConfig.APIKey {
		t.Errorf("APIKey = %q, want %q", loaded.APIKey, newConfig.APIKey)
	}
	if loaded.DefaultRelayOnly != newConfig.DefaultRelayOnly {
		t.Errorf("DefaultRelayOnly = %v, want %v", loaded.DefaultRelayOnly, newConfig.DefaultRelayOnly)
	}
	if loaded.UIPort != newConfig.UIPort {
		t.Errorf("UIPort = %d, want %d", loaded.UIPort, newConfig.UIPort)
	}
	if loaded.UIPassword != newConfig.UIPassword {
		t.Errorf("UIPassword = %q, want %q", loaded.UIPassword, newConfig.UIPassword)
	}
}

func TestGetEnvInt(t *testing.T) {
	tests := []struct {
		name     string
		envValue string
		def      int
		want     int
	}{
		{"empty uses default", "", 10, 10},
		{"valid number", "42", 10, 42},
		{"zero value", "0", 10, 0},
		{"negative", "-5", 10, -5},
		{"invalid uses default", "abc", 10, 10},
		{"invalid with spaces", "  5  ", 10, 10},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := "TEST_INT_ENV"
			if tt.envValue != "" {
				os.Setenv(key, tt.envValue)
				defer os.Unsetenv(key)
			}

			got := getEnvInt(key, tt.def)
			if got != tt.want {
				t.Errorf("getEnvInt() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestNewManager_ZeroHistoryLimitsUseDefaults(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	configDir := filepath.Join(homeDir, ".sharebridge")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"history_entries": 0, "history_days": 0}`), 0600); err != nil {
		t.Fatal(err)
	}
	m, err := NewManager()
	if err != nil {
		t.Fatal(err)
	}
	if cfg := m.Get(); cfg.HistoryEntries != 1000 || cfg.HistoryDays != 30 {
		t.Fatalf("limits = %d entries, %d days, want 1000 and 30", cfg.HistoryEntries, cfg.HistoryDays)
	}
}

func TestIntegrationDefaultsAndExplicitPause(t *testing.T) {
	t.Setenv("IMMICH_URL", "http://localhost:2283")
	t.Setenv("IMMICH_API_KEY", "sample")
	manager := newTempConfigManager(t)
	cfg := manager.Get()
	if !cfg.Integration("immich").Enabled || (&Config{}).Integration("immich").Enabled {
		t.Fatalf("wrong default for immich")
	}
	if cfg.Integration("nextcloud").Enabled || cfg.Integration("opencloud").Enabled {
		t.Fatalf("deprecated integrations should not be enabled")
	}
	off := false
	cfg.ImmichEnabled = &off
	if err := manager.Save(cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := NewManager()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Get().Integration("immich").Enabled {
		t.Fatalf("immich resumed on restart")
	}
}

func TestImmichPausePreservesOverriddenSettings(t *testing.T) {
	manager := newTempConfigManager(t)
	original := *manager.Get()
	original.ImmichURL, original.ImmichAPIKey = "https://photos.example.com", "saved"
	if err := manager.Save(&original); err != nil {
		t.Fatal(err)
	}
	t.Setenv("IMMICH_API_KEY", "temporary")
	t.Setenv("IMMICH_URL", "https://temporary.example.com")
	override, err := NewManager()
	if err != nil {
		t.Fatal(err)
	}
	cfg := *override.Get()
	cfg.ImmichEnabled = new(bool)
	if err := override.Save(&cfg); err != nil {
		t.Fatal(err)
	}
	t.Setenv("IMMICH_API_KEY", "")
	t.Setenv("IMMICH_URL", "")
	reloaded, err := NewManager()
	if err != nil {
		t.Fatal(err)
	}
	got := reloaded.Get()
	if got.ImmichURL != original.ImmichURL || got.ImmichAPIKey != original.ImmichAPIKey || got.Integration("immich").Enabled {
		t.Fatal("lost saved settings or pause")
	}
}

func TestConfigLoadsUIAllowedHostsEnv(t *testing.T) {
	t.Setenv("UI_ALLOWED_HOSTS", "sbagent.tail1234.ts.net, proxy.internal")
	mgr := newTempConfigManager(t)
	cfg := mgr.Get()
	if cfg.UIAddr != "127.0.0.1" {
		t.Fatalf("UIAddr = %q, want 127.0.0.1", cfg.UIAddr)
	}
	if cfg.UIAllowedHosts != "sbagent.tail1234.ts.net, proxy.internal" {
		t.Fatalf("UIAllowedHosts = %q, want %q", cfg.UIAllowedHosts, "sbagent.tail1234.ts.net, proxy.internal")
	}
}

func TestRuntimeSecretsStayOutOfConfig(t *testing.T) {
	for _, source := range []string{"UI_PASSWORD", "UI_PASSWORD_FILE"} {
		t.Run(source, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("UI_PASSWORD", "")
			t.Setenv("UI_PASSWORD_FILE", "")
			t.Setenv("SIGNALING_SERVER", "wss://override.example")
			t.Setenv("SHAREBRIDGE_API_KEY", "temporary-key")
			if source == "UI_PASSWORD_FILE" {
				path := filepath.Join(t.TempDir(), "password")
				if err := os.WriteFile(path, []byte("temporary-password\r\n"), 0600); err != nil {
					t.Fatal(err)
				}
				t.Setenv(source, path)
			} else {
				t.Setenv(source, "temporary-password")
			}
			m, err := NewManager()
			if err != nil {
				t.Fatal(err)
			}
			checkFile := func() {
				t.Helper()
				data, err := os.ReadFile(m.FilePath())
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(data), "temporary-") {
					t.Fatal("save persisted runtime secrets")
				}
			}
			checkFile()
			cfg := *m.Get()
			cfg.HistoryDays = 45
			if err := m.Save(&cfg); err != nil {
				t.Fatal(err)
			}
			checkFile()
			if err := os.WriteFile(m.FilePath(), []byte(`{"api_key":"saved-key","signaling_url":"wss://saved.example","ui_password":"saved-password"}`), 0600); err != nil {
				t.Fatal(err)
			}
			m, err = NewManager()
			if err != nil {
				t.Fatal(err)
			}
			cfg = *m.Get()
			cfg.HistoryDays = 42
			if err := m.Save(&cfg); err != nil {
				t.Fatal(err)
			}
			if m.Get().APIKey != "temporary-key" || m.Get().UIPassword != "temporary-password" {
				t.Fatal("runtime credentials lost")
			}
			t.Setenv(source, "")
			t.Setenv("SHAREBRIDGE_API_KEY", "")
			t.Setenv("SIGNALING_SERVER", "")
			saved, err := LoadReadOnly()
			if err != nil {
				t.Fatal(err)
			}
			if saved.APIKey != "saved-key" || saved.SignalingURL != "wss://saved.example" || saved.UIPassword != "saved-password" || saved.HistoryDays != 42 {
				t.Fatal("save did not preserve file credentials and history change")
			}
		})
	}
}

func TestInvalidPasswordFileFailsClosed(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("UI_PASSWORD", "")
	path := filepath.Join(t.TempDir(), "password")
	t.Setenv("UI_PASSWORD_FILE", path)
	if _, err := NewManager(); err == nil {
		t.Fatal("accepted missing file")
	}
	if err := os.WriteFile(path, []byte("\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewManager(); err == nil {
		t.Fatal("accepted empty password")
	}
}
