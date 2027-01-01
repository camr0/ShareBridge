package daemon

import (
	"log"
	"slices"
	"sync"
	"time"

	"sharebridge/gateway/internal/config"
	"sharebridge/gateway/internal/history"
	"sharebridge/gateway/internal/store"
	"sharebridge/gateway/internal/traffic"
	"sharebridge/gateway/internal/transfer"
)

type visitor struct {
	code, connID, email string
	opened              bool
	expires             time.Time
}

type visitorCache struct {
	mu     sync.Mutex
	recent []visitor
}

func (c *visitorCache) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	c.recent = slices.DeleteFunc(c.recent, func(v visitor) bool { return !v.expires.After(now) })
}

// Keep the identity through transport fallback without relying on a disconnect event.
func (c *visitorCache) lookup(code, connID string) *visitor {
	now := time.Now()
	for i := range c.recent {
		v := &c.recent[i]
		if v.connID == connID && v.code == code && v.expires.After(now) {
			return v
		}
	}
	if len(c.recent) >= 1024 {
		c.recent = slices.Delete(c.recent, 0, 1)
	}
	c.recent = append(c.recent, visitor{code: code, connID: connID, expires: now.Add(time.Hour)})
	return &c.recent[len(c.recent)-1]
}

func (d *Daemon) rememberRecipient(code, connID, email string) {
	if connID == "" || !d.GetConfig().RequireAccount {
		return
	}
	d.visitors.mu.Lock()
	defer d.visitors.mu.Unlock()
	d.visitors.lookup(code, connID).email = email
}

func (d *Daemon) openShare(s *Session, connID string, route traffic.Route) func(transfer.Download) {
	now := time.Now()
	first, email := true, ""
	// Older relay servers supply no connection ID, so each session stands alone.
	if connID != "" {
		d.visitors.mu.Lock()
		v := d.visitors.lookup(s.Code, connID)
		first, email = !v.opened, v.email
		v.opened = true
		d.visitors.mu.Unlock()
	}
	record := func(e history.Entry) {
		e.ShareCode = s.Code
		e.Source = s.ShareType
		e.ShareName = s.Snapshot().Name
		if e.ShareName == "" {
			e.ShareName = s.Code
		}
		if d.GetConfig().RequireAccount {
			e.Recipient = email
		}
		e.Route = "direct"
		if route == traffic.Relay {
			e.Route = "relay"
		}
		d.history.Record(e)
	}
	if first {
		s.mu.Lock()
		s.Views++
		s.mu.Unlock()
		if err := d.store.UpdateSession(s.Code, func(e *store.SessionEntry) { e.Views++ }); err != nil {
			log.Printf("persist view count: %v", err)
		}
		record(history.Entry{Kind: "view", Start: now, End: now})
	}
	return func(r transfer.Download) {
		record(history.Entry{Kind: "download", ItemType: r.ItemType, ItemName: r.ItemName, Start: r.Start, End: r.End, Bytes: r.Bytes, Result: r.Result})
	}
}

func (d *Daemon) History() *history.Store { return d.history }

func historyLimits(cfg *config.Config) history.Limits {
	return history.Limits{Entries: cfg.HistoryEntries, Days: cfg.HistoryDays}
}
