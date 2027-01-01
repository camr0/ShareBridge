--------------------------- MODULE RelayFallback ---------------------------
(*
 * TLA+ specification of ShareBridge's relay preparation, peer waits,
 * timeout races, direct success/failure, fallback, cleanup, and JTI rules.
 *
 * Models:
 *   - signaling-server/internal/relay/registry.go
 *   - signaling-server/internal/handler/relay_ws.go
 *   - signaling-server/internal/handler/gateway_ws.go (handleAuthOK)
 *   - signaling-server/web/src/connectTransferChannel.js
 *   - gateway/internal/daemon/daemon.go (handleRelayPrepare)
 *
 * Time is modeled as discrete ticks t \in 0..MaxTime, preserving real
 * strict orderings:
 *   - Bug 1 (historical): PendingWindow=7s  < DirectTimeout=10s < TokenLifetime=120s
 *   - Pre-#97 baseline:   DirectTimeout=10s < PendingWindow=45s < TokenLifetime=120s
 *
 * Note on scope:
 *   - PR #97 fixed the select race and JTI checks on origin/main.
 *   - `MarkDirectSuccess` is not present on origin/main; `DirectCleanupEnabled`
 *     models the proposed cleanup behavior.
 *   - Registry-unit configs set AllowForeignJTI / AllowFreshSessionSameJTI = TRUE.
 *     EnforceJTIBinding = TRUE tests that the fixed registry rejects those inputs.
 *   - End-to-end configs enforce signed SID/JTI pairing from gateway_ws.go.
 *)
EXTENDS Integers, FiniteSets

CONSTANTS
    PendingWindow,               \* Server RELAY_PENDING_WAIT_WINDOW (ticks)
    DirectTimeout,               \* Browser DEFAULT_DIRECT_TIMEOUT_MS (ticks)
    HelloTimeout,                \* Server relay hello read timeout (ticks)
    FallbackDelay,               \* Max delay after direct failure before browser binds
    TokenLifetime,               \* JWT exp - iat (relay.TokenLifetime) (ticks)
    MaxTime,                     \* Bounded clock horizon (ticks)
    RelayAllowed,                \* Whether account quota/policy allows relay
    RelayOnly,                   \* Whether share requires relay without direct attempt
    AllowGoSelectRace,           \* TRUE models Go select firing timeout even when ready is closed
    AllowForeignJTI,             \* TRUE models Registry receiving jti_foreign != session.JTI
    EnforceJTIBinding,           \* TRUE models BindBrowserSocket rejecting jti != session.JTI
    DirectCleanupEnabled,        \* TRUE models releasing pending session on direct win
    ForgetJTIOnClose,            \* TRUE models cleanupSessionLocked deleting spentJTI[session.JTI]
    AllowFreshSessionSameJTI     \* TRUE models unit test creating a new session reusing session.JTI

ASSUME PendingWindow \in Nat /\ DirectTimeout \in Nat /\ HelloTimeout \in Nat
ASSUME FallbackDelay \in Nat /\ TokenLifetime \in Nat
ASSUME MaxTime >= DirectTimeout /\ MaxTime >= PendingWindow

VARIABLES
    t,                           \* Current discrete clock tick
    regState,                    \* "absent" | "pending" | "active" | "closed"
    expiresAt,                   \* Session/JWT expiry tick
    gatewayBound,                  \* Gateway socket bound
    browserBound,                \* Browser socket bound
    gatewayDeadline,               \* Relative deadline set when gateway enters waitForPeer (-1 = unset)
    browserDeadline,             \* Relative deadline set when browser enters waitForPeer (-1 = unset)
    gatewayWaitState,              \* "idle" | "waiting" | "timed_out_pre_lock" | "paired" | "timeout" | "closed"
    browserWaitState,            \* "idle" | "waiting" | "timed_out_pre_lock" | "paired" | "watching" | "timeout" | "closed"
    helloState,                  \* "open" | "expired" (independent hello read deadline)
    browserState,                \* "trying_direct" | "direct_ok" | "fallback_needed"
                                 \*   | "relay_ok" | "relay_failed_expired" | "relay_failed_hello"
                                 \*   | "failed_no_relay"
    fallbackFailAt,              \* Tick when direct failed (-1 = not yet)
    proxyStarted,                \* TRUE once the waiting peer returned from waitForPeer to run proxyRelayPair
    spentJTIs,                   \* Subset of {"jti_session", "jti_foreign"} in spentJTI map
    successfulSessionJTIBinds,   \* Count of successful BindBrowserSocket calls with jti_session
    successfulForeignJTIBinds,   \* Count of successful BindBrowserSocket calls with jti_foreign
    killedWhileActive,           \* TRUE if waitForPeer timeout cleanup tore down an active session
    stalePendingAfterDir,        \* TRUE if direct succeeded while session remained pending
    sessionGeneration            \* 1 = initial session, 2 = fresh session created (unit test only)

