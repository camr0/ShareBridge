--------------------------- MODULE DownloadQuota ---------------------------
(*
 * TLA+ specification of ShareBridge's share-wide max_downloads enforcement.
 *
 * Models:
 *   - gateway/internal/daemon/daemon.go (per-connection Manager setup & OnDownloadComplete)
 *   - gateway/internal/transfer/manager.go
 *
 * Compares two modes:
 *   - AtomicReserve = FALSE (pre-#98 baseline): each connection copies session.Downloads
 *     on connect, checks its local copy at download start, and increments only on
 *     completion. Two concurrent tabs (or a shared check-then-complete race)
 *     can exceed MaxDownloads.
 *   - AtomicReserve = TRUE (fixed in PR #98): one shared slot is atomically reserved on
 *     the share before transfer begins (completed + inFlight < MaxDownloads), released
 *     on failure/cancel, and converted to completed on finish.
 *)
EXTENDS Integers, FiniteSets

CONSTANTS
    Clients,          \* Set of browser connections, e.g. {"b1", "b2"}
    MaxDownloads,         \* Share limit (e.g., 1)
    AtomicReserve,        \* FALSE = pre-#98 baseline, TRUE = atomic share-wide reservation (PR #98)
    SharedCounter,        \* FALSE = per-connection snapshot copy (pre-#98), TRUE = shared counter
    OneInFlightPerClient  \* TRUE restricts each client to 1 active download to isolate cross-client races

ASSUME MaxDownloads \in Nat /\ MaxDownloads >= 1

VARIABLES
    sessionDownloads, \* Share-wide completed download count (daemon session.Downloads)
    connected,        \* Subset of Clients currently connected
    localCount,       \* [b \in Clients -> Nat] (manager.downloads snapshot)
    inFlight,         \* [b \in Clients -> Nat] (active downloads started by b)
    completed         \* [b \in Clients -> Nat] (completed downloads by b)

vars == <<sessionDownloads, connected, localCount, inFlight, completed>>

TotalInFlight ==
    LET Sum[S \in SUBSET Clients] ==
        IF S = {} THEN 0
        ELSE LET b == CHOOSE x \in S : TRUE IN inFlight[b] + Sum[S \ {b}]
    IN Sum[Clients]

Init ==
    /\ sessionDownloads = 0
    /\ connected = {}
    /\ localCount = [b \in Clients |-> 0]
    /\ inFlight = [b \in Clients |-> 0]
    /\ completed = [b \in Clients |-> 0]

(*
 * Browser opens a connection and daemon creates a transfer.Manager.
 * Mirrors daemon.go:829-831: copies session.Downloads into m.downloads.
 *)
Connect(b) ==
    /\ b \notin connected
    /\ connected' = connected \union {b}
    /\ localCount' = [localCount EXCEPT ![b] = sessionDownloads]
    /\ UNCHANGED <<sessionDownloads, inFlight, completed>>

(*
 * Browser starts a download request (manager.go:334).
 * - Current main: checks localCount[b] < MaxDownloads (no reservation!).
 * - Fixed: atomically checks sessionDownloads + TotalInFlight < MaxDownloads.
 *)
StartDownload(b) ==
    /\ b \in connected
    /\ (~OneInFlightPerClient \/ inFlight[b] = 0)
    /\ IF AtomicReserve
          THEN /\ sessionDownloads + TotalInFlight < MaxDownloads
               /\ inFlight' = [inFlight EXCEPT ![b] = @ + 1]
          ELSE /\ (IF SharedCounter
                      THEN sessionDownloads < MaxDownloads
                      ELSE localCount[b] < MaxDownloads)
               /\ inFlight' = [inFlight EXCEPT ![b] = @ + 1]
    /\ UNCHANGED <<sessionDownloads, connected, localCount, completed>>

(*
 * Download finishes cleanly: increments local and share-wide counters.
 * Mirrors manager.go:460,931 + daemon.go:842-852.
 *)
CompleteDownload(b) ==
    /\ inFlight[b] > 0
    /\ inFlight' = [inFlight EXCEPT ![b] = @ - 1]
    /\ completed' = [completed EXCEPT ![b] = @ + 1]
    /\ sessionDownloads' = sessionDownloads + 1
    /\ localCount' = [localCount EXCEPT ![b] = @ + 1]
    /\ UNCHANGED connected

(*
 * Download aborts/cancels before completing.
 * With AtomicReserve, the reserved slot is released without incrementing sessionDownloads.
 *)
CancelDownload(b) ==
    /\ inFlight[b] > 0
    /\ inFlight' = [inFlight EXCEPT ![b] = @ - 1]
    /\ UNCHANGED <<sessionDownloads, connected, localCount, completed>>

Next ==
    \/ \E b \in Clients : Connect(b)
    \/ \E b \in Clients : StartDownload(b)
    \/ \E b \in Clients : CompleteDownload(b)
    \/ \E b \in Clients : CancelDownload(b)

Spec == Init /\ [][Next]_vars

(* --- Invariants --- *)

TypeOK ==
    /\ sessionDownloads \in Nat
    /\ connected \subseteq Clients
    /\ localCount \in [Clients -> Nat]
    /\ inFlight \in [Clients -> Nat]
    /\ completed \in [Clients -> Nat]

\* Core rule: total completed downloads across the whole share must never exceed MaxDownloads.
ShareLimitNeverExceeded ==
    sessionDownloads <= MaxDownloads

\* Stronger rule: completed + currently admitted in-flight downloads must never exceed MaxDownloads.
AdmittedNeverExceedsLimit ==
    sessionDownloads + TotalInFlight <= MaxDownloads

=============================================================================
