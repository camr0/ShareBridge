package directwt

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/quicvarint"
	"github.com/stretchr/testify/require"
)

func TestGenerateSelfSignedCert(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	tlsCert, der, hash, err := generateSelfSignedCert(now, []net.IP{net.IPv4(192, 168, 1, 20)})
	require.NoError(t, err)
	require.Len(t, tlsCert.Certificate, 1)
	require.Equal(t, der, tlsCert.Certificate[0])

	parsed, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	pub, ok := parsed.PublicKey.(*ecdsa.PublicKey)
	require.True(t, ok, "expected ECDSA public key")
	require.Equal(t, elliptic.P256(), pub.Curve)

	// WebTransport serverCertificateHashes requires total validity <= 14 days.
	require.Equal(t, now.Add(-time.Hour), parsed.NotBefore)
	require.Equal(t, now.Add(10*24*time.Hour), parsed.NotAfter)
	require.LessOrEqual(t, parsed.NotAfter.Sub(parsed.NotBefore), 14*24*time.Hour)
	require.Equal(t, x509.KeyUsageDigitalSignature, parsed.KeyUsage)
	require.Equal(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, parsed.ExtKeyUsage)

	expectedHash := sha256.Sum256(der)
	require.Equal(t, expectedHash, hash)

	srv := &Server{certSHA256: hash}
	b64 := srv.CertSHA256Base64()
	decoded, err := base64.StdEncoding.DecodeString(b64)
	require.NoError(t, err)
	require.Len(t, decoded, 32)
	require.Equal(t, expectedHash[:], decoded)
}

func TestCollectCandidateURLs(t *testing.T) {
	ifaces := []ifaceInfo{
		{Name: "lo0", Flags: net.FlagUp | net.FlagLoopback, IPs: []net.IP{net.IPv4(127, 0, 0, 1), net.ParseIP("::1")}},
		{Name: "docker0", Flags: net.FlagUp, IPs: []net.IP{net.IPv4(172, 17, 0, 1)}},
		{Name: "br-1234abcd", Flags: net.FlagUp, IPs: []net.IP{net.IPv4(172, 18, 0, 1)}},
		{Name: "veth9988", Flags: net.FlagUp, IPs: []net.IP{net.IPv4(172, 19, 0, 2)}},
		{Name: "virbr0", Flags: net.FlagUp, IPs: []net.IP{net.IPv4(192, 168, 122, 1)}},
		{Name: "cni0", Flags: net.FlagUp, IPs: []net.IP{net.IPv4(10, 244, 0, 1)}},
		{Name: "flannel.1", Flags: net.FlagUp, IPs: []net.IP{net.IPv4(10, 244, 1, 0)}},
		{Name: "cali1234", Flags: net.FlagUp, IPs: []net.IP{net.IPv4(10, 244, 2, 1)}},
		{Name: "kube-ipvs0", Flags: net.FlagUp, IPs: []net.IP{net.IPv4(10, 96, 0, 1)}},
		{Name: "podman0", Flags: net.FlagUp, IPs: []net.IP{net.IPv4(10, 88, 0, 1)}},
		{Name: "DOCKER1", Flags: net.FlagUp, IPs: []net.IP{net.IPv4(172, 20, 0, 1)}},
		{Name: "eth-down", Flags: 0, IPs: []net.IP{net.IPv4(192, 168, 99, 99)}},
		{Name: "en0", Flags: net.FlagUp, IPs: []net.IP{
			net.IPv4(169, 254, 10, 20), // link-local, must skip
			net.IPv4(224, 0, 0, 1),     // multicast, must skip
			net.IPv4(0, 0, 0, 0),       // unspecified, must skip
			net.ParseIP("2001:db8::1"), // IPv6, must skip
			net.IPv4(192, 168, 1, 42),
		}},
		{Name: "en1", Flags: net.FlagUp, IPs: []net.IP{
			net.IPv4(192, 168, 1, 42), // duplicate, must deduplicate
			net.IPv4(10, 0, 0, 7),
		}},
	}

	urlsNoLoop, _ := collectCandidateURLs(ifaces, 4433, false)
	require.Equal(t, []string{
		"https://192.168.1.42:4433/sb-wt",
		"https://10.0.0.7:4433/sb-wt",
	}, urlsNoLoop)

	urlsWithLoop, _ := collectCandidateURLs(ifaces, 4433, true)
	require.Equal(t, []string{
		"https://127.0.0.1:4433/sb-wt",
		"https://192.168.1.42:4433/sb-wt",
		"https://10.0.0.7:4433/sb-wt",
	}, urlsWithLoop)
}

