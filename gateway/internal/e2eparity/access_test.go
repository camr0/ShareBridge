//go:build e2eparity

package e2eparity

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"sharebridge/gateway/internal/config"
	"sharebridge/gateway/internal/shareauth"
	"sharebridge/gateway/internal/signaling"
)

func TestRecipientPasswords(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	browser, err := startBrowser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer browser.close()
	const password = "test shared phrase"
	verifier, err := config.HashSharePassword(password)
	if err != nil {
		t.Fatal(err)
	}
	salt, err := shareauth.Salt(verifier)
	if err != nil {
		t.Fatal(err)
	}
	const web = "../../../signaling-server/web"
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.Dir(web)))
	mux.HandleFunc("/i/ALBUM123", func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, web+"/index.html") })
	result := make(chan signaling.Message, 1)
	mux.HandleFunc("/ws/client", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		var msg signaling.Message
		if err := wsjson.Write(ctx, conn, map[string]any{"type": "ice_config", "ice_servers": []any{}, "immich_password": true}); err != nil {
			t.Error(err)
			return
		}
		if err := wsjson.Read(ctx, conn, &msg); err != nil || msg.Type != "knock" {
			t.Errorf("challenge request: %s %v", msg.Type, err)
			return
		}
		if err := wsjson.Write(ctx, conn, map[string]string{"type": "nonce", "value": "browser-test", "gateway_salt": salt}); err != nil {
			t.Error(err)
			return
		}
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
			t.Error(err)
			return
		}
		result <- msg
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	err = chromedp.Do(browser.ctx,
		chromedp.EmulateViewport(390, 844),
		chromedp.Navigate(server.URL+"/i/ALBUM123"),
		chromedp.WaitVisible(chromedp.CSS("#gateway-password")),
	)
	if err != nil {
		t.Fatal(err)
	}
	title, err := chromedp.Run(browser.ctx, chromedp.Text(chromedp.CSS("#access-title")))
	if err != nil {
		t.Fatal(err)
	}
	err = chromedp.Do(browser.ctx,
		chromedp.SendKeys(chromedp.CSS("#gateway-password"), password),
		chromedp.SendKeys(chromedp.CSS("#password-input"), "album secret"),
		chromedp.Click(chromedp.CSS("#unlock")),
	)
	if err != nil {
		t.Fatal(err)
	}
	if title != "Two passwords required" {
		t.Fatalf("unexpected heading %q", title)
	}
	select {
	case msg := <-result:
		if msg.Type != "password_submit" || msg.Code != "ALBUM123" || msg.Password != "album secret" || !shareauth.Verify(verifier, "browser-test", msg.GatewayProof) {
			t.Fatal("browser failed to supply both independent credentials")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
