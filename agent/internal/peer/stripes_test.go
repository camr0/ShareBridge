package peer

import (
	"fmt"
	"strings"
	"testing"
)

func TestHandleStripeICEBoundsCountAndBytes(t *testing.T) {
	p := &Peer{stripes: map[int]*auxStripe{1: {gone: make(chan struct{})}}}
	cand := []byte(`{"candidate":"candidate:1 1 udp 2122260223 192.0.2.1 50000 typ host"}`)

	for i := range maxPendingStripeICE {
		if err := p.handleStripeICE(1, cand); err != nil {
			t.Fatalf("candidate %d unexpectedly rejected: %v", i, err)
		}
	}
	if err := p.handleStripeICE(1, cand); err == nil {
		t.Fatal("expected error when pending ICE candidate count reaches cap")
	}

	p2 := &Peer{stripes: map[int]*auxStripe{2: {gone: make(chan struct{})}}}
	bigCand := []byte(fmt.Sprintf(`{"candidate":"%s"}`, strings.Repeat("a", maxPendingStripeICEBytes)))
	if err := p2.handleStripeICE(2, bigCand); err == nil {
		t.Fatal("expected error when pending ICE candidate exceeds byte cap")
	}

	// Byte cap should also reject cumulative payload exceeding maxPendingStripeICEBytes.
	halfCand := []byte(fmt.Sprintf(`{"candidate":"%s"}`, strings.Repeat("b", maxPendingStripeICEBytes/2+1)))
	if err := p2.handleStripeICE(2, halfCand); err != nil {
		t.Fatalf("first half candidate unexpectedly rejected: %v", err)
	}
	if err := p2.handleStripeICE(2, halfCand); err == nil {
		t.Fatal("expected error when cumulative pending ICE bytes exceed cap")
	}
}
