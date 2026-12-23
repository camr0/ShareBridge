# ShareBridge Formal Verification (TLA+ / TLC)

Focused TLA+ state-machine models for the protocol and concurrency areas where timing and message-ordering bugs hide in ShareBridge.

## Running

Prerequisites:
- Java 11+ (automatically detects `$JAVA_HOME`, Homebrew `openjdk@21`, or `PATH`)
- `tla2tools.jar` (automatically detects `$TLA2TOOLS_JAR` or `~/.local/share/tla/tla2tools.jar`)

Download `tla2tools.jar` (v1.8.0) once if needed:

```bash
mkdir -p ~/.local/share/tla
curl -sSL -o ~/.local/share/tla/tla2tools.jar \
  https://github.com/tlaplus/tlaplus/releases/download/v1.8.0/tla2tools.jar
```

Run the full suite:

```bash
./formal/run.sh
```

Run a single spec/config:

```bash
./formal/run.sh RelayFallback.tla RelayFallback_safe.cfg
```

All `*_TTrace_*` files and TLC metadata are written to a temporary directory and cleaned up automatically.

## Models

### 1. `RelayFallback.tla`

Models relay preparation, timeout, direct success, fallback, cleanup, and single-use JTI handling across:
- `signaling-server/internal/relay/registry.go`
- `signaling-server/internal/handler/relay_ws.go`
- `signaling-server/internal/handler/agent_ws.go` (`handleAuthOK`)
- `signaling-server/web/src/connectTransferChannel.js`
- `agent/internal/daemon/daemon.go` (`handleRelayPrepare`)

Time is scaled to discrete ticks while preserving the strict orderings of production constants:
- Historical Bug 1: `7s < 10s < 120s` → `PendingWindow = 2, DirectTimeout = 3, TokenLifetime = 6`
- Current `main`: `10s < 45s < 120s` → `PendingWindow = 4, DirectTimeout = 3, TokenLifetime = 6`

| Config / Invariant | Result | Code reference |
| --- | --- | --- |
| `RelayFallback_bug1.cfg` / `FallbackNeverExpires` | Counterexample (historical Bug 1) | `docs/superpowers/spikes/2026-09-15-v1-transport-bugs.md` |
| `RelayFallback_current.cfg` / `NoActiveSessionKilledByTimeout` | Counterexample (Go `select` can pick timeout even when `ready` is closed) | `signaling-server/internal/relay/registry.go:137-144` |
| `RelayFallback_current.cfg` / `NoForeignJTIBound` | Counterexample (`BindBrowserSocket` does not verify `jti == entry.session.JTI`) | `signaling-server/internal/relay/registry.go:74-83` |
| `RelayFallback_current.cfg` / `NoJTIForgottenBeforeExpiry` | Counterexample (`cleanupSessionLocked` deletes `spentJTI[entry.session.JTI]` before JWT `exp`) | `signaling-server/internal/relay/registry.go:220` |
| `RelayFallback_current.cfg` / `NoStalePendingAfterDirect` | Counterexample (`MarkDirectSuccess` is only called in tests, never production) | `signaling-server/internal/relay/registry.go:187` |
| `RelayFallback_safe.cfg` | Pass (all invariants hold) | Target fixed design |

### 2. `SignalingLifecycle.tla`

Models signaling WebSocket reconnect, `sendAndWait` reply matching, `pendingRemoval` retry tracking, and single-slot hub agent ownership across:
- `agent/internal/signaling/client.go` (`sendAndWait`, `Listen`, `RegisterShareWithOptions`, `UnregisterShare`)
- `agent/internal/daemon/daemon.go` (`RevokeSession`, `applyMode`, `reregisterSessions`, `finalizeRemovedSession`)
- `agent/internal/daemon/integrations.go` (`retryRemovals`)
- `signaling-server/internal/hub/hub.go` (`RegisterAgent`, `UnregisterAgent`, `RegisterCode`, `UnregisterCode`)
- `signaling-server/internal/handler/agent_ws.go` (`IsCurrentAgent`, `handleRegisterShare`, `handleUnregisterShare`)

| Config / Invariant | Result | Code reference |
| --- | --- | --- |
| `SignalingLifecycle_current.cfg` / `NoMismatchedRegisterAck` | Counterexample: when `sendAndWait` times out without closing the socket (true in `applyMode`, `unregisterShare`, `restoreSessions`; fixed only in `reregisterSessions` by PR #92), a delayed `share_registered` for `c1` satisfies a subsequent `register_share` for `c2` because `RegisterShareWithOptions` does not verify `resp.Code` | `agent/internal/signaling/client.go:268-295`, `agent/internal/signaling/client.go:399-413`, `agent/internal/daemon/daemon.go:577` |
| `SignalingLifecycle_multiagent.cfg` / `NoSilentDisplacement` | Counterexample (Bug 2): a second agent connecting with the same `api_key` silently overwrites `hub.agents[apiKey]` while the first remains `welcomed` with live shares | `signaling-server/internal/hub/hub.go:26`, `signaling-server/internal/hub/hub.go:50-61` |
| `SignalingLifecycle_safe.cfg` | Pass (`NoMismatchedRegisterAck`, `NoSilentDisplacement`, `NoLostPendingRemoval` across all reachable states for single-agent reconnect with `CloseOnTimeout = TRUE`) | Post-PR #92 `reregisterSessions` contract |

## Note on checking `resp.Code` alone

Even if `RegisterShareWithOptions` checks `resp.Code == opts.PreferredCode`, a delayed reply from a *previous* timed-out request for the **same** share code (e.g., two back-to-back `applyMode(c1, ...)` calls where the first timed out) cannot be distinguished without either closing the socket on `context.DeadlineExceeded` or attaching a per-request ID/nonce to signaling requests.

## Next models (from `TODO.md`)

- Lane backpressure and multi-stripe failure/reordering
- Download quota accounting and revocation drain
- Turn each counterexample above into a targeted Go regression test when fixing the underlying code
