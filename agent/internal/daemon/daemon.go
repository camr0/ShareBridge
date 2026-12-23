package daemon

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"
	"sharebridge/agent/internal/cloudwebdav"
	"sharebridge/agent/internal/config"
	"sharebridge/agent/internal/history"
	"sharebridge/agent/internal/immich"
	"sharebridge/agent/internal/multilane"
	"sharebridge/agent/internal/peer"
	"sharebridge/agent/internal/relaychannel"
	"sharebridge/agent/internal/shareauth"
	"sharebridge/agent/internal/signaling"
	"sharebridge/agent/internal/store"
	"sharebridge/agent/internal/traffic"
	"sharebridge/agent/internal/transfer"
)

const (
	registerTimeout = 10 * time.Second
	notifyTimeout   = 2 * time.Second
	// Long enough to find and type a password.
	challengeLifetime = 10 * time.Minute
	// Shorter than the dashboard's 10 s write timeout, so the dialog gets an answer.
	modeChangeTimeout = 8 * time.Second
	// A signaling connection must stay authenticated this long before reconnect backoff resets.
	signalingStableThreshold = 10 * time.Second
	// Per-attempt timeout for signaling reconnect dials.
	signalingDialTimeout = 15 * time.Second
)

// ErrShareNotFound means the share was removed, for example by the Immich poller.
var ErrShareNotFound = errors.New("this share no longer exists")

type nonceEntry struct {
	code      string
	nonce     string
	expiresAt time.Time
}

// relayTransferChannel is a multi-lane transfer session with a startable relay lifecycle.
type relayTransferChannel interface {
	multilane.ChannelSet
	Start(ctx context.Context) error
}

type relayChannelConfig struct {
	RelayURL      string
	RelayJWT      string
	StaticPrivate []byte
}

type immichAuthenticator interface {
	ValidatePassword(ctx context.Context, password string) (bool, error)
}

type immichTransferAdapter struct {
	client *immich.Client
}

func (a immichTransferAdapter) ValidatePassword(ctx context.Context, password string) (bool, error) {
	return a.client.ValidatePassword(ctx, password)
}

func (a immichTransferAdapter) ListGallery(ctx context.Context) (transfer.Gallery, error) {
	g, err := a.client.ListGallery(ctx)
	if err != nil {
		return transfer.Gallery{}, err
	}
	items := make([]transfer.GalleryItem, len(g.Items))
	for i, item := range g.Items {
		items[i] = transfer.GalleryItem{
			ID: item.ID, Name: item.Name, MimeType: item.MimeType,
			Width: item.Width, Height: item.Height, Size: item.Size,
			Duration: item.Duration, SHA1: item.SHA1,
		}
	}
	return transfer.Gallery{AlbumName: g.AlbumName, AlbumDescription: g.AlbumDescription, Items: items}, nil
}

func (a immichTransferAdapter) GetThumbnail(ctx context.Context, id string, w io.Writer) (int64, error) {
	return a.client.GetThumbnail(ctx, id, w)
}

func (a immichTransferAdapter) GetAssetInfo(ctx context.Context, id string) (string, int64, string, error) {
	asset, err := a.client.GetAssetInfo(ctx, id)
	if err != nil {
		return "", 0, "", err
	}
	return asset.OriginalFileName, asset.FileSize(), asset.OriginalMimeType, nil
}

func (a immichTransferAdapter) GetAsset(ctx context.Context, id, quality string, w io.Writer) (int64, error) {
	switch quality {
	case "", "original":
		return a.client.GetFile(ctx, id, w)
	case "preview":
		return a.client.GetPreview(ctx, id, w)
	case "thumbnail":
		return a.client.GetThumbnail(ctx, id, w)
	case "video":
		return a.client.GetVideoPlayback(ctx, id, w)
	default:
		return 0, fmt.Errorf("unsupported asset quality: %s", quality)
	}
}

func (a immichTransferAdapter) HeadVideoPlayback(ctx context.Context, id string) (int64, error) {
	return a.client.HeadVideoPlayback(ctx, id)
}

func (a immichTransferAdapter) GetAssetRange(ctx context.Context, id, quality string, startOffset int64, w io.Writer) (int64, error) {
	if quality == "video" {
		return a.client.GetVideoPlaybackRange(ctx, id, startOffset, w)
	}
	return a.GetAsset(ctx, id, quality, w)
}

func (a immichTransferAdapter) GetAlbumDownload(ctx context.Context) (transfer.AlbumDownload, error) {
	download, err := a.client.GetAlbumDownloadInfo(ctx)
	if err != nil {
		return transfer.AlbumDownload{}, err
	}
	archives := make([]transfer.AlbumArchive, len(download.Archives))
	for i, archive := range download.Archives {
		archives[i] = transfer.AlbumArchive{
			AssetIDs:      append([]string(nil), archive.AssetIDs...),
			EstimatedSize: archive.Size,
		}
	}
	return transfer.AlbumDownload{AlbumName: download.AlbumName, TotalSize: download.TotalSize, Archives: archives}, nil
}

func (a immichTransferAdapter) StreamAlbumArchive(ctx context.Context, assetIDs []string, w io.Writer) (int64, error) {
	return a.client.DownloadArchive(ctx, assetIDs, w)
}

type immichPoller interface {
	PollShares(ctx context.Context) ([]immich.SharedLink, error)
}

type shareOptionRegistrar interface {
	RegisterShareWithOptions(ctx context.Context, opts signaling.RegisterShareOptions) (string, bool, error)
}

type shareUnregistrar interface {
	UnregisterShare(ctx context.Context, code string) error
}

type validationError struct{ message string }

func (e validationError) Error() string           { return e.message }
func (e validationError) IsValidationError() bool { return true }

// WebServer is the interface for the admin UI web server.
// This interface avoids a circular import between daemon and web packages.
type WebServer interface {
	Start(ctx context.Context) error
	Stop() error
	SetDaemon(d *Daemon)
}

// ConfigManagerInterface defines the interface for config management.
type ConfigManagerInterface interface {
	Get() *config.Config
}

// StoreInterface defines the interface for session storage.
type StoreInterface interface {
	GetAgentID() string
	GetRelayStaticPrivateKey() ([]byte, error)
	GetSession(code string) *store.SessionEntry
	GetByShareURL(shareURL string) *store.SessionEntry
	ListSessions(filterExpired bool) []store.SessionEntry
	SaveSession(session store.SessionEntry) error
	UpdateSession(code string, change func(*store.SessionEntry)) error
	DeleteSession(code string) error
	IncrementDownloads(code string) (int, error)
}

// SignalingClientInterface defines the interface for signaling client.
type SignalingClientInterface interface {
	Connect(ctx context.Context) error
	RegisterShare(ctx context.Context, shareURL, preferredCode string, relayOnly bool, relayStaticPub string) (string, bool, error)
	DownloadComplete(ctx context.Context, code string, bytesTransferred int64) error
	Send(ctx context.Context, msg any) error
	GetICEServers() []webrtc.ICEServer
	Listen(ctx context.Context) error
	SetOnMessage(handler func(signaling.Message))
}

