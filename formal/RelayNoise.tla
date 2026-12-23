---------------------------- MODULE RelayNoise ----------------------------
(*
 * TLA+ specification of ShareBridge's secure-relay Noise transport framing:
 *   - Strict monotonic send/recv nonce progression (single writer, single reader)
 *   - Multi-fragment encrypted records (moreFragments flag)
 *   - Close / abortTransport vs. in-flight readLoop delivery
 *
 * Models agent/internal/relaychannel/channel.go:
 *   - writeScheduled (:249-285): serialized by scheduler.pump(), increments sendNonce per Encrypt
 *   - readLoop (:175-218): single goroutine, increments recvNonce per Decrypt, closes on error
 *   - Close (:231-241) and notifyClose (:294-308): marks closed = TRUE and fires close callbacks
 *   - relayEndpoint.deliver (:363-369): invokes handler WITHOUT checking owner.closed!
 *)
EXTENDS Integers, Sequences

CONSTANTS
    MaxMessages,          \* Bounded number of encrypted records sent
    CheckClosedOnDeliver  \* FALSE = current origin/main, TRUE = guard deliver on !closed

NoPlain == [nonce |-> -1]

VARIABLES
    sendNonce,            \* Next Noise send nonce (starts at 0)
    recvNonce,            \* Next expected Noise recv nonce (starts at 0)
    wire,                 \* Ordered FIFO WebSocket queue of [nonce]
    inFlightPlain,        \* "none" | [nonce] (decrypted by readLoop, not yet delivered)
    transportOpen,        \* TRUE until Close() / abortTransport() / read error
    closedNotified,       \* TRUE once notifyClose() ran and set c.closed = TRUE
    deliveredAfterClose,  \* TRUE if endpoint.deliver ran after closedNotified
    nonceViolated,        \* TRUE if a record was sent with duplicate/out-of-order nonce or decrypted out of order
    lastSentNonce         \* -1 initially, else last sent nonce

vars == <<
    sendNonce, recvNonce, wire, inFlightPlain,
    transportOpen, closedNotified, deliveredAfterClose,
    nonceViolated, lastSentNonce
>>

Init ==
    /\ sendNonce = 0
    /\ recvNonce = 0
    /\ wire = <<>>
    /\ inFlightPlain = NoPlain
    /\ transportOpen = TRUE
    /\ closedNotified = FALSE
    /\ deliveredAfterClose = FALSE
    /\ nonceViolated = FALSE
    /\ lastSentNonce = -1

(*
 * Single serialized writer (scheduler.pump -> writeScheduled) encrypts and writes a record.
 *)
WriteRecord ==
    /\ transportOpen
    /\ sendNonce < MaxMessages
    /\ IF sendNonce <= lastSentNonce
          THEN nonceViolated' = TRUE
          ELSE UNCHANGED nonceViolated
    /\ wire' = Append(wire, [nonce |-> sendNonce])
    /\ lastSentNonce' = sendNonce
    /\ sendNonce' = sendNonce + 1
    /\ UNCHANGED <<recvNonce, inFlightPlain, transportOpen, closedNotified, deliveredAfterClose>>

(*
 * Writer encounters a transport write failure after encrypting (channel.go:275-279).
 * Calls abortTransport() -> CloseNow() + notifyClose(), consuming sendNonce without putting on wire.
 *)
WriteFailAbort ==
    /\ transportOpen
    /\ sendNonce < MaxMessages
    /\ sendNonce' = sendNonce + 1
    /\ transportOpen' = FALSE
    /\ closedNotified' = TRUE
    /\ UNCHANGED <<recvNonce, wire, inFlightPlain, deliveredAfterClose, nonceViolated, lastSentNonce>>

(*
 * Single reader (readLoop) reads head record and decrypts with recvNonce.
 * Note: decrypt succeeds iff rec.nonce = recvNonce; otherwise aborts transport.
 *)
ReadDecrypt ==
    /\ inFlightPlain = NoPlain
    /\ Len(wire) > 0
    /\ LET rec == Head(wire) IN
        /\ wire' = Tail(wire)
        /\ IF rec.nonce = recvNonce
              THEN /\ recvNonce' = recvNonce + 1
                   /\ inFlightPlain' = rec
                   /\ UNCHANGED <<transportOpen, closedNotified, nonceViolated>>
              ELSE /\ nonceViolated' = TRUE
                   /\ transportOpen' = FALSE
                   /\ closedNotified' = TRUE
                   /\ UNCHANGED <<recvNonce, inFlightPlain>>
    /\ UNCHANGED <<sendNonce, deliveredAfterClose, lastSentNonce>>

(*
 * readLoop calls endpoint.deliver(payload) (channel.go:216,363-369).
 * When CheckClosedOnDeliver = FALSE (origin/main), deliver does NOT check c.closed!
 *)
Deliver ==
    /\ inFlightPlain.nonce /= -1
    /\ inFlightPlain' = NoPlain
    /\ IF CheckClosedOnDeliver /\ closedNotified
          THEN UNCHANGED deliveredAfterClose
          ELSE IF closedNotified
                  THEN deliveredAfterClose' = TRUE
                  ELSE UNCHANGED deliveredAfterClose
    /\ UNCHANGED <<sendNonce, recvNonce, wire, transportOpen, closedNotified,
                   nonceViolated, lastSentNonce>>

(*
 * Caller calls Close() (channel.go:231-241): closes scheduler/conn and runs notifyClose().
 * Does NOT wait for readLoop to finish delivering inFlightPlain!
 *)
Close ==
    /\ ~closedNotified
    /\ transportOpen' = FALSE
    /\ closedNotified' = TRUE
    /\ UNCHANGED <<sendNonce, recvNonce, wire, inFlightPlain,
                   deliveredAfterClose, nonceViolated, lastSentNonce>>

Next ==
    \/ WriteRecord
    \/ WriteFailAbort
    \/ ReadDecrypt
    \/ Deliver
    \/ Close

Spec == Init /\ [][Next]_vars

(* --- Invariants --- *)

TypeOK ==
    /\ sendNonce \in 0..MaxMessages
    /\ recvNonce \in 0..MaxMessages
    /\ transportOpen \in BOOLEAN
    /\ closedNotified \in BOOLEAN

\* Noise send/recv nonces stay strictly monotonic with zero reuse or out-of-order decrypt.
StrictNonceOrder ==
    ~nonceViolated

\* Real gap on origin/main: readLoop can call endpoint.deliver AFTER notifyClose() ran.
NoDeliveryAfterClose ==
    ~deliveredAfterClose

=============================================================================
