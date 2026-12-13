package directwt

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/quicvarint"
)

const (
	// HTTP/3 stream and frame types used by WebTransport over HTTP/3.
	h3StreamControl      uint64 = 0x00
	h3StreamQPACKEncoder uint64 = 0x02
	h3StreamQPACKDecoder uint64 = 0x03
	wtUniStreamType      uint64 = 0x54

	h3FrameHeaders  uint64 = 0x01
	h3FrameSettings uint64 = 0x04

	// ShareBridge WebTransport bulk stream header: [0x14][0x01][uint64 BE opID].
	BulkStreamMagic   byte = 0x14
	BulkStreamVersion byte = 0x01
	BulkHeaderSize         = 10

	maxH3HeadersLen    = 64 * 1024
	defaultAuthTimeout = 3 * time.Second
	socketBufferBytes  = 16 << 20 // 16 MiB
)

var virtualInterfacePrefixes = []string{
	"docker",
	"br-",
	"veth",
	"virbr",
	"cni",
	"flannel",
	"cali",
	"kube",
	"podman",
}

// ServerOptions configures a direct WebTransport (HTTP/3 QUIC) server.
type ServerOptions struct {
	ListenAddr      string // default ":0"
	IncludeLoopback bool
}

// OfferInfo is advertised to a browser over the authenticated WebRTC control
// channel so it can dial the direct WebTransport server and prove possession
// of the single-use token.
type OfferInfo struct {
	URLs       []string `json:"urls"`
	CertSHA256 string   `json:"cert_sha256"`
	Token      string   `json:"token"`
}

type pendingEntry struct {
	id      uint64
	token   [32]byte
	onReady func(*Session)
}

// Server accepts direct HTTP/3 WebTransport connections over QUIC and matches
// them to registered WebRTC peers via constant-time 32-byte token auth.
type Server struct {
	packetConn net.PacketConn
	listener   *quic.Listener
	cert       *tls.Certificate
	renewAt    time.Time
	sanIPs     []net.IP
	certSHA256 [32]byte
	urls       []string
	port       int

	ctx    context.Context
	cancel context.CancelFunc

	authTimeout time.Duration

	mu        sync.Mutex
	closed    bool
	nextRegID uint64
	pending   map[uint64]*pendingEntry
	sessions  map[*Session]struct{}

	closeOnce sync.Once
	wg        sync.WaitGroup
}

// Session represents one authenticated WebTransport session with a browser.
type Session struct {
	conn            *quic.Conn
	connectStreamID uint64
	reqStream       *quic.Stream
	controlStreams  []*quic.SendStream
	onClose         func(*Session)

	closed    atomic.Bool
	closeOnce sync.Once
}

// NewServer starts a minimal HTTP/3 + WebTransport QUIC server with a fresh
// 10-day self-signed ECDSA P-256 certificate.
func NewServer(opts ServerOptions) (*Server, error) {
	listenAddr := opts.ListenAddr
	if listenAddr == "" {
		listenAddr = ":0"
	}

	udpAddr, err := net.ResolveUDPAddr("udp4", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("resolve udp addr %q: %w", listenAddr, err)
	}
	udpConn, err := net.ListenUDP("udp4", udpAddr)
	if err != nil {
		return nil, fmt.Errorf("listen udp4 %q: %w", listenAddr, err)
	}
	_ = udpConn.SetReadBuffer(socketBufferBytes)
	_ = udpConn.SetWriteBuffer(socketBufferBytes)

	boundAddr := udpConn.LocalAddr().(*net.UDPAddr)
	port := boundAddr.Port

	var urls []string
	var sanIPs []net.IP
	boundIP := boundAddr.IP.To4()
	if boundIP != nil && !boundIP.IsUnspecified() {
		urls = []string{fmt.Sprintf("https://%s:%d/sb-wt", boundIP.String(), port)}
		sanIPs = []net.IP{boundIP}
	} else {
		urls, sanIPs = discoverLocalURLs(port, opts.IncludeLoopback)
	}

	return newServerWithPacketConn(udpConn, port, urls, sanIPs)
}

