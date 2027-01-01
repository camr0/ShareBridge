--------------------------- MODULE MultilaneDRR ---------------------------
(*
 * TLA+ specification of ShareBridge's multilane scheduler byte accounting,
 * admission waiters, cancellation, close/error termination, and bounded
 * control burst limit.
 *
 * Models gateway/internal/multilane/scheduler.go (scaled capacities & burst limit):
 *   - ControlBurstLimit = 2 (models real ControlBurstLimit = 8)
 *   - Per-class queue byte caps: bytes[c] = queuedBytes[c] + activeBytes[c] <= Cap[c]
 *   - Admission waiters block when bytes[c] + size > Cap[c] and admit in FIFO order
 *   - Caller cancellation models head removal from waiters/queues (production
 *     scheduler.go removes specific queued/waiting requests by identity)
 *   - Negative-control mutants verify invariants catch real accounting / burst bugs
 *)
EXTENDS Integers, Sequences, FiniteSets

CONSTANTS
    Classes,                  \* {"ctrl", "media", "bulk"}
    CapBytes,                 \* Per-class cap (scaled integer, e.g., 2)
    ControlBurstLimit,        \* Scaled control burst limit (e.g., 2)
    MaxRequests,              \* Total requests generated in bounded check
    AllowControlBurstBug,     \* Mutant: TRUE skips ControlBurstLimit when data is waiting
    AllowCancelLeakBug        \* Mutant: TRUE forgets to subtract bytes on queued cancel

Sizes == 1..CapBytes
NoneActive == [id |-> 0, class |-> "none", size |-> 0]

VARIABLES
    nextId,                   \* Next request ID
    queues,                   \* [c \in Classes -> Seq([id, size])]
    waiters,                  \* [c \in Classes -> Seq([id, size])]
    bytes,                    \* [c \in Classes -> Int] (tracked s.bytes[c])
    active,                   \* "none" | [id, class, size]
    terminal,                 \* BOOLEAN (s.terminal != nil)
    controlBurst,             \* Consecutive control writes while data waiting
    completed,                \* Count of requests finished (writer returned)
    canceled,                 \* Count of requests canceled before writer started
    failed,                   \* Count of requests failed due to Close / writer error
    burstViolated             \* TRUE if control wrote > ControlBurstLimit while data waited

vars == <<
    nextId, queues, waiters, bytes, active, terminal,
    controlBurst, completed, canceled, failed, burstViolated
>>

SumSizes(seq) ==
    LET F[i \in 0..Len(seq)] ==
        IF i = 0 THEN 0 ELSE seq[i].size + F[i - 1]
    IN F[Len(seq)]

HasDataWaiting ==
    Len(queues["media"]) > 0 \/ Len(queues["bulk"]) > 0

ActiveBytes(c) ==
    IF active.id /= 0 /\ active.class = c THEN active.size ELSE 0

(* Helper: admit FIFO waiters while bytes[c] + Head.size <= CapBytes. *)
RECURSIVE AdmitRec(_, _, _)
AdmitRec(q, w, b) ==
    IF Len(w) = 0 \/ b + Head(w).size > CapBytes
       THEN [q |-> q, w |-> w, b |-> b]
       ELSE AdmitRec(Append(q, Head(w)), Tail(w), b + Head(w).size)

Init ==
    /\ nextId = 1
    /\ queues = [c \in Classes |-> <<>>]
    /\ waiters = [c \in Classes |-> <<>>]
    /\ bytes = [c \in Classes |-> 0]
    /\ active = NoneActive
    /\ terminal = FALSE
    /\ controlBurst = 0
    /\ completed = 0
    /\ canceled = 0
    /\ failed = 0
    /\ burstViolated = FALSE

(*
 * Caller calls Send(c, size) (scheduler.go:93-130).
 * Admits immediately if no waiters and fits in cap; else appends to waiters.
 *)