func TestTokenRegistryConstantTimeAndUnregister(t *testing.T) {
	var fakeHash [32]byte
	for i := range fakeHash {
		fakeHash[i] = byte(i + 1)
	}
	s := &Server{
		certSHA256: fakeHash,
		urls:       []string{"https://127.0.0.1:5000/sb-wt"},
		pending:    make(map[uint64]*pendingEntry),
		sessions:   make(map[*Session]struct{}),
	}

	called1 := false
	called2 := false
	offer1, unreg1 := s.Register(func(*Session) { called1 = true })
	offer2, unreg2 := s.Register(func(*Session) { called2 = true })
	defer unreg2()

	require.Len(t, offer1.Token, 64)
	require.Len(t, offer2.Token, 64)
	require.NotEqual(t, offer1.Token, offer2.Token)
	require.Equal(t, s.CertSHA256Base64(), offer1.CertSHA256)
	require.Equal(t, []string{"https://127.0.0.1:5000/sb-wt"}, offer1.URLs)

	tok1, err := hex.DecodeString(offer1.Token)
	require.NoError(t, err)
	require.Len(t, tok1, 32)
	tok2, err := hex.DecodeString(offer2.Token)
	require.NoError(t, err)
	require.Len(t, tok2, 32)

	// Invalid length & wrong token must not match.
	_, ok := s.matchToken(tok1[:31])
	require.False(t, ok)
	wrong := make([]byte, 32)
	_, ok = s.matchToken(wrong)
	require.False(t, ok)

	// Unregister removes token 1 (and is idempotent).
	unreg1()
	unreg1()
	_, ok = s.matchToken(tok1)
	require.False(t, ok)

	// Token 2 matches once and is consumed (single-use).
	fn, ok := s.matchToken(tok2)
	require.True(t, ok)
	require.NotNil(t, fn)
	fn(nil)
	require.False(t, called1)
	require.True(t, called2)

	_, ok = s.matchToken(tok2)
	require.False(t, ok, "token must be single-use")
}

func TestHTTP3AndWTBulkFraming(t *testing.T) {
	// Verify SETTINGS control stream encoding.
	settings := encodeH3ServerSettings()
	br := bufio.NewReader(bytes.NewReader(settings))
	stype, err := quicvarint.Read(br)
	require.NoError(t, err)
	require.Equal(t, h3StreamControl, stype)
	ftype, err := quicvarint.Read(br)
	require.NoError(t, err)
	require.Equal(t, h3FrameSettings, ftype)
	flen, err := quicvarint.Read(br)
	require.NoError(t, err)
	payload := make([]byte, flen)
	_, err = io.ReadFull(br, payload)
	require.NoError(t, err)

	pbr := bufio.NewReader(bytes.NewReader(payload))
	gotSettings := make(map[uint64]uint64)
	for {
		k, kerr := quicvarint.Read(pbr)
		if kerr == io.EOF {
			break
		}
		require.NoError(t, kerr)
		v, verr := quicvarint.Read(pbr)
		require.NoError(t, verr)
		gotSettings[k] = v
	}
	require.Equal(t, map[uint64]uint64{
		0x08:       1,
		0x33:       1,
		0x2b603742: 1,
		0xc671706a: 1,
		0xffd277:   1,
	}, gotSettings)

	// Verify HEADERS reader accepts 0x01 and rejects non-HEADERS or oversized frames.
	var validHdr []byte
	validHdr = quicvarint.Append(validHdr, h3FrameHeaders)
	validHdr = quicvarint.Append(validHdr, 4)
	validHdr = append(validHdr, 0x00, 0x00, 0xd1, 0xd7)
	require.NoError(t, readH3ConnectHeaders(bufio.NewReader(bytes.NewReader(validHdr))))

	var wrongType []byte
	wrongType = quicvarint.Append(wrongType, 0x00)
	wrongType = quicvarint.Append(wrongType, 0)
	require.Error(t, readH3ConnectHeaders(bufio.NewReader(bytes.NewReader(wrongType))))

	var oversized []byte
	oversized = quicvarint.Append(oversized, h3FrameHeaders)
	oversized = quicvarint.Append(oversized, maxH3HeadersLen+1)
	require.Error(t, readH3ConnectHeaders(bufio.NewReader(bytes.NewReader(oversized))))

	// Verify :status 200 response frame.
	resp := encodeH3Status200()
	require.Equal(t, []byte{0x01, 0x03, 0x00, 0x00, 0xd9}, resp)

	// Verify WebTransport bulk stream header encoding.
	const connectID uint64 = 4
	const opID uint64 = 0x0102030405060708
	bulkHdr := encodeWTBulkStreamHeader(connectID, opID)
	bbr := bufio.NewReader(bytes.NewReader(bulkHdr))
	wtType, err := quicvarint.Read(bbr)
	require.NoError(t, err)
	require.Equal(t, wtUniStreamType, wtType)
	wtSID, err := quicvarint.Read(bbr)
	require.NoError(t, err)
	require.Equal(t, connectID, wtSID)
	var sb [BulkHeaderSize]byte
	_, err = io.ReadFull(bbr, sb[:])
	require.NoError(t, err)
	require.Equal(t, BulkStreamMagic, sb[0])
	require.Equal(t, BulkStreamVersion, sb[1])
	require.Equal(t, opID, binary.BigEndian.Uint64(sb[2:10]))
}