// Session represents an active share session with WebRTC peers.
type Session struct {
	Code                string
	Name                string // album name; guarded by mu
	ShareURL            string
	ShareType           string
	FileID              string // oc:fileid extracted via WebDAV PROPFIND on share root
	Password            string
	ExpiresAt           time.Time
	MaxDownloads        int
	Downloads           int  // guarded by mu
	inFlightDownloads   int  // guarded by mu
	Views               int  // guarded by mu
	RelayOnly           bool // guarded by mu
	CreatedAt           time.Time
	IsPasswordProtected bool

	relayAdmissions map[string]time.Time // connID -> expiry

	immichClient  immichAuthenticator
	webdavClient  *cloudwebdav.Client
	peers         map[string]*peer.Peer           // peerID -> Peer
	relayChannels map[string]relayTransferChannel // sid -> relay channel
	closing       bool
	modeUnsettled bool // the signaling server may hold another mode than RelayOnly
	mu            sync.Mutex
}

// CanDownload reports whether the share has remaining download quota.
func (s *Session) CanDownload() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.MaxDownloads <= 0 || s.Downloads+s.inFlightDownloads < s.MaxDownloads
}

// QuotaExhausted reports whether completed downloads have permanently reached MaxDownloads.
func (s *Session) QuotaExhausted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.MaxDownloads > 0 && s.Downloads >= s.MaxDownloads
}

// ReserveDownload atomically reserves one download slot if quota allows.
func (s *Session) ReserveDownload() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.MaxDownloads > 0 && s.Downloads+s.inFlightDownloads >= s.MaxDownloads {
		return false
	}
	s.inFlightDownloads++
	return true
}

// CompleteDownload commits a reserved download slot and returns the new completed count.
func (s *Session) CompleteDownload() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inFlightDownloads > 0 {
		s.inFlightDownloads--
	}
	s.Downloads++
	return s.Downloads
}

// ReleaseDownload frees a previously reserved download slot without incrementing completed downloads.
func (s *Session) ReleaseDownload() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inFlightDownloads > 0 {
		s.inFlightDownloads--
	}
}

// Snapshot returns a consistent copy of the share's metadata.
func (s *Session) Snapshot() store.SessionEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return store.SessionEntry{
		Code:                s.Code,
		Name:                s.Name,
		ShareURL:            s.ShareURL,
		ShareType:           s.ShareType,
		FileID:              s.FileID,
		Password:            s.Password,
		IsPasswordProtected: s.IsPasswordProtected,
		ExpiresAt:           s.ExpiresAt,
		MaxDownloads:        s.MaxDownloads,
		Downloads:           s.Downloads,
		Views:               s.Views,
		RelayOnly:           s.RelayOnly,
		CreatedAt:           s.CreatedAt,
	}
}

// Daemon manages multiple concurrent sessions, a single signaling connection,
// and the web server.
type Daemon struct {
	config    *config.Config
	configMgr ConfigManagerInterface
	store     StoreInterface
	signaling SignalingClientInterface
	sessions  map[string]*Session // code -> Session
	mu        sync.RWMutex
	shareLock chan struct{} // held while a share is registered, changed or removed

	pollWake       chan struct{}
	pollCancel     context.CancelFunc
	immichStatus   string
	pendingRemoval map[string]bool
	restorePending bool

	webServer          WebServer
	meter              *traffic.Meter
	history            *history.Store
	visitors           visitorCache
	startTime          time.Time
	signalingConnected bool
	authenticatedAt    time.Time
	hasTURN            bool

	nonces   map[string]nonceEntry // connID -> nonce
	noncesMu sync.Mutex

	// Factories injected for testing
	newRelayChannel func(cfg relayChannelConfig) (relayTransferChannel, error)
	newPeer         func(iceServers []webrtc.ICEServer, relayOnly bool) (*peer.Peer, error)
	newImmichPoller func() (immichPoller, error)
	waitReconnect   func(ctx context.Context, delay time.Duration) error
	stableAfter     time.Duration

	// Callbacks for external handling (e.g., web server refresh)
	OnSessionAdded   func(session *Session)
	OnSessionRemoved func(code string)
}

// New creates a new Daemon with the given config manager and store.
func New(cfgMgr ConfigManagerInterface, st StoreInterface) (*Daemon, error) {
	cfg := cfgMgr.Get()
	sig := signaling.New(cfg.SignalingURL, cfg.APIKey, st.GetAgentID())
	d, err := NewWithSignaling(cfgMgr, st, sig)
	if err != nil {
		return nil, err
	}
	if dir, ok := st.(interface{ DataDir() string }); ok {
		d.history = history.Open(filepath.Join(dir.DataDir(), "history.jsonl"), historyLimits(cfg))
		d.meter = traffic.Open(filepath.Join(dir.DataDir(), "usage.json"))
	}
	return d, nil
}

// NewWithSignaling creates a new Daemon with a custom signaling client.
func NewWithSignaling(cfgMgr ConfigManagerInterface, st StoreInterface, sig SignalingClientInterface) (*Daemon, error) {
	return &Daemon{
		config:         cfgMgr.Get(),
		configMgr:      cfgMgr,
		store:          st,
		signaling:      sig,
		sessions:       make(map[string]*Session),
		shareLock:      make(chan struct{}, 1),
		pollWake:       make(chan struct{}),
		pendingRemoval: make(map[string]bool),
		nonces:         make(map[string]nonceEntry),
		meter:          traffic.Open(""),
		history:        history.Open("", history.DefaultLimits),
		startTime:      time.Now(),
	}, nil
}

// SetWebServer sets the web server instance.
func (d *Daemon) SetWebServer(ws WebServer) { d.webServer = ws }

// Start connects to signaling server, loads sessions from store, starts the
// web server, and begins the expiry pruner.
func (d *Daemon) Start(ctx context.Context) <-chan error {
	errChan := make(chan error, 10)

	if err := d.signaling.Connect(ctx); err != nil {
		errChan <- fmt.Errorf("connect to signaling server: %w", err)
		return errChan
	}
	log.Printf("connected to signaling server at %s", d.GetConfig().SignalingURL)

	d.signaling.SetOnMessage(d.handleSignalingMessage)

	runBg := func(name string, fn func(context.Context) error) {
		go func() {
			if err := fn(ctx); err != nil && !errors.Is(err, context.Canceled) {
				errChan <- fmt.Errorf("%s: %w", name, err)
			}
		}()
	}

	// Start listener before loadSessionsFromStore — Listen is the sole WS reader
	// and feeds RegisterShare's response channel.
	go d.runSignalingLoop(ctx)

	d.loadSessionsFromStore(ctx)

	go d.runImmichPoller(ctx)
	go runEvery(ctx, time.Minute, d.pruneExpiredSessions)
	go runEvery(ctx, time.Minute, d.history.Prune)
	go runEvery(ctx, time.Minute, d.visitors.expire)
	go runEvery(ctx, 15*time.Second, func() { d.settleModes(ctx) })
	go runEvery(ctx, traffic.TickInterval, d.meter.Tick)

	if d.webServer != nil {
		runBg("web server", d.webServer.Start)
	}

	return errChan
}

