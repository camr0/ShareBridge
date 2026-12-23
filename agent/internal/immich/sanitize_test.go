package immich

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestSanitizeError_RedactsCredentialsAndPreservesCause(t *testing.T) {
	const (
		apiKey   = "immich_api_sentinel_111"
		shareKey = "immich_share_sentinel_222"
		password = "immich_pass_sentinel_333"
	)
	c := &Client{
		apiKey:   apiKey,
		shareKey: shareKey,
		password: password,
	}

	raw := &url.Error{
		Op:  "Get",
		URL: "https://immich.example/api/assets/abc/original?key=" + shareKey + "&password=" + password,
		Err: context.DeadlineExceeded,
	}
	err := c.sanitizeError(raw)
	for _, secret := range []string{apiKey, shareKey, password} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("sanitized error leaked %q: %v", secret, err)
		}
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("sanitized error lost context.DeadlineExceeded: %v", err)
	}

	// Non-url.Error carrying apiKey should also be redacted.
	err2 := c.sanitizeError(errors.New("upstream rejected " + apiKey))
	if strings.Contains(err2.Error(), apiKey) {
		t.Fatalf("sanitized error leaked apiKey: %v", err2)
	}
}

func TestResponseStatusError_OmitsUpstreamBody(t *testing.T) {
	const secretBody = "secret_upstream_stacktrace_token_999"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, secretBody, http.StatusInternalServerError)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	client, err := New(Config{
		BaseURL:     srv.URL,
		AllowedHost: u.Host,
		ShareKey:    "sharekey_sentinel_444",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ListGallery(t.Context())
	if err == nil {
		t.Fatal("expected error on 500 response")
	}
	if strings.Contains(err.Error(), secretBody) {
		t.Fatalf("error leaked upstream response body: %v", err)
	}
	if strings.Contains(err.Error(), "sharekey_sentinel_444") {
		t.Fatalf("error leaked share key: %v", err)
	}
	if !strings.Contains(err.Error(), "500") {
		t.Fatalf("expected HTTP status in error, got: %v", err)
	}
}