vars == <<
    t, regState, expiresAt, gatewayBound, browserBound, gatewayDeadline, browserDeadline,
    gatewayWaitState, browserWaitState, helloState, browserState, fallbackFailAt,
    proxyStarted, spentJTIs, successfulSessionJTIBinds, successfulForeignJTIBinds,
    killedWhileActive, stalePendingAfterDir, sessionGeneration
>>

Init ==
    /\ t = 0
    /\ regState = IF RelayAllowed THEN "pending" ELSE "absent"
    /\ expiresAt = TokenLifetime
    /\ gatewayBound = FALSE
    /\ browserBound = FALSE
    /\ gatewayDeadline = -1
    /\ browserDeadline = -1
    /\ gatewayWaitState = "idle"
    /\ browserWaitState = "idle"
    /\ helloState = "open"
    /\ browserState = IF RelayOnly
                         THEN (IF RelayAllowed THEN "fallback_needed" ELSE "failed_no_relay")
                         ELSE "trying_direct"
    /\ fallbackFailAt = IF RelayOnly /\ RelayAllowed THEN 0 ELSE -1
    /\ proxyStarted = FALSE
    /\ spentJTIs = {}
    /\ successfulSessionJTIBinds = 0
    /\ successfulForeignJTIBinds = 0
    /\ killedWhileActive = FALSE
    /\ stalePendingAfterDir = FALSE
    /\ sessionGeneration = 1

(*
 * Helper: cleanupSessionLocked (registry.go:216-225).
 * Deletes sessions[sid], closes ready/done channels, and (when ForgetJTIOnClose)
 * deletes spentJTI[entry.session.JTI] (line 224).
 *)
CleanupLocked ==
    /\ regState' = "closed"
    /\ IF ForgetJTIOnClose
          THEN spentJTIs' = spentJTIs \ {"jti_session"}
          ELSE spentJTIs' = spentJTIs

(* Helper: min(a, b). *)
Min(a, b) == IF a < b THEN a ELSE b

(*
 * Gateway handles relay_prepare, passes hello, and calls BindGatewaySocket.
 * Mirrors relay_ws.go:56-105 + registry.go:93-112.
 *)
GatewayBind ==
    /\ regState = "pending"
    /\ ~gatewayBound
    /\ helloState = "open"
    /\ t <= expiresAt
    /\ gatewayBound' = TRUE
    /\ IF browserBound
          THEN /\ regState' = "active"
               /\ gatewayWaitState' = "watching"
               /\ UNCHANGED gatewayDeadline
          ELSE /\ regState' = "pending"
               /\ gatewayWaitState' = "waiting"
               /\ gatewayDeadline' = Min(t + PendingWindow, expiresAt)
    /\ UNCHANGED <<t, expiresAt, browserBound, browserDeadline, browserWaitState,
                   helloState, browserState, fallbackFailAt, proxyStarted,
                   spentJTIs, successfulSessionJTIBinds, successfulForeignJTIBinds,
                   killedWhileActive, stalePendingAfterDir, sessionGeneration>>

(*
 * Browser fails direct path (early failure for t < DirectTimeout OR timeout at DirectTimeout).
 * Mirrors connectTransferChannel.js:39-55.
 *)
