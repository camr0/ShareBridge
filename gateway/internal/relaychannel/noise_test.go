package relaychannel

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/flynn/noise"
	"sharebridge/gateway/internal/multilane"
)

const noiseVectorName = "Noise_NK_25519_AESGCM_SHA256"

// TestNoiseNKVector replays the cacophony vector through the production responder.
func TestNoiseNKVector(t *testing.T) {
	raw, err := os.ReadFile("../../../testdata/external/cacophony.txt")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Vectors []struct {
			Name          string                                 `json:"name"`
			InitPrologue  string                                 `json:"init_prologue"`
			RespStatic    string                                 `json:"resp_static"`
			RespEphemeral string                                 `json:"resp_ephemeral"`
			Messages      []struct{ Payload, Ciphertext string } `json:"messages"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	unhex := func(s string) []byte {
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	keypair := func(private string) noise.DHKey {
		key, err := staticKeypair(unhex(private))
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	for _, vec := range doc.Vectors {
		if vec.Name != noiseVectorName {
			continue
		}
		hs, err := newResponderHandshake(keypair(vec.RespStatic), unhex(vec.InitPrologue), bytes.NewReader(unhex(vec.RespEphemeral)))
		if err != nil {
			t.Fatal(err)
		}
		var recv, send *noise.CipherState
		for i, msg := range vec.Messages {
			payload, wire := unhex(msg.Payload), unhex(msg.Ciphertext)
			switch {
			case i == 0:
				got, _, _, err := hs.ReadMessage(nil, wire)
				if err != nil || !bytes.Equal(got, payload) {
					t.Fatalf("msg %d: payload %x err %v", i, got, err)
				}
			case i == 1:
				var out []byte
				out, recv, send, err = hs.WriteMessage(nil, payload)
				if err != nil || !bytes.Equal(out, wire) {
					t.Fatalf("msg %d: got %x want %x err %v", i, out, wire, err)
				}
			case i%2 == 0:
				got, err := recv.Decrypt(nil, nil, wire)
				if err != nil || !bytes.Equal(got, payload) {
					t.Fatalf("msg %d: payload %x err %v", i, got, err)
				}
			default:
				if out, err := send.Encrypt(nil, nil, payload); err != nil || !bytes.Equal(out, wire) {
					t.Fatalf("msg %d: got %x want %x err %v", i, out, wire, err)
				}
			}
		}
		return
	}
	t.Fatalf("vector %s not found", noiseVectorName)
}

// relayPeer runs fn as the browser against a started channel.
func relayPeer(t *testing.T, fn func(ctx context.Context, conn *websocket.Conn, send, recv *noise.CipherState)) *SecureRelayChannel {
	t.Helper()
	static := mustGenerateKey()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(1 << 20)
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		send, recv := mustInitiate(t, r.Context(), conn, static)
		fn(r.Context(), conn, send, recv)
	}))
	t.Cleanup(server.Close)
	channel, err := NewSecureRelayChannel(SecureRelayConfig{RelayURL: "ws" + strings.TrimPrefix(server.URL, "http"), RelayJWT: "jwt", StaticPrivate: static})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	if err := channel.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { channel.Close() })
	return channel
}

func TestSecureRelayOutboundRecordsFitNoiseLimit(t *testing.T) {
	for _, tc := range []struct{ size, records int }{
		{1, 1}, {MaxRecordPayloadBytes, 1}, {MaxRecordPayloadBytes + 1, 2}, {3*MaxRecordPayloadBytes + 5, 4},
	} {
		want := make([]byte, tc.size)
		for i := range want {
			want[i] = byte(i * 7)
		}
		type result struct {
			lengths []int
			payload []byte
		}
		got := make(chan result, 1)
		channel := relayPeer(t, func(ctx context.Context, conn *websocket.Conn, _, recv *noise.CipherState) {
			var res result
			var asm fragmentAssembler
			for {
				_, data, err := conn.Read(ctx)
				if err != nil {
					return
				}
				frame, _, err := DecodeOneFrame(data)
				if err != nil {
					t.Errorf("DecodeOneFrame: %v", err)
					return
				}
				res.lengths = append(res.lengths, len(frame.Payload))
				plain, err := recv.Decrypt(nil, nil, frame.Payload)
				if err != nil {
					t.Errorf("Decrypt: %v", err)
					return
				}
				_, payload, done, err := asm.add(frame.Kind, plain)
				if err != nil {
					t.Errorf("assemble: %v", err)
					return
				}
				if done {
					res.payload = payload
					got <- res
					return
				}
			}
		})
		if err := channel.Endpoint(multilane.LaneControl).SendBinary(want); err != nil {
			t.Fatalf("size %d: %v", tc.size, err)
		}
		res := <-got
		if len(res.lengths) != tc.records || !bytes.Equal(res.payload, want) {
			t.Fatalf("size %d: records %v, payload match %v, want %d records", tc.size, res.lengths, bytes.Equal(res.payload, want), tc.records)
		}
		for _, length := range res.lengths {
			if length > 65535 {
				t.Fatalf("size %d: ciphertext %d exceeds Noise limit", tc.size, length)
			}
		}
	}
}

func TestSecureRelayReassemblesInboundFragments(t *testing.T) {
	want := bytes.Repeat([]byte("abc"), 50_000)
	ready := make(chan struct{})
	channel := relayPeer(t, func(ctx context.Context, conn *websocket.Conn, send, _ *noise.CipherState) {
		<-ready
		for rest := want; len(rest) > 0; {
			size := min(len(rest), MaxRecordPayloadBytes)
			header := byte(multilane.LaneBulk)
			if size < len(rest) {
				header |= moreFragments
			}
			ct, _ := send.Encrypt(nil, nil, append([]byte{header}, rest[:size]...))
			_ = conn.Write(ctx, websocket.MessageBinary, mustFrame(FrameBinary, ct))
			rest = rest[size:]
		}
		_, _, _ = conn.Read(ctx)
	})
	got := make(chan []byte, 1)
	channel.Endpoint(multilane.LaneBulk).SetOnMessage(func(data []byte) { got <- data })
	close(ready)
	select {
	case data := <-got:
		if !bytes.Equal(data, want) {
			t.Fatalf("reassembled %d bytes, want %d", len(data), len(want))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no reassembled message")
	}
}

func TestFragmentAssemblerRejectsBadSequences(t *testing.T) {
	more := func(lane multilane.Lane) []byte {
		record := make([]byte, MaxRecordPayloadBytes+1)
		record[0] = byte(lane) | moreFragments
		return record
	}
	for name, run := range map[string]func(a *fragmentAssembler) error{
		"lane changes": func(a *fragmentAssembler) error {
			_, _, _, _ = a.add(FrameBinary, more(multilane.LaneBulk))
			_, _, _, err := a.add(FrameBinary, []byte{byte(multilane.LaneMedia), 1})
			return err
		},
		"kind changes": func(a *fragmentAssembler) error {
			_, _, _, _ = a.add(FrameBinary, more(multilane.LaneBulk))
			_, _, _, err := a.add(FrameText, []byte{byte(multilane.LaneBulk), 1})
			return err
		},
		"short continuation": func(a *fragmentAssembler) error {
			_, _, _, err := a.add(FrameBinary, []byte{moreFragments, 1})
			return err
		},
		"too many fragments": func(a *fragmentAssembler) error {
			a.count, a.lane, a.kind = maxFragments-1, multilane.LaneBulk, FrameBinary
			_, _, _, err := a.add(FrameBinary, more(multilane.LaneBulk))
			return err
		},
		"unknown lane": func(a *fragmentAssembler) error { _, _, _, err := a.add(FrameBinary, []byte{0x07}); return err },
		"too large": func(a *fragmentAssembler) error {
			a.partial = make([]byte, MaxRelayPayloadBytes)
			a.count, a.lane, a.kind = 1, multilane.LaneBulk, FrameBinary
			_, _, _, err := a.add(FrameBinary, []byte{byte(multilane.LaneBulk), 1})
			return err
		},
	} {
		if err := run(&fragmentAssembler{}); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestRejectsAllZeroEphemeralKey(t *testing.T) {
	static, err := staticKeypair(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	hs, err := newResponderHandshake(static, NoisePrologue, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := hs.ReadMessage(nil, make([]byte, 48)); err == nil {
		t.Fatal("expected rejection of all-zero ephemeral public key")
	}
}

func TestNoiseFrameBounds(t *testing.T) {
	for _, tc := range []struct {
		kind  byte
		size  int
		valid bool
	}{
		{FrameHandshake, 47, false}, {FrameHandshake, 48, true}, {FrameHandshake, 49, false},
		{FrameBinary, 16, false}, {FrameBinary, 17, true}, {FrameBinary, 65535, true}, {FrameBinary, 65536, false},
	} {
		raw := mustFrame(tc.kind, make([]byte, tc.size))
		for _, typ := range []websocket.MessageType{websocket.MessageBinary, websocket.MessageText} {
			_, err := decodeNoiseFrame(typ, raw, tc.kind == FrameHandshake)
			if (err == nil) != (tc.valid && typ == websocket.MessageBinary) {
				t.Errorf("type %v kind %d size %d: %v", typ, tc.kind, tc.size, err)
			}
		}
	}
}

func TestEmptyContinuationsCloseChannel(t *testing.T) {
	closed := make(chan struct{})
	channel := relayPeer(t, func(ctx context.Context, conn *websocket.Conn, send, _ *noise.CipherState) {
		for range 10_000 {
			ct, err := send.Encrypt(nil, nil, []byte{moreFragments})
			if err != nil {
				t.Error(err)
				return
			}
			if conn.Write(ctx, websocket.MessageBinary, mustFrame(FrameBinary, ct)) != nil {
				break
			}
		}
		_, _, _ = conn.Read(ctx)
	})
	channel.AddOnClose(func() { close(closed) })
	select {
	case <-closed:
		if channel.assembler.count != 0 || channel.assembler.partial != nil {
			t.Fatal("retained empty continuation")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("channel stayed open")
	}
}
