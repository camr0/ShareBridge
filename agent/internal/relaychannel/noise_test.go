package relaychannel

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/coder/websocket"
	"github.com/flynn/noise"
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
		{FrameRecord, 16, false}, {FrameRecord, 17, true}, {FrameRecord, 65535, true},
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