// memPacketNet routes UDP datagrams in-memory between PacketConn endpoints so
// full QUIC/HTTP3/WebTransport handshake & auth tests run hermetically inside
// sandboxes without OS network syscalls.
type memPacketNet struct {
	mu    sync.RWMutex
	conns map[string]*memPacketConn
}

type memPacket struct {
	data []byte
	from net.Addr
}

type memPacketConn struct {
	net  *memPacketNet
	addr *net.UDPAddr
	rx   chan memPacket

	mu       sync.Mutex
	closed   bool
	closedCh chan struct{}
}

func newMemPacketNet() *memPacketNet {
	return &memPacketNet{conns: make(map[string]*memPacketConn)}
}

func (n *memPacketNet) listen(port int) *memPacketConn {
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}
	c := &memPacketConn{
		net:      n,
		addr:     addr,
		rx:       make(chan memPacket, 1024),
		closedCh: make(chan struct{}),
	}
	n.mu.Lock()
	n.conns[addr.String()] = c
	n.mu.Unlock()
	return c
}

func (c *memPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	select {
	case pkt := <-c.rx:
		n := copy(p, pkt.data)
		return n, pkt.from, nil
	case <-c.closedCh:
		return 0, nil, net.ErrClosed
	}
}

func (c *memPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return 0, net.ErrClosed
	}
	c.net.mu.RLock()
	dst := c.net.conns[addr.String()]
	c.net.mu.RUnlock()
	if dst == nil {
		return len(p), nil
	}
	cp := append([]byte(nil), p...)
	select {
	case dst.rx <- memPacket{data: cp, from: c.addr}:
	case <-dst.closedCh:
	default:
	}
	return len(p), nil
}

func (c *memPacketConn) Close() error {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.closedCh)
	}
	c.mu.Unlock()
	c.net.mu.Lock()
	delete(c.net.conns, c.addr.String())
	c.net.mu.Unlock()
	return nil
}

func (c *memPacketConn) LocalAddr() net.Addr              { return c.addr }
func (c *memPacketConn) SetDeadline(time.Time) error      { return nil }
func (c *memPacketConn) SetReadDeadline(time.Time) error  { return nil }
func (c *memPacketConn) SetWriteDeadline(time.Time) error { return nil }