DirectFails ==
    /\ browserState = "trying_direct"
    /\ t <= DirectTimeout
    /\ browserState' = IF RelayAllowed THEN "fallback_needed" ELSE "failed_no_relay"
    /\ fallbackFailAt' = IF RelayAllowed THEN t ELSE -1
    /\ UNCHANGED <<t, regState, expiresAt, gatewayBound, browserBound, gatewayDeadline,
                   browserDeadline, gatewayWaitState, browserWaitState, helloState,
                   proxyStarted, spentJTIs, successfulSessionJTIBinds,
                   successfulForeignJTIBinds, killedWhileActive,
                   stalePendingAfterDir, sessionGeneration>>

(*
 * Direct WebRTC connection succeeds before DirectTimeout.
 *)
DirectSucceeds ==
    /\ browserState = "trying_direct"
    /\ t <= DirectTimeout
    /\ browserState' = "direct_ok"
    /\ IF DirectCleanupEnabled /\ regState = "pending"
          THEN /\ CleanupLocked
               /\ stalePendingAfterDir' = FALSE
               /\ IF gatewayWaitState = "waiting"
                     THEN gatewayWaitState' = "closed"
                     ELSE UNCHANGED gatewayWaitState
          ELSE /\ stalePendingAfterDir' = (regState = "pending")
               /\ UNCHANGED <<regState, spentJTIs, gatewayWaitState>>
    /\ UNCHANGED <<t, expiresAt, gatewayBound, browserBound, gatewayDeadline,
                   browserDeadline, browserWaitState, helloState, fallbackFailAt,
                   proxyStarted, successfulSessionJTIBinds, successfulForeignJTIBinds,
                   killedWhileActive, sessionGeneration>>

(*
 * Independent 10s hello read timeout on a relay WebSocket before Bind (relay_ws.go:17,34-43).
 * Models a browser whose fallback hello stalls past HelloTimeout.
 *)
BrowserHelloTimeout ==
    /\ browserState = "fallback_needed"
    /\ ~browserBound
    /\ helloState = "open"
    /\ t >= fallbackFailAt + HelloTimeout
    /\ helloState' = "expired"
    /\ browserState' = "relay_failed_hello"
    /\ UNCHANGED <<t, regState, expiresAt, gatewayBound, browserBound, gatewayDeadline,
                   browserDeadline, gatewayWaitState, browserWaitState, fallbackFailAt,
                   proxyStarted, spentJTIs, successfulSessionJTIBinds,
                   successfulForeignJTIBinds, killedWhileActive,
                   stalePendingAfterDir, sessionGeneration>>

(*
 * Browser calls BindBrowserSocket (registry.go:73-91).
 * Note: browser can arrive before OR after the gateway (symmetric waiting).
 * In end-to-end configs (AllowForeignJTI = FALSE), signed JWTs only carry jti_session.
 *)
