package relay

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const TokenLifetime = 120 * time.Second

type BrowserPolicyClaims struct {
	SID               string `json:"sid"`
	SessionCode       string `json:"session_code"`
	RelayAllowed      bool   `json:"relay_allowed"`
	RelayOnly         bool   `json:"relay_only"`
	ExpectedStaticPub string `json:"expected_gateway_static_pub"`
	Purpose           string `json:"purpose"`
	jwt.RegisteredClaims
}

type GatewayRelayClaims struct {
	SID       string `json:"sid"`
	GatewayID string `json:"gateway_id"`
	Purpose   string `json:"purpose"`
	jwt.RegisteredClaims
}

func SignBrowserPolicyJWT(secret string, claims BrowserPolicyClaims, issuedAt time.Time) (string, error) {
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

func SignGatewayRelayJWT(secret string, claims GatewayRelayClaims, issuedAt time.Time) (string, error) {
	claims.Purpose = "gateway_relay"
	claims.RegisteredClaims = registeredClaims(claims.RegisteredClaims.ID, issuedAt)
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
}

func VerifyGatewayRelayJWT(secret, token string, now time.Time) (*GatewayRelayClaims, error) {
	claims := &GatewayRelayClaims{}
	if err := parseJWT(secret, token, now, claims); err != nil {
		return nil, err
	}
	if claims.Purpose != "gateway_relay" {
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

func parseJWT(secret, token string, now time.Time, claims jwt.Claims) error {
	parser := jwt.NewParser(
		jwt.WithTimeFunc(func() time.Time { return now }),
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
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
