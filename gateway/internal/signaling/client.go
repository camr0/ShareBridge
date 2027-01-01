package signaling

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/webrtc/v4"
)

// ICEServer represents an ICE server configuration from the signaling server.
type ICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

// Message is any message received from the signaling server.
type Message struct {
	Type         string          `json:"type"`
	SessionID    string          `json:"session_id,omitempty"` // Share code
	PeerID       string          `json:"peer_id,omitempty"`    // Unique peer connection ID
	SDP          string          `json:"sdp,omitempty"`
	Candidate    json.RawMessage `json:"candidate,omitempty"`
	Err          string          `json:"message,omitempty"`
	Code         string          `json:"code,omitempty"`
	ConnID       string          `json:"conn_id,omitempty"`
	GatewayProof string          `json:"gateway_proof,omitempty"`
	HMAC         string          `json:"hmac,omitempty"`
	Password     string          `json:"password,omitempty"`
	Reconnected  bool            `json:"reconnected,omitempty"`
	ICEServers   []ICEServer     `json:"ice_servers,omitempty"`
	SID          string          `json:"sid,omitempty"`
	RelayJWT     string          `json:"relay_jwt,omitempty"`
	ExpiresAt    string          `json:"expires_at,omitempty"`

	// Set by the signaling server, never copied from the browser.
	AccountVerified bool   `json:"account_verified,omitempty"`
	AccountEmail    string `json:"account_email,omitempty"`
}

type RegisterShareOptions struct {
	ExpiresAt           time.Time
	ShareURL            string
	PreferredCode       string
	ShareType           string
	IsPasswordProtected bool
	RelayOnly           bool
	RelayStaticPub      string
}

const (
	defaultPingInterval = 30 * time.Second
	defaultPingTimeout  = 10 * time.Second
)

type regResponse struct {
	msg Message
	err error
}

// Client manages a WebSocket connection to the signaling server.
type Client struct {
	serverURL    string
	apiKey       string
	gatewayID    string
	conn         *websocket.Conn
	OnMessage    func(msg Message)
	mu           sync.Mutex
	iceServers   []webrtc.ICEServer // Store ICE config from server
	pingInterval time.Duration
	pingTimeout  time.Duration

	// pendingReg receives the response for the share operation currently in flight.
	// nil when no operation is pending. All WebSocket reads go through Listen, so
	// RegisterShare/UnregisterShare must not call conn.Read directly.
	pendingReg   chan regResponse
	pendingType  string
	pendingRegMu sync.Mutex
}

func New(serverURL, apiKey, gatewayID string) *Client {
	return &Client{
		serverURL:    serverURL,
		apiKey:       apiKey,
		gatewayID:    gatewayID,
		pingInterval: defaultPingInterval,
		pingTimeout:  defaultPingTimeout,
	}
}

func (c *Client) currentConn() *websocket.Conn {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn
}

func (c *Client) setConn(conn *websocket.Conn) *websocket.Conn {
	c.mu.Lock()
	defer c.mu.Unlock()
	old := c.conn
	c.conn = conn
	return old
}

func (c *Client) clearConnIf(conn *websocket.Conn) {
	c.mu.Lock()
	if c.conn == conn {
		c.conn = nil
	}
	c.mu.Unlock()
}

func writeJSON(ctx context.Context, conn *websocket.Conn, msg any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshal message: %w", err)
	}
	return conn.Write(ctx, websocket.MessageText, data)
}

func redactAPIKey(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "[redacted]"
	}
	q := u.Query()
	if q.Has("api_key") {
		q.Set("api_key", "REDACTED")
		u.RawQuery = q.Encode()
	}
	return u.String()
}

func redactSecretText(msg, secret string) string {
	if secret == "" {
		return msg
	}
	msg = strings.ReplaceAll(msg, secret, "REDACTED")
	msg = strings.ReplaceAll(msg, url.QueryEscape(secret), "REDACTED")
	return msg
}

func sanitizeDialError(err error, apiKey string) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		inner := urlErr.Err
		if apiKey != "" && inner != nil {
			redacted := redactSecretText(inner.Error(), apiKey)
			if redacted != inner.Error() {
				inner = errors.New(redacted)
			}
		}
		return fmt.Errorf("%s %s: %w", urlErr.Op, redactAPIKey(urlErr.URL), inner)
	}
	if apiKey != "" {
		redacted := redactSecretText(err.Error(), apiKey)
		if redacted != err.Error() {
			return errors.New(redacted)
		}
	}
	return err
}

func (c *Client) failPendingReg(err error) {
	c.pendingRegMu.Lock()
	ch := c.pendingReg
	c.pendingReg = nil
	c.pendingType = ""
	c.pendingRegMu.Unlock()
	if ch != nil {
		select {
		case ch <- regResponse{err: fmt.Errorf("connection closed: %w", err)}:
		default:
		}
	}
}

