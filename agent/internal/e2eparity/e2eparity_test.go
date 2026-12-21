//go:build e2eparity

package e2eparity

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/coder/websocket"
	"sharebridge/agent/internal/directwt"
	"sharebridge/agent/internal/multilane"
	"sharebridge/agent/internal/peer"
	"sharebridge/agent/internal/relaychannel"
	"sharebridge/agent/internal/transfer"
)

func init() {
	_ = mime.AddExtensionType(".js", "text/javascript; charset=utf-8")
	_ = mime.AddExtensionType(".mjs", "text/javascript; charset=utf-8")
}

const relayWSReadLimit = 10 * 1024 * 1024

type browserDoneResult struct {
	OK            bool    `json:"ok"`
	Intact        bool    `json:"intact"`
	Code          string  `json:"code"`
	SHA1          string  `json:"sha1"`
	ReceivedBytes int64   `json:"received_bytes"`
	WrittenBytes  int64   `json:"written_bytes"`
	WriterClosed  bool    `json:"writer_closed"`
	Secs          float64 `json:"secs"`
	Error         string  `json:"error"`
}

type relaySummary struct {
	Mode           string  `json:"mode"`
	SizeMB         float64 `json:"size_mb"`
	Secs           float64 `json:"secs"`
	Mbps           float64 `json:"mbps"`
	Intact         bool    `json:"intact"`
	SHA1           string  `json:"sha1"`
	ChromeCPUPerGB float64 `json:"chrome_cpu_per_gb"`
	GoCPUPerGB     float64 `json:"go_cpu_per_gb"`
}

type directSummary struct {
	Mode           string  `json:"mode"`
	RTTMs          float64 `json:"rtt_ms"`
	RateMbps       float64 `json:"rate_mbps"`
	QueueKB        float64 `json:"queue_kb"`
	Loss           float64 `json:"loss"`
	SizeMB         float64 `json:"size_mb"`
	Secs           float64 `json:"secs"`
	Mbps           float64 `json:"mbps"`
	Intact         bool    `json:"intact"`
	SHA1           string  `json:"sha1"`
	ChromeCPUPerGB float64 `json:"chrome_cpu_per_gb"`
	GoCPUPerGB     float64 `json:"go_cpu_per_gb"`
	TailDrops      int64   `json:"tail_drops"`
	LossDrops      int64   `json:"loss_drops"`
	LateFracGt5ms  float64 `json:"late_frac_gt5ms"`
}

func envFloat(key string, def float64) float64 {
	raw, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return def
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return def
	}
	return v
}

func envString(key, def string) string {
	raw, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return def
	}
	return strings.TrimSpace(raw)
}

func e2eSizeBytes() (sizeMB float64, sizeBytes int64) {
	sizeMB = envFloat("E2E_SIZE_MB", 100)
	if sizeMB <= 0 {
		sizeMB = 100
	}
	sizeBytes = int64(sizeMB * 1024 * 1024)
	return sizeMB, sizeBytes
}

func e2eTimeout() time.Duration {
	secs := envFloat("E2E_TIMEOUT_SEC", 300)
	if secs <= 0 {
		secs = 300
	}
	return time.Duration(secs * float64(time.Second))
}

func findWebDir(t *testing.T) string {
	t.Helper()
	var candidates []string
	if envDir := strings.TrimSpace(os.Getenv("E2E_WEB_DIR")); envDir != "" {
		candidates = append(candidates, envDir)
	}
	if _, file, _, ok := runtime.Caller(0); ok {
		candidates = append(candidates, filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "..", "signaling-server", "web")))
	}
	candidates = append(candidates,
		filepath.Clean(filepath.Join("..", "..", "..", "signaling-server", "web")),
		filepath.Clean(filepath.Join("..", "signaling-server", "web")),
		filepath.Clean(filepath.Join("signaling-server", "web")),
	)
	for _, dir := range candidates {
		if info, err := os.Stat(filepath.Join(dir, "src", "secureRelayChannel.js")); err == nil && !info.IsDir() {
			return dir
		}
	}
	t.Fatalf("could not locate signaling-server/web directory (checked %v)", candidates)
	return ""
}

// relayBridge is a minimal in-process WebSocket relay bridge matching
// signaling-server/internal/handler/relay_ws.go.
type relayBridge struct {
	agentToken   string
	browserToken string

	mu          sync.Mutex
	agentConn   *websocket.Conn
	browserConn *websocket.Conn
	paired      chan struct{}
	pairOnce    sync.Once
	done        chan struct{}
	doneOnce    sync.Once
}

