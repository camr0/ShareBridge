package web

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sharebridge/agent/internal/config"
	"sharebridge/agent/internal/history"
)

func (m *mockDaemonV1) History() *history.Store { return history.Open("", history.DefaultLimits) }
func (m *mockDaemonMiddleware) History() *history.Store {
	return history.Open("", history.DefaultLimits)
}

type activityDaemon struct {
	*mockDaemonV1
	events *history.Store
}

func (d *activityDaemon) History() *history.Store { return d.events }

func TestActivityPages(t *testing.T) {
	d := &activityDaemon{newMockDaemonV1(&config.Config{HistoryEntries: 5000, HistoryDays: 90}), history.Open("", history.DefaultLimits)}
	d.addSession("code", "https://example.test/path", "id")
	e := history.Entry{End: time.Now(), Kind: "download", Result: "sent", ShareCode: "code", ShareName: "<share>", Recipient: "<recipient>", ItemName: "<file>"}
	d.events.Record(e)
	e.Kind, e.ShareCode, e.ShareName = "view", "elsewhere", "Other share"
	d.events.Record(e)
	ws, err := NewWebServer(d, "", 0, "")
	require.NoError(t, err)
	mux := http.NewServeMux()
	ws.registerRoutes(mux)
	for _, path := range []string{"/history", "/api/recent-downloads", "/api/shares/code/details"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		require.Equal(t, 200, rec.Code)
		html := rec.Body.String()
		for _, want := range []string{"&lt;share&gt;", "&lt;file&gt;", "&lt;recipient&gt;", "Sent"} {
			require.Contains(t, html, want)
		}
		if path == "/history" {
			require.Contains(t, html, "Other share")
			require.Contains(t, html, "no password")
			require.Contains(t, html, "5,000 entries for up to 90 days")
			require.Contains(t, html, "hx-confirm")
		} else {
			require.NotContains(t, html, "Other share")
		}
	}
}

func TestClearHistoryProtection(t *testing.T) {
	d := &activityDaemon{newMockDaemonV1(&config.Config{}), history.Open("", history.DefaultLimits)}
	d.events.Record(history.Entry{Kind: "view", End: time.Now()})
	ws, err := NewWebServer(d, "", 0, "")
	require.NoError(t, err)
	mux := http.NewServeMux()
	ws.registerRoutes(mux)
	for _, tc := range []struct {
		hx, origin string
		status     int
	}{{"", "", 403}, {"true", "https://other.test", 403}, {"true", "", 204}} {
		req := httptest.NewRequest("DELETE", "/api/history", nil)
		req.Header.Set("HX-Request", tc.hx)
		req.Header.Set("Origin", tc.origin)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		require.Equal(t, tc.status, rec.Code)
		require.Equal(t, tc.status == 204, len(d.events.Recent("", "", 0)) == 0)
	}
}
