package config

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"sharebridge/agent/internal/history"
)

const (
	currentConfigVersion      = 1
	DefaultImmichPollInterval = 5
)

// Config holds all agent configuration settings.
// JSON tags use snake_case for file persistence.
type Config struct {
	SetupPending       bool   `json:"setup_pending,omitempty"`
	ConfigVersion      int    `json:"config_version"`
	SignalingURL       string `json:"signaling_url"`
	APIKey             string `json:"api_key,omitempty"`
	ImmichEnabled      *bool  `json:"immich_enabled,omitempty"`
	ImmichURL          string `json:"immich_url,omitempty"`
	ImmichAllowedHost  string `json:"immich_allowed_host,omitempty"`
	ImmichAPIKey       string `json:"immich_api_key,omitempty"`
	ImmichPollInterval int    `json:"immich_poll_interval,omitempty"`
	DefaultRelayOnly   bool   `json:"default_relay_only"`
	HistoryEntries     int    `json:"history_entries"`
	HistoryDays        int    `json:"history_days"`
	UIPort             int    `json:"ui_port"`                    // default: 7878
	UIAddr             string `json:"ui_addr,omitempty"`          // default: 127.0.0.1
	UIAllowedHosts     string `json:"ui_allowed_hosts,omitempty"` // comma-separated trusted Host header hostnames
	SharePassword      string `json:"share_password,omitempty"`
	RequireAccount     bool   `json:"require_account,omitempty"` // recipients must sign in with a verified account
	UIPassword         string `json:"ui_password,omitempty"`
}

type Integration struct {
	ID, Name            string
	Configured, Enabled bool
}

// An unset switch keeps existing installations running.
func (cfg *Config) Integration(id string) Integration {
	item := Integration{ID: id}
	var enabled *bool
	if id == "immich" {
		item.Name, enabled = "Immich", cfg.ImmichEnabled
		item.Configured = cfg.ImmichURL != "" && cfg.ImmichAPIKey != ""
	}
	item.Enabled = item.Configured && (enabled == nil || *enabled)
	return item
}

// Manager handles configuration persistence.
type Manager struct {
	filePath string
	config   *Config
	// Saving a switch must preserve the settings underneath environment overrides.
	savedSignalingURL, savedAPIKey, savedUIPassword *string
	savedImmichURL, savedImmichKey, savedImmichHost *string
	savedImmichInterval                             *int
}

// LoadReadOnly reads the effective configuration from disk (if present) and
// environment overrides without creating directories or writing files.
func LoadReadOnly() (*Config, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}

	m := &Manager{
		filePath: filepath.Join(homeDir, ".sharebridge", "config.json"),
	}
	return m.load()
}

// NewManager creates a new config manager, loading from the config file.
// Creates the config directory if it doesn't exist.
func NewManager() (*Manager, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}

	configDir := filepath.Join(homeDir, ".sharebridge")
	filePath := filepath.Join(configDir, "config.json")

	m := &Manager{
		filePath: filePath,
	}

	cfg, err := m.load()
	if err != nil {
		return nil, err
	}

	m.config = cfg

	_, statErr := os.Stat(filePath)
	needsSave := os.IsNotExist(statErr)
	if needsSave {
		// Relay was the default before, so an existing agent with no saved settings keeps it.
		dataDir := getEnv("SHAREBRIDGE_DATA_DIR", configDir)
		_, statErr = os.Stat(filepath.Join(dataDir, "sessions.json"))
		cfg.DefaultRelayOnly = statErr == nil
		cfg.SetupPending = os.IsNotExist(statErr)
		if err := m.save(*m.config); err != nil {
			log.Printf("warning: could not persist updated agent config: %v", err)
		}
	}

	return m, nil
}

// Get returns the current configuration.
func (m *Manager) Get() *Config {
	return m.config
}

// FilePath returns the path to the config file.
func (m *Manager) FilePath() string {
	return m.filePath
}

// Save persists the configuration to the config file.
func (m *Manager) Save(cfg *Config) error {
	cfg.ConfigVersion = currentConfigVersion
	if cfg.SharePassword != "" {
		if _, _, err := ParseSharePassword(cfg.SharePassword); err != nil {
			return err
		}
	}
	if err := m.save(*cfg); err != nil {
		return err
	}
	m.config = cfg
	return nil
}