func newServerWithPacketConn(pc net.PacketConn, port int, urls []string, sanIPs []net.IP) (*Server, error) {
	now := time.Now()
	cert, _, certHash, err := generateSelfSignedCert(now, sanIPs)
	if err != nil {
		_ = pc.Close()
		return nil, fmt.Errorf("generate cert: %w", err)
	}

	s := &Server{cert: &cert, certSHA256: certHash, sanIPs: sanIPs, renewAt: now.Add(9 * 24 * time.Hour)}
	tlsConf := &tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.cert, nil
		},
		NextProtos: []string{"h3"},
	}
	qconf := &quic.Config{
		EnableDatagrams:            true,
		MaxIdleTimeout:             60 * time.Second,
		InitialStreamReceiveWindow: 4 << 20,
		MaxStreamReceiveWindow:     16 << 20,
		MaxConnectionReceiveWindow: 32 << 20,
	}

	ln, err := quic.Listen(pc, tlsConf, qconf)
	if err != nil {
		_ = pc.Close()
		return nil, fmt.Errorf("quic listen: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	s.packetConn = pc
	s.listener = ln
	s.urls = urls
	s.port = port
	s.ctx, s.cancel = ctx, cancel
	s.authTimeout = defaultAuthTimeout
	s.pending = make(map[uint64]*pendingEntry)
	s.sessions = make(map[*Session]struct{})

	s.wg.Add(1)
	go s.acceptLoop()
	return s, nil
}

// CertSHA256Base64 returns the standard base64 encoding of the server
// certificate's 32-byte SHA-256 DER digest.
func (s *Server) CertSHA256Base64() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return base64.StdEncoding.EncodeToString(s.certSHA256[:])
}

// URLs returns a copy of the server's candidate WebTransport URLs.
func (s *Server) URLs() []string {
	return append([]string(nil), s.urls...)
}

// Port returns the bound UDP port.
func (s *Server) Port() int {
	return s.port
}

// Register allocates a fresh single-use 32-byte authentication token and
// registers onReady to be invoked when a browser authenticates with that token.
func (s *Server) Register(onReady func(*Session)) (OfferInfo, func()) {
	var rawToken [32]byte
	if _, err := io.ReadFull(rand.Reader, rawToken[:]); err != nil {
		panic(fmt.Sprintf("directwt: crypto/rand failed: %v", err))
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return OfferInfo{}, func() {}
	}
	// Rotate before advertising a pin. Established QUIC connections keep
	// their original TLS sessions. A failed refresh leaves WebRTC available.
	if now := time.Now(); !s.renewAt.IsZero() && !now.Before(s.renewAt) {
		cert, _, hash, err := generateSelfSignedCert(now, s.sanIPs)
		if err != nil {
			s.mu.Unlock()
			return OfferInfo{}, func() {}
		}
		s.cert, s.certSHA256 = &cert, hash
		s.renewAt = now.Add(9 * 24 * time.Hour)
	}
	s.nextRegID++
	id := s.nextRegID
	s.pending[id] = &pendingEntry{
		id:      id,
		token:   rawToken,
		onReady: onReady,
	}
	s.mu.Unlock()

	info := OfferInfo{
		URLs:       append([]string(nil), s.urls...),
		CertSHA256: s.CertSHA256Base64(),
		Token:      hex.EncodeToString(rawToken[:]),
	}
	unregister := func() {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
	}
	return info, unregister
}

// matchToken performs a constant-time scan over all pending tokens and
// atomically consumes the matching registration if found.
func (s *Server) matchToken(candidate []byte) (func(*Session), bool) {
	if len(candidate) != 32 {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || len(s.pending) == 0 {
		return nil, false
	}
	var matchedID uint64
	var matchedFn func(*Session)
	found := false
	for id, entry := range s.pending {
		if subtle.ConstantTimeCompare(entry.token[:], candidate) == 1 {
			matchedID = id
			matchedFn = entry.onReady
			found = true
		}
	}
	if !found {
		return nil, false
	}
	delete(s.pending, matchedID)
	return matchedFn, true
}

// Close shuts down the listener, UDP socket, and all active sessions.
func (s *Server) Close() error {
	var firstErr error
	s.closeOnce.Do(func() {
		s.cancel()

		s.mu.Lock()
		s.closed = true
		clear(s.pending)
		sessions := make([]*Session, 0, len(s.sessions))
		for sess := range s.sessions {
			sessions = append(sessions, sess)
		}
		clear(s.sessions)
		s.mu.Unlock()

		for _, sess := range sessions {
			_ = sess.Close()
		}
		if err := s.listener.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		if err := s.packetConn.Close(); err != nil && !errors.Is(err, net.ErrClosed) && firstErr == nil {
			firstErr = err
		}
		s.wg.Wait()
	})
	return firstErr
}

func (s *Server) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept(s.ctx)
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func(c *quic.Conn) {
			defer s.wg.Done()
			s.handleConn(c)
		}(conn)
	}
}

