package handler

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/pocketbase/pocketbase/core"
	"sharebridge/server/internal/config"
	"sharebridge/server/internal/relay"
)

var helloTimeout = 10 * time.Second

// Each binary message carries one opaque Noise record and its five-byte header.
const relayWebSocketReadLimit = 5 + 65535

func SetHelloTimeout(d time.Duration) { helloTimeout = d }
func HelloTimeout() time.Duration     { return helloTimeout }

func RelayWS(app core.App, reg *relay.Registry, cfg *config.Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(relayWebSocketReadLimit)

		// Short timeout for hello only; active relay sessions outlive helloTimeout.
		helloCtx, cancel := context.WithTimeout(context.Background(), helloTimeout)
		defer cancel()
		sessionCtx := context.Background()

		_, payload, err := conn.Read(helloCtx)
		if err != nil {
			log.Printf("relay_ws: hello read error: %v", err)
			conn.Close(websocket.StatusPolicyViolation, "hello timeout")
			return
		}

		var hello struct {
			Token string `json:"token"`
		}
		if json.Unmarshal(payload, &hello) != nil {
			log.Printf("relay_ws: invalid hello JSON")
			conn.Close(websocket.StatusPolicyViolation, "invalid relay hello")
			return
		}

		now := time.Now()
		if claims, err := relay.VerifyAgentRelayJWT(cfg.RelayJWTSecret, hello.Token, now); err == nil {
			serveRelayPeer(sessionCtx, app, reg, conn, claims.SID, now, "agent", "browser", relay.StatePendingAgent,
				func() (*websocket.Conn, relay.SessionState, error) {
					return reg.BindAgentSocket(claims.SID, claims.AgentID, conn, now)
				}, reg.WaitForBrowser)
			return
		}
		if claims, err := relay.VerifyBrowserPolicyJWT(cfg.RelayJWTSecret, hello.Token, now); err == nil {
			serveRelayPeer(sessionCtx, app, reg, conn, claims.SID, now, "browser", "agent", relay.StatePendingBrowser,
				func() (*websocket.Conn, relay.SessionState, error) {
					return reg.BindBrowserSocket(claims.SID, claims.RegisteredClaims.ID, conn, now)
				}, reg.WaitForAgent)
			return
		}

		log.Printf("relay_ws: invalid relay token")
		conn.Close(websocket.StatusPolicyViolation, "invalid relay token")
	}
}

func serveRelayPeer(
	ctx context.Context,
	app core.App,
	reg *relay.Registry,
	conn *websocket.Conn,
	sid string,
	now time.Time,
	role, peerRole string,
	pendingState relay.SessionState,
	bind func() (*websocket.Conn, relay.SessionState, error),
	waitPeer func(string, time.Time) (*websocket.Conn, error),
) {
	peer, state, err := bind()
	if err != nil {
		log.Printf("relay_ws: %s bind failed for sid=%s: %v", role, sid, err)
		conn.Close(websocket.StatusPolicyViolation, err.Error())
		return
	}
	log.Printf("relay_ws: %s connected sid=%s", role, sid)

	switch state {
	case pendingState:
		peer, err = waitPeer(sid, now)
		if err != nil {
			log.Printf("relay_ws: %s wait for %s failed sid=%s: %v", role, peerRole, sid, err)
			conn.Close(websocket.StatusPolicyViolation, err.Error())
			return
		}
		log.Printf("relay_ws: relay pair connected sid=%s", sid)
		proxyRelayPair(ctx, app, reg, sid, conn, peer, role, peerRole)
	case relay.StateActive:
		done, err := reg.WatchSession(sid)
		if err != nil {
			conn.Close(websocket.StatusPolicyViolation, err.Error())
			return
		}
		<-done
	}
}

func proxyRelayPair(ctx context.Context, app core.App, reg *relay.Registry, sid string, left, right *websocket.Conn, leftRole, rightRole string) {
	var once sync.Once
	closeAndFlush := func(trigger string) {
		once.Do(func() {
			left.Close(websocket.StatusNormalClosure, "")
			right.Close(websocket.StatusNormalClosure, "")
			accountID, bytes, err := reg.CloseSessionForFlush(sid)
			if err == nil && bytes > 0 {
				var (
					applied        bool
					persistedBytes int64
					periodEnd      time.Time
				)
				if app != nil {
					var applyErr error
					persistedBytes, periodEnd, applyErr = relay.ApplyRelayBytes(app, accountID, bytes, time.Now().UTC())
					if applyErr != nil {
						log.Printf("relay_ws: failed to apply relay bytes sid=%s account=%s bytes=%d: %v", sid, accountID, bytes, applyErr)
					} else {
						applied = true
					}
				}
				reg.FinishFlush(accountID, bytes, persistedBytes, periodEnd, applied)
			}
			log.Printf("relay_ws: relay session closed sid=%s trigger=%s bytes=%d", sid, trigger, bytes)
		})
	}

	go forwardRelayFrames(ctx, reg, sid, right, left, rightRole, leftRole, closeAndFlush)
	forwardRelayFrames(ctx, reg, sid, left, right, leftRole, rightRole, closeAndFlush)
}

func forwardRelayFrames(ctx context.Context, reg *relay.Registry, sid string, src, dst *websocket.Conn, srcRole, dstRole string, onClose func(string)) {
	dir := srcRole + "->" + dstRole
	for {
		typ, data, err := src.Read(ctx)
		if err != nil {
			log.Printf("relay_ws: forward read failed sid=%s direction=%s: %v", sid, dir, err)
			onClose(dir + " read")
			return
		}
		if err := reg.TryAddForwardedBytes(sid, int64(len(data))); err != nil {
			log.Printf("relay_ws: forward byte limit rejected sid=%s direction=%s bytes=%d: %v", sid, dir, len(data), err)
			onClose(dir + " quota")
			return
		}
		if err := dst.Write(ctx, typ, data); err != nil {
			log.Printf("relay_ws: forward write failed sid=%s direction=%s type=%v bytes=%d: %v", sid, dir, typ, len(data), err)
			onClose(dir + " write")
			return
		}
	}
}
