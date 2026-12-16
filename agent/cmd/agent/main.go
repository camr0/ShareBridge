package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/spf13/cobra"
	"sharebridge/agent/internal/cloudwebdav"
	"sharebridge/agent/internal/config"
	"sharebridge/agent/internal/daemon"
	"sharebridge/agent/internal/peer"
	"sharebridge/agent/internal/shareauth"
	"sharebridge/agent/internal/signaling"
	"sharebridge/agent/internal/store"
	"sharebridge/agent/internal/transfer"
	"sharebridge/agent/internal/web"
)

var (
	password     string
	maxDownloads int
	expiryHours  int
	relayOnly    bool
	shareType    string
)

type nonceEntry struct {
	nonce     string
	expiresAt time.Time
}

type relayStaticKeyStore interface {
	GetRelayStaticPrivateKey() ([]byte, error)
}

var (
	rootCmd = &cobra.Command{
		Use:   "sharebridge",
		Short: "ShareBridge agent for secure file sharing",
	}
	shareCmd = &cobra.Command{
		Use:   "share [SHARE_URL]",
		Short: "Share files from a WebDAV URL",
		Args:  cobra.ExactArgs(1),
		RunE:  runShare,
	}
	daemonCmd = &cobra.Command{
		Use:   "daemon",
		Short: "Start the persistent daemon with web UI",
		RunE:  runDaemon,
	}
)

func init() {
	rootCmd.AddCommand(shareCmd, daemonCmd)

	f := shareCmd.Flags()
	f.StringVarP(&password, "password", "p", "", "Optional password for share access")
	f.IntVarP(&maxDownloads, "max-downloads", "n", 0, "Maximum number of downloads (0=unlimited)")
	f.IntVarP(&expiryHours, "expiry", "e", 24, "Expiry time in hours")
	f.BoolVarP(&relayOnly, "relay", "r", false, "Force relay-only mode (TURN required)")
	f.StringVarP(&shareType, "share-type", "t", "", "Share backend type: 'opencloud' or 'nextcloud' (required)")

	daemonCmd.Flags().StringVarP(&password, "password", "p", "", "Password for web UI (optional)")
}

func main() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runDaemon(cmd *cobra.Command, args []string) error {
	cfgMgr, err := config.NewManager()
	if err != nil {
		return fmt.Errorf("create config manager: %w", err)
	}
	cfg := cfgMgr.Get()
	if cfg.APIKey == "" {
		return fmt.Errorf("API key required — set in config.json or SHAREBRIDGE_API_KEY env var")
	}

	st, err := store.New()
	if err != nil {
		return fmt.Errorf("session store: %w", err)
	}
	d, err := daemon.New(cfgMgr, st)
	if err != nil {
		return fmt.Errorf("create daemon: %w", err)
	}

	uiPassword := cfg.UIPassword
	if uiPassword == "" {
		uiPassword = password
	}
	webServer, err := web.NewWebServer(nil, cfg.UIAddr, cfg.UIPort, uiPassword)
	if err != nil {
		return fmt.Errorf("create web server: %w", err)
	}
	d.SetWebServer(webServer)
	webServer.SetDaemon(d)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	errChan := d.Start(ctx)
	log.Printf("daemon started — web UI at http://%s:%d", cfg.UIAddr, cfg.UIPort)

	select {
	case <-ctx.Done():
		log.Println("shutting down...")
	case err := <-errChan:
		log.Printf("daemon error: %v", err)
	}

	if err := d.Stop(); err != nil {
		log.Printf("stop error: %v", err)
	}
	return nil
}

func runShare(cmd *cobra.Command, args []string) error {
	shareURL := args[0]
	if shareType == "" {
		return fmt.Errorf("--share-type is required (opencloud or nextcloud)")
	}
	if shareType != "opencloud" && shareType != "nextcloud" {
		return fmt.Errorf("--share-type must be 'opencloud' or 'nextcloud', got '%s'", shareType)
	}

	resp, err := (&http.Client{Timeout: 2 * time.Second}).Get("http://127.0.0.1:7878/api/status")
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil && resp.StatusCode == http.StatusOK {
		return runShareClient(shareURL)
	}
	return runShareSingle(shareURL)
}