// Stop gracefully shuts down the daemon.
func (d *Daemon) Stop() error {
	for _, session := range d.ListSessions() {
		d.closeSessionResources(session)
	}
	if err := d.meter.Flush(); err != nil {
		log.Printf("warning: could not save traffic totals: %v", err)
	}

	if d.webServer != nil {
		if err := d.webServer.Stop(); err != nil {
			log.Printf("stop web server: %v", err)
		}
	}
	return nil
}

// CreateSession creates a new share session and registers it with the
// signaling server. The shareType must be explicitly provided by the caller
// ("opencloud", "nextcloud", or "immich").
func (d *Daemon) CreateSession(ctx context.Context, shareURL, shareType, password string, expiryDuration time.Duration, maxDownloads int, relayOnly bool) (string, error) {
	if shareType == "immich" {
		return d.createManualImmichSession(ctx, shareURL)
	}

	cfg := d.GetConfig()
	integration := cfg.Integration(shareType)
	if !integration.Enabled {
		return "", validationError{message: "Integration is off or not configured."}
	}
	webdavClient, err := cloudwebdav.New(shareType, shareURL, []string{integration.Host}, password)
	if err != nil {
		return "", fmt.Errorf("create WebDAV client: %w", err)
	}

	fileID, err := webdavClient.GetRootFileID()
	if err != nil {
		log.Printf("warning: could not extract fileID for %s: %v", shareURL, err)
		fileID = ""
	}

	relayStaticPub, err := d.relayStaticPubHex()
	if err != nil {
		return "", err
	}

	if err := d.lockShares(ctx); err != nil {
		return "", err
	}
	defer d.unlockShares()
	if d.GetConfig() != cfg {
		return "", validationError{message: "Settings changed. Try again."}
	}
	code, reconnected, err := d.register(ctx, store.SessionEntry{
		ShareURL: shareURL, ShareType: shareType, RelayOnly: relayOnly,
	}, relayStaticPub)
	if err != nil {
		return "", fmt.Errorf("register share: %w", err)
	}

	now := time.Now()
	session := &Session{
		Code:         code,
		ShareURL:     shareURL,
		ShareType:    shareType,
		FileID:       fileID,
		Password:     password,
		ExpiresAt:    now.Add(expiryDuration),
		MaxDownloads: maxDownloads,
		RelayOnly:    relayOnly,
		CreatedAt:    now,
		webdavClient: webdavClient,
		peers:        make(map[string]*peer.Peer),
	}

	if err := d.store.SaveSession(session.Snapshot()); err != nil {
		_ = d.unregisterShare(ctx, code)
		return "", fmt.Errorf("save share: %w", err)
	}
	d.addSession(session, true)

	if reconnected {
		log.Printf("session reclaimed - code: %s", code)
	} else {
		log.Printf("session created - code: %s", code)
	}
	return code, nil
}

func (d *Daemon) createManualImmichSession(ctx context.Context, shareURL string) (string, error) {
	const prefix = "immich://"
	key := strings.TrimPrefix(shareURL, prefix)
	if !strings.HasPrefix(shareURL, prefix) || key == "" {
		return "", validationError{message: "share_url must be immich://KEY for manual Immich shares"}
	}

	if existing := d.GetSession(key); existing != nil && existing.ShareType == "immich" {
		if !existing.ExpiresAt.IsZero() && !existing.ExpiresAt.After(time.Now()) {
			return "", validationError{message: "This Immich link has expired."}
		}
		return existing.Code, nil
	}

	cfg, changed := d.immichSettings()
	if !cfg.Integration("immich").Enabled {
		return "", validationError{message: "Immich is off or not configured."}
	}
	links, err := d.pollImmichShares(ctx, cfg)
	if err != nil {
		return "", err
	}

	var link immich.SharedLink
	found := false
	for _, candidate := range links {
		if candidate.Key == key {
			link, found = candidate, true
			break
		}
	}
	if !found {
		return "", fmt.Errorf("immich share %q not found", key)
	}

	relayStaticPub, err := d.relayStaticPubHex()
	if err != nil {
		return "", err
	}
	if err := d.lockShares(ctx); err != nil {
		return "", err
	}
	defer d.unlockShares()
	if _, current := d.immichSettings(); current != changed {
		return "", validationError{message: "Settings changed. Try again."}
	}
	// The poller may have registered it while we waited.
	if existing := d.GetSession(key); existing != nil {
		return existing.Code, nil
	}
	session, err := d.registerImmichShare(ctx, link, relayStaticPub)
	if err != nil {
		return "", err
	}
	return session.Code, nil
}

// RevokeSession removes a session by code, deregistering it from the
// signaling server and closing all peer connections.
func (d *Daemon) RevokeSession(code string) error {
	_ = d.lockShares(context.Background())
	defer d.unlockShares()

	d.mu.Lock()
	session, ok := d.sessions[code]
	if ok {
		delete(d.sessions, code)
	}
	d.mu.Unlock()
	if !ok {
		return fmt.Errorf("session %s not found", code)
	}

	d.finalizeRemovedSession(session)
	log.Printf("session revoked: %s", code)
	return nil
}

// SetRelayOnly changes the connection mode for new connections to a share.
// The signaling server changes first, and open connections stay as they are.
func (d *Daemon) SetRelayOnly(ctx context.Context, code string, relayOnly bool) error {
	// A closed browser tab must not abandon a change halfway.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), modeChangeTimeout)
	defer cancel()
	if err := d.lockShares(ctx); err != nil {
		return errors.New("another share is being updated, try again in a moment")
	}
	defer d.unlockShares()

	session := d.GetSession(code)
	if session == nil {
		return ErrShareNotFound
	}
	session.mu.Lock()
	closing, unchanged := session.closing, session.RelayOnly == relayOnly && !session.modeUnsettled
	session.mu.Unlock()
	if closing {
		return ErrShareNotFound
	}
	if unchanged {
		return nil
	}
	return d.applyMode(ctx, session, relayOnly)
}