func (s *Server) handleConn(conn *quic.Conn) {
	authDur := s.authTimeout
	if authDur <= 0 {
		authDur = defaultAuthTimeout
	}
	handshakeCtx, cancelHandshake := context.WithTimeout(s.ctx, authDur)
	defer cancelHandshake()

	// 1. Open HTTP/3 control uni stream (0x00) and write SETTINGS frame (0x04).
	ctrl, err := conn.OpenUniStreamSync(handshakeCtx)
	if err != nil {
		_ = conn.CloseWithError(0x100, "control stream failed")
		return
	}
	if _, err := ctrl.Write(encodeH3ServerSettings()); err != nil {
		_ = conn.CloseWithError(0x100, "write settings failed")
		return
	}

	// 2. Open empty QPACK encoder (0x02) and decoder (0x03) uni streams.
	controlStreams := []*quic.SendStream{ctrl}
	for _, stype := range []uint64{h3StreamQPACKEncoder, h3StreamQPACKDecoder} {
		qs, qerr := conn.OpenUniStreamSync(handshakeCtx)
		if qerr != nil {
			_ = conn.CloseWithError(0x100, "qpack stream failed")
			return
		}
		if _, werr := qs.Write(quicvarint.Append(nil, stype)); werr != nil {
			_ = conn.CloseWithError(0x100, "write qpack stream failed")
			return
		}
		controlStreams = append(controlStreams, qs)
	}

	// 3. Accept browser's extended CONNECT bidi stream and respond :status 200.
	reqStream, err := conn.AcceptStream(handshakeCtx)
	if err != nil {
		_ = conn.CloseWithError(0x100, "accept connect failed")
		return
	}
	_ = reqStream.SetReadDeadline(time.Now().Add(authDur))
	br := bufio.NewReader(reqStream)
	if err := readH3ConnectHeaders(br); err != nil {
		_ = conn.CloseWithError(0x100, "invalid connect headers")
		return
	}
	_ = reqStream.SetReadDeadline(time.Time{})

	if _, err := reqStream.Write(encodeH3Status200()); err != nil {
		_ = conn.CloseWithError(0x100, "write 200 failed")
		return
	}

	connectStreamID := uint64(reqStream.StreamID())

	// 4. Auth phase (3-second deadline): accept client uni streams, drain H3
	// control/QPACK/GREASE streams in background, and await a WebTransport uni
	// stream (0x54 + sessionID + 32-byte raw token).
	authDeadline := time.Now().Add(authDur)
	authCtx, cancelAuth := context.WithDeadline(s.ctx, authDeadline)
	defer cancelAuth()

	type authResult struct {
		token [32]byte
		err   error
	}
	authCh := make(chan authResult, 1)
	sendAuthResult := func(res authResult) {
		select {
		case authCh <- res:
		default:
		}
	}

	authLoopDone := make(chan struct{})
	go func() {
		defer close(authLoopDone)
		for {
			us, uerr := conn.AcceptUniStream(authCtx)
			if uerr != nil {
				sendAuthResult(authResult{err: uerr})
				return
			}
			go func(stream *quic.ReceiveStream) {
				_ = stream.SetReadDeadline(authDeadline)
				sbr := bufio.NewReader(stream)
				stype, rerr := quicvarint.Read(sbr)
				if rerr != nil {
					return
				}
				if stype != wtUniStreamType {
					// Drain HTTP/3 control (0x00), QPACK (0x02/0x03), or GREASE streams.
					_ = stream.SetReadDeadline(time.Time{})
					_, _ = io.Copy(io.Discard, sbr)
					return
				}
				sid, rerr := quicvarint.Read(sbr)
				if rerr != nil || sid != connectStreamID {
					sendAuthResult(authResult{err: errors.New("webtransport session id mismatch")})
					return
				}
				var tok [32]byte
				if _, rerr := io.ReadFull(sbr, tok[:]); rerr != nil {
					sendAuthResult(authResult{err: rerr})
					return
				}
				sendAuthResult(authResult{token: tok})
				_ = stream.SetReadDeadline(time.Time{})
				_, _ = io.Copy(io.Discard, sbr)
			}(us)
		}
	}()

	var res authResult
	select {
	case res = <-authCh:
	case <-authCtx.Done():
		_ = conn.CloseWithError(0x100, "auth timeout")
		return
	}
	if res.err != nil {
		_ = conn.CloseWithError(0x100, "auth failed")
		return
	}

	onReady, ok := s.matchToken(res.token[:])
	if !ok {
		_ = conn.CloseWithError(0x100, "unauthorized")
		return
	}
	cancelAuth()
	<-authLoopDone

	sess := &Session{
		conn:            conn,
		connectStreamID: connectStreamID,
		reqStream:       reqStream,
		controlStreams:  controlStreams,
		onClose: func(closedSess *Session) {
			s.mu.Lock()
			delete(s.sessions, closedSess)
			s.mu.Unlock()
		},
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = sess.Close()
		return
	}
	s.sessions[sess] = struct{}{}
	s.mu.Unlock()

	// Continue draining any additional client uni streams after auth succeeds.
	go func() {
		for {
			us, uerr := conn.AcceptUniStream(conn.Context())
			if uerr != nil {
				return
			}
			go func(r io.Reader) { _, _ = io.Copy(io.Discard, r) }(us)
		}
	}()

	// Keep reqStream open until sess.Close() or peer closes the WT session.
	go func() {
		_, _ = io.Copy(io.Discard, br)
		_ = sess.Close()
	}()

	if onReady != nil {
		onReady(sess)
	}
}

