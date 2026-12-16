package config

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"unicode/utf8"
)

var ErrSharePasswordLength = errors.New("Use at least 8 characters for the global access password.")

func HashSharePassword(password string) (string, error) {
	if !utf8.ValidString(password) || utf8.RuneCountInString(password) < 8 || strings.TrimSpace(password) == "" {
		return "", ErrSharePasswordLength
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, 600000, sha256.Size)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(salt) + ":" + hex.EncodeToString(key), nil
}

func ParseSharePassword(encoded string) (string, []byte, error) {
	salt, hash, ok := strings.Cut(encoded, ":")
	if ok && len(salt) == 32 && len(hash) == 2*sha256.Size {
		_, saltErr := hex.DecodeString(salt)
		key, keyErr := hex.DecodeString(hash)
		if saltErr == nil && keyErr == nil {
			return salt, key, nil
		}
	}
	return "", nil, errors.New("invalid share_password verifier")
}