// applyMode must run with the share lock held, so the session cannot be removed meanwhile.
func (d *Daemon) applyMode(ctx context.Context, session *Session, relayOnly bool) error {
	relayStaticPub, err := d.relayStaticPubHex()
	if err != nil {
		return err
	}
	entry := session.Snapshot()
	entry.RelayOnly = relayOnly
	if _, _, err := d.register(ctx, entry, relayStaticPub); err != nil {
		log.Printf("change mode of share %s: %v", session.Code, err)
		// The server may have applied it before the reply was lost.
		session.mu.Lock()
		session.modeUnsettled = true
		session.mu.Unlock()
		return errors.New("the signaling server did not confirm the change")
	}

	session.mu.Lock()
	session.RelayOnly = relayOnly
	session.modeUnsettled = false
	session.mu.Unlock()
	log.Printf("share %s now uses relay_only=%v for new connections", session.Code, relayOnly)
	if err := d.store.UpdateSession(session.Code, func(entry *store.SessionEntry) { entry.RelayOnly = relayOnly }); err != nil {
		log.Printf("persist mode of share %s: %v", session.Code, err)
		return errors.New("the mode changed, but it could not be saved and may be lost when the agent restarts")
	}
	return nil
}

// settleModes sends the agent's mode again for shares whose last change was not confirmed.
func (d *Daemon) settleModes(ctx context.Context) {
	if err := d.lockShares(ctx); err != nil {
		return
	}
	defer d.unlockShares()
	d.retryRemovals(ctx)
	if d.restorePending {
		d.restoreSessions(ctx, false)
	}
	for _, session := range d.ListSessions() {
		session.mu.Lock()
		unsettled, relayOnly := session.modeUnsettled && !session.closing, session.RelayOnly
		session.mu.Unlock()
		if !unsettled {
			continue
		}
		if err := d.applyMode(ctx, session, relayOnly); err != nil {
			return
		}
	}
}

// ListSessions returns all active sessions.
func (d *Daemon) ListSessions() []*Session {
	d.mu.RLock()
	defer d.mu.RUnlock()

	sessions := make([]*Session, 0, len(d.sessions))
	for _, session := range d.sessions {
		sessions = append(sessions, session)
	}
	return sessions
}

// GetSession returns a session by code, or nil if not found.
func (d *Daemon) GetSession(code string) *Session {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.sessions[code]
}

