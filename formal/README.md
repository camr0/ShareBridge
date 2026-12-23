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

Models relay preparation, symmetric agent-first and browser-first waits, relative pending deadlines, independent hello read timeout, direct early/timeout failures, bounded fallback delay, cleanup, and single-use JTI handling across:
- `signaling-server/internal/relay/registry.go`
- `signaling-server/internal/handler/relay_ws.go`
- `signaling-server/internal/handler/agent_ws.go` (`handleAuthOK`)
- `signaling-server/web/src/connectTransferChannel.js`
- `agent/internal/daemon/daemon.go` (`handleRelayPrepare`)

Time is scaled to discrete ticks while preserving strict orderings of production constants:
- Historical Bug 1: `7s < 10s < 120s` → `PendingWindow = 2, DirectTimeout = 3, TokenLifetime = 6`
- Current `main`: `10s < 45s < 120s` → `PendingWindow = 5, DirectTimeout = 3, FallbackDelay = 1, TokenLifetime = 7`

| Config / Invariant | Result | Scope & code reference |
| --- | --- | --- |
| `RelayFallback_bug1.cfg` / `FallbackNeverExpires` | Counterexample | Historical Bug 1 (`docs/superpowers/spikes/2026-09-15-v1-transport-bugs.md`) |
| `RelayFallback_current.cfg` / `NoActiveSessionKilledByTimeout` | Counterexample | End-to-end: Go `select` can pick timeout after `ready` closes and before acquiring `r.mu`, tearing down an active session (`signaling-server/internal/relay/registry.go:137-144`) |
| `RelayFallback_current.cfg` / `NoForeignJTIBound` | Counterexample | Registry-unit hardening (`AllowForeignJTI = TRUE`): `BindBrowserSocket` does not verify `jti == entry.session.JTI` (`signaling-server/internal/relay/registry.go:74-83`). End-to-end JWT minting pairs SID/JTI in `agent_ws.go:194-226` and `relay_ws.go:63-67`. |
| `RelayFallback_current.cfg` / `NoJTIRecycledWhileUnexpired` | Counterexample | Registry-unit hardening (`AllowFreshSessionSameJTI = TRUE`): `cleanupSessionLocked` deletes `spentJTI[entry.session.JTI]` at `signaling-server/internal/relay/registry.go:224` before JWT `exp`. End-to-end single-session binds also remove the SID at line 223, so `NoDoubleBindSameSession` prevents double-binding the same session. |
| `RelayFallback_current.cfg` / `NoStalePendingAfterDirect` | Counterexample | End-to-end: `MarkDirectSuccess` (`signaling-server/internal/relay/registry.go:187`) is only called in tests, never production |
| `RelayFallback_safe.cfg` | Pass | Fixed design with `PendingWindow > DirectTimeout + FallbackDelay`, symmetric waits, `MarkDirectSuccess`, no select race, strict JTI binding, and JTI retention until expiry. *(Does not prove unbounded fallback delays beyond `FallbackDelay`.)* |

### 2. `SignalingLifecycle.tla`

Models both `client.go` and `daemon.go` validation layers, operation-specific timeout policies, request identity and mode payloads, asynchronous server disconnect, tentative vs. acknowledged shares, `pendingRemoval` lifecycle, and single-slot hub agent ownership across:
- `agent/internal/signaling/client.go` (`sendAndWait`, `Listen`, `RegisterShareWithOptions`, `UnregisterShare`)
- `agent/internal/daemon/daemon.go` (`RevokeSession`, `applyMode`, `reregisterSessions`, `register`, `finalizeRemovedSession`)
- `agent/internal/daemon/integrations.go` (`retryRemovals`)
- `signaling-server/internal/hub/hub.go` (`RegisterAgent`, `UnregisterAgent`, `RegisterCode`, `UnregisterCode`)
- `signaling-server/internal/handler/agent_ws.go` (`IsCurrentAgent`, `handleRegisterShare`, `handleUnregisterShare`)