// OpenBulkStream opens a server-initiated WebTransport unidirectional stream
// and writes the WebTransport stream header (0x54 + sessionID) followed by the
// 10-byte ShareBridge bulk stream header ([0x14][0x01][uint64 BE operationID]).
func (s *Session) OpenBulkStream(ctx context.Context, operationID uint64) (io.WriteCloser, error) {
	if !s.IsOpen() {
		return nil, errors.New("webtransport session closed")
	}
	uni, err := s.conn.OpenUniStreamSync(ctx)
	if err != nil {
		return nil, fmt.Errorf("open wt uni stream: %w", err)
	}
	hdr := encodeWTBulkStreamHeader(s.connectStreamID, operationID)
	if _, err := uni.Write(hdr); err != nil {
		uni.CancelWrite(0)
		return nil, fmt.Errorf("write wt bulk header: %w", err)
	}
	return uni, nil
}

// IsOpen reports whether the WebTransport session and underlying QUIC
// connection are still active.
func (s *Session) IsOpen() bool {
	if s == nil || s.closed.Load() {
		return false
	}
	return s.conn.Context().Err() == nil
}

// Close closes the WebTransport CONNECT stream and underlying QUIC connection.
func (s *Session) Close() error {
	if s == nil {
		return nil
	}
	var closeErr error
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		if s.onClose != nil {
			s.onClose(s)
		}
		if s.reqStream != nil {
			_ = s.reqStream.Close()
		}
		if s.conn != nil {
			closeErr = s.conn.CloseWithError(0, "session closed")
		}
	})
	return closeErr
}

// --- HTTP/3 & WebTransport framing helpers ---

func encodeH3ServerSettings() []byte {
	var payload []byte
	for _, kv := range [][2]uint64{
		{0x08, 1},       // SETTINGS_ENABLE_CONNECT_PROTOCOL (RFC 9220)
		{0x33, 1},       // SETTINGS_H3_DATAGRAM (RFC 9297)
		{0x2b603742, 1}, // SETTINGS_ENABLE_WEBTRANSPORT (draft-02)
		{0xc671706a, 1}, // SETTINGS_WEBTRANSPORT_MAX_SESSIONS (draft-07+)
		{0xffd277, 1},   // SETTINGS_H3_DATAGRAM_DRAFT00
	} {
		payload = quicvarint.Append(payload, kv[0])
		payload = quicvarint.Append(payload, kv[1])
	}
	var out []byte
	out = quicvarint.Append(out, h3StreamControl)
	out = quicvarint.Append(out, h3FrameSettings)
	out = quicvarint.Append(out, uint64(len(payload)))
	out = append(out, payload...)
	return out
}

func readH3ConnectHeaders(br *bufio.Reader) error {
	ftype, err := quicvarint.Read(br)
	if err != nil {
		return fmt.Errorf("read frame type: %w", err)
	}
	flen, err := quicvarint.Read(br)
	if err != nil {
		return fmt.Errorf("read frame len: %w", err)
	}
	if ftype != h3FrameHeaders {
		return fmt.Errorf("expected HEADERS frame (1), got %d", ftype)
	}
	if flen > maxH3HeadersLen {
		return fmt.Errorf("headers frame too large: %d", flen)
	}
	if _, err := io.CopyN(io.Discard, br, int64(flen)); err != nil {
		return fmt.Errorf("read headers payload: %w", err)
	}
	return nil
}