// lockShares serializes changes to the share list, because the signaling client
// accepts only one registration at a time.
func (d *Daemon) lockShares(ctx context.Context) error {
	select {
	case d.shareLock <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *Daemon) unlockShares() { <-d.shareLock }

func (d *Daemon) addSession(session *Session, notify bool) {
	d.mu.Lock()
	d.sessions[session.Code] = session
	d.mu.Unlock()
	if notify && d.OnSessionAdded != nil {
		d.OnSessionAdded(session)
	}
}

func (d *Daemon) finalizeRemovedSession(session *Session) {
	d.closeSessionResources(session)
	if err := d.store.DeleteSession(session.Code); err != nil {
		log.Printf("warning: could not delete session from store: %v", err)
	}
	if err := d.unregisterShare(context.Background(), session.Code); err != nil {
		log.Printf("warning: could not unregister share %s: %v", session.Code, err)
		d.pendingRemoval[session.Code] = true
	}
	if d.OnSessionRemoved != nil {
		d.OnSessionRemoved(session.Code)
	}
}

func (d *Daemon) sendSignal(msg any) {
	_ = d.signaling.Send(context.Background(), msg)
}

func (d *Daemon) handleSignalingMessage(msg signaling.Message) {
	switch msg.Type {
	case "welcome":
		log.Println("agent authenticated with signaling server")
		d.mu.Lock()
		d.signalingConnected = true
		d.authenticatedAt = time.Now()
		d.hasTURN = hasTURNServer(d.signaling.GetICEServers())
		d.mu.Unlock()
	case "knock":
		go d.handleKnock(msg.ConnID, msg.Code)
	case "join", "password_submit":
		go d.authorize(msg)
	case "answer":
		d.handleAnswer(msg.PeerID, msg.SDP)
	case "ice_candidate":
		d.handleICECandidate(msg.PeerID, msg.Candidate)
	case "relay_prepare":
		go d.handleRelayPrepare(msg)
	case "error":
		log.Printf("signaling error: %s", msg.Err)
	}
}

func (d *Daemon) handleKnock(connID, sessionCode string) {
	session := d.GetSession(sessionCode)
	if session == nil {
		log.Printf("knock for unknown session %s", sessionCode)
		return
	}

	cfg := d.GetConfig()
	salt, err := shareauth.Salt(cfg.SharePassword)
	if err != nil {
		d.sendSignal(map[string]any{"type": "auth_failed", "conn_id": connID})
		return
	}
	nonceBytes := make([]byte, 32)
	if _, err := rand.Read(nonceBytes); err != nil {
		log.Printf("generate nonce for session %s: %v", sessionCode, err)
		return
	}
	nonce := hex.EncodeToString(nonceBytes)

	d.noncesMu.Lock()
	now := time.Now()
	for id, entry := range d.nonces {
		if now.After(entry.expiresAt) {
			delete(d.nonces, id)
		}
	}
	d.nonces[connID] = nonceEntry{code: sessionCode, nonce: nonce, expiresAt: now.Add(challengeLifetime)}
	d.noncesMu.Unlock()

	d.sendSignal(map[string]any{
		"type":             "nonce",
		"conn_id":          connID,
		"value":            nonce,
		"has_password":     session.Password != "",
		"agent_salt":       salt,
		"account_required": cfg.RequireAccount,
	})
	log.Printf("nonce sent for session %s conn %s", sessionCode, connID)
}

func (d *Daemon) takeChallenge(connID, code string) (string, bool) {
	d.noncesMu.Lock()
	defer d.noncesMu.Unlock()
	entry, found := d.nonces[connID]
	delete(d.nonces, connID)
	return entry.nonce, found && entry.code == code && time.Now().Before(entry.expiresAt)
}

type sessionResource interface {
	comparable
	Close() error
}

func registerSessionResource[T sessionResource](d *Daemon, session *Session, m *map[string]T, key string, res T) bool {
	var old T
	var hasOld bool
	if !d.withActiveSession(session, func() bool {
		if *m == nil {
			*m = make(map[string]T)
		}
		old, hasOld = (*m)[key]
		(*m)[key] = res
		return true
	}) {
		_ = res.Close()
		return false
	}
	if hasOld && old != res {
		_ = old.Close()
	}
	return true
}

func removeSessionResource[T comparable](session *Session, m *map[string]T, key string, res T) {
	session.mu.Lock()
	if (*m)[key] == res {
		delete(*m, key)
	}
	session.mu.Unlock()
}

// withActiveSession runs fn under d.mu.RLock() and session.mu.Lock() only if
// session is still the current entry for its code, is not closing and has not expired.
func (d *Daemon) withActiveSession(session *Session, fn func() bool) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.sessions[session.Code] != session {
		return false
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.closing || session.expired() {
		return false
	}
	return fn()
}

// wireDirectTransferSession waits for Peer.SetOnOpen, which fires only after
// all three direct lanes are open and the transport v2 handshake has completed.
func (d *Daemon) wireDirectTransferSession(session *Session, peerID string, channels multilane.ChannelSet, isCurrent func() bool) {
	var activateOnce sync.Once
	channels.SetOnOpen(func() {
		activateOnce.Do(func() {
			if isCurrent != nil && !isCurrent() {
				return
			}
			log.Printf("DataChannel lanes ready for peer %s (session %s)", peerID, session.Code)
			d.activateTransferSession(session, peerID, traffic.Direct, channels)
		})
	})
}

func (d *Daemon) activateTransferSession(session *Session, peerID string, route traffic.Route, channels multilane.ChannelSet) {
	var tm *transfer.Manager
	if session.ShareType == "immich" {
		galleryBackend, ok := session.immichClient.(transfer.GalleryBackend)
		if !ok {
			log.Printf("Immich session %s has no gallery transfer backend", session.Code)
			_ = channels.Close()
			return
		}
		tm = transfer.NewGalleryManagerWithQuota(channels, galleryBackend, session.MaxDownloads, session)
	} else {
		tm = transfer.NewManagerWithQuota(channels, session.webdavClient, session.MaxDownloads, session)
	}

	tm.OnDownloadEnded = d.openShare(session, peerID, route)
	tm.OnPayloadSent = func(n int) { d.meter.Add(route, n) }
	tm.OnSessionExpired = func() {
		msg := map[string]any{"type": "session_expired", "session_id": session.Code}
		if route == traffic.Direct && peerID != "" {
			msg["peer_id"] = peerID
		}
		d.sendSignal(msg)
	}
	tm.OnDownloadComplete = func(bytesTransferred int64) {
		newCount := session.Snapshot().Downloads

		if _, err := d.store.IncrementDownloads(session.Code); err != nil {
			log.Printf("warning: could not persist download count: %v", err)
		}
		_ = d.signaling.DownloadComplete(context.Background(), session.Code, bytesTransferred)
		log.Printf("download complete for session %s (count: %d)", session.Code, newCount)
	}

	tm.HandleOpen()
}

// createPeer takes the authorized session, so a share replaced meanwhile gets no offer.
func (d *Daemon) createPeer(connID string, session *Session) {
	sessionCode := session.Code
	log.Printf("browser joined session %s (conn %s) - starting WebRTC handshake", sessionCode, connID)

	iceServers := d.signaling.GetICEServers()
	if len(iceServers) == 0 {
		log.Printf("warning: no ICE servers received, using default STUN")
		iceServers = []webrtc.ICEServer{{URLs: []string{"stun:stun.cloudflare.com:3478"}}}
	}

	newPeer := d.newPeer
	if newPeer == nil {
		newPeer = peer.New
	}
	p, err := newPeer(iceServers, session.Snapshot().RelayOnly)
	if err != nil {
		log.Printf("create peer for session %s: %v", sessionCode, err)
		return
	}

	isCurrent := func() bool {
		return d.withActiveSession(session, func() bool { return session.peers[connID] == p })
	}

	p.SetOnClose(func() {
		log.Printf("peer %s closed (session %s)", connID, sessionCode)
		removeSessionResource(session, &session.peers, connID, p)
	})
	p.SetOnICECandidate(func(init webrtc.ICECandidateInit) {
		if isCurrent() {
			d.sendSignal(map[string]any{
				"type": "ice_candidate", "session_id": sessionCode, "peer_id": connID, "candidate": init,
			})
		}
	})
	d.wireDirectTransferSession(session, connID, p, isCurrent)

	if !registerSessionResource(d, session, &session.peers, connID, p) {
		return
	}

	sdp, err := p.CreateOffer()
	if err != nil {
		log.Printf("create offer for session %s: %v", sessionCode, err)
		removeSessionResource(session, &session.peers, connID, p)
		_ = p.Close()
		return
	}
	if !isCurrent() {
		_ = p.Close()
		return
	}
	d.sendSignal(map[string]any{
		"type": "offer", "session_id": sessionCode, "peer_id": connID, "sdp": sdp,
	})
}

func (d *Daemon) findPeer(peerID string) *peer.Peer {
	d.mu.RLock()
	defer d.mu.RUnlock()
	for _, sess := range d.sessions {
		sess.mu.Lock()
		p := sess.peers[peerID]
		sess.mu.Unlock()
		if p != nil {
			return p
		}
	}
	return nil
}

func (d *Daemon) handleAnswer(peerID, sdp string) {
	p := d.findPeer(peerID)
	if p == nil {
		log.Printf("answer for unknown peer %s", peerID)
		return
	}
	if err := p.SetAnswer(sdp); err != nil {
		log.Printf("set answer for peer %s: %v", peerID, err)
	}
}

func (d *Daemon) handleICECandidate(peerID string, candidate json.RawMessage) {
	p := d.findPeer(peerID)
	if p == nil {
		log.Printf("ICE candidate for unknown peer %s", peerID)
		return
	}
	var init webrtc.ICECandidateInit
	if err := json.Unmarshal(candidate, &init); err != nil {
		log.Printf("parse ICE candidate for peer %s: %v", peerID, err)
		return
	}
	if err := p.AddICECandidate(init); err != nil {
		log.Printf("add ICE candidate for peer %s: %v", peerID, err)
	}
}

func (d *Daemon) handleRelayPrepare(msg signaling.Message) {
	log.Printf("relay_prepare received for session %s sid=%s", msg.Code, msg.SID)

	session := d.GetSession(msg.Code)
	if session == nil || !session.takeRelayAdmission(msg.ConnID) {
		log.Printf("relay_prepare denied for session %s conn %s", msg.Code, msg.ConnID)
		return
	}

	rawPriv, err := d.store.GetRelayStaticPrivateKey()
	if err != nil {
		log.Printf("get relay static key: %v", err)
		return
	}

	relayURL := signaling.RelayWebSocketURL(d.GetConfig().SignalingURL)
	var channel relayTransferChannel
	if d.newRelayChannel != nil {
		channel, err = d.newRelayChannel(relayChannelConfig{
			RelayURL: relayURL, RelayJWT: msg.RelayJWT, StaticPrivate: rawPriv,
		})
	} else {
		channel, err = relaychannel.NewSecureRelayChannel(relaychannel.SecureRelayConfig{
			RelayURL: relayURL, RelayJWT: msg.RelayJWT, StaticPrivate: rawPriv,
		})
	}
	if err != nil {
		log.Printf("new relay channel: %v", err)
		return
	}

	isCurrent := func() bool {
		return d.withActiveSession(session, func() bool { return session.relayChannels[msg.SID] == channel })
	}

	var activateOnce, removeOnce sync.Once
	multilane.InstallHandshakeResponder(channel, func() {
		activateOnce.Do(func() {
			if isCurrent() {
				d.activateTransferSession(session, msg.ConnID, traffic.Relay, channel)
			}
		})
	})
	channel.SetOnClose(func() {
		removeOnce.Do(func() { removeSessionResource(session, &session.relayChannels, msg.SID, channel) })
	})

	if !registerSessionResource(d, session, &session.relayChannels, msg.SID, channel) {
		return
	}

	log.Printf("relay_prepare: starting relay channel for session %s sid=%s", msg.Code, msg.SID)
	if err := channel.Start(context.Background()); err != nil {
		log.Printf("start relay channel sid=%s: %v", msg.SID, err)
		removeSessionResource(session, &session.relayChannels, msg.SID, channel)
		return
	}
	if !isCurrent() {
		_ = channel.Close()
		return
	}
	log.Printf("relay_prepare: relay channel started successfully for session %s sid=%s", msg.Code, msg.SID)
}

func waitWithContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (d *Daemon) markSignalingDisconnected() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	authAt := d.authenticatedAt
	d.signalingConnected = false
	d.authenticatedAt = time.Time{}
	return authAt
}

