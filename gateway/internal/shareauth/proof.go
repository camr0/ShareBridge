package shareauth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"

	"sharebridge/gateway/internal/config"
)

func Salt(verifier string) (string, error) {
	if verifier == "" {
		return "", nil
	}
	salt, _, err := config.ParseSharePassword(verifier)
	return salt, err
}

func Verify(verifier, nonce, proof string) bool {
	if verifier == "" {
		return true
	}
	_, key, err := config.ParseSharePassword(verifier)
	if err != nil {
		return false
	}
	received, err := hex.DecodeString(proof)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("ShareBridge:gateway:v1:" + nonce))
	return hmac.Equal(received, mac.Sum(nil))
}
