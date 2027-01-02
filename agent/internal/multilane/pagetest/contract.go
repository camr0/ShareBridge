package pagetest

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sharebridge/agent/internal/multilane"
)

var data = []multilane.Channel{multilane.Media, multilane.Thumbs, multilane.Bulk}

// Contract checks what docs/channels.md promises. Every link must pass it.
func Contract(t *testing.T, connect func(t testing.TB) (*Page, *multilane.Set)) {
	t.Run("messages arrive in order and whole", func(t *testing.T) {
		t.Parallel()
		page, set := connect(t)
		sizes := []int{0, 1, multilane.MaxFrameData, multilane.MaxFrameData + 1, multilane.MaxMessage, 3}
		for _, channel := range append(data, multilane.Control) {
			go func() {
				for round := range 4 {
					for i, size := range sizes {
						kind := multilane.Bytes
						if i%2 == 1 {
							kind = multilane.Text
						}
						_ = set.Send(t.Context(), channel, kind, bytes.Repeat([]byte{byte(round*8 + i)}, size))
					}
				}
			}()
		}
		for _, channel := range append(data, multilane.Control) {
			for round := range 4 {
				for i, size := range sizes {
					got := page.Next(channel)
					require.Equal(t, i%2 == 1, got.Kind == multilane.Text)
					require.Len(t, got.Data, size)
					require.Equal(t, size, bytes.Count(got.Data, []byte{byte(round*8 + i)}), "%s message %d", channel, i)
				}
			}
		}
	})

	t.Run("a stuck consumer stops only its own channel", func(t *testing.T) {
		t.Parallel()
		for _, stuck := range data {
			page, set := connect(t)
			page.Hold(stuck)
			sent := fill(t, set, stuck)
			// A Send that ends before it was admitted must leave no trace.
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			require.ErrorIs(t, set.Send(ctx, stuck, multilane.Bytes, make([]byte, multilane.MaxMessage)), context.DeadlineExceeded)
			cancel()
			for _, other := range append(data, multilane.Control) {
				if other != stuck {
					require.NoError(t, set.Send(t.Context(), other, multilane.Text, []byte("through")))
					require.Equal(t, "through", string(page.Next(other).Data))
				}
			}
			for range sent {
				page.Next(stuck)
			}
			page.Release(stuck)
			require.NoError(t, set.Send(t.Context(), stuck, multilane.Text, []byte("after")))
			require.Equal(t, "after", string(page.Next(stuck).Data))
		}
	})

	t.Run("closing wakes a blocked sender and tells the page why", func(t *testing.T) {
		t.Parallel()
		page, set := connect(t)
		page.Hold(multilane.Bulk)
		fill(t, set, multilane.Bulk)
		blocked := make(chan error, 1)
		go func() {
			blocked <- set.Send(context.Background(), multilane.Bulk, multilane.Bytes, make([]byte, multilane.MaxMessage))
		}()
		ended := make(chan struct{})
		set.AddOnClose(func() { close(ended) })
		set.CloseWithMessage("share has been removed")
		select {
		case err := <-blocked:
			require.ErrorIs(t, err, multilane.ErrClosed)
		case <-time.After(patience):
			t.Fatal("sender still blocked")
		}
		<-ended
		for {
			if fields := page.Next(multilane.Internal).Fields(); fields["type"] == "error" {
				require.Equal(t, "share has been removed", fields["message"])
				break
			}
		}
		select {
		case <-page.Closed:
		case <-time.After(patience):
			t.Fatal("connection still open")
		}
	})

	t.Run("credit above what was sent closes the connection", func(t *testing.T) {
		t.Parallel()
		page, set := connect(t)
		page.Credit(multilane.Bulk, 1)
		select {
		case <-set.Context().Done():
		case <-time.After(patience):
			t.Fatal("still open")
		}
	})
}

// fill sends until the window is full and returns how many messages fit.
func fill(t testing.TB, set *multilane.Set, channel multilane.Channel) int {
	payload := make([]byte, multilane.MaxMessage)
	for sent := 0; ; sent++ {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		if int64(sent+1)*(multilane.MaxMessage+17*256) > multilane.Windows[channel] {
			cancel()
			return sent
		}
		require.NoError(t, set.Send(ctx, channel, multilane.Bytes, payload))
		cancel()
	}
}
