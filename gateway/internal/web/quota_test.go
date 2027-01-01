package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"sharebridge/gateway/internal/config"
)

func TestFetchQuota_SendsBearerHeaderAndRejectsRedirect(t *testing.T) {
	const sentinel = "sk_quota_sentinel_888"

	var gotAuth, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"limit_gb":10,"used_gb":1,"remaining_gb":9}`))
	}))
	defer srv.Close()

	ws := &WebServer{}
	cfg := &config.Config{
		SignalingURL: strings.Replace(srv.URL, "http://", "ws://", 1),
		APIKey:       sentinel,
	}
	quota, err := ws.fetchQuotaFromSignalingServer(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, 10.0, quota.LimitGB)
	require.Equal(t, "Bearer "+sentinel, gotAuth)
	require.NotContains(t, gotQuery, "api_key")
	require.NotContains(t, gotQuery, sentinel)

	var targetHit atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirecter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/api/account/quota", http.StatusTemporaryRedirect)
	}))
	defer redirecter.Close()

	cfg.SignalingURL = strings.Replace(redirecter.URL, "http://", "ws://", 1)
	_, err = ws.fetchQuotaFromSignalingServer(context.Background(), cfg)
	require.Error(t, err)
	require.False(t, targetHit.Load(), "quota fetch must not follow redirects with Authorization header")
}