BrowserBind(jti) ==
    /\ (browserState = "fallback_needed"
        \/ (sessionGeneration = 2 /\ regState = "pending"))
    /\ (jti = "jti_session" \/ (AllowForeignJTI /\ jti = "jti_foreign"))
    /\ helloState = "open"
    /\ (browserState /= "fallback_needed" \/ t <= fallbackFailAt + FallbackDelay)
    /\ jti \notin spentJTIs
    /\ IF EnforceJTIBinding /\ jti /= "jti_session"
          THEN UNCHANGED <<regState, spentJTIs, browserBound, browserState,
                           browserWaitState, browserDeadline,
                           successfulSessionJTIBinds, successfulForeignJTIBinds>>
          ELSE IF regState \in {"pending", "active"} /\ t <= expiresAt
          THEN /\ spentJTIs' = spentJTIs \union {jti}
               /\ browserBound' = TRUE
               /\ IF jti = "jti_session"
                     THEN /\ successfulSessionJTIBinds' = successfulSessionJTIBinds + 1
                          /\ UNCHANGED successfulForeignJTIBinds
                     ELSE /\ successfulForeignJTIBinds' = successfulForeignJTIBinds + 1
                          /\ UNCHANGED successfulSessionJTIBinds
               /\ IF gatewayBound
                     THEN /\ regState' = "active"
                          /\ browserState' = "relay_ok"
                          /\ browserWaitState' = "watching"
                          /\ UNCHANGED browserDeadline
                     ELSE /\ regState' = "pending"
                          /\ browserState' = "relay_ok"
                          /\ browserWaitState' = "waiting"
                          /\ browserDeadline' = Min(t + PendingWindow, expiresAt)
          ELSE /\ browserState' = "relay_failed_expired"
               /\ UNCHANGED <<regState, spentJTIs, browserBound, browserWaitState,
                              browserDeadline, successfulSessionJTIBinds,
                              successfulForeignJTIBinds>>
    /\ UNCHANGED <<t, expiresAt, gatewayBound, gatewayDeadline, gatewayWaitState,
                   helloState, fallbackFailAt, proxyStarted, killedWhileActive,
                   stalePendingAfterDir, sessionGeneration>>

(*
 * Waiting peer observes ready closed and enters proxyRelayPair (relay_ws.go:96-105).
 *)
GatewayWaitPaired ==
    /\ gatewayWaitState = "waiting"
    /\ browserBound
    /\ regState = "active"
    /\ gatewayWaitState' = "paired"
    /\ proxyStarted' = TRUE
    /\ UNCHANGED <<t, regState, expiresAt, gatewayBound, browserBound, gatewayDeadline,
                   browserDeadline, browserWaitState, helloState, browserState,
                   fallbackFailAt, spentJTIs, successfulSessionJTIBinds,
                   successfulForeignJTIBinds, killedWhileActive,
                   stalePendingAfterDir, sessionGeneration>>

BrowserWaitPaired ==
    /\ browserWaitState = "waiting"
    /\ gatewayBound
    /\ regState = "active"
    /\ browserWaitState' = "paired"
    /\ proxyStarted' = TRUE
    /\ UNCHANGED <<t, regState, expiresAt, gatewayBound, browserBound, gatewayDeadline,
                   browserDeadline, gatewayWaitState, helloState, browserState,
                   fallbackFailAt, spentJTIs, successfulSessionJTIBinds,
                   successfulForeignJTIBinds, killedWhileActive,
                   stalePendingAfterDir, sessionGeneration>>

(*
 * Timeout branch selected in waitForPeer, BEFORE acquiring r.mu (registry.go:137-143).
 * Models the real two-step race: Go select picks time.After, then acquires r.mu later.
 *)
GatewaySelectTimeout ==
    /\ gatewayWaitState = "waiting"
    /\ gatewayDeadline >= 0
    /\ t >= gatewayDeadline
    /\ (AllowGoSelectRace \/ ~browserBound)
    /\ gatewayWaitState' = "timed_out_pre_lock"
    /\ UNCHANGED <<t, regState, expiresAt, gatewayBound, browserBound, gatewayDeadline,
                   browserDeadline, browserWaitState, helloState, browserState,
                   fallbackFailAt, proxyStarted, spentJTIs,
                   successfulSessionJTIBinds, successfulForeignJTIBinds,
                   killedWhileActive, stalePendingAfterDir, sessionGeneration>>

BrowserSelectTimeout ==
    /\ browserWaitState = "waiting"
    /\ browserDeadline >= 0
    /\ t >= browserDeadline
    /\ (AllowGoSelectRace \/ ~gatewayBound)
    /\ browserWaitState' = "timed_out_pre_lock"
    /\ UNCHANGED <<t, regState, expiresAt, gatewayBound, browserBound, gatewayDeadline,
                   browserDeadline, gatewayWaitState, helloState, browserState,
                   fallbackFailAt, proxyStarted, spentJTIs,
                   successfulSessionJTIBinds, successfulForeignJTIBinds,
                   killedWhileActive, stalePendingAfterDir, sessionGeneration>>