Send(c, sz) ==
    /\ ~terminal
    /\ nextId <= MaxRequests
    /\ nextId' = nextId + 1
    /\ IF Len(waiters[c]) = 0 /\ bytes[c] + sz <= CapBytes
          THEN /\ queues' = [queues EXCEPT ![c] = Append(@, [id |-> nextId, size |-> sz])]
               /\ bytes' = [bytes EXCEPT ![c] = @ + sz]
               /\ UNCHANGED waiters
          ELSE /\ waiters' = [waiters EXCEPT ![c] = Append(@, [id |-> nextId, size |-> sz])]
               /\ UNCHANGED <<queues, bytes>>
    /\ UNCHANGED <<active, terminal, controlBurst, completed, canceled, failed, burstViolated>>

(*
 * pump() picks next request from control (respecting ControlBurstLimit) or data.
 * Mirrors scheduler.go:214-233.
 *)
StartWrite(c) ==
    /\ ~terminal
    /\ active = NoneActive
    /\ Len(queues[c]) > 0
    /\ LET req == Head(queues[c])
           dataWait == HasDataWaiting IN
        /\ IF c = "ctrl"
              THEN /\ (AllowControlBurstBug \/ controlBurst < ControlBurstLimit \/ ~dataWait)
                   /\ IF dataWait /\ controlBurst >= ControlBurstLimit
                         THEN burstViolated' = TRUE
                         ELSE UNCHANGED burstViolated
                   /\ controlBurst' = controlBurst + 1
              ELSE /\ (Len(queues["ctrl"]) = 0 \/ controlBurst >= ControlBurstLimit)
                   /\ controlBurst' = 0
                   /\ UNCHANGED burstViolated
        /\ queues' = [queues EXCEPT ![c] = Tail(@)]
        /\ active' = [id |-> req.id, class |-> c, size |-> req.size]
    /\ UNCHANGED <<nextId, waiters, bytes, terminal, completed, canceled, failed>>

(*
 * writer() completes cleanly (scheduler.go:188-201).
 * Decrements bytes[c], admits waiting FIFO items, clears active.
 *)
FinishWriteOk ==
    /\ active.id /= 0
    /\ LET c == active.class
           sz == active.size
           afterSub == bytes[c] - sz IN
        /\ active' = NoneActive
        /\ completed' = completed + 1
        /\ IF ~terminal
              THEN LET res == AdmitRec(queues[c], waiters[c], afterSub) IN
                    /\ queues' = [queues EXCEPT ![c] = res.q]
                    /\ waiters' = [waiters EXCEPT ![c] = res.w]
                    /\ bytes' = [bytes EXCEPT ![c] = res.b]
              ELSE /\ bytes' = [bytes EXCEPT ![c] = afterSub]
                   /\ UNCHANGED <<queues, waiters>>
    /\ UNCHANGED <<nextId, terminal, controlBurst, canceled, failed, burstViolated>>

(*
 * writer() fails -> sets terminal, fails all waiters and queued items.
 * Mirrors scheduler.go:192-197.
 *)
FinishWriteErr ==
    /\ active.id /= 0
    /\ LET c == active.class
           sz == active.size IN
        /\ active' = NoneActive
        /\ completed' = completed + 1
        /\ IF ~terminal
              THEN /\ terminal' = TRUE
                   /\ failed' = failed
                        + Len(waiters["ctrl"]) + Len(waiters["media"]) + Len(waiters["bulk"])
                        + Len(queues["ctrl"]) + Len(queues["media"]) + Len(queues["bulk"])
                   /\ waiters' = [x \in Classes |-> <<>>]
                   /\ queues' = [x \in Classes |-> <<>>]
                   /\ bytes' = [x \in Classes |-> 0]
              ELSE /\ bytes' = [bytes EXCEPT ![c] = @ - sz]
                   /\ UNCHANGED <<terminal, waiters, queues, failed>>
    /\ UNCHANGED <<nextId, controlBurst, canceled, burstViolated>>

(*
 * Caller cancels head admission waiter (scheduler.go:135-146).
 * Removing a waiter admits subsequent waiters that fit.
 *)
