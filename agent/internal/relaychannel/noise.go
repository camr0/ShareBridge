package relaychannel

import (
	"crypto/ecdh"
	"fmt"
	"io"

	"github.com/flynn/noise"
)

// noiseSuite is Noise_NK_25519_AESGCM_SHA256; the browser knows the agent's static key.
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