// TestInMemoryQUICAuthAndBulkStream exercises the real QUIC/HTTP3/WebTransport
// handshake, token authentication, unauthorized rejection, and bulk stream
// transfer over an in-memory PacketConn (zero OS UDP syscalls, sandbox-safe).
func TestInMemoryQUICAuthAndBulkStream(t *testing.T) {
	pnet := newMemPacketNet()
	srvPC := pnet.listen(4433)
	srv, err := newServerWithPacketConn(
		srvPC,
		4433,
		[]string{fmt.Sprintf("https://127.0.0.1:%d/sb-wt", 4433)},
		[]net.IP{net.IPv4(127, 0, 0, 1)},
	)
	require.NoError(t, err)
	defer srv.Close()
	srv.authTimeout = 2 * time.Second

	require.Equal(t, []string{"https://127.0.0.1:4433/sb-wt"}, srv.URLs())

	previousPin := srv.CertSHA256Base64()
	srv.renewAt = time.Now().Add(-time.Hour)
	sessCh := make(chan *Session, 1)
	offer, unreg := srv.Register(func(sess *Session) {
		sessCh <- sess
	})
	defer unreg()

	require.NotEqual(t, previousPin, offer.CertSHA256)
	rawToken, err := hex.DecodeString(offer.Token)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dial := func(clientPort int) (*quic.Conn, *quic.Stream, *memPacketConn) {
		cliPC := pnet.listen(clientPort)
		conn, derr := quic.Dial(ctx, cliPC, srvPC.LocalAddr(), &tls.Config{
			ServerName:         "127.0.0.1",
			InsecureSkipVerify: true,
			NextProtos:         []string{"h3"},
		}, &quic.Config{
			EnableDatagrams:         true,
			InitialPacketSize:       1252,
			DisablePathMTUDiscovery: true,
		})
		require.NoError(t, derr)
		pin := sha256.Sum256(conn.ConnectionState().TLS.PeerCertificates[0].Raw)
		require.Equal(t, offer.CertSHA256, base64.StdEncoding.EncodeToString(pin[:]))

		// Open client H3 control + QPACK + GREASE streams (as Chrome does).
		for _, st := range []uint64{h3StreamControl, h3StreamQPACKEncoder, h3StreamQPACKDecoder, 0x21} {
			us, uerr := conn.OpenUniStreamSync(ctx)
			require.NoError(t, uerr)
			_, werr := us.Write(quicvarint.Append(nil, st))
			require.NoError(t, werr)
		}

		// Open extended CONNECT bidi stream and send HEADERS frame.
		req, serr := conn.OpenStreamSync(ctx)
		require.NoError(t, serr)
		var hdr []byte
		hdr = quicvarint.Append(hdr, h3FrameHeaders)
		hdr = quicvarint.Append(hdr, 2)
		hdr = append(hdr, 0x00, 0x00)
		_, werr := req.Write(hdr)
		require.NoError(t, werr)

		// Read server 200 HEADERS response.
		rbr := bufio.NewReader(req)
		ft, rerr := quicvarint.Read(rbr)
		require.NoError(t, rerr)
		require.Equal(t, h3FrameHeaders, ft)
		fl, rerr := quicvarint.Read(rbr)
		require.NoError(t, rerr)
		respPayload := make([]byte, fl)
		_, rerr = io.ReadFull(rbr, respPayload)
		require.NoError(t, rerr)
		require.Equal(t, []byte{0x00, 0x00, 0xd9}, respPayload)
		return conn, req, cliPC
	}

	// 1. Unauthorized token must close connection immediately.
	badConn, badReq, badPC := dial(50001)
	defer badPC.Close()
	badAuth, err := badConn.OpenUniStreamSync(ctx)
	require.NoError(t, err)
	var badBuf []byte
	badBuf = quicvarint.Append(badBuf, wtUniStreamType)
	badBuf = quicvarint.Append(badBuf, uint64(badReq.StreamID()))
	badBuf = append(badBuf, bytes.Repeat([]byte{0xaa}, 32)...)
	_, err = badAuth.Write(badBuf)
	require.NoError(t, err)
	_ = badAuth.Close()

	select {
	case <-badConn.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("expected unauthorized connection to be closed by server")
	}

	// 2. Valid token authenticates and delivers a server-initiated bulk stream.
	goodConn, goodReq, goodPC := dial(50002)
	defer goodPC.Close()
	defer goodConn.CloseWithError(0, "test done")

	goodAuth, err := goodConn.OpenUniStreamSync(ctx)
	require.NoError(t, err)
	var goodBuf []byte
	goodBuf = quicvarint.Append(goodBuf, wtUniStreamType)
	goodBuf = quicvarint.Append(goodBuf, uint64(goodReq.StreamID()))
	goodBuf = append(goodBuf, rawToken...)
	_, err = goodAuth.Write(goodBuf)
	require.NoError(t, err)
	require.NoError(t, goodAuth.Close())

	var sess *Session
	select {
	case sess = <-sessCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for authenticated WebTransport session")
	}
	require.True(t, sess.IsOpen())

	const testOpID uint64 = 42
	wantPayload := bytes.Repeat([]byte("ShareBridgeWT!"), 1024)

	bulkWriter, err := sess.OpenBulkStream(ctx, testOpID)
	require.NoError(t, err)
	_, err = bulkWriter.Write(wantPayload)
	require.NoError(t, err)
	require.NoError(t, bulkWriter.Close())

	// Accept server uni streams on client side, skipping H3 control & QPACK streams.
	var gotPayload []byte
	for {
		us, aerr := goodConn.AcceptUniStream(ctx)
		require.NoError(t, aerr)
		ubr := bufio.NewReader(us)
		st, rerr := quicvarint.Read(ubr)
		require.NoError(t, rerr)
		if st != wtUniStreamType {
			continue
		}
		sid, rerr := quicvarint.Read(ubr)
		require.NoError(t, rerr)
		require.Equal(t, uint64(goodReq.StreamID()), sid)

		var sbHdr [BulkHeaderSize]byte
		_, rerr = io.ReadFull(ubr, sbHdr[:])
		require.NoError(t, rerr)
		require.Equal(t, BulkStreamMagic, sbHdr[0])
		require.Equal(t, BulkStreamVersion, sbHdr[1])
		require.Equal(t, testOpID, binary.BigEndian.Uint64(sbHdr[2:10]))

		gotPayload, rerr = io.ReadAll(ubr)
		require.NoError(t, rerr)
		break
	}
	require.Equal(t, wantPayload, gotPayload)

	require.NoError(t, sess.Close())
	require.False(t, sess.IsOpen())
}