func (d *Daemon) runSignalingLoop(ctx context.Context) {
	backoff := signaling.NewBackoff()
	waitFn := d.waitReconnect
	if waitFn == nil {
		waitFn = waitWithContext
	}
	stableAfter := d.stableAfter
	if stableAfter <= 0 {
		stableAfter = signalingStableThreshold
	}

	reconnected := false

	for {
		var (
			connCtx    context.Context
			cancelConn context.CancelFunc
			reregDone  chan struct{}
		)
		if reconnected {
			connCtx, cancelConn = context.WithCancel(ctx)
			reregDone = make(chan struct{})
			go func() {
				defer close(reregDone)
				d.reregisterSessions(connCtx)
			}()
		}

		err := d.signaling.Listen(ctx)

		if cancelConn != nil {
			cancelConn()
			<-reregDone
		}
		authAt := d.markSignalingDisconnected()
		if ctx.Err() != nil {
			return
		}

		log.Printf("signaling disconnected: %v", err)
		if !authAt.IsZero() && time.Since(authAt) >= stableAfter {
			backoff.Reset()
		}

		for {
			delay := backoff.Next()
			log.Printf("reconnecting to signaling server in %s", delay.Round(time.Millisecond))
			if waitErr := waitFn(ctx, delay); waitErr != nil {
				return
			}
			dialCtx, dialCancel := context.WithTimeout(ctx, signalingDialTimeout)
			err := d.signaling.Connect(dialCtx)
			dialCancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				log.Printf("signaling reconnect failed: %v", err)
				continue
			}
			reconnected = true
			log.Printf("reconnected to signaling server at %s", d.GetConfig().SignalingURL)
			break
		}
	}
}

func (d *Daemon) reregisterSessions(ctx context.Context) {
	if err := d.lockShares(ctx); err != nil {
		return
	}
	defer d.unlockShares()

	d.retryRemovals(ctx)

	relayStaticPub, err := d.relayStaticPubHex()
	if err != nil {
		log.Printf("warning: %v", err)
	}

	for _, session := range d.ListSessions() {
		if ctx.Err() != nil {
			return
		}
		session.mu.Lock()
		skip := session.closing || session.expired()
		session.mu.Unlock()
		if skip {
			continue
		}
		entry := session.Snapshot()
		code, _, err := d.register(ctx, entry, relayStaticPub)
		if err != nil {
			log.Printf("warning: could not re-register session %s after reconnect: %v", session.Code, err)
			session.mu.Lock()
			session.modeUnsettled = true
			session.mu.Unlock()
			if ctx.Err() != nil {
				return
			}
			// A timeout leaves the server reply ambiguous; reset the socket so the
			// next reconnect starts cleanly instead of cascading mismatched replies.
			if errors.Is(err, context.DeadlineExceeded) {
				if closer, ok := d.signaling.(interface{ Close() }); ok {
					closer.Close()
				}
				return
			}
			continue
		}
		session.mu.Lock()
		session.modeUnsettled = false
		session.mu.Unlock()
		log.Printf("session re-registered after reconnect - code: %s", code)
	}

	if d.restorePending {
		d.restoreSessions(ctx, false)
	}
}

func (d *Daemon) loadSessionsFromStore(ctx context.Context) {
	if d.lockShares(ctx) != nil {
		return
	}
	defer d.unlockShares()
	d.restoreSessions(ctx, true)
}

func (d *Daemon) restoreSessions(ctx context.Context, startup bool) {
	d.restorePending = false
	entries := d.store.ListSessions(true)

	relayStaticPub, err := d.relayStaticPubHex()
	if err != nil {
		log.Printf("warning: %v", err)
	}

	cfg := d.GetConfig()

	for _, entry := range entries {
		if entry.ShareType == "" {
			log.Printf("warning: skipping legacy session %s: missing share_type", entry.Code)
			continue
		}

		integration := cfg.Integration(entry.ShareType)
		if !integration.Enabled {
			if startup {
				d.pendingRemoval[entry.Code] = true
			}
			continue
		}
		// Only a fresh poll can tell whether an album was removed during a pause.
		if d.GetSession(entry.Code) != nil || entry.ShareType == "immich" {
			continue
		}
		if ctx.Err() != nil {
			d.restorePending = true
			break
		}

		session := &Session{
			Name:                entry.Name,
			ShareURL:            entry.ShareURL,
			ShareType:           entry.ShareType,
			FileID:              entry.FileID,
			Password:            entry.Password,
			IsPasswordProtected: entry.IsPasswordProtected,
			ExpiresAt:           entry.ExpiresAt,
			MaxDownloads:        entry.MaxDownloads,
			Downloads:           entry.Downloads,
			Views:               entry.Views,
			RelayOnly:           entry.RelayOnly,
			CreatedAt:           entry.CreatedAt,
			peers:               make(map[string]*peer.Peer),
			relayChannels:       make(map[string]relayTransferChannel),
		}

		webdavClient, err := cloudwebdav.New(entry.ShareType, entry.ShareURL, []string{integration.Host}, entry.Password)
		if err != nil {
			log.Printf("warning: could not create WebDAV client for %s: %v", entry.Code, err)
			continue
		}
		code, reconnected, err := d.register(ctx, entry, relayStaticPub)
		if err != nil {
			d.restorePending = true
			log.Printf("warning: could not re-register session %s: %v", entry.Code, err)
			if errors.Is(err, context.DeadlineExceeded) {
				d.pendingRemoval[entry.Code] = true
				break
			}
			continue
		}
		session.webdavClient = webdavClient
		session.Code = code
		d.addSession(session, !startup)

		state := "loaded"
		if reconnected {
			state = "reconnected"
		}
		log.Printf("%s session %s - code: %s", entry.ShareType, state, code)
	}

	if startup {
		d.retryRemovals(ctx)
	}
}

func (d *Daemon) immichSettings() (*config.Config, <-chan struct{}) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.config, d.pollWake
}

