package multilane_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sharebridge/agent/internal/multilane"
	"sharebridge/agent/internal/multilane/pagetest"
)

func TestContractInMemory(t *testing.T) { pagetest.Contract(t, pagetest.Connect) }

func TestRequestsBeforeTheHandlerAreKept(t *testing.T) {
	page, set := pagetest.Connect(t)
	for i := range 20 {
		page.Request(map[string]int{"n": i})
	}
	got := make(chan int, 20)
	set.OnControl(func(message []byte) {
		var request struct{ N int }
		_ = json.Unmarshal(message, &request)
		got <- request.N
	})
	for i := range 20 {
		require.Equal(t, i, <-got)
	}
}

func TestProtocolErrorsCloseTheConnection(t *testing.T) {
	for name, send := range map[string]func(*pagetest.Page){
		"data from the page":   func(p *pagetest.Page) { p.Send([]byte{byte(multilane.Bulk), 1}) },
		"empty frame":          func(p *pagetest.Page) { p.Send(nil) },
		"frame over the limit": func(p *pagetest.Page) { p.Send(make([]byte, multilane.MaxFrame+1)) },
		"protocol v2 text":     func(p *pagetest.Page) { p.Send([]byte(`{"type":"transport_hello","version":2}`)) },
		"other version":        func(p *pagetest.Page) { p.Internal(map[string]any{"type": "hello", "version": 99}) },
		"endless requests": func(p *pagetest.Page) {
			for range 1000 {
				p.Request("x")
			}
		},
		"malformed credit size": func(p *pagetest.Page) { p.Send([]byte{byte(multilane.Internal), 3}) },
	} {
		t.Run(name, func(t *testing.T) {
			page, set := pagetest.Connect(t)
			send(page)
			select {
			case <-set.Context().Done():
			case <-time.After(5 * time.Second):
				t.Fatal("still open")
			}
		})
	}
}
