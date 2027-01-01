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

TLC is invoked with `-deadlock` because bounded clocks (`MaxTime`), completed sessions, and bounded epoch/request counters intentionally stutter in terminal states. Specs are copied into a temporary directory and `-noGenerateSpecTE` is passed so no `_TTrace_` files are written into the checkout. Expected counterexamples assert TLC exit code `12` (invariant violation) explicitly.

## Models

### 1. `RelayFallback.tla`

Models relay preparation, symmetric gateway-first and browser-first waits, relative pending deadlines, independent hello read timeout, direct early/timeout failures, bounded fallback delay, cleanup, and single-use JTI handling across:
- `signaling-server/internal/relay/registry.go`
- `signaling-server/internal/handler/relay_ws.go`
- `signaling-server/internal/handler/gateway_ws.go` (`handleAuthOK`)
- `signaling-server/web/src/connectTransferChannel.js`
- `gateway/internal/daemon/daemon.go` (`handleRelayPrepare`)

Time is scaled to discrete ticks while preserving strict orderings of production constants:
- Historical Bug 1: `7s < 10s < 120s` → `PendingWindow = 2, DirectTimeout = 3, TokenLifetime = 6`
- Pre-#97 baseline: `10s < 45s < 120s` → `PendingWindow = 5, DirectTimeout = 3, FallbackDelay = 1, TokenLifetime = 7`

The `*_current.cfg` and `*_registry_unit.cfg` configs capture the **pre-#97** bugs fixed in PR #97 (`registry.go` now checks `entry.session.JTI == jti`, keeps spent JTIs, and re-checks `current.active` / `isClosed(ready)` on timeout). `MarkDirectSuccess` is not present on `origin/main`; `DirectCleanupEnabled` models the proposed cleanup behavior.

| Config / Invariant | Result | Scope & code reference |
| --- | --- | --- |
| `RelayFallback_bug1.cfg` / `FallbackNeverExpires` | Counterexample | Historical Bug 1 (`docs/superpowers/spikes/2026-09-15-v1-transport-bugs.md`) |
| `RelayFallback_current.cfg` / `FallbackNeverExpires` | Pass | End-to-end pre-#97 timing check (`PendingWindow = 5 > DirectTimeout + FallbackDelay = 4`) |
| `RelayFallback_current.cfg` / `NoActiveSessionKilledByTimeout` | Counterexample | End-to-end pre-#97: Go `select` could pick timeout after `ready` closed and before acquiring `r.mu`, tearing down an active session (fixed in PR #97) |
| `RelayFallback_current.cfg` / `NoStalePendingAfterDirect` | Counterexample | End-to-end: direct win leaves a pending session open until timeout/expiry (`MarkDirectSuccess` is not on `origin/main`) |
| `RelayFallback_registry_unit.cfg` / `NoForeignJTIBound` | Counterexample | Registry-unit pre-#97 (`AllowForeignJTI = TRUE, EnforceJTIBinding = FALSE`): `BindBrowserSocket` did not verify `jti == entry.session.JTI` (fixed in PR #97) |
| `RelayFallback_registry_unit.cfg` / `NoJTIRecycledWhileUnexpired` | Counterexample | Registry-unit pre-#97 (`AllowFreshSessionSameJTI = TRUE, ForgetJTIOnClose = TRUE`): `cleanupSessionLocked` deleted `spentJTI` before JWT `exp` (fixed in PR #97) |
| `RelayFallback_safe.cfg` | Pass | Fixed design with adversarial `AllowForeignJTI = TRUE` and `AllowFreshSessionSameJTI = TRUE` enabled alongside `EnforceJTIBinding = TRUE`, `ForgetJTIOnClose = FALSE`, `DirectCleanupEnabled = TRUE`, and no select race. *(Does not prove unbounded fallback delays beyond `FallbackDelay`; `NoDoubleBindSameSession` only covers the single-session model.)* |

### 2. `SignalingLifecycle.tla`

Models both `client.go` and `daemon.go` validation layers, operation-specific timeout policies, request identity and mode payloads, asynchronous server disconnect, tentative vs. acknowledged shares, `pendingRemoval` lifecycle, and single-slot hub gateway ownership across:
- `gateway/internal/signaling/client.go` (`sendAndWait`, `Listen`, `RegisterShareWithOptions`, `UnregisterShare`)
- `gateway/internal/daemon/daemon.go` (`RevokeSession`, `applyMode`, `reregisterSessions`, `register`, `finalizeRemovedSession`)
- `gateway/internal/daemon/integrations.go` (`retryRemovals`)
- `signaling-server/internal/hub/hub.go` (`RegisterGateway`, `UnregisterGateway`, `RegisterCode`, `UnregisterCode`)
- `signaling-server/internal/handler/gateway_ws.go` (`IsCurrentGateway`, `handleRegisterShare`, `handleUnregisterShare`)

