package cloudwebdav

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
)

func TestSanitizeError_RedactsTokenAndPassword(t *testing.T) {
	const (
		token    = "webdav_token_sentinel_111"
		password = "webdav_pass_sentinel_222"
	)
	c := &Client{
		token:    token,
		password: password,
	}

	raw := &url.Error{
		Op:  "PROPFIND",
		URL: "https://cloud.example/remote.php/dav/public-files/" + token + "?password=" + password,
		Err: context.DeadlineExceeded,
	}
	err := c.sanitizeError(raw)
	for _, secret := range []string{token, password} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("sanitized error leaked %q: %v", secret, err)
		}
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("sanitized error lost context.DeadlineExceeded: %v", err)
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		t.Fatalf("sanitized error lost *url.Error type: %T", err)
	}

	// Malformed browser subpath in ListFiles must not leak the share token.
	c.baseURL = "https://cloud.example/remote.php/dav/public-files/" + token
	if _, err := c.ListFiles("bad\x7fpath"); err == nil || strings.Contains(err.Error(), token) {
		t.Fatalf("ListFiles error leaked token or succeeded: %v", err)
	}

	// Malformed constructor URL must not echo the share token.
	if _, err := New("opencloud", "https://cloud.example/s/bad\n"+token, []string{"cloud.example"}, ""); err == nil || strings.Contains(err.Error(), token) {
		t.Fatalf("New error leaked token or succeeded: %v", err)
	}
}