// Close closes the active WebSocket connection, if any, so Listen exits and
// callers can reconnect cleanly.
func (c *Client) Close() {
	c.mu.Lock()
	conn := c.conn
	c.conn = nil
	c.mu.Unlock()
	if conn != nil {
		conn.CloseNow()
	}
}

// Connect dials the signaling server with API key auth and sends hello.
func (c *Client) Connect(ctx context.Context) error {
	wsURL := c.serverURL + "/ws/gateway"
	opts := &websocket.DialOptions{
		HTTPClient: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	if c.apiKey != "" {
		opts.HTTPHeader = http.Header{
			"Authorization": {"Bearer " + c.apiKey},
		}
	}

	conn, _, err := websocket.Dial(ctx, wsURL, opts)
	if err != nil {
		return fmt.Errorf("dial signaling server: %w", sanitizeDialError(err, c.apiKey))
	}

	// Send hello before publishing conn so it is always the first frame sent.
	if err := writeJSON(ctx, conn, map[string]string{
		"type":       "hello",
		"version":    "1.0",
		"gateway_id": c.gatewayID,
	}); err != nil {
		conn.CloseNow()
		return fmt.Errorf("send hello: %w", err)
	}

	if old := c.setConn(conn); old != nil {
		old.CloseNow()
	}
	return nil
}

// RegisterShare sends register_share message and waits for the response.
// It must not call conn.Read directly — all reads go through Listen.
// The response is delivered via pendingReg, which Listen feeds.
// relayStaticPub is the hex-encoded X25519 public key for relay identity.
func (c *Client) RegisterShare(ctx context.Context, shareURL, preferredCode string, relayOnly bool, relayStaticPub string) (string, bool, error) {
	return c.RegisterShareWithOptions(ctx, RegisterShareOptions{
		ShareURL:       shareURL,
		PreferredCode:  preferredCode,
		RelayOnly:      relayOnly,
		RelayStaticPub: relayStaticPub,
	})
}

func (c *Client) sendAndWait(ctx context.Context, expectedType, sendLabel, busyMsg string, msg any) (Message, error) {
	responseCh := make(chan regResponse, 1)
	c.pendingRegMu.Lock()
	if c.pendingReg != nil {
		c.pendingRegMu.Unlock()
		return Message{}, errors.New(busyMsg)
	}
	c.pendingReg = responseCh
	c.pendingType = expectedType
	c.pendingRegMu.Unlock()
	defer func() {
		c.pendingRegMu.Lock()
		if c.pendingReg == responseCh {
			c.pendingReg = nil
			c.pendingType = ""
		}
		c.pendingRegMu.Unlock()
	}()

	conn := c.currentConn()
	if conn == nil {
		return Message{}, fmt.Errorf("send %s: signaling client not connected", sendLabel)
	}
	if err := writeJSON(ctx, conn, msg); err != nil {
		return Message{}, fmt.Errorf("send %s: %w", sendLabel, err)
	}

	select {
	case resp := <-responseCh:
		if resp.err != nil {
			return Message{}, resp.err
		}
		if resp.msg.Type == "error" {
			return Message{}, fmt.Errorf("server error: %s", resp.msg.Err)
		}
		return resp.msg, nil
	case <-ctx.Done():
		// Close the socket used for this request so a delayed reply cannot
		// satisfy a subsequent request on the same connection.
		c.clearConnIf(conn)
		conn.CloseNow()
		return Message{}, ctx.Err()
	}
}

func (c *Client) RegisterShareWithOptions(ctx context.Context, opts RegisterShareOptions) (string, bool, error) {
	msg := map[string]any{
		"type":       "register_share",
		"share_url":  opts.ShareURL,
		"relay_only": opts.RelayOnly,
	}
	if opts.PreferredCode != "" {
		msg["code"] = opts.PreferredCode
	}
	if opts.ShareType != "" {
		msg["share_type"] = opts.ShareType
	}
	if !opts.ExpiresAt.IsZero() {
		msg["expires_at"] = opts.ExpiresAt
	}
	if opts.IsPasswordProtected {
		msg["is_password_protected"] = true
	}
	if opts.RelayStaticPub != "" {
		msg["relay_static_pub"] = opts.RelayStaticPub
	}
	resp, err := c.sendAndWait(ctx, "share_registered", "register_share", "registration already in progress", msg)
	if err != nil {
		return "", false, err
	}
	if resp.Code == "" {
		return "", false, errors.New("signaling server returned empty share code")
	}
	if opts.PreferredCode != "" && resp.Code != opts.PreferredCode {
		return "", false, fmt.Errorf("signaling server answered register for share %s instead of %s", resp.Code, opts.PreferredCode)
	}
	return resp.Code, resp.Reconnected, nil
}

func (c *Client) UnregisterShare(ctx context.Context, code string) error {
	resp, err := c.sendAndWait(ctx, "share_unregistered", "unregister_share", "signaling request already in progress", map[string]string{
		"type": "unregister_share",
		"code": code,
	})
	if err != nil {
		return err
	}
	if resp.Code != "" && resp.Code != code {
		return fmt.Errorf("signaling server answered unregister for share %s instead of %s", resp.Code, code)
	}
	return nil
}

// DownloadComplete notifies server of completed download.
func (c *Client) DownloadComplete(ctx context.Context, code string, bytesTransferred int64) error {
	return c.Send(ctx, map[string]any{
		"type":              "download_complete",
		"code":              code,
		"bytes_transferred": bytesTransferred,
	})
}

// Send serializes msg as JSON and writes it to the WebSocket.
func (c *Client) Send(ctx context.Context, msg any) error {
	conn := c.currentConn()
	if conn == nil {
		return fmt.Errorf("signaling client not connected")
	}
	return writeJSON(ctx, conn, msg)
}

// GetICEServers returns the ICE servers received from the server's welcome message.
func (c *Client) GetICEServers() []webrtc.ICEServer {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.iceServers
}

// Listen reads messages in a loop and dispatches them.
// It is the sole reader of the WebSocket connection — RegisterShare and
// other callers must not call conn.Read concurrently.
func (c *Client) Listen(ctx context.Context) error {
	conn := c.currentConn()
	if conn == nil {
		return fmt.Errorf("signaling client not connected")
	}
	defer func() {
		conn.CloseNow()
		c.clearConnIf(conn)
	}()

	pingInterval := c.pingInterval
	if pingInterval <= 0 {
		pingInterval = defaultPingInterval
	}
	pingTimeout := c.pingTimeout
	if pingTimeout <= 0 {
		pingTimeout = defaultPingTimeout
	}

	// Keepalive ping: sends every 30s to prevent Cloudflare's 100s WebSocket timeout
	// from disconnecting idle gateways. Any WebSocket frame resets the timeout.
	// If a ping fails, close the connection so Read unblocks and reconnect triggers.
	keepaliveCtx, cancel := context.WithCancel(ctx)
	keepaliveDone := make(chan struct{})
	go func() {
		defer close(keepaliveDone)
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				pingCtx, pingCancel := context.WithTimeout(keepaliveCtx, pingTimeout)
				err := conn.Ping(pingCtx)
				pingCancel()
				if err != nil {
					if keepaliveCtx.Err() == nil {
						conn.CloseNow()
					}
					return
				}
			case <-keepaliveCtx.Done():
				return
			}
		}
	}()
	defer func() {
		cancel()
		<-keepaliveDone
	}()

	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			conn.CloseNow()
			c.clearConnIf(conn)
			c.failPendingReg(err)
			return err
		}
		var msg Message
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}

		// Update ICE servers whenever the server sends a welcome.
		if msg.Type == "welcome" && len(msg.ICEServers) > 0 {
			c.mu.Lock()
			c.iceServers = make([]webrtc.ICEServer, len(msg.ICEServers))
			for i, s := range msg.ICEServers {
				c.iceServers[i] = webrtc.ICEServer{
					URLs:       s.URLs,
					Username:   s.Username,
					Credential: s.Credential,
				}
			}
			c.mu.Unlock()
		}

		// Route responses to the in-flight RegisterShare or UnregisterShare call.
		if msg.Type == "share_registered" || msg.Type == "share_unregistered" || msg.Type == "error" {
			c.pendingRegMu.Lock()
			var ch chan regResponse
			if c.pendingReg != nil && (msg.Type == "error" || msg.Type == c.pendingType) {
				ch = c.pendingReg
				c.pendingReg = nil
				c.pendingType = ""
			}
			c.pendingRegMu.Unlock()
			if ch != nil {
				select {
				case ch <- regResponse{msg: msg}:
				default:
				}
				continue
			}
		}

		c.mu.Lock()
		handler := c.OnMessage
		c.mu.Unlock()
		if handler != nil {
			handler(msg)
		}
	}
}

// SetOnMessage sets the message handler callback.
func (c *Client) SetOnMessage(handler func(Message)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.OnMessage = handler
}

// RelayWebSocketURL derives the relay WebSocket URL from the signaling URL.
// It converts http/https to ws/wss and appends "/ws/relay" path.
func RelayWebSocketURL(signalingURL string) string {
	u, err := url.Parse(signalingURL)
	if err != nil {
		return signalingURL + "/ws/relay"
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	}
	u.Path = "/ws/relay"
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}