| Config / Invariant | Result | Scope & code reference |
| --- | --- | --- |
| `SignalingLifecycle_current.cfg` / `NoWrongCodeReturnedByClient` | Counterexample | Client layer pre-#97: `RegisterShareWithOptions` returned mismatched `resp.Code` without verifying `opts.PreferredCode` (fixed in PR #97). |
| `SignalingLifecycle_current.cfg` / `NoWrongCodeAcceptedByDaemon` | Pass | Daemon safeguard: `daemon.go` explicitly rejects mismatched `resp.Code` replies. |
| `SignalingLifecycle_current.cfg` / `NoSameCodeStaleAck` | Counterexample | **Pre-#97 bug (fixed in PR #97):** with `TimeoutPolicy = "reregister_only"`, a timed-out `applyMode(c1, relay)` left its reply on the wire and satisfied a subsequent `applyMode(c1, direct)`. PR #97 closes timed-out signaling sockets. |
| `SignalingLifecycle_current.cfg` / `NoLostPendingRemoval` | Pass | Removal tracking / current-epoch in-flight requests are preserved across disconnects (not eventual retry liveness). |
| `SignalingLifecycle_multigateway.cfg` / `NoSilentDisplacement` | Counterexample | Bug 2: a second gateway connecting with the same `api_key` silently overwrites `hub.gateways[apiKey]` after the first gateway already holds an **acknowledged** share. |
| `SignalingLifecycle_safe.cfg` | Pass | Single-gateway safety (`MaxEpochs = 3`, `TimeoutPolicy = "all_ops"`, `CheckClientCode = TRUE`, `CheckDaemonCode = TRUE`). *(Multi-gateway displacement is intentionally tested separately in `SignalingLifecycle_multigateway.cfg`.)* |

### 3. `DownloadQuota.tla`

Models share-wide `max_downloads` enforcement across concurrent browser connections (pre-#98 baseline vs. atomic share-wide reservation fixed in PR #98):

| Config / Invariant | Result | Finding |
| --- | --- | --- |
| `DownloadQuota_current.cfg` / `ShareLimitNeverExceeded` | Counterexample | Pre-#98 (`OneInFlightPerClient = TRUE` to isolate cross-client snapshots): each connection copies `session.Downloads` on connect, so two concurrent clients on a `max_downloads = 1` share both pass and complete. |
| `DownloadQuota_shared_only.cfg` / `ShareLimitNeverExceeded` | Counterexample | Even with a shared counter (`OneInFlightPerClient = TRUE`), checking at start and incrementing only on completion still allows two concurrent clients to exceed `MaxDownloads`. |
| `DownloadQuota_safe.cfg` | Pass | Atomically reserving a slot on the share (`completed + inFlight < MaxDownloads`, even with `OneInFlightPerClient = FALSE`) and releasing it on cancel guarantees both `ShareLimitNeverExceeded` and `AdmittedNeverExceedsLimit`. |

### 4. `MultilaneDRR.tla`

Models bounded per-class byte accounting, FIFO admission waiters, head-only cancellation (production `scheduler.go` removes specific items by identity), `Close()`/writer-error draining, and the control burst cap (`ControlBurstLimit = 2, MaxRequests = 4` in both safe and burst-mutant configs) in `gateway/internal/multilane/scheduler.go`:

| Config / Invariant | Result | Finding |
| --- | --- | --- |
| `MultilaneDRR_safe.cfg` | Pass | `BytesWithinCaps`, `BytesMatchAccounting`, `ControlBurstBounded`, `RequestConservation`, and `CleanOnTerminal` all hold across all reachable states. |
| `MultilaneDRR_burst_mutant.cfg` / `ControlBurstBounded` | Counterexample | Negative-control mutant skipping `ControlBurstLimit` when data is waiting (same `ControlBurstLimit = 2, MaxRequests = 4` bounds as safe). |
| `MultilaneDRR_leak_mutant.cfg` / `BytesMatchAccounting` | Counterexample | Negative-control mutant omitting byte decrement on queued cancel. |

### 5. `RelayNoise.tla`

Models Noise send/recv nonce ordering (under assumed FIFO wire order and single writer/reader) and the pre-#99 close-vs-delivery race in `gateway/internal/relaychannel/channel.go`. Does **not** model record fragmentation or PR #99's `beginDelivery`/`endDelivery` refcounting:

| Config / Invariant | Result | Finding |
| --- | --- | --- |
| `RelayNoise_current.cfg` / `StrictNonceOrder` | Pass | Single writer and single reader preserve monotonic nonce ordering under assumed FIFO wire order. |
| `RelayNoise_current.cfg` / `NoDeliveryAfterClose` | Counterexample | Pre-#99 gap: `Close()` ran `notifyClose()` without waiting for `readLoop`, and `relayEndpoint.deliver` did not check `c.closed` (fixed in PR #99 via active-delivery refcounting). |
| `RelayNoise_safe.cfg` | Pass | Guarding `deliver` atomically on `!closed` eliminates post-close delivery in this simplified model. |

## Next extensions (from `TODO.md`)

- Bounded liveness properties (eventual relay completion under fairness, eventual `pendingRemoval` drain)
- Browser rebinding and per-gateway share-ownership routing in `hub.go`
- Outer/inner DRR byte-deficit fairness across asymmetric frame sizes (e.g., 512 KiB interactive vs. 64 KiB bulk)