func (d *Daemon) runImmichPoller(ctx context.Context) {
	for ctx.Err() == nil {
		d.mu.Lock()
		cfg, changed := d.config, d.pollWake
		pollCtx, cancel := context.WithCancel(ctx)
		d.pollCancel = cancel
		d.mu.Unlock()
		var next <-chan time.Time
		if cfg.Integration("immich").Enabled {
			err := d.syncImmichShares(pollCtx)
			d.mu.Lock()
			if pollCtx.Err() == nil {
				d.immichStatus = "Connected"
				if err != nil {
					d.immichStatus = "Sync failed. Check Immich and signaling."
					log.Print("Immich sync failed")
				}
			}
			d.mu.Unlock()
			interval := time.Duration(cfg.ImmichPollInterval) * time.Second
			if interval <= 0 {
				interval = 30 * time.Second
			}
			next = time.After(interval)
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-next:
		}
	}
}

func (d *Daemon) IntegrationStatus(id string) string {
	if id != "immich" {
		for _, entry := range d.store.ListSessions(true) {
			if entry.ShareType == id && d.GetSession(entry.Code) == nil {
				return "Some links are unavailable. Check the host and signaling."
			}
		}
		return "On"
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.immichStatus
}

func (d *Daemon) syncImmichShares(ctx context.Context) error {
	cfg, changed := d.immichSettings()
	if !cfg.Integration("immich").Enabled {
		return nil
	}
	links, err := d.pollImmichShares(ctx, cfg)
	if err != nil {
		return err
	}
	relayStaticPub, err := d.relayStaticPubHex()
	if err != nil {
		return err
	}

	active := make(map[string]immich.SharedLink, len(links))
	now := time.Now()
	for _, link := range links {
		if link.Key != "" && strings.EqualFold(link.Type, "ALBUM") && (link.ExpiresAt.IsZero() || link.ExpiresAt.After(now)) {
			active[link.Key] = link
		}
	}

	if err := d.lockShares(ctx); err != nil {
		return err
	}
	defer d.unlockShares()

	// A poll from before a pause must not apply even after a quick resume.
	if _, current := d.immichSettings(); current != changed || ctx.Err() != nil {
		return nil
	}
	var removed []*Session
	d.mu.RLock()
	for code, session := range d.sessions {
		if session.ShareType == "immich" {
			if link, ok := active[code]; !ok || !link.ExpiresAt.Equal(session.ExpiresAt) || link.IsPasswordProtected() != session.IsPasswordProtected {
				removed = append(removed, session)
			}
		}
	}
	d.mu.RUnlock()

	for _, session := range removed {
		d.closeSessionResourcesWithError(session, "share has been removed")
		if err := d.unregisterShare(ctx, session.Code); err != nil {
			return err
		}
		// A share with a new expiry or password is registered again below from its stored entry.
		if _, replaced := active[session.Code]; !replaced {
			if err := d.store.DeleteSession(session.Code); err != nil {
				return err
			}
		}
		d.mu.Lock()
		if d.sessions[session.Code] == session {
			delete(d.sessions, session.Code)
		}
		d.mu.Unlock()
		if d.OnSessionRemoved != nil {
			d.OnSessionRemoved(session.Code)
		}
	}
	// Links deleted while the agent was down or paused are stored but not loaded.
	for _, entry := range d.store.ListSessions(false) {
		if _, ok := active[entry.Code]; ok || entry.ShareType != "immich" {
			continue
		}
		if err := d.unregisterShare(ctx, entry.Code); err != nil {
			return err
		}
		if err := d.store.DeleteSession(entry.Code); err != nil {
			return err
		}
	}
	var syncErr error
	for code, link := range active {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if session := d.GetSession(code); session != nil {
			if session.ShareType != "immich" {
				syncErr = errors.New("share code belongs to another integration")
				continue
			}
			d.updateShareName(session, link.Album)
			continue
		}
		if _, err := d.registerImmichShare(ctx, link, relayStaticPub); err != nil {
			syncErr = err
			if errors.Is(err, context.DeadlineExceeded) {
				break
			}
		}
	}
	return syncErr
}

func immichConfig(cfg *config.Config, shareKey string) immich.Config {
	return immich.Config{
		BaseURL:     cfg.ImmichURL,
		AllowedHost: cfg.ImmichAllowedHost,
		APIKey:      cfg.ImmichAPIKey,
		ShareKey:    shareKey,
	}
}

func (d *Daemon) pollImmichShares(ctx context.Context, cfg *config.Config) ([]immich.SharedLink, error) {
	var (
		poller immichPoller
		err    error
	)
	if d.newImmichPoller != nil {
		poller, err = d.newImmichPoller()
	} else {
		poller, err = immich.New(immichConfig(cfg, ""))
	}
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	links, err := poller.PollShares(ctx)
	if err != nil {
		return nil, errors.New("could not read Immich shares")
	}
	return links, nil
}

// updateShareName follows an album rename. The signaling server never stores the
// name, so nothing is registered again.
func (d *Daemon) updateShareName(session *Session, album *immich.Album) {
	if album == nil {
		return
	}
	session.mu.Lock()
	renamed := session.Name != album.Name
	session.Name = album.Name
	session.mu.Unlock()
	if !renamed {
		return
	}
	if err := d.store.UpdateSession(session.Code, func(entry *store.SessionEntry) { entry.Name = album.Name }); err != nil {
		log.Printf("warning: could not persist share name: %v", err)
	}
}

// register sends one registration and waits for its reply.
func (d *Daemon) register(ctx context.Context, entry store.SessionEntry, relayStaticPub string) (string, bool, error) {
	// A lost reply must not hold the share lock forever.
	ctx, cancel := context.WithTimeout(ctx, registerTimeout)
	defer cancel()

	var (
		code        string
		reconnected bool
		err         error
	)
	if entry.ShareType == "immich" {
		reg, ok := d.signaling.(shareOptionRegistrar)
		if !ok {
			return "", false, fmt.Errorf("signaling client does not support option registration")
		}
		code, reconnected, err = reg.RegisterShareWithOptions(ctx, signaling.RegisterShareOptions{
			ExpiresAt:           entry.ExpiresAt,
			ShareURL:            entry.ShareURL,
			PreferredCode:       entry.Code,
			ShareType:           "immich",
			IsPasswordProtected: entry.IsPasswordProtected,
			RelayOnly:           entry.RelayOnly,
			RelayStaticPub:      relayStaticPub,
		})
	} else {
		code, reconnected, err = d.signaling.RegisterShare(ctx, entry.ShareURL, entry.Code, entry.RelayOnly, relayStaticPub)
	}
	if err != nil {
		return "", false, err
	}
	// The late reply to a timed-out request can arrive as the answer to this one.
	if entry.Code != "" && code != entry.Code {
		return "", false, fmt.Errorf("signaling server answered for share %s instead of %s", code, entry.Code)
	}
	if entry.Code == "" && d.store.GetSession(code) != nil {
		return "", false, fmt.Errorf("signaling server answered for existing share %s", code)
	}
	return code, reconnected, nil
}

func (d *Daemon) registerImmichShare(ctx context.Context, link immich.SharedLink, relayStaticPub string) (*Session, error) {
	if !link.ExpiresAt.IsZero() && !link.ExpiresAt.After(time.Now()) {
		return nil, validationError{message: "This Immich link has expired."}
	}
	session := &Session{
		Code:                link.Key,
		ShareURL:            "immich://" + link.Key,
		ShareType:           "immich",
		ExpiresAt:           link.ExpiresAt,
		IsPasswordProtected: link.IsPasswordProtected(),
		RelayOnly:           d.GetConfig().DefaultRelayOnly,
		CreatedAt:           time.Now(),
		peers:               make(map[string]*peer.Peer),
		relayChannels:       make(map[string]relayTransferChannel),
	}
	if link.Album != nil {
		session.Name = link.Album.Name
	}
	// A stored entry means this share was registered before, so keep its choices and counts.
	if previous := d.store.GetSession(link.Key); previous != nil {
		if previous.ShareType != "immich" {
			return nil, errors.New("share code belongs to another integration")
		}
		session.RelayOnly = previous.RelayOnly
		session.Downloads = previous.Downloads
		session.Views = previous.Views
		session.CreatedAt = previous.CreatedAt
	}
	entry := session.Snapshot()
	log.Printf("registering Immich share %s (relay_only=%v, password_protected=%v)", link.Key, entry.RelayOnly, entry.IsPasswordProtected)

	if _, _, err := d.register(ctx, entry, relayStaticPub); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			d.pendingRemoval[entry.Code] = true
		}
		return nil, err
	}
	client, err := d.newImmichClient(session.Code)
	if err != nil {
		_ = d.unregisterShare(ctx, session.Code)
		return nil, err
	}
	session.immichClient = client
	if err := d.store.SaveSession(entry); err != nil {
		if d.unregisterShare(ctx, session.Code) != nil {
			d.pendingRemoval[session.Code] = true
		}
		return nil, err
	}
	d.addSession(session, true)
	return session, nil
}