| Config / Invariant | Result | Scope & code reference |
| --- | --- | --- |
| `SignalingLifecycle_current.cfg` / `NoWrongCodeReturnedByClient` | Counterexample | Client layer only: `RegisterShareWithOptions` (`agent/internal/signaling/client.go:299-303`) returns mismatched `resp.Code` without verifying `opts.PreferredCode` (unlike `UnregisterShare` at lines 314-316); reply routing in `Listen` is at `client.go:425-441`. |
| `SignalingLifecycle_current.cfg` / `NoWrongCodeAcceptedByDaemon` | Pass | Production safeguard: `daemon.go:1483-1489` explicitly rejects mismatched `resp.Code` replies. |
| `SignalingLifecycle_current.cfg` / `NoSameCodeStaleAck` | Counterexample | **Real bug on `origin/main`:** with `TimeoutPolicy = "reregister_only"` (`daemon.go:1138-1148`), a timed-out `applyMode(c1, relay)` leaves its reply on the wire and satisfies a subsequent `applyMode(c1, direct)` even with `daemon.go:1483-1489` in place. |
| `SignalingLifecycle_multiagent.cfg` / `NoSilentDisplacement` | Counterexample | Bug 2: a second agent connecting with the same `api_key` silently overwrites `hub.agents[apiKey]` (`signaling-server/internal/hub/hub.go:50-61`) after the first agent already holds an **acknowledged** share. |
| `SignalingLifecycle_safe.cfg` | Pass | Single-agent safety (`MaxEpochs = 3`, `TimeoutPolicy = "all_ops"`, `CheckClientCode = TRUE`, `CheckDaemonCode = TRUE`). `NoLostPendingRemoval` checks preservation of removal tracking / current-epoch in-flight requests, not eventual retry liveness. *(Multi-agent displacement is intentionally tested separately in `SignalingLifecycle_multiagent.cfg`.)* |

### 3. `DownloadQuota.tla`

Models share-wide `max_downloads` enforcement across concurrent browser connections (`agent/internal/daemon/daemon.go:823-850`, `agent/internal/transfer/manager.go:333-342,460,931,1367-1369`):

| Config / Invariant | Result | Finding |
| --- | --- | --- |
| `DownloadQuota_current.cfg` / `ShareLimitNeverExceeded` | Counterexample | Each connection copies `session.Downloads` on connect (`daemon.go:829-831`), so two concurrent connections on a `max_downloads = 1` share both pass and complete. |
| `DownloadQuota_shared_only.cfg` / `ShareLimitNeverExceeded` | Counterexample | Even with a shared counter, checking at start (`manager.go:334`) and incrementing only on completion (`manager.go:460,931`) still allows concurrent downloads to exceed `MaxDownloads`. |
| `DownloadQuota_safe.cfg` | Pass | Atomically reserving a slot on the share (`completed + inFlight < MaxDownloads`) and releasing it on cancel guarantees both `ShareLimitNeverExceeded` and `AdmittedNeverExceedsLimit`. |

### 4. `MultilaneDRR.tla`

Models bounded per-class byte accounting, FIFO admission waiters, cancellation, `Close()`/writer-error draining, and the control burst cap in `agent/internal/multilane/scheduler.go` (scaled caps and burst limit):

| Config / Invariant | Result | Finding |
| --- | --- | --- |
| `MultilaneDRR_safe.cfg` | Pass | `BytesWithinCaps`, `BytesMatchAccounting`, `ControlBurstBounded`, `RequestConservation`, and `CleanOnTerminal` all hold across all reachable states. |
| `MultilaneDRR_burst_mutant.cfg` / `ControlBurstBounded` | Counterexample | Negative-control mutant skipping `ControlBurstLimit` when data is waiting. |
| `MultilaneDRR_leak_mutant.cfg` / `BytesMatchAccounting` | Counterexample | Negative-control mutant omitting byte decrement on queued cancel. |

### 5. `RelayNoise.tla`

Models Noise send/recv nonce ordering and close-vs-delivery races in `agent/internal/relaychannel/channel.go`:

| Config / Invariant | Result | Finding |
| --- | --- | --- |
| `RelayNoise_current.cfg` / `StrictNonceOrder` | Pass | Single writer (`scheduler.pump()`) and single reader (`readLoop`) preserve strict monotonic nonce ordering with zero reuse. |
| `RelayNoise_current.cfg` / `NoDeliveryAfterClose` | Counterexample | `Close()` (`channel.go:231-241`) calls `notifyClose()` without waiting for `readLoop`, and `relayEndpoint.deliver` (`channel.go:363-369`) does not check `c.closed` — so an already-decrypted message can be delivered after close callbacks fire. |
| `RelayNoise_safe.cfg` | Pass | Guarding `deliver` on `!closed` eliminates post-close delivery. |

## Next extensions (from `TODO.md` & thread `e586f828`)

- Bounded liveness properties (eventual relay completion under fairness, eventual `pendingRemoval` drain)
- Browser rebinding and per-agent share-ownership routing in `hub.go`
- Outer/inner DRR byte-deficit fairness across asymmetric frame sizes (e.g., 512 KiB interactive vs. 64 KiB bulk)
