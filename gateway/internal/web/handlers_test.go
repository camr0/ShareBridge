package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sharebridge/gateway/internal/config"
)

func TestPagesRenderCurrentConnectionStatus(t *testing.T) {
	ws, err := NewWebServer(newMockDaemon(&config.Config{}), "127.0.0.1", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	ws.registerRoutes(mux)
	for _, path := range []string{"/", "/history", "/settings"} {
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if !strings.Contains(recorder.Body.String(), "● Connected</span>") {
			t.Errorf("GET %s did not render the connected status", path)
		}
	}
}

func TestDerivePublicURLUsesImmichGalleryRoute(t *testing.T) {
	got := derivePublicURL("wss://sharebridge.app/ws", "IMMICHKEY", "immich")
	want := "https://sharebridge.app/i/IMMICHKEY"
	if got != want {
		t.Fatalf("derivePublicURL() = %q, want %q", got, want)
	}
}

func TestDerivePublicURLKeepsFileRouteForNonImmichShares(t *testing.T) {
	got := derivePublicURL("wss://sharebridge.app/ws", "FILECODE", "opencloud")
	want := "https://sharebridge.app/s/FILECODE"
	if got != want {
		t.Fatalf("derivePublicURL() = %q, want %q", got, want)
	}
}
