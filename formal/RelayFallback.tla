--------------------------- MODULE RelayFallback ---------------------------
(*
 * TLA+ specification of ShareBridge's relay preparation, timeout, direct
 * success, fallback, cleanup, and single-use JTI handling.
 *
 * Models:
 *   - signaling-server/internal/relay/registry.go
 *   - signaling-server/internal/handler/relay_ws.go
 *   - signaling-server/internal/handler/agent_ws.go (handleAuthOK)
 *   - signaling-server/web/src/connectTransferChannel.js
 *   - agent/internal/daemon/daemon.go (handleRelayPrepare)
 *
 * Time is modeled as a discrete tick t \in 0..MaxTime. Real defaults preserve
 * the same strict orderings:
 *   - Bug 1 (historical): PendingWindow=7s  < DirectTimeout=10s < TokenLifetime=120s
 *   - Current main:       DirectTimeout=10s < PendingWindow=45s < TokenLifetime=120s
 *)
EXTENDS Integers, FiniteSets

CONSTANTS
    PendingWindow,        \* Server RELAY_PENDING_WAIT_WINDOW (ticks)
    DirectTimeout,        \* Browser DEFAULT_DIRECT_TIMEOUT_MS (ticks)
    TokenLifetime,        \* JWT exp - iat (relay.TokenLifetime) (ticks)
    MaxTime,              \* Bounded model-checking horizon (ticks)
    RelayAllowed,         \* Whether account quota/policy allows relay
    AllowGoSelectRace,    \* TRUE models non-deterministic select in registry.waitForPeer
    AllowForeignJTI,      \* TRUE models BindBrowserSocket not verifying jti == session.JTI
    DirectCleanupEnabled, \* TRUE models calling registry.MarkDirectSuccess on direct win
    ForgetJTIOnClose      \* TRUE models cleanupSessionLocked deleting spentJTI[session.JTI]

ASSUME PendingWindow \in Nat /\ DirectTimeout \in Nat /\ TokenLifetime \in Nat
ASSUME MaxTime >= DirectTimeout /\ MaxTime >= PendingWindow

VARIABLES
    t,                    \* Current discrete clock tick
    regState,             \* "absent" | "pending" | "active" | "closed"
    expiresAt,            \* Session/JWT expiry tick
    agentBound,           \* Agent WebSocket bound to relay session
    browserBound,         \* Browser WebSocket bound to relay session
    agentWaitOutcome,     \* "idle" | "waiting" | "paired" | "timeout" | "unknown"
    browserState,         \* "trying_direct" | "direct_ok" | "fallback_needed"
                          \*   | "relay_ok" | "relay_failed_expired" | "failed_no_relay"
    sessionJTI,           \* "jti_session" (JTI issued for this pending session)
    spentJTIs,            \* Subset of {"jti_session", "jti_foreign"} currently in spentJTI
    usedSessionJTI,       \* TRUE once jti_session has been accepted by BindBrowserSocket
    killedWhileActive,    \* TRUE if waitForPeer timeout branch cleaned up an active session
    foreignJTIBound,      \* TRUE if browser bound using jti_foreign != sessionJTI
    sessionJTIReplayed,   \* TRUE if jti_session was accepted a second time before expiry
    stalePendingAfterDir  \* TRUE if direct succeeded while server session stayed pending

vars == <<
    t, regState, expiresAt, agentBound, browserBound, agentWaitOutcome,
    browserState, sessionJTI, spentJTIs, usedSessionJTI,
    killedWhileActive, foreignJTIBound, sessionJTIReplayed, stalePendingAfterDir
>>

Init ==
    /\ t = 0
    /\ regState = IF RelayAllowed THEN "pending" ELSE "absent"
    /\ expiresAt = TokenLifetime
    /\ agentBound = FALSE
    /\ browserBound = FALSE
    /\ agentWaitOutcome = "idle"
    /\ browserState = "trying_direct"
    /\ sessionJTI = "jti_session"
    /\ spentJTIs = {}
    /\ usedSessionJTI = FALSE
    /\ killedWhileActive = FALSE
    /\ foreignJTIBound = FALSE
    /\ sessionJTIReplayed = FALSE
    /\ stalePendingAfterDir = FALSE

(*
 * Registry cleanupSessionLocked: closes channels, removes session, and
 * deletes spentJTI[entry.session.JTI]. Note: if a foreign JTI was spent, it
 * is leaked; and deleting session.JTI forgets that the token was already used.
 *)
CleanupLocked ==
    /\ regState' = "closed"
    /\ IF ForgetJTIOnClose
          THEN spentJTIs' = spentJTIs \ {sessionJTI}
          ELSE spentJTIs' = spentJTIs