// load reads config from file and then applies any explicit environment
// variable overrides on top. This makes one-off local testing and temporary
// key rotation easy without editing config.json.
func (m *Manager) load() (*Config, error) {
	// Set defaults for fields where 0 is a valid value (so file can override with 0)
	cfg := &Config{
		ConfigVersion: currentConfigVersion,
		// UIPort: leave as 0, use env fallback with default
	}

	// Load from file (file overrides defaults, including setting 0 for unlimited)
	data, err := os.ReadFile(m.filePath)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
		// File doesn't exist, use defaults
	} else {
		// Keep Relay for existing configs so an omitted mode won't expose the owner's IP.
		cfg.DefaultRelayOnly = true
		if err := json.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("malformed config.json: %w", err)
		}

		var metadata struct {
			SharePassword json.RawMessage `json:"share_password"`
		}
		if err := json.Unmarshal(data, &metadata); err != nil {
			return nil, fmt.Errorf("read share password: %w", err)
		}
		if metadata.SharePassword != nil {
			if _, _, err := ParseSharePassword(cfg.SharePassword); err != nil {
				return nil, err
			}
		}
	}

	// Apply explicit env var overrides. If an env var isn't set, keep the file
	// value and then fall back to defaults where needed.
	if v := os.Getenv("SIGNALING_SERVER"); v != "" {
		if os.Getenv("SHAREBRIDGE_API_KEY") != "" {
			m.savedSignalingURL = new(cfg.SignalingURL)
		}
		cfg.SignalingURL = v
	}
	if v := os.Getenv("SHAREBRIDGE_API_KEY"); v != "" {
		m.savedAPIKey = new(cfg.APIKey)
		cfg.APIKey = v
	}
	if v := os.Getenv("IMMICH_URL"); v != "" {
		m.savedImmichURL = new(cfg.ImmichURL)
		cfg.ImmichURL = v
	}
	if v := os.Getenv("IMMICH_ALLOWED_HOST"); v != "" {
		m.savedImmichHost = new(cfg.ImmichAllowedHost)
		cfg.ImmichAllowedHost = v
	}
	if v := os.Getenv("IMMICH_API_KEY"); v != "" {
		m.savedImmichKey = new(cfg.ImmichAPIKey)
		cfg.ImmichAPIKey = v
	}
	if v := os.Getenv("IMMICH_POLL_INTERVAL"); v != "" {
		m.savedImmichInterval = new(cfg.ImmichPollInterval)
		cfg.ImmichPollInterval = getEnvInt("IMMICH_POLL_INTERVAL", cfg.ImmichPollInterval)
	}
	if v := os.Getenv("UI_PORT"); v != "" {
		cfg.UIPort = getEnvInt("UI_PORT", cfg.UIPort)
	}
	password := os.Getenv("UI_PASSWORD")
	if path := os.Getenv("UI_PASSWORD_FILE"); path != "" {
		if password != "" {
			return nil, fmt.Errorf("set only one of UI_PASSWORD and UI_PASSWORD_FILE")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read UI_PASSWORD_FILE: %w", err)
		}
		password = strings.TrimRight(string(data), "\r\n")
		if password == "" {
			return nil, fmt.Errorf("UI_PASSWORD_FILE is empty")
		}
	}
	if password != "" {
		m.savedUIPassword = new(cfg.UIPassword)
		cfg.UIPassword = password
	}
	if v := os.Getenv("UI_ADDR"); v != "" {
		cfg.UIAddr = v
	}
	if v := os.Getenv("UI_ALLOWED_HOSTS"); v != "" {
		cfg.UIAllowedHosts = v
	}

	if cfg.SignalingURL == "" {
		cfg.SignalingURL = "wss://sharebridge.app"
	}
	if cfg.UIPort == 0 {
		cfg.UIPort = 7878
	}
	if cfg.ImmichPollInterval == 0 {
		cfg.ImmichPollInterval = DefaultImmichPollInterval
	}
	// Zero would delete all history, so treat it as unset.
	if cfg.HistoryEntries <= 0 {
		cfg.HistoryEntries = history.DefaultLimits.Entries
	}
	if cfg.HistoryDays <= 0 {
		cfg.HistoryDays = history.DefaultLimits.Days
	}
	if cfg.UIAddr == "" {
		cfg.UIAddr = "127.0.0.1"
	}

	return cfg, nil
}

// save atomically writes the configuration to the config file.
func (m *Manager) save(cfg Config) error {
	// Ensure directory exists
	dir := filepath.Dir(m.filePath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}

	if m.savedSignalingURL != nil {
		cfg.SignalingURL = *m.savedSignalingURL
	}
	if m.savedAPIKey != nil {
		cfg.APIKey = *m.savedAPIKey
	}
	if m.savedUIPassword != nil {
		cfg.UIPassword = *m.savedUIPassword
	}
	if m.savedImmichURL != nil {
		cfg.ImmichURL = *m.savedImmichURL
	}
	if m.savedImmichHost != nil {
		cfg.ImmichAllowedHost = *m.savedImmichHost
	}
	if m.savedImmichKey != nil {
		cfg.ImmichAPIKey = *m.savedImmichKey
	}
	if m.savedImmichInterval != nil {
		cfg.ImmichPollInterval = *m.savedImmichInterval
	}

	// Marshal with indentation for readability
	data, err := json.MarshalIndent(&cfg, "", "  ")
	if err != nil {
		return err
	}

	// Write to temp file first, then rename for atomicity
	tempPath := m.filePath + ".tmp"
	if err := os.WriteFile(tempPath, data, 0600); err != nil {
		return err
	}

	// Atomic rename
	return os.Rename(tempPath, m.filePath)
}

// getEnv retrieves an environment variable or returns the default value.
func getEnv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// getEnvInt retrieves an integer environment variable or returns the default value.
func getEnvInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	i, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return i
}