func (d *Daemon) unregisterShare(ctx context.Context, code string) error {
	ctx, cancel := context.WithTimeout(ctx, registerTimeout)
	defer cancel()
	if unreg, ok := d.signaling.(shareUnregistrar); ok {
		return unreg.UnregisterShare(ctx, code)
	}
	return d.signaling.Send(ctx, map[string]string{"type": "unregister_share", "code": code})
}

func (d *Daemon) newImmichClient(code string) (immichAuthenticator, error) {
	client, err := immich.New(immichConfig(d.GetConfig(), code))
	if err != nil {
		return nil, err
	}
	return immichTransferAdapter{client: client}, nil
}

func (d *Daemon) relayStaticPubHex() (string, error) {
	priv, err := d.store.GetRelayStaticPrivateKey()
	if err != nil {
		return "", fmt.Errorf("get relay static key: %w", err)
	}
	pub, err := RelayStaticPubHex(priv)
	if err != nil {
		return "", fmt.Errorf("derive relay static public key: %w", err)
	}
	return pub, nil
}

func (d *Daemon) closeSessionResources(session *Session) {
	d.closeSessionResourcesWithError(session, "")
}

func (d *Daemon) closeSessionResourcesWithError(session *Session, message string) {
	session.mu.Lock()
	session.closing = true
	// Detach maps before closing so synchronous close callbacks can safely reenter.
	peers := session.peers
	relays := session.relayChannels
	session.peers = make(map[string]*peer.Peer)
	session.relayChannels = make(map[string]relayTransferChannel)
	session.mu.Unlock()

	if message != "" {
		msg, err := json.Marshal(map[string]string{"type": "error", "scope": "connection", "message": message})
		if err != nil {
			log.Printf("marshal session close error: %v", err)
		} else {
			// A stalled recipient must not hold the share lock.
			stalled := time.AfterFunc(notifyTimeout, func() {
				for _, channel := range relays {
					go channel.Close()
				}
			})
			for sid, channel := range relays {
				control := channel.Endpoint(multilane.LaneControl)
				if control == nil {
					log.Printf("notify relay channel %s before close: missing control lane", sid)
					continue
				}
				if err := control.SendText(string(msg)); err != nil {
					log.Printf("notify relay channel %s before close: %v", sid, err)
				}
			}
			stalled.Stop()
		}
	}
	for peerID, peerConn := range peers {
		if err := peerConn.Close(); err != nil {
			log.Printf("close peer %s: %v", peerID, err)
		}
	}
	for sid, channel := range relays {
		if err := channel.Close(); err != nil {
			log.Printf("close relay channel %s: %v", sid, err)
		}
	}
}

func runEvery(ctx context.Context, interval time.Duration, fn func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			fn()
		}
	}
}

func (d *Daemon) pruneExpiredSessions() {
	_ = d.lockShares(context.Background())
	defer d.unlockShares()

	now := time.Now()
	var expired []*Session
	d.mu.Lock()
	for code, session := range d.sessions {
		if session.ShareType != "immich" && !session.ExpiresAt.IsZero() && session.ExpiresAt.Before(now) {
			delete(d.sessions, code)
			expired = append(expired, session)
		}
	}
	d.mu.Unlock()

	for _, session := range expired {
		log.Printf("session %s expired at %s", session.Code, session.ExpiresAt)
		d.finalizeRemovedSession(session)
	}
	for _, entry := range d.store.ListSessions(false) {
		if !entry.ExpiresAt.IsZero() && !entry.ExpiresAt.After(now) && d.GetSession(entry.Code) == nil {
			if err := d.store.DeleteSession(entry.Code); err != nil {
				log.Printf("prune paused share: %v", err)
			}
		}
	}
}

// IsConnected returns whether the daemon has authenticated with the signaling server.
func (d *Daemon) IsConnected() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.signalingConnected
}

// HasTURN returns whether TURN servers are available.
func (d *Daemon) HasTURN() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.hasTURN
}

// GetConfig returns the current configuration.
func (d *Daemon) GetConfig() *config.Config {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.config
}

// GetUptime returns the duration since the daemon started.
func (d *Daemon) GetUptime() time.Duration { return time.Since(d.startTime) }

// Traffic returns the current send rate and 30-day totals.
func (d *Daemon) Traffic() traffic.Snapshot { return d.meter.Snapshot() }

// GetConfigPath returns the path to the config file on disk.
func (d *Daemon) GetConfigPath() string {
	if mgr, ok := d.configMgr.(*config.Manager); ok {
		return mgr.FilePath()
	}
	return ""
}

func hasTURNServer(servers []webrtc.ICEServer) bool {
	for _, server := range servers {
		for _, url := range server.URLs {
			if strings.HasPrefix(url, "turn:") || strings.HasPrefix(url, "turns:") {
				return true
			}
		}
	}
	return false
}

// RelayStaticPubHex derives the hex-encoded X25519 public key from the raw private key bytes.
func RelayStaticPubHex(rawPrivateKey []byte) (string, error) {
	priv, err := ecdh.X25519().NewPrivateKey(rawPrivateKey)
	if err != nil {
		return "", fmt.Errorf("import relay static key: %w", err)
	}
	return hex.EncodeToString(priv.PublicKey().Bytes()), nil
}