(*
 * Agent handles relay_prepare and calls BindAgentSocket + WaitForBrowser.
 * Mirrors relay_ws.go + registry.go: agent binds before direct timeout.
 *)
AgentBind ==
    /\ regState = "pending"
    /\ ~agentBound
    /\ t <= expiresAt
    /\ agentBound' = TRUE
    /\ IF browserBound
          THEN /\ regState' = "active"
               /\ agentWaitOutcome' = "paired"
          ELSE /\ regState' = "pending"
               /\ agentWaitOutcome' = "waiting"
    /\ UNCHANGED <<t, expiresAt, browserBound, browserState, sessionJTI, spentJTIs,
                   usedSessionJTI, killedWhileActive, foreignJTIBound,
                   sessionJTIReplayed, stalePendingAfterDir>>

(*
 * Agent waitForPeer observes browserReady closed and proceeds to proxyRelayPair.
 *)
AgentWaitPaired ==
    /\ agentWaitOutcome = "waiting"
    /\ browserBound
    /\ regState = "active"
    /\ agentWaitOutcome' = "paired"
    /\ UNCHANGED <<t, regState, expiresAt, agentBound, browserBound, browserState,
                   sessionJTI, spentJTIs, usedSessionJTI, killedWhileActive,
                   foreignJTIBound, sessionJTIReplayed, stalePendingAfterDir>>

(*
 * Agent waitForPeer hits its timeout branch (t >= min(PendingWindow, expiresAt)).
 * When AllowGoSelectRace = TRUE, Go's select may pick time.After even if
 * browserReady is already closed (regState = "active").
 *)
AgentWaitTimeout ==
    /\ agentWaitOutcome = "waiting"
    /\ t >= IF expiresAt < PendingWindow THEN expiresAt ELSE PendingWindow
    /\ (AllowGoSelectRace \/ ~browserBound)
    /\ IF regState = "active"
          THEN killedWhileActive' = TRUE
          ELSE UNCHANGED killedWhileActive
    /\ CleanupLocked
    /\ agentWaitOutcome' = "timeout"
    /\ UNCHANGED <<t, expiresAt, agentBound, browserBound, browserState,
                   sessionJTI, usedSessionJTI, foreignJTIBound,
                   sessionJTIReplayed, stalePendingAfterDir>>

(*
 * Direct WebRTC connection succeeds before DirectTimeout.
 * In current main (DirectCleanupEnabled = FALSE), MarkDirectSuccess is never
 * called in production, leaving the server session pending until timeout.
 *)
DirectSucceeds ==
    /\ browserState = "trying_direct"
    /\ t <= DirectTimeout
    /\ browserState' = "direct_ok"
    /\ IF DirectCleanupEnabled /\ regState = "pending"
          THEN /\ CleanupLocked
               /\ stalePendingAfterDir' = FALSE
               /\ IF agentWaitOutcome = "waiting"
                     THEN agentWaitOutcome' = "unknown"
                     ELSE UNCHANGED agentWaitOutcome
          ELSE /\ stalePendingAfterDir' = (regState = "pending")
               /\ UNCHANGED <<regState, spentJTIs, agentWaitOutcome>>
    /\ UNCHANGED <<t, expiresAt, agentBound, browserBound, sessionJTI,
                   usedSessionJTI, killedWhileActive, foreignJTIBound,
                   sessionJTIReplayed>>

(*
 * Direct WebRTC connection fails (either immediately before timeout or at DirectTimeout).
 * Browser falls back to relay if RelayAllowed, otherwise fails cleanly.
 *)
DirectFails ==
    /\ browserState = "trying_direct"
    /\ t >= DirectTimeout
    /\ browserState' = IF RelayAllowed THEN "fallback_needed" ELSE "failed_no_relay"
    /\ UNCHANGED <<t, regState, expiresAt, agentBound, browserBound, agentWaitOutcome,
                   sessionJTI, spentJTIs, usedSessionJTI, killedWhileActive,
                   foreignJTIBound, sessionJTIReplayed, stalePendingAfterDir>>

(*
 * Browser calls BindBrowserSocket immediately upon entering fallback_needed
 * (t = DirectTimeout in the normal fallback path, matching connectTransferChannel.js).
 *)