func newRelayBridge(agentToken, browserToken string) *relayBridge {
	return &relayBridge{
		agentToken:   agentToken,
		browserToken: browserToken,
		paired:       make(chan struct{}),
		done:         make(chan struct{}),
	}
}

func (b *relayBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(relayWSReadLimit)

	helloCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	_, payload, err := conn.Read(helloCtx)
	cancel()
	if err != nil {
		_ = conn.Close(websocket.StatusPolicyViolation, "hello read error")
		return
	}
	var hello struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(payload, &hello); err != nil {
		_ = conn.Close(websocket.StatusPolicyViolation, "invalid relay hello")
		return
	}

	var isFirst bool
	b.mu.Lock()
	switch hello.Token {
	case b.agentToken:
		b.agentConn = conn
		isFirst = b.browserConn == nil
	case b.browserToken:
		b.browserConn = conn
		isFirst = b.agentConn == nil
	default:
		b.mu.Unlock()
		_ = conn.Close(websocket.StatusPolicyViolation, "invalid relay token")
		return
	}
	bothReady := b.agentConn != nil && b.browserConn != nil
	b.mu.Unlock()

	if bothReady {
		b.pairOnce.Do(func() { close(b.paired) })
	}

	if !isFirst {
		b.mu.Lock()
		agent := b.agentConn
		browser := b.browserConn
		b.mu.Unlock()
		b.proxyPair(context.Background(), agent, browser)
		return
	}

	select {
	case <-b.paired:
	case <-r.Context().Done():
		b.closeAll()
		return
	}
	<-b.done
}

func (b *relayBridge) proxyPair(ctx context.Context, left, right *websocket.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	forward := func(src, dst *websocket.Conn) {
		defer wg.Done()
		for {
			typ, data, err := src.Read(ctx)
			if err != nil {
				b.closeAll()
				return
			}
			if err := dst.Write(ctx, typ, data); err != nil {
				b.closeAll()
				return
			}
		}
	}
	go forward(left, right)
	go forward(right, left)
	wg.Wait()
}

func (b *relayBridge) closeAll() {
	b.doneOnce.Do(func() {
		b.mu.Lock()
		a := b.agentConn
		br := b.browserConn
		b.mu.Unlock()
		if a != nil {
			_ = a.Close(websocket.StatusNormalClosure, "")
		}
		if br != nil {
			_ = br.Close(websocket.StatusNormalClosure, "")
		}
		close(b.done)
	})
}

