package main

import (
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
