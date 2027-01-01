package relay_test

import (
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"sharebridge/server/internal/relay"
)

func TestSignAndVerifyBrowserPolicyJWT(t *testing.T) {
	claims := relay.BrowserPolicyClaims{
		SID:               "sid-123",
		SessionCode:       "SHARE123",
		RelayAllowed:      true,
		RelayOnly:         false,
		ExpectedStaticPub: "04abcd",
		RegisteredClaims:  jwt.RegisteredClaims{ID: "jti-123"},
	}

	token, err := relay.SignBrowserPolicyJWT("test-secret", claims, time.Unix(1_800_000_000, 0))
	if err != nil {
		t.Fatalf("SignBrowserPolicyJWT failed: %v", err)
	}

	parsed, err := relay.VerifyBrowserPolicyJWT("test-secret", token, time.Unix(1_800_000_010, 0))
	if err != nil {
		t.Fatalf("VerifyBrowserPolicyJWT failed: %v", err)
	}
	if parsed.SID != claims.SID {
		t.Errorf("SID mismatch: got %q, want %q", parsed.SID, claims.SID)
	}
	if parsed.Purpose != "browser_policy" {
		t.Errorf("Purpose mismatch: got %q, want %q", parsed.Purpose, "browser_policy")
	}
}

func TestVerifyBrowserPolicyJWT_RejectsExpiredToken(t *testing.T) {
	claims := relay.BrowserPolicyClaims{
		SID:              "sid-123",
		RegisteredClaims: jwt.RegisteredClaims{ID: "jti-123"},
	}
	token, err := relay.SignBrowserPolicyJWT("test-secret", claims, time.Unix(1_800_000_000, 0))
	if err != nil {
		t.Fatalf("SignBrowserPolicyJWT failed: %v", err)
	}

	_, err = relay.VerifyBrowserPolicyJWT("test-secret", token, time.Unix(1_800_000_200, 0))
	if err == nil {
		t.Error("expected error for expired token")
	}
}

func TestVerifyBrowserPolicyJWT_RejectsWrongPurpose(t *testing.T) {
	// Create an agent_relay token and try to verify it as browser_policy
	claims := relay.AgentRelayClaims{SID: "sid-123", AgentID: "agent-1"}
	token, err := relay.SignAgentRelayJWT("test-secret", claims, time.Unix(1_800_000_000, 0))
	if err != nil {
		t.Fatalf("SignAgentRelayJWT failed: %v", err)
	}

	_, err = relay.VerifyBrowserPolicyJWT("test-secret", token, time.Unix(1_800_000_010, 0))
	if err == nil {
		t.Error("expected error for wrong purpose token")
	}
}

func TestSignAndVerifyAgentRelayJWT(t *testing.T) {
	claims := relay.AgentRelayClaims{SID: "sid-123", AgentID: "agent-1"}
	token, err := relay.SignAgentRelayJWT("test-secret", claims, time.Unix(1_800_000_000, 0))
	if err != nil {
		t.Fatalf("SignAgentRelayJWT failed: %v", err)
	}

	parsed, err := relay.VerifyAgentRelayJWT("test-secret", token, time.Unix(1_800_000_010, 0))
	if err != nil {
		t.Fatalf("VerifyAgentRelayJWT failed: %v", err)
	}
	if parsed.Purpose != "agent_relay" {
		t.Errorf("Purpose mismatch: got %q, want %q", parsed.Purpose, "agent_relay")
	}
	if parsed.AgentID != "agent-1" {
		t.Errorf("AgentID mismatch: got %q, want %q", parsed.AgentID, "agent-1")
	}
}

func TestJTIRoundTrip_BrowserPolicy(t *testing.T) {
	jti := "jti_browser_abc123"
	claims := relay.BrowserPolicyClaims{
		SID:              "sid-123",
		RegisteredClaims: jwt.RegisteredClaims{ID: jti},
	}

	token, err := relay.SignBrowserPolicyJWT("test-secret", claims, time.Unix(1_800_000_000, 0))
	if err != nil {
		t.Fatalf("SignBrowserPolicyJWT failed: %v", err)
	}

	parsed, err := relay.VerifyBrowserPolicyJWT("test-secret", token, time.Unix(1_800_000_010, 0))
	if err != nil {
		t.Fatalf("VerifyBrowserPolicyJWT failed: %v", err)
	}

	if parsed.ID != jti {
		t.Errorf("JTI mismatch: got %q, want %q", parsed.ID, jti)
	}
}

func TestJTIRoundTrip_AgentRelay(t *testing.T) {
	jti := "jti_agent_xyz789"
	claims := relay.AgentRelayClaims{
		SID:              "sid-456",
		AgentID:          "agent-2",
		RegisteredClaims: jwt.RegisteredClaims{ID: jti},
	}

	token, err := relay.SignAgentRelayJWT("test-secret", claims, time.Unix(1_800_000_000, 0))
	if err != nil {
		t.Fatalf("SignAgentRelayJWT failed: %v", err)
	}

	parsed, err := relay.VerifyAgentRelayJWT("test-secret", token, time.Unix(1_800_000_010, 0))
	if err != nil {
		t.Fatalf("VerifyAgentRelayJWT failed: %v", err)
	}

	if parsed.ID != jti {
		t.Errorf("JTI mismatch: got %q, want %q", parsed.ID, jti)
	}
}

