package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"sharebridge/gateway/internal/config"
	"sharebridge/gateway/internal/daemon"
)

func get(t *testing.T, mux *http.ServeMux, path string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body)
	}
	return rec.Body.String()
}

func TestShareDetailsShowsCurrentMode(t *testing.T) {
	for name, relayOnly := range map[string]bool{"relay": true, "direct": false} {
		t.Run(name, func(t *testing.T) {
			d, mux := newSettingsTest(t, &config.Config{SignalingURL: "wss://share.example.com"})
			d.sessions["ABC12345"] = &daemon.Session{Code: "ABC12345", ShareType: "immich", RelayOnly: relayOnly}

			body := get(t, mux, "/api/shares/ABC12345/details")
			if !strings.Contains(body, `id="mode-save">Save</button>`) {
				t.Error("expected Save button")
			}
			assertRadioChecked(t, body, "mode-relay", "true", relayOnly)
			assertRadioChecked(t, body, "mode-direct", "false", !relayOnly)
			assertRadioLabelledBy(t, body, "mode-relay", "mode-relay-title", "Relay")
			assertRadioLabelledBy(t, body, "mode-direct", "mode-direct-title", "Direct (recommended)")
			if !strings.Contains(body, `href="https://share.example.com/i/ABC12345"`) {
				t.Error("details must link to the share")
			}
		})
	}
}

func TestShareNames(t *testing.T) {
	for _, tc := range []struct{ name, album, want string }{
		{"escaped", `<script>alert("x")</script>`, "&lt;script&gt;alert(&#34;x&#34;)&lt;/script&gt;"},
		{"missing", "", "https://cloud.example.com/s/abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, mux := newSettingsTest(t, &config.Config{})
			d.sessions["ABC12345"] = &daemon.Session{Code: "ABC12345", Name: tc.album, ShareURL: "https://cloud.example.com/s/abc"}
			for _, path := range []string{"/api/shares", "/api/shares/ABC12345/details"} {
				body := get(t, mux, path)
				if !strings.Contains(body, ">"+tc.want+"<") || strings.Contains(body, "<script>alert") {
					t.Errorf("%s does not show %q: %s", path, tc.want, body)
				}
			}
		})
	}
}

func TestShareListKeepsItsOrder(t *testing.T) {
	d, mux := newSettingsTest(t, &config.Config{})
	now := time.Now()
	for i, code := range []string{"newest", "middle", "oldest"} {
		d.sessions[code] = &daemon.Session{Code: code, CreatedAt: now.Add(-time.Duration(i) * time.Hour)}
	}
	order := regexp.MustCompile(`(?s)id="share-newest".*id="share-middle".*id="share-oldest"`)
	for range 10 {
		if body := get(t, mux, "/api/shares"); !order.MatchString(body) {
			t.Fatalf("shares are not listed newest first: %s", body)
		}
	}
}

func TestSetShareMode(t *testing.T) {
	for _, tc := range []struct {
		name, code, mode string
		header           http.Header
		err              error
		wantStatus       int
		wantBody         string
	}{
		{name: "saved", mode: "false", wantStatus: http.StatusNoContent},
		{name: "invalid mode", mode: "maybe", wantStatus: http.StatusBadRequest, wantBody: "Choose Relay or Direct"},
		{name: "removed share", code: "REMOVED1", mode: "false", wantStatus: http.StatusNotFound, wantBody: "no longer exists"},
		{name: "server failure", mode: "false", err: errors.New("no answer"), wantStatus: http.StatusBadGateway, wantBody: "no answer"},
		{name: "cross origin", mode: "false", header: http.Header{"Sec-Fetch-Site": {"cross-site"}}, wantStatus: http.StatusForbidden},
		{name: "plain form", mode: "false", header: http.Header{"Hx-Request": {""}}, wantStatus: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, mux := newSettingsTest(t, &config.Config{})
			session := &daemon.Session{Code: "ABC12345", RelayOnly: true}
			d.sessions["ABC12345"] = session
			d.setModeErr = tc.err
			if tc.code == "" {
				tc.code = "ABC12345"
			}
			req := httptest.NewRequest(http.MethodPut, "/api/shares/"+tc.code+"/mode", strings.NewReader(url.Values{"relay_only": {tc.mode}}.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("HX-Request", "true")
			for key, value := range tc.header {
				req.Header[key] = value
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus || !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Fatalf("got %d %q, want %d %q", rec.Code, rec.Body, tc.wantStatus, tc.wantBody)
			}
			saved := tc.wantStatus == http.StatusNoContent
			if trigger := rec.Header().Get("HX-Trigger"); (trigger == "shareChanged") != saved {
				t.Fatalf("unexpected mode save trigger %q", trigger)
			}
			if changed := !session.RelayOnly; changed != saved {
				t.Fatalf("mode changed = %v", changed)
			}
		})
	}
}

func TestQuotaShowsResetDate(t *testing.T) {
	year := time.Now().Year()
	for _, tc := range []struct {
		end  time.Time
		want string
	}{
		{time.Date(year, time.March, 21, 0, 0, 0, 0, time.UTC), "Resets Mar 21<"},
		{time.Date(year+1, time.January, 5, 0, 0, 0, 0, time.UTC), fmt.Sprintf("Resets Jan 5, %d<", year+1)},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, quotaResponse{LimitGB: 10, RemainingGB: 5, PercentageUsed: 50, PeriodEnd: tc.end})
		}))
		defer server.Close()
		_, mux := newSettingsTest(t, &config.Config{SignalingURL: server.URL, APIKey: "key"})
		if body := get(t, mux, "/api/quota-inline"); !strings.Contains(body, tc.want) {
			t.Errorf("want %q in %s", tc.want, body)
		}
	}
}

func assertRadioChecked(t *testing.T, body, id, value string, wantChecked bool) {
	t.Helper()

	input := findRadioInput(t, body, id, value)
	if got := strings.Contains(input, "checked"); got != wantChecked {
		t.Errorf("radio id=%q checked = %t, want %t: %s", id, got, wantChecked, input)
	}
}

func assertRadioLabelledBy(t *testing.T, body, id, titleID, title string) {
	t.Helper()

	input := findRadioInput(t, body, id, "")
	if !strings.Contains(input, `aria-labelledby="`+titleID+`"`) {
		t.Errorf("radio id=%q missing aria-labelledby=%q: %s", id, titleID, input)
	}
	titlePattern := regexp.MustCompile(`<[^>]+id="` + regexp.QuoteMeta(titleID) + `"[^>]*>\s*` + regexp.QuoteMeta(title) + `\s*</[^>]+>`)
	if !titlePattern.MatchString(body) {
		t.Errorf("title id=%q with text %q not found", titleID, title)
	}
}

func findRadioInput(t *testing.T, body, id, value string) string {
	t.Helper()

	pattern := `<input\s+[^>]*id="` + regexp.QuoteMeta(id) + `"[^>]*`
	if value != "" {
		pattern += `value="` + regexp.QuoteMeta(value) + `"[^>]*`
	}
	input := regexp.MustCompile(pattern + `>`).FindString(body)
	if input == "" {
		t.Fatalf("radio id=%q not found", id)
	}
	return input
}