CancelWaiter(c) ==
    /\ ~terminal
    /\ Len(waiters[c]) > 0
    /\ LET res == AdmitRec(queues[c], Tail(waiters[c]), bytes[c]) IN
        /\ queues' = [queues EXCEPT ![c] = res.q]
        /\ waiters' = [waiters EXCEPT ![c] = res.w]
        /\ bytes' = [bytes EXCEPT ![c] = res.b]
    /\ canceled' = canceled + 1
    /\ UNCHANGED <<nextId, active, terminal, controlBurst, completed, failed, burstViolated>>

(*
 * Caller cancels head queued item (scheduler.go:154-166).
 * Decrements bytes[c] (unless AllowCancelLeakBug mutant is enabled) and admits waiters.
 *)
CancelQueued(c) ==
    /\ ~terminal
    /\ Len(queues[c]) > 0
    /\ LET req == Head(queues[c])
           newBytes == IF AllowCancelLeakBug THEN bytes[c] ELSE bytes[c] - req.size
           res == AdmitRec(Tail(queues[c]), waiters[c], newBytes) IN
        /\ queues' = [queues EXCEPT ![c] = res.q]
        /\ waiters' = [waiters EXCEPT ![c] = res.w]
        /\ bytes' = [bytes EXCEPT ![c] = res.b]
    /\ canceled' = canceled + 1
    /\ UNCHANGED <<nextId, active, terminal, controlBurst, completed, failed, burstViolated>>

(*
 * Close() sets terminal and drains waiters and queued items (scheduler.go:170-180).
 *)
Close ==
    /\ ~terminal
    /\ terminal' = TRUE
    /\ failed' = failed
         + Len(waiters["ctrl"]) + Len(waiters["media"]) + Len(waiters["bulk"])
         + Len(queues["ctrl"]) + Len(queues["media"]) + Len(queues["bulk"])
    /\ waiters' = [c \in Classes |-> <<>>]
    /\ queues' = [c \in Classes |-> <<>>]
    /\ bytes' = [c \in Classes |-> ActiveBytes(c)]
    /\ UNCHANGED <<nextId, active, controlBurst, completed, canceled, burstViolated>>

Next ==
    \/ \E c \in Classes, sz \in Sizes : Send(c, sz)
    \/ \E c \in Classes : StartWrite(c)
    \/ FinishWriteOk
    \/ FinishWriteErr
    \/ \E c \in Classes : CancelWaiter(c)
    \/ \E c \in Classes : CancelQueued(c)
    \/ Close

Spec == Init /\ [][Next]_vars

(* --- Invariants --- *)

TypeOK ==
    /\ nextId \in 1..(MaxRequests + 1)
    /\ terminal \in BOOLEAN
    /\ controlBurst \in Nat

\* Every class stays strictly within its configured byte cap.
BytesWithinCaps ==
    \A c \in Classes : bytes[c] >= 0 /\ bytes[c] <= CapBytes

\* Tracked bytes[c] always equals queued payload bytes plus any active write.
BytesMatchAccounting ==
    \A c \in Classes : bytes[c] = SumSizes(queues[c]) + ActiveBytes(c)

\* Control cannot write more than ControlBurstLimit consecutive frames while data waits.
ControlBurstBounded ==
    ~burstViolated

\* Conservation: every submitted request is either waiting, queued, active, completed, canceled, or failed.
RequestConservation ==
    (nextId - 1) =
        Len(waiters["ctrl"]) + Len(waiters["media"]) + Len(waiters["bulk"])
        + Len(queues["ctrl"]) + Len(queues["media"]) + Len(queues["bulk"])
        + (IF active.id = 0 THEN 0 ELSE 1)
        + completed + canceled + failed

\* After Close/error with no active write, all queues/waiters/bytes are zero.
CleanOnTerminal ==
    (terminal /\ active.id = 0) =>
        \A c \in Classes : bytes[c] = 0 /\ Len(queues[c]) = 0 /\ Len(waiters[c]) = 0

=============================================================================