func waitForBrowserDone(
	t *testing.T,
	ctx context.Context,
	b *browserSession,
	doneCh <-chan browserDoneResult,
	extraErrCh <-chan error,
) browserDoneResult {
	t.Helper()
	poll := time.NewTicker(250 * time.Millisecond)
	defer poll.Stop()

	for {
		select {
		case res := <-doneCh:
			return res
		case err := <-extraErrCh:
			if err != nil {
				t.Fatalf("transport error: %v (browser errors: %v)", err, readBrowserErrors(b))
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for transfer completion: %v (browser errors: %v)", ctx.Err(), readBrowserErrors(b))
		case <-poll.C:
			var res browserDoneResult
			var hasResult bool
			if err := chromedp.Run(b.ctx, chromedp.Evaluate(`Boolean(window.__e2eResult)`, &hasResult)); err != nil {
				t.Fatalf("browser poll failed: %v", err)
			}
			if hasResult {
				if err := chromedp.Run(b.ctx, chromedp.Evaluate(`window.__e2eResult`, &res)); err != nil {
					t.Fatalf("read browser result failed: %v", err)
				}
				return res
			}
		}
	}
}

func readBrowserErrors(b *browserSession) []string {
	if b == nil {
		return nil
	}
	var errs []string
	_ = chromedp.Run(b.ctx, chromedp.Evaluate(`window.__e2eErrors || []`, &errs))
	return errs
}

func verifyBrowserResult(t *testing.T, res browserDoneResult, storage *memStorage, b *browserSession) {
	t.Helper()
	if !res.OK || !res.Intact {
		t.Fatalf("transfer failed: ok=%v intact=%v code=%q sha1=%q wantSha1=%q received=%d written=%d closed=%v err=%q browserErrors=%v",
			res.OK, res.Intact, res.Code, res.SHA1, storage.sha1Hex, res.ReceivedBytes, res.WrittenBytes, res.WriterClosed, res.Error, readBrowserErrors(b))
	}
	if !strings.EqualFold(res.SHA1, storage.sha1Hex) {
		t.Fatalf("sha1 mismatch: got %q want %q", res.SHA1, storage.sha1Hex)
	}
	if res.ReceivedBytes != storage.size || res.WrittenBytes != storage.size {
		t.Fatalf("byte count mismatch: received=%d written=%d want=%d", res.ReceivedBytes, res.WrittenBytes, storage.size)
	}
	if !res.WriterClosed {
		t.Fatalf("writer was not closed")
	}
	if res.Secs <= 0 {
		t.Fatalf("invalid elapsed secs: %v", res.Secs)
	}
}

func TestE2ERelayLoopback(t *testing.T) {
	sizeMB, sizeBytes := e2eSizeBytes()
	webDir := findWebDir(t)

	ctx, cancel := context.WithTimeout(context.Background(), e2eTimeout())
	defer cancel()

	staticPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate X25519 static key: %v", err)
	}
	staticPubHex := hex.EncodeToString(staticPriv.PublicKey().Bytes())

	const (
		agentToken   = "e2e-agent-token"
		browserToken = "e2e-browser-token"
	)

	var (
		b              *browserSession
		cpuMu          sync.Mutex
		cpuStarted     bool
		goCPUStart     float64
		chromeCPUStart float64
	)
	snapshotCPUStart := func() {
		cpuMu.Lock()
		defer cpuMu.Unlock()
		if cpuStarted {
			return
		}
		cpuStarted = true
		goCPUStart = selfCPUSeconds()
		chromeCPUStart = b.chromeCPUSeconds()
	}

	storage := newMemStorage(sizeBytes, snapshotCPUStart)
	bridge := newRelayBridge(agentToken, browserToken)
	defer bridge.closeAll()

	doneCh := make(chan browserDoneResult, 1)

	mux := http.NewServeMux()
	mux.Handle("/ws/relay", bridge)
	mux.HandleFunc("/bench-relay.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(benchRelayHTML))
	})
	mux.HandleFunc("/bench-common.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write([]byte(benchCommonJS))
	})
	mux.HandleFunc("/config", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"browser_token":  browserToken,
			"static_pub_hex": staticPubHex,
			"expected_sha1":  storage.sha1Hex,
			"size_bytes":     storage.size,
		})
	})
	mux.HandleFunc("/activate-transfer", func(w http.ResponseWriter, r *http.Request) {
		snapshotCPUStart()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/done", func(w http.ResponseWriter, r *http.Request) {
		var res browserDoneResult
		if err := json.NewDecoder(r.Body).Decode(&res); err == nil {
			select {
			case doneCh <- res:
			default:
			}
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.Handle("/", http.FileServer(http.Dir(webDir)))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen http: %v", err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	baseURL := "http://" + ln.Addr().String()
	wsRelayURL := "ws://" + ln.Addr().String() + "/ws/relay"

	rc, err := relaychannel.NewSecureRelayChannel(relaychannel.SecureRelayConfig{
		RelayURL:      wsRelayURL,
		RelayJWT:      agentToken,
		StaticPrivate: staticPriv.Bytes(),
	})
	if err != nil {
		t.Fatalf("NewSecureRelayChannel: %v", err)
	}
	defer func() { _ = rc.Close() }()

	multilane.InstallHandshakeResponder(rc, func() {
		tm := transfer.NewManager(rc, storage, 0)
		tm.HandleOpen()
	})

	startErrCh := make(chan error, 1)
	go func() {
		if err := rc.Start(ctx); err != nil {
			startErrCh <- fmt.Errorf("relay Start: %w", err)
		}
	}()

	b, err = startBrowser(ctx)
	if err != nil {
		t.Fatalf("startBrowser: %v", err)
	}
	defer b.close()

	if err := chromedp.Run(b.ctx, chromedp.Navigate(baseURL+"/bench-relay.html")); err != nil {
		t.Fatalf("navigate browser: %v", err)
	}

	res := waitForBrowserDone(t, ctx, b, doneCh, startErrCh)
	goCPUEnd := selfCPUSeconds()
	chromeCPUEnd := b.chromeCPUSeconds()

	verifyBrowserResult(t, res, storage, b)

	cpuMu.Lock()
	gStart, cStart := goCPUStart, chromeCPUStart
	cpuMu.Unlock()

	gb := float64(sizeBytes) / float64(1<<30)
	goCPU := max(0.0, goCPUEnd-gStart)
	chromeCPU := max(0.0, chromeCPUEnd-cStart)
	mbps := float64(sizeBytes) * 8.0 / res.Secs / 1e6

	summary := relaySummary{
		Mode:           "relay",
		SizeMB:         sizeMB,
		Secs:           res.Secs,
		Mbps:           mbps,
		Intact:         res.Intact,
		SHA1:           res.SHA1,
		ChromeCPUPerGB: chromeCPU / gb,
		GoCPUPerGB:     goCPU / gb,
	}
	line, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	fmt.Println(string(line))
}

func TestE2EDirectLoopback(t *testing.T) {
	runDirectParityTest(t, false, false, shimConfig{})
}

func TestE2EDirectWebTransportLoopback(t *testing.T) {
	runDirectParityTest(t, false, true, shimConfig{})
}

func TestE2EDirectShaped(t *testing.T) {
	cfg := shimConfig{
		RateMbps:  envFloat("E2E_RATE_MBPS", 100),
		QueueKB:   envFloat("E2E_QUEUE_KB", 256),
		RTTMs:     envFloat("E2E_RTT_MS", 50),
		LossModel: envString("E2E_LOSS_MODEL", "bernoulli"),
		Loss:      envFloat("E2E_LOSS", 0),
		GEBurst:   envFloat("E2E_GE_BURST", 4),
	}
	runDirectParityTest(t, true, false, cfg)
}

func runDirectParityTest(t *testing.T, shaped bool, enableWT bool, shimCfg shimConfig) {
	t.Helper()
	sizeMB, sizeBytes := e2eSizeBytes()
	webDir := findWebDir(t)
	striped := envString("E2E_STRIPED", "1") != "0"

	ctx, cancel := context.WithTimeout(context.Background(), e2eTimeout())
	defer cancel()

	var (
		b              *browserSession
		shim           *ShimLink
		primaryFlow    *ShimFlow
		auxFlowMu      sync.Mutex
		auxFlows       = make(map[int]*ShimFlow)
		cpuMu          sync.Mutex
		cpuStarted     bool
		goCPUStart     float64
		chromeCPUStart float64
	)

	activateTransfer := func() {
		cpuMu.Lock()
		defer cpuMu.Unlock()
		if cpuStarted {
			return
		}
		cpuStarted = true
		if shim != nil {
			shim.ActivateTransfer()
		}
		goCPUStart = selfCPUSeconds()
		chromeCPUStart = b.chromeCPUSeconds()
	}

	storage := newMemStorage(sizeBytes, activateTransfer)

	peerOpts := peer.NewOptions{
		IncludeLoopback: true,
	}
	if enableWT {
		wtSrv, err := directwt.NewServer(directwt.ServerOptions{
			ListenAddr:      "127.0.0.1:0",
			IncludeLoopback: true,
		})
		if err != nil {
			t.Fatalf("directwt.NewServer: %v", err)
		}
		defer func() { _ = wtSrv.Close() }()
		peerOpts.WebTransportServer = wtSrv
	}
	if shaped {
		var err error
		shim, err = newShimLink(shimCfg)
		if err != nil {
			t.Fatalf("newShimLink: %v", err)
		}
		defer func() { _ = shim.Close() }()

		primaryFlow, err = shim.NewFlow()
		if err != nil {
			t.Fatalf("shim.NewFlow (primary): %v", err)
		}

		peerOpts.OnAuxOffer = func(stripeID int, sdp string) (string, error) {
			flow, err := shim.NewFlow()
			if err != nil {
				return "", fmt.Errorf("shim.NewFlow (stripe %d): %w", stripeID, err)
			}
			rewritten, origIP, goPort, err := rewriteHostCandidate(sdp, flow.Addr().Port)
			if err != nil {
				return "", fmt.Errorf("rewrite aux offer %d: %w", stripeID, err)
			}
			flow.SetPeerA(&net.UDPAddr{IP: net.ParseIP(origIP).To4(), Port: goPort})
			auxFlowMu.Lock()
			auxFlows[stripeID] = flow
			auxFlowMu.Unlock()
			return rewritten, nil
		}
		peerOpts.OnAuxAnswer = func(stripeID int, sdp string) (string, error) {
			auxFlowMu.Lock()
			flow := auxFlows[stripeID]
			auxFlowMu.Unlock()
			if flow == nil {
				return "", fmt.Errorf("no shim flow registered for aux stripe %d", stripeID)
			}
			rewritten, _, _, err := rewriteHostCandidate(sdp, flow.Addr().Port)
			if err != nil {
				return "", fmt.Errorf("rewrite aux answer %d: %w", stripeID, err)
			}
			return rewritten, nil
		}
	}

	p, err := peer.NewWithOptions(nil, false, peerOpts)
	if err != nil {
		t.Fatalf("peer.NewWithOptions: %v", err)
	}
	defer func() { _ = p.Close() }()

	p.SetOnOpen(func() {
		tm := transfer.NewManager(p, storage, 0)
		tm.HandleOpen()
	})

	offerSDP, err := p.CreateOfferGathered()
	if err != nil {
		t.Fatalf("peer.CreateOfferGathered: %v", err)
	}
	if shaped {
		rewrittenOffer, origIP, goPort, err := rewriteHostCandidate(offerSDP, primaryFlow.Addr().Port)
		if err != nil {
			t.Fatalf("rewrite primary offer: %v", err)
		}
		primaryFlow.SetPeerA(&net.UDPAddr{IP: net.ParseIP(origIP).To4(), Port: goPort})
		offerSDP = rewrittenOffer
	}

	doneCh := make(chan browserDoneResult, 1)
	sigErrCh := make(chan error, 1)

	mux := http.NewServeMux()
	mux.HandleFunc("/bench-direct.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(benchDirectHTML))
	})
	mux.HandleFunc("/bench-common.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write([]byte(benchCommonJS))
	})
	mux.HandleFunc("/config", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"expected_sha1": storage.sha1Hex,
			"size_bytes":    storage.size,
			"shaped":        shaped,
			"striped":       striped,
			"enable_wt":     enableWT,
			"max_stripes":   int(envFloat("E2E_MAX_STRIPES", 5)),
			"rtt_ms":        shimCfg.RTTMs,
		})
	})
	mux.HandleFunc("/offer", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"offer": offerSDP})
	})
	mux.HandleFunc("/answer", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			SDP string `json:"sdp"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		answerSDP := body.SDP
		if shaped {
			rewrittenAnswer, _, _, err := rewriteHostCandidate(answerSDP, primaryFlow.Addr().Port)
			if err != nil {
				select {
				case sigErrCh <- fmt.Errorf("rewrite primary answer: %w", err):
				default:
				}
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			answerSDP = rewrittenAnswer
		}
		if err := p.SetAnswer(answerSDP); err != nil {
			select {
			case sigErrCh <- fmt.Errorf("SetAnswer: %w", err):
			default:
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/activate-transfer", func(w http.ResponseWriter, r *http.Request) {
		activateTransfer()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/done", func(w http.ResponseWriter, r *http.Request) {
		var res browserDoneResult
		if err := json.NewDecoder(r.Body).Decode(&res); err == nil {
			select {
			case doneCh <- res:
			default:
			}
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.Handle("/", http.FileServer(http.Dir(webDir)))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen http: %v", err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	baseURL := "http://" + ln.Addr().String()

	b, err = startBrowser(ctx)
	if err != nil {
		t.Fatalf("startBrowser: %v", err)
	}
	defer b.close()

	if err := chromedp.Run(b.ctx, chromedp.Navigate(baseURL+"/bench-direct.html")); err != nil {
		t.Fatalf("navigate browser: %v", err)
	}

	res := waitForBrowserDone(t, ctx, b, doneCh, sigErrCh)
	goCPUEnd := selfCPUSeconds()
	chromeCPUEnd := b.chromeCPUSeconds()

	var stats shimStats
	if shim != nil {
		stats = shim.Stats()
	}

	verifyBrowserResult(t, res, storage, b)

	cpuMu.Lock()
	gStart, cStart := goCPUStart, chromeCPUStart
	cpuMu.Unlock()

	gb := float64(sizeBytes) / float64(1<<30)
	goCPU := max(0.0, goCPUEnd-gStart)
	chromeCPU := max(0.0, chromeCPUEnd-cStart)
	mbps := float64(sizeBytes) * 8.0 / res.Secs / 1e6

	summary := directSummary{
		Mode:           "direct",
		RTTMs:          shimCfg.RTTMs,
		RateMbps:       shimCfg.RateMbps,
		QueueKB:        shimCfg.QueueKB,
		Loss:           shimCfg.Loss,
		SizeMB:         sizeMB,
		Secs:           res.Secs,
		Mbps:           mbps,
		Intact:         res.Intact,
		SHA1:           res.SHA1,
		ChromeCPUPerGB: chromeCPU / gb,
		GoCPUPerGB:     goCPU / gb,
		TailDrops:      stats.TailDrops,
		LossDrops:      stats.LossDrops,
		LateFracGt5ms:  stats.lateFracGt5ms(),
	}
	line, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	fmt.Println(string(line))
}
