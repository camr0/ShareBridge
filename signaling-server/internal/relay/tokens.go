package relay

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const TokenLifetime = 120 * time.Second

var ErrMissingSecret = errors.New("relay: JWT secret is required")

type BrowserPolicyClaims struct {
	SID               string `json:"sid"`
	SessionCode       string `json:"session_code"`
	RelayAllowed      bool   `json:"relay_allowed"`
	RelayOnly         bool   `json:"relay_only"`
	ExpectedStaticPub string `json:"expected_agent_static_pub"`
	Purpose           string `json:"purpose"`
	jwt.RegisteredClaims
}

type AgentRelayClaims struct {
	SID     string `json:"sid"`
	AgentID string `json:"agent_id"`
	Purpose string `json:"purpose"`
	jwt.RegisteredClaims
}

func SignBrowserPolicyJWT(secret string, claims BrowserPolicyClaims, issuedAt time.Time) (string, error) {
	if err := validateSecret(secret); err != nil {
		return "", err
	}
	claims.Purpose = "browser_policy"
	claims.RegisteredClaims = registeredClaims(claims.RegisteredClaims.ID, issuedAt)
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
}

func VerifyBrowserPolicyJWT(secret, token string, now time.Time) (*BrowserPolicyClaims, error) {
	claims := &BrowserPolicyClaims{}
	if err := parseJWT(secret, token, now, claims); err != nil {
		return nil, err
	}
	if claims.Purpose != "browser_policy" {
		return nil, errors.New("relay: invalid token purpose")
	}
	return claims, nil
}

func SignAgentRelayJWT(secret string, claims AgentRelayClaims, issuedAt time.Time) (string, error) {
	if err := validateSecret(secret); err != nil {
		return "", err
	}
	claims.Purpose = "agent_relay"
	claims.RegisteredClaims = registeredClaims(claims.RegisteredClaims.ID, issuedAt)
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
}

func VerifyAgentRelayJWT(secret, token string, now time.Time) (*AgentRelayClaims, error) {
	claims := &AgentRelayClaims{}
	if err := parseJWT(secret, token, now, claims); err != nil {
		return nil, err
	}
	if claims.Purpose != "agent_relay" {
		return nil, errors.New("relay: invalid token purpose")
	}
	return claims, nil
}

func registeredClaims(id string, issuedAt time.Time) jwt.RegisteredClaims {
	return jwt.RegisteredClaims{
		ID:        id,
		IssuedAt:  jwt.NewNumericDate(issuedAt),
		ExpiresAt: jwt.NewNumericDate(issuedAt.Add(TokenLifetime)),
	}
}

func validateSecret(secret string) error {
	if strings.TrimSpace(secret) == "" {
		return ErrMissingSecret
	}
	return nil
}

func parseJWT(secret, token string, now time.Time, claims jwt.Claims) error {
	if err := validateSecret(secret); err != nil {
		return err
	}
	parser := jwt.NewParser(
		jwt.WithTimeFunc(func() time.Time { return now }),
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithExpirationRequired(),
	)
	_, err := parser.ParseWithClaims(token, claims, func(*jwt.Token) (any, error) {
		return []byte(secret), nil
	})
	return err
}

func NewSID() string { return newTokenID("sid") }
func NewJTI() string { return newTokenID("jti") }

func newTokenID(prefix string) string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return prefix + "_" + hex.EncodeToString(buf)
}