func encodeH3Status200() []byte {
	// QPACK static table index 25 (:status: 200) -> 0x00, 0x00, 0xd9.
	hdrPayload := []byte{0x00, 0x00, 0xd9}
	var resp []byte
	resp = quicvarint.Append(resp, h3FrameHeaders)
	resp = quicvarint.Append(resp, uint64(len(hdrPayload)))
	resp = append(resp, hdrPayload...)
	return resp
}

func encodeWTBulkStreamHeader(connectStreamID, operationID uint64) []byte {
	hdr := make([]byte, 0, 16+BulkHeaderSize)
	hdr = quicvarint.Append(hdr, wtUniStreamType)
	hdr = quicvarint.Append(hdr, connectStreamID)
	var sb [BulkHeaderSize]byte
	sb[0] = BulkStreamMagic
	sb[1] = BulkStreamVersion
	binary.BigEndian.PutUint64(sb[2:10], operationID)
	hdr = append(hdr, sb[:]...)
	return hdr
}

// --- Self-signed 10-day ECDSA P-256 cert ---

func generateSelfSignedCert(now time.Time, extraIPs []net.IP) (tls.Certificate, []byte, [32]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, [32]byte{}, err
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return tls.Certificate{}, nil, [32]byte{}, err
	}
	if serial.Sign() == 0 {
		serial = big.NewInt(1)
	}

	ips := []net.IP{net.IPv4(127, 0, 0, 1)}
	seen := map[string]struct{}{"127.0.0.1": {}}
	for _, ip := range extraIPs {
		if ip4 := ip.To4(); ip4 != nil {
			k := ip4.String()
			if _, ok := seen[k]; !ok {
				seen[k] = struct{}{}
				ips = append(ips, ip4)
			}
		}
	}

	// WebTransport serverCertificateHashes requires ECDSA and validity <= 14 days.
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "sharebridge-directwt"},
		IPAddresses:  ips,
		DNSNames:     []string{"localhost"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(10 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, nil, [32]byte{}, err
	}
	sum := sha256.Sum256(der)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, der, sum, nil
}

// --- Interface discovery & URL filtering ---

type ifaceInfo struct {
	Name  string
	Flags net.Flags
	IPs   []net.IP
}

func isVirtualInterface(name string) bool {
	lower := strings.ToLower(name)
	for _, prefix := range virtualInterfacePrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func discoverLocalURLs(port int, includeLoopback bool) ([]string, []net.IP) {
	sysIfaces, err := net.Interfaces()
	if err != nil {
		if includeLoopback {
			return []string{fmt.Sprintf("https://127.0.0.1:%d/sb-wt", port)}, []net.IP{net.IPv4(127, 0, 0, 1)}
		}
		return nil, nil
	}
	infos := make([]ifaceInfo, 0, len(sysIfaces))
	for _, iface := range sysIfaces {
		addrs, aerr := iface.Addrs()
		if aerr != nil {
			continue
		}
		var ips []net.IP
		for _, a := range addrs {
			switch v := a.(type) {
			case *net.IPNet:
				ips = append(ips, v.IP)
			case *net.IPAddr:
				ips = append(ips, v.IP)
			}
		}
		infos = append(infos, ifaceInfo{
			Name:  iface.Name,
			Flags: iface.Flags,
			IPs:   ips,
		})
	}
	return collectCandidateURLs(infos, port, includeLoopback)
}

func collectCandidateURLs(ifaces []ifaceInfo, port int, includeLoopback bool) ([]string, []net.IP) {
	seen := make(map[string]struct{})
	var urls []string
	var ips []net.IP

	addIP := func(ip net.IP) {
		ip4 := ip.To4()
		if ip4 == nil || ip4.IsUnspecified() || ip4.IsMulticast() || ip4.IsLinkLocalUnicast() {
			return
		}
		if ip4.IsLoopback() && !includeLoopback {
			return
		}
		key := ip4.String()
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		ips = append(ips, ip4)
		urls = append(urls, fmt.Sprintf("https://%s:%d/sb-wt", key, port))
	}

	// Place 127.0.0.1 first when IncludeLoopback is enabled.
	if includeLoopback {
		addIP(net.IPv4(127, 0, 0, 1))
	}

	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		if isVirtualInterface(iface.Name) {
			continue
		}
		for _, ip := range iface.IPs {
			addIP(ip)
		}
	}
	return urls, ips
}
