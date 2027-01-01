package relaychannel

import (
	"crypto/ecdh"
	"fmt"
	"io"

	"github.com/flynn/noise"
	"sharebridge/gateway/internal/multilane"
)

// noiseSuite is Noise_NK_25519_AESGCM_SHA256; the browser knows the gateway's static key.
var noiseSuite = noise.NewCipherSuite(noise.DH25519, noise.CipherAESGCM, noise.HashSHA256)

// NoisePrologue is mixed into the handshake hash; the browser must use the same bytes.
var NoisePrologue = []byte("sharebridge-relay-v1")

func staticKeypair(private []byte) (noise.DHKey, error) {
	key, err := ecdh.X25519().NewPrivateKey(private)
	if err != nil {
		return noise.DHKey{}, fmt.Errorf("relaychannel: invalid X25519 static key: %w", err)
	}
	return noise.DHKey{Private: key.Bytes(), Public: key.PublicKey().Bytes()}, nil
}

// newResponderHandshake starts the NK responder; random is nil outside tests
// (flynn/noise draws the ephemeral key from it, so tests inject a fixed one).
func newResponderHandshake(static noise.DHKey, prologue []byte, random io.Reader) (*noise.HandshakeState, error) {
	return noise.NewHandshakeState(noise.Config{
		CipherSuite:   noiseSuite,
		Pattern:       noise.HandshakeNK,
		Prologue:      prologue,
		StaticKeypair: static,
		Random:        random,
	})
}

// fragmentAssembler rebuilds logical messages that were split across Noise records.
type fragmentAssembler struct {
	lane    multilane.Lane
	kind    byte
	partial []byte
	count   int
}

// add takes one decrypted record and returns the message once its last fragment arrives.
func (a *fragmentAssembler) add(kind byte, plain []byte) (multilane.Lane, []byte, bool, error) {
	if len(plain) == 0 {
		return 0, nil, false, fmt.Errorf("empty lane envelope")
	}
	lane, more := multilane.Lane(plain[0]&^moreFragments), plain[0]&moreFragments != 0
	if !lane.Valid() {
		return 0, nil, false, fmt.Errorf("invalid lane: %#x", byte(lane))
	}
	if a.count > 0 && (lane != a.lane || kind != a.kind) {
		return 0, nil, false, fmt.Errorf("fragment lane or kind changed mid-message")
	}
	if more && len(plain)-1 != MaxRecordPayloadBytes {
		return 0, nil, false, fmt.Errorf("non-final fragment must fill a Noise record")
	}
	if more && a.count+1 >= maxFragments {
		return 0, nil, false, fmt.Errorf("too many relay fragments")
	}
	if len(a.partial)+len(plain)-1 > MaxRelayPayloadBytes {
		return 0, nil, false, fmt.Errorf("relay message exceeds %d bytes", MaxRelayPayloadBytes)
	}
	if a.count == 0 && !more {
		return lane, plain[1:], true, nil
	}
	a.lane, a.kind = lane, kind
	a.count++
	a.partial = append(a.partial, plain[1:]...)
	if more {
		return 0, nil, false, nil
	}
	payload := a.partial
	*a = fragmentAssembler{}
	return lane, payload, true, nil
}
