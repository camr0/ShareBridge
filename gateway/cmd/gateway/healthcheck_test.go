package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHealthProbeURL(t *testing.T) {
	tests := []struct {
		name string
		addr string
		port int
		want string
	}{
		{name: "empty defaults to ipv4 loopback", addr: "", port: 7878, want: "http://127.0.0.1:7878/health"},
		{name: "wildcard ipv4 maps to loopback", addr: "0.0.0.0", port: 8080, want: "http://127.0.0.1:8080/health"},
		{name: "wildcard ipv6 maps to loopback", addr: "::", port: 9000, want: "http://[::1]:9000/health"},
		{name: "explicit ipv6 bracketed", addr: "::1", port: 7878, want: "http://[::1]:7878/health"},
		{name: "explicit interface address", addr: "10.0.0.5", port: 7999, want: "http://10.0.0.5:7999/health"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := healthProbeURL(tc.addr, tc.port); got != tc.want {
				t.Fatalf("healthProbeURL(%q, %d) = %q, want %q", tc.addr, tc.port, got, tc.want)
			}
		})
	}
}

func TestResolveHealthProbeURL_DoesNotWriteToDisk(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("UI_ADDR", "0.0.0.0")
	t.Setenv("UI_PORT", "8123")

	got, err := resolveHealthProbeURL()
	if err != nil {
		t.Fatalf("resolveHealthProbeURL() error = %v", err)
	}
	want := "http://127.0.0.1:8123/health"
	if got != want {
		t.Fatalf("resolveHealthProbeURL() = %q, want %q", got, want)
	}

	configDir := filepath.Join(homeDir, ".sharebridge")
	if _, err := os.Stat(configDir); !os.IsNotExist(err) {
		t.Fatalf("expected %s not to be created by healthcheck, stat err = %v", configDir, err)
	}
}
