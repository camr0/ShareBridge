package config

import (
	"bytes"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

func TestSharePasswordPersistence(t *testing.T) {
	m := newTempConfigManager(t)
	const password = "coffee and crème brûlée"
	cfg := *m.Get()
	var err error
	cfg.SharePassword, err = HashSharePassword(password)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Save(&cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(m.FilePath())
	if err != nil || bytes.Contains(data, []byte(password)) {
		t.Fatalf("config must contain only a verifier, read error %v", err)
	}
	reopened, err := NewManager()
	if err != nil {
		t.Fatal(err)
	}
	saltHex, key, err := ParseSharePassword(reopened.Get().SharePassword)
	if err != nil {
		t.Fatal(err)
	}
	salt, err := hex.DecodeString(saltHex)
	if err != nil || len(salt) != 16 {
		t.Fatal("invalid salt")
	}
	want, err := pbkdf2.Key(sha256.New, password, salt, 600000, 32)
	if err != nil || !bytes.Equal(key, want) {
		t.Fatal("persisted verifier does not match the browser's derivation")
	}
	again, err := HashSharePassword(password)
	if err != nil || strings.HasPrefix(again, saltHex) {
		t.Fatal("rotation should generate a fresh salt")
	}
}

func TestSharePasswordLength(t *testing.T) {
	for password, want := range map[string]error{
		"1234567":  ErrSharePasswordLength,
		"12345678": nil,
		"éééé":     ErrSharePasswordLength, // 8 bytes, 4 characters
		"        ": ErrSharePasswordLength,
	} {
		if _, err := HashSharePassword(password); err != want {
			t.Errorf("%q: got %v, want %v", password, err, want)
		}
	}
}

func TestInvalidSharePasswordFailsClosed(t *testing.T) {
	m := newTempConfigManager(t)
	for _, value := range []string{`null`, `""`, `"secret"`, `"00:00"`, `"` + strings.Repeat("a", 32) + ":" + strings.Repeat("g", 64) + `"`} {
		if err := os.WriteFile(m.FilePath(), []byte(`{"share_password":`+value+`}`), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewManager(); err == nil {
			t.Error("accepted malformed password verifier")
		}
	}
}
