package daemon

import (
	"context"
	"time"

	"sharebridge/agent/internal/config"
)

// Commit the switch before detaching sessions so a failed save changes nothing.
func (d *Daemon) SaveConfig(cfg *config.Config) error {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	if err := d.lockShares(ctx); err != nil {
		return err
	}
	defer d.unlockShares()
	if mgr, ok := d.configMgr.(*config.Manager); ok {
		if err := mgr.Save(cfg); err != nil {
			return err
		}
	}

	d.mu.Lock()
	old := d.config
	d.config = cfg
	started := d.started
	wtChanged := old.DirectWebTransportEnabled() != cfg.DirectWebTransportEnabled()
	immichChanged := old.Integration("immich") != cfg.Integration("immich") ||
		old.ImmichURL != cfg.ImmichURL || old.ImmichAPIKey != cfg.ImmichAPIKey || old.ImmichAllowedHost != cfg.ImmichAllowedHost
	if immichChanged || cfg.ImmichPollInterval != old.ImmichPollInterval {
		if d.pollCancel != nil {
			d.pollCancel()
		}
		d.immichStatus = ""
		close(d.pollWake)
		d.pollWake = make(chan struct{})
	}
	var paused []*Session
	for code, session := range d.sessions {
		kind := session.ShareType
		if (kind == "immich" && immichChanged) || old.Integration(kind) != cfg.Integration(kind) {
			delete(d.sessions, code)
			paused = append(paused, session)
			d.pendingRemoval[code] = true
		}
	}
	d.mu.Unlock()
	if started && wtChanged {
		if cfg.DirectWebTransportEnabled() {
			d.startWebTransport()
		} else {
			d.stopWebTransport()
		}
	}
	d.history.SetLimits(historyLimits(cfg))
	for _, session := range paused {
		d.closeSessionResourcesWithError(session, "Sharing is paused.")
		if d.OnSessionRemoved != nil {
			d.OnSessionRemoved(session.Code)
		}
	}
	d.retryRemovals(ctx)
	if old.Integration("nextcloud") != cfg.Integration("nextcloud") || old.Integration("opencloud") != cfg.Integration("opencloud") {
		d.restoreSessions(ctx, false)
	}
	return nil
}

// A disconnected agent can still pause locally. Retry only while the code is inactive.
func (d *Daemon) retryRemovals(ctx context.Context) {
	for code := range d.pendingRemoval {
		// Writing with an expired context would drop the signaling connection.
		if ctx.Err() != nil {
			return
		}
		if d.GetSession(code) == nil && d.unregisterShare(ctx, code) != nil {
			continue
		}
		delete(d.pendingRemoval, code)
	}
}