(*
 * Timeout handler acquires r.mu (registry.go:141-143).
 * - When AllowGoSelectRace = TRUE (origin/main), it calls cleanupSessionLocked
 *   unconditionally, even if the peer bound between select and Lock().
 * - When AllowGoSelectRace = FALSE (fixed), it re-checks regState = "active"
 *   under r.mu and returns the paired peer instead of cleaning up.
 *)
GatewayTimeoutCleanup ==
    /\ gatewayWaitState = "timed_out_pre_lock"
    /\ IF regState = "active" /\ ~AllowGoSelectRace
          THEN /\ gatewayWaitState' = "paired"
               /\ proxyStarted' = TRUE
               /\ UNCHANGED <<regState, spentJTIs, killedWhileActive>>
          ELSE /\ IF regState = "active"
                     THEN killedWhileActive' = TRUE
                     ELSE UNCHANGED killedWhileActive
               /\ CleanupLocked
               /\ gatewayWaitState' = "timeout"
               /\ UNCHANGED proxyStarted
    /\ UNCHANGED <<t, expiresAt, gatewayBound, browserBound, gatewayDeadline,
                   browserDeadline, browserWaitState, helloState, browserState,
                   fallbackFailAt, successfulSessionJTIBinds,
                   successfulForeignJTIBinds, stalePendingAfterDir, sessionGeneration>>

BrowserTimeoutCleanup ==
    /\ browserWaitState = "timed_out_pre_lock"
    /\ IF regState = "active" /\ ~AllowGoSelectRace
          THEN /\ browserWaitState' = "paired"
               /\ proxyStarted' = TRUE
               /\ UNCHANGED <<regState, spentJTIs, killedWhileActive>>
          ELSE /\ IF regState = "active"
                     THEN killedWhileActive' = TRUE
                     ELSE UNCHANGED killedWhileActive
               /\ CleanupLocked
               /\ browserWaitState' = "timeout"
               /\ UNCHANGED proxyStarted
    /\ UNCHANGED <<t, expiresAt, gatewayBound, browserBound, gatewayDeadline,
                   browserDeadline, gatewayWaitState, helloState, browserState,
                   fallbackFailAt, successfulSessionJTIBinds,
                   successfulForeignJTIBinds, stalePendingAfterDir, sessionGeneration>>

(*
 * Periodic CleanupExpired removes inactive expired sessions (registry.go:205-214).
 *)
PeriodicCleanupExpired ==
    /\ regState = "pending"
    /\ t > expiresAt
    /\ CleanupLocked
    /\ UNCHANGED <<t, expiresAt, gatewayBound, browserBound, gatewayDeadline,
                   browserDeadline, gatewayWaitState, browserWaitState, helloState,
                   browserState, fallbackFailAt, proxyStarted,
                   successfulSessionJTIBinds, successfulForeignJTIBinds,
                   killedWhileActive, stalePendingAfterDir, sessionGeneration>>

(*
 * Active relay session closes normally AFTER proxyRelayPair started (relay_ws.go:118-125).
 *)
CloseActiveRelay ==
    /\ regState = "active"
    /\ proxyStarted
    /\ CleanupLocked
    /\ gatewayWaitState' = "closed"
    /\ browserWaitState' = "closed"
    /\ UNCHANGED <<t, expiresAt, gatewayBound, browserBound, gatewayDeadline,
                   browserDeadline, helloState, browserState, fallbackFailAt,
                   proxyStarted, successfulSessionJTIBinds, successfulForeignJTIBinds,
                   killedWhileActive, stalePendingAfterDir, sessionGeneration>>

(*
 * Registry unit-test scenario only: after a session using jti_session closed
 * before expiresAt, a fresh session reusing the same JTI is created so TLC can
 * check whether BindBrowserSocket actually succeeds a second time.
 *)