func runShareClient(shareURL string) error {
	formData := url.Values{
		"share_url":     {shareURL},
		"share_type":    {shareType},
		"expiry_hours":  {strconv.Itoa(expiryHours)},
		"max_downloads": {strconv.Itoa(maxDownloads)},
	}
	if password != "" {
		formData.Set("password", password)
	}
	if relayOnly {
		formData.Set("relay_only", "true")
	}

	req, err := http.NewRequest("POST", "http://127.0.0.1:7878/api/shares", bytes.NewBufferString(formData.Encode()))
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	if uiPassword := os.Getenv("UI_PASSWORD"); uiPassword != "" {
		req.SetBasicAuth("", uiPassword)
	}

	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return fmt.Errorf("daemon request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("daemon error (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	if code := extractCodeFromHTML(string(body)); code == "" {
		fmt.Printf("Share created — check daemon web UI at http://127.0.0.1:7878\n")
	} else {
		fmt.Printf("Session ready — code: %s\n", code)
		fmt.Printf("Open http://localhost:8080 and enter code: %s\n", code)
	}
	return nil
}

func extractCodeFromHTML(html string) string {
	_, afterH3, ok := strings.Cut(html, "<h3")
	if !ok {
		return ""
	}
	_, content, ok := strings.Cut(afterH3, ">")
	if !ok {
		return ""
	}
	code, _, ok := strings.Cut(content, "</h3>")
	if !ok {
		return ""
	}
	return strings.TrimSpace(code)
}

func runShareSingle(shareURL string) error {
	mgr, err := config.NewManager()
	if err != nil {
		return err
	}
	cfg := mgr.Get()
	cfg.Password = password
	cfg.MaxDownloads = maxDownloads
	if cfg.APIKey == "" {
		return fmt.Errorf("SHAREBRIDGE_API_KEY environment variable required")
	}

	webdavClient, err := cloudwebdav.New(shareType, shareURL, []string{cfg.AllowedHost, cfg.NCAllowedHost}, password)
	if err != nil {
		return fmt.Errorf("create WebDAV client: %w", err)
	}
	st, err := store.New()
	if err != nil {
		return fmt.Errorf("session store: %w", err)
	}

	agentID := st.GetAgentID()
	var preferredCode string
	if existing := st.GetByShareURL(shareURL); existing != nil {
		preferredCode = existing.Code
		log.Printf("found existing session for this URL — code: %s", preferredCode)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	backoff := signaling.NewBackoff()
	for {
		code, err := runSession(ctx, cfg, webdavClient, shareURL, st, preferredCode, agentID, relayOnly)
		if err != nil {
			log.Printf("session ended: %v", err)
		} else {
			backoff.Reset()
		}
		if code != "" {
			preferredCode = code
		}
		if ctx.Err() != nil {
			log.Println("shutting down...")
			return nil
		}

		delay := backoff.Next()
		log.Printf("reconnecting in %v...", delay)
		select {
		case <-ctx.Done():
			log.Println("shutting down...")
			return nil
		case <-time.After(delay):
		}
	}
}

func runSession(ctx context.Context, cfg *config.Config, webdavClient *cloudwebdav.Client, shareURL string, st *store.Store, preferredCode string, agentID string, relayOnly bool) (string, error) {
	if relayOnly {
		return "", fmt.Errorf("relay-only mode requires daemon mode")
	}

	salt, err := shareauth.Salt(cfg.SharePassword)
	if err != nil {
		return "", err
	}
	sig := signaling.New(cfg.SignalingURL, cfg.APIKey, agentID)
	if err := sig.Connect(ctx); err != nil {
		return "", fmt.Errorf("connect to signaling server: %w", err)
	}
	log.Printf("connected to signaling server at %s", cfg.SignalingURL)

	relayStaticPub, err := registrationRelayStaticPub(true, st)
	if err != nil {
		return "", fmt.Errorf("derive relay static public key: %w", err)
	}

	code, reconnected, err := sig.RegisterShare(ctx, shareURL, preferredCode, relayOnly, relayStaticPub)
	if err != nil {
		return "", fmt.Errorf("register share: %w", err)
	}
	if reconnected {
		log.Printf("session reclaimed — code: %s", code)
	} else {
		log.Printf("session ready — code: %s", code)
	}
	log.Printf("open browser: http://localhost:8080 then enter code: %s", code)

	now := time.Now()
	if err := st.SaveSession(store.SessionEntry{
		Code:         code,
		ShareURL:     shareURL,
		ShareType:    shareType,
		Password:     password,
		ExpiresAt:    now.Add(time.Duration(expiryHours) * time.Hour),
		MaxDownloads: maxDownloads,
		RelayOnly:    relayOnly,
		CreatedAt:    now,
	}); err != nil {
		log.Printf("warning: could not save session: %v", err)
	}

	var (
		mu       sync.Mutex
		peers    = make(map[string]*peer.Peer)
		nonces   = make(map[string]nonceEntry)
		noncesMu sync.Mutex
	)

	send := func(label string, payload map[string]any) {
		if err := sig.Send(ctx, payload); err != nil {
			log.Printf("send %s: %v", label, err)
		}
	}
	getPeer := func(id string) (*peer.Peer, bool) {
		mu.Lock()
		defer mu.Unlock()
		p, ok := peers[id]
		return p, ok
	}
	verifyJoin := func(connID, receivedHMAC, proof string) bool {
		noncesMu.Lock()
		entry, found := nonces[connID]
		delete(nonces, connID)
		noncesMu.Unlock()

		if !found || time.Now().After(entry.expiresAt) {
			log.Printf("join with expired/missing nonce: conn %s", connID)
			return false
		}
		if !shareauth.Verify(cfg.SharePassword, entry.nonce, proof) {
			return false
		}
		if password != "" {
			mac := hmac.New(sha256.New, []byte(password))
			mac.Write([]byte(entry.nonce))
			receivedBytes, err := hex.DecodeString(receivedHMAC)
			if err != nil || !hmac.Equal(mac.Sum(nil), receivedBytes) {
				log.Printf("HMAC mismatch for conn %s", connID)
				return false
			}
		}
		return true
	}

	sig.OnMessage = func(msg signaling.Message) {
		switch msg.Type {
		case "welcome":
			log.Println("agent authenticated with signaling server")

		case "knock":
			nonceBytes := make([]byte, 32)
			if _, err := rand.Read(nonceBytes); err != nil {
				log.Printf("generate nonce: %v", err)
				return
			}
			nonce := hex.EncodeToString(nonceBytes)

			noncesMu.Lock()
			now := time.Now()
			for id, entry := range nonces {
				if now.After(entry.expiresAt) {
					delete(nonces, id)
				}
			}
			nonces[msg.ConnID] = nonceEntry{nonce: nonce, expiresAt: now.Add(60 * time.Second)}
			noncesMu.Unlock()

			send("nonce", map[string]any{
				"type": "nonce", "conn_id": msg.ConnID, "value": nonce, "has_password": password != "", "agent_salt": salt,
				"account_required": cfg.RequireAccount,
			})

		case "join":
			connID, sessionCode := msg.ConnID, msg.Code
			if (cfg.RequireAccount && !msg.AccountVerified) || !verifyJoin(connID, msg.HMAC, msg.AgentProof) {
				send("auth_failed", map[string]any{"type": "auth_failed", "conn_id": connID})
				return
			}
			log.Printf("browser joined session %s (conn %s) — starting WebRTC handshake", sessionCode, connID)
			send("auth_ok", map[string]any{"type": "auth_ok", "conn_id": connID, "code": sessionCode})

			iceServers := sig.GetICEServers()
			if len(iceServers) == 0 {
				log.Printf("warning: no ICE servers received, using default STUN")
				iceServers = []webrtc.ICEServer{{URLs: []string{"stun:stun.cloudflare.com:3478"}}}
			}
			p, err := peer.New(iceServers, relayOnly)
			if err != nil {
				log.Printf("create peer: %v", err)
				return
			}

			mu.Lock()
			peers[connID] = p
			mu.Unlock()

			p.SetOnClose(func() {
				log.Printf("peer closed (conn %s, session %s)", connID, sessionCode)
				mu.Lock()
				delete(peers, connID)
				mu.Unlock()
			})
			p.SetOnICECandidate(func(init webrtc.ICECandidateInit) {
				send("ICE candidate", map[string]any{
					"type": "ice_candidate", "session_id": sessionCode, "peer_id": connID, "candidate": init,
				})
			})

			tm := transfer.NewManager(p, webdavClient, cfg.MaxDownloads)
			if existing := st.GetSession(code); existing != nil {
				tm.SetDownloadCount(existing.Downloads)
			}
			tm.OnSessionExpired = func() {
				send("session_expired", map[string]any{
					"type": "session_expired", "session_id": sessionCode, "peer_id": connID,
				})
			}
			tm.OnDownloadComplete = func(bytesTransferred int64) {
				if _, err := st.IncrementDownloads(code); err != nil {
					log.Printf("warning: could not persist download count: %v", err)
				}
				if err := sig.DownloadComplete(ctx, code, bytesTransferred); err != nil {
					log.Printf("warning: could not send download_complete: %v", err)
				}
			}
			p.SetOnOpen(func() {
				log.Printf("DataChannel open! (conn %s, session %s)", connID, sessionCode)
				tm.HandleOpen()
			})

			sdp, err := p.CreateOffer()
			if err != nil {
				log.Printf("create offer: %v", err)
				return
			}
			p.SetOnMessage(tm.HandleMessage)
			send("offer", map[string]any{
				"type": "offer", "session_id": sessionCode, "peer_id": connID, "sdp": sdp,
			})

		case "answer":
			p, ok := getPeer(msg.PeerID)
			if !ok {
				log.Printf("answer for unknown peer %s", msg.PeerID)
				return
			}
			if err := p.SetAnswer(msg.SDP); err != nil {
				log.Printf("set answer: %v", err)
			}

		case "ice_candidate":
			p, ok := getPeer(msg.PeerID)
			if !ok {
				log.Printf("ICE candidate for unknown peer %s", msg.PeerID)
				return
			}
			var init webrtc.ICECandidateInit
			if err := json.Unmarshal(msg.Candidate, &init); err != nil {
				log.Printf("parse ICE candidate: %v", err)
				return
			}
			if err := p.AddICECandidate(init); err != nil {
				log.Printf("add ICE candidate: %v", err)
			}

		case "error":
			log.Printf("signaling error: %s", msg.Err)
		}
	}

	log.Println("waiting for browser connections (Ctrl-C to stop)...")
	if err := sig.Listen(ctx); err != nil {
		return code, fmt.Errorf("signaling disconnected: %w", err)
	}
	return code, nil
}

func registrationRelayStaticPub(relayTransportEnabled bool, st relayStaticKeyStore) (string, error) {
	if !relayTransportEnabled {
		return "", nil
	}
	relayStaticPriv, err := st.GetRelayStaticPrivateKey()
	if err != nil {
		return "", fmt.Errorf("get relay static key: %w", err)
	}
	relayStaticPub, err := daemon.RelayStaticPubHex(relayStaticPriv)
	if err != nil {
		return "", fmt.Errorf("derive relay static public key: %w", err)
	}
	return relayStaticPub, nil
}