func TestVerifyAgentRelayJWT_RejectsWrongPurpose(t *testing.T) {
	// Create a browser_policy token and try to verify it as agent_relay
	claims := relay.BrowserPolicyClaims{SID: "sid-123", SessionCode: "SHARE123"}
	token, err := relay.SignBrowserPolicyJWT("test-secret", claims, time.Unix(1_800_000_000, 0))
	if err != nil {
		t.Fatalf("SignBrowserPolicyJWT failed: %v", err)
	}

	_, err = relay.VerifyAgentRelayJWT("test-secret", token, time.Unix(1_800_000_010, 0))
	if err == nil {
		t.Error("expected error for wrong purpose token")
	}
}

func TestJWT_RejectsEmptyOrWhitespaceSecret(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	browserClaims := relay.BrowserPolicyClaims{
		SID:              "sid-empty",
		SessionCode:      "SHARE123",
		RelayAllowed:     true,
		RegisteredClaims: jwt.RegisteredClaims{ID: "jti-empty"},
	}
	agentClaims := relay.AgentRelayClaims{
		SID:              "sid-empty",
		AgentID:          "agent-empty",
		RegisteredClaims: jwt.RegisteredClaims{ID: "jti-empty"},
	}

	// Forged tokens signed with empty/whitespace secret directly via golang-jwt
	// must still be rejected by Verify*.
	forgedBrowser := browserClaims
	forgedBrowser.Purpose = "browser_policy"
	forgedBrowser.RegisteredClaims = jwt.RegisteredClaims{
		ID:        "jti-empty",
		IssuedAt:  jwt.NewNumericDate(now),
		ExpiresAt: jwt.NewNumericDate(now.Add(relay.TokenLifetime)),
	}
	forgedAgent := agentClaims
	forgedAgent.Purpose = "agent_relay"
	forgedAgent.RegisteredClaims = forgedBrowser.RegisteredClaims

	for _, secret := range []string{"", "   ", "\t\n"} {
		if _, err := relay.SignBrowserPolicyJWT(secret, browserClaims, now); !errors.Is(err, relay.ErrMissingSecret) {
			t.Errorf("SignBrowserPolicyJWT(%q): got %v, want ErrMissingSecret", secret, err)
		}
		if _, err := relay.SignAgentRelayJWT(secret, agentClaims, now); !errors.Is(err, relay.ErrMissingSecret) {
			t.Errorf("SignAgentRelayJWT(%q): got %v, want ErrMissingSecret", secret, err)
		}

		browserTok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, forgedBrowser).SignedString([]byte(secret))
		if err != nil {
			t.Fatalf("failed to forge browser token: %v", err)
		}
		if _, err := relay.VerifyBrowserPolicyJWT(secret, browserTok, now.Add(time.Second)); !errors.Is(err, relay.ErrMissingSecret) {
			t.Errorf("VerifyBrowserPolicyJWT(%q): got %v, want ErrMissingSecret", secret, err)
		}

		agentTok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, forgedAgent).SignedString([]byte(secret))
		if err != nil {
			t.Fatalf("failed to forge agent token: %v", err)
		}
		if _, err := relay.VerifyAgentRelayJWT(secret, agentTok, now.Add(time.Second)); !errors.Is(err, relay.ErrMissingSecret) {
			t.Errorf("VerifyAgentRelayJWT(%q): got %v, want ErrMissingSecret", secret, err)
		}
	}
}

func TestJWT_RejectsMissingExpiration(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	browserClaims := relay.BrowserPolicyClaims{
		SID:     "sid-noexp",
		Purpose: "browser_policy",
		RegisteredClaims: jwt.RegisteredClaims{
			ID:       "jti-noexp",
			IssuedAt: jwt.NewNumericDate(now),
		},
	}
	browserTok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, browserClaims).SignedString([]byte("test-secret"))
	if err != nil {
		t.Fatalf("failed to sign token without exp: %v", err)
	}
	if _, err := relay.VerifyBrowserPolicyJWT("test-secret", browserTok, now.Add(time.Second)); err == nil {
		t.Error("expected VerifyBrowserPolicyJWT to reject token without exp claim")
	}

	agentClaims := relay.AgentRelayClaims{
		SID:     "sid-noexp",
		AgentID: "agent-1",
		Purpose: "agent_relay",
		RegisteredClaims: jwt.RegisteredClaims{
			ID:       "jti-noexp",
			IssuedAt: jwt.NewNumericDate(now),
		},
	}
	agentTok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, agentClaims).SignedString([]byte("test-secret"))
	if err != nil {
		t.Fatalf("failed to sign agent token without exp: %v", err)
	}
	if _, err := relay.VerifyAgentRelayJWT("test-secret", agentTok, now.Add(time.Second)); err == nil {
		t.Error("expected VerifyAgentRelayJWT to reject token without exp claim")
	}
}