CreateFreshSessionSameJTI ==
    /\ AllowFreshSessionSameJTI
    /\ sessionGeneration = 1
    /\ regState = "closed"
    /\ successfulSessionJTIBinds >= 1
    /\ t <= expiresAt
    /\ sessionGeneration' = 2
    /\ regState' = "pending"
    /\ browserBound' = FALSE
    /\ gatewayBound' = FALSE
    /\ gatewayWaitState' = "idle"
    /\ browserWaitState' = "idle"
    /\ gatewayDeadline' = -1
    /\ browserDeadline' = -1
    /\ UNCHANGED <<t, expiresAt, helloState, browserState, fallbackFailAt,
                   proxyStarted, spentJTIs, successfulSessionJTIBinds,
                   successfulForeignJTIBinds, killedWhileActive,
                   stalePendingAfterDir>>

(*
 * Advance clock by one tick.
 * Do not skip past an overdue DirectTimeout or FallbackDelay deadline when
 * fallback/direct must act within its modeled bound.
 *)
Tick ==
    /\ t < MaxTime
    /\ ~(browserState = "trying_direct" /\ t = DirectTimeout)
    /\ ~(browserState = "fallback_needed" /\ t = fallbackFailAt + FallbackDelay)
    /\ t' = t + 1
    /\ UNCHANGED <<regState, expiresAt, gatewayBound, browserBound, gatewayDeadline,
                   browserDeadline, gatewayWaitState, browserWaitState, helloState,
                   browserState, fallbackFailAt, proxyStarted, spentJTIs,
                   successfulSessionJTIBinds, successfulForeignJTIBinds,
                   killedWhileActive, stalePendingAfterDir, sessionGeneration>>

DoneStutter ==
    /\ t = MaxTime
    /\ UNCHANGED vars

Next ==
    \/ GatewayBind
    \/ DirectFails
    \/ DirectSucceeds
    \/ BrowserHelloTimeout
    \/ \E jti \in {"jti_session", "jti_foreign"} : BrowserBind(jti)
    \/ GatewayWaitPaired
    \/ BrowserWaitPaired
    \/ GatewaySelectTimeout
    \/ BrowserSelectTimeout
    \/ GatewayTimeoutCleanup
    \/ BrowserTimeoutCleanup
    \/ PeriodicCleanupExpired
    \/ CloseActiveRelay
    \/ CreateFreshSessionSameJTI
    \/ Tick
    \/ DoneStutter

Spec == Init /\ [][Next]_vars

(* --- Invariants --- *)

TypeOK ==
    /\ t \in 0..MaxTime
    /\ regState \in {"absent", "pending", "active", "closed"}
    /\ gatewayBound \in BOOLEAN
    /\ browserBound \in BOOLEAN
    /\ helloState \in {"open", "expired"}
    /\ browserState \in {"trying_direct", "direct_ok", "fallback_needed",
                         "relay_ok", "relay_failed_expired", "relay_failed_hello",
                         "failed_no_relay"}
    /\ spentJTIs \subseteq {"jti_session", "jti_foreign"}
    /\ successfulSessionJTIBinds \in Nat
    /\ successfulForeignJTIBinds \in Nat

\* Bug 1 check: fallback must not encounter an expired pending session.
FallbackNeverExpires ==
    browserState /= "relay_failed_expired"

\* Single-session model invariant (not a general duplicate-bind proof).
NoDoubleBindSameSession ==
    sessionGeneration = 1 => successfulSessionJTIBinds <= 1

\* Registry-hardening check (unit test with AllowFreshSessionSameJTI = TRUE):
\* spent session JTI must not succeed on a second bind before expiresAt.
NoJTIRecycledWhileUnexpired ==
    successfulSessionJTIBinds <= 1

\* Registry-hardening check (unit test with AllowForeignJTI = TRUE):
\* BindBrowserSocket must never succeed with a JTI different from entry.session.JTI.
NoForeignJTIBound ==
    successfulForeignJTIBinds = 0

\* Go select race check in registry.waitForPeer (registry.go:137-144).
NoActiveSessionKilledByTimeout ==
    ~killedWhileActive

\* Pending relay cleanup check: direct win should not leave session pending.
NoStalePendingAfterDirect ==
    ~stalePendingAfterDir

=============================================================================