BrowserBind(jti) ==
    /\ browserState = "fallback_needed"
    /\ t = DirectTimeout
    /\ (jti = sessionJTI \/ (AllowForeignJTI /\ jti = "jti_foreign"))
    /\ jti \notin spentJTIs
    /\ IF regState \in {"pending", "active"} /\ t <= expiresAt
          THEN /\ spentJTIs' = spentJTIs \union {jti}
               /\ browserBound' = TRUE
               /\ IF jti = "jti_foreign"
                     THEN foreignJTIBound' = TRUE
                     ELSE UNCHANGED foreignJTIBound
               /\ IF jti = sessionJTI
                     THEN /\ IF usedSessionJTI THEN sessionJTIReplayed' = TRUE ELSE UNCHANGED sessionJTIReplayed
                          /\ usedSessionJTI' = TRUE
                     ELSE UNCHANGED <<usedSessionJTI, sessionJTIReplayed>>
               /\ IF agentBound
                     THEN /\ regState' = "active"
                          /\ browserState' = "relay_ok"
                     ELSE /\ regState' = "pending"
                          /\ browserState' = "fallback_needed"
          ELSE /\ browserState' = "relay_failed_expired"
               /\ UNCHANGED <<regState, spentJTIs, browserBound, usedSessionJTI,
                              foreignJTIBound, sessionJTIReplayed>>
    /\ UNCHANGED <<t, expiresAt, agentBound, agentWaitOutcome, sessionJTI,
                   killedWhileActive, stalePendingAfterDir>>

(*
 * Models attempting to replay sessionJTI against a freshly created/re-checked
 * session after CleanupLocked cleared spentJTI[sessionJTI] while t <= expiresAt.
 * Captures the fact that spentJTI forgets spent JTIs when the session closes,
 * even though the JWT (exp = expiresAt) is still cryptographically valid.
 *)
ReplayAfterCleanup ==
    /\ regState = "closed"
    /\ usedSessionJTI
    /\ t <= expiresAt
    /\ sessionJTI \notin spentJTIs
    /\ sessionJTIReplayed' = TRUE
    /\ UNCHANGED <<t, regState, expiresAt, agentBound, browserBound, agentWaitOutcome,
                   browserState, sessionJTI, spentJTIs, usedSessionJTI,
                   killedWhileActive, foreignJTIBound, stalePendingAfterDir>>

(*
 * Active relay session closes normally (calls CloseSession -> cleanupSessionLocked).
 *)
CloseActiveRelay ==
    /\ regState = "active"
    /\ CleanupLocked
    /\ UNCHANGED <<t, expiresAt, agentBound, browserBound, agentWaitOutcome,
                   browserState, sessionJTI, usedSessionJTI,
                   killedWhileActive, foreignJTIBound, sessionJTIReplayed,
                   stalePendingAfterDir>>

(*
 * Advance discrete clock by one tick.
 * Do not skip past an overdue DirectTimeout so browser reacts at DirectTimeout.
 *)
Tick ==
    /\ t < MaxTime
    /\ ~(browserState = "trying_direct" /\ t = DirectTimeout)
    /\ t' = t + 1
    /\ UNCHANGED <<regState, expiresAt, agentBound, browserBound, agentWaitOutcome,
                   browserState, sessionJTI, spentJTIs, usedSessionJTI,
                   killedWhileActive, foreignJTIBound, sessionJTIReplayed,
                   stalePendingAfterDir>>

DoneStutter ==
    /\ t = MaxTime
    /\ UNCHANGED vars

Next ==
    \/ AgentBind
    \/ AgentWaitPaired
    \/ AgentWaitTimeout
    \/ DirectSucceeds
    \/ DirectFails
    \/ \E jti \in {"jti_session", "jti_foreign"} : BrowserBind(jti)
    \/ ReplayAfterCleanup
    \/ CloseActiveRelay
    \/ Tick
    \/ DoneStutter

Spec == Init /\ [][Next]_vars

(* --- Invariants --- *)

TypeOK ==
    /\ t \in 0..MaxTime
    /\ regState \in {"absent", "pending", "active", "closed"}
    /\ agentBound \in BOOLEAN
    /\ browserBound \in BOOLEAN
    /\ agentWaitOutcome \in {"idle", "waiting", "paired", "timeout", "unknown"}
    /\ browserState \in {"trying_direct", "direct_ok", "fallback_needed",
                         "relay_ok", "relay_failed_expired", "failed_no_relay"}
    /\ spentJTIs \subseteq {"jti_session", "jti_foreign"}

\* Bug 1 check: if the agent bound and relay is allowed, fallback must never
\* hit an already-expired pending session when PendingWindow > DirectTimeout.
FallbackNeverExpires ==
    browserState /= "relay_failed_expired"

\* Go select race check in registry.waitForPeer (registry.go:137-144).
NoActiveSessionKilledByTimeout ==
    ~killedWhileActive

\* JTI binding check in registry.BindBrowserSocket (registry.go:74-83).
NoForeignJTIBound ==
    ~foreignJTIBound

\* JTI replay window check in registry.cleanupSessionLocked (registry.go:220).
NoJTIForgottenBeforeExpiry ==
    ~sessionJTIReplayed

\* Pending relay cleanup check: direct win should not leave session pending.
NoStalePendingAfterDirect ==
    ~stalePendingAfterDir

=============================================================================
