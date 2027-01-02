---------------------------- MODULE StripedBulk ----------------------------
(* Bulk on direct: numbered messages spread over several connections.        *)
(* Shows that the striped path behaves as one ordered, lossless channel,     *)
(* also when an extra connection dies or hangs while it still looks open.    *)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
  N,            \* messages
  Aux,          \* extra stripes, e.g. {1, 2}. Stripe 0 is the primary.
  Window,       \* unacknowledged messages allowed
  Frontier,     \* how many messages from the oldest missing one may be resent
  MaxCopies,    \* bound on needless sends of one message
  Hedge,        \* TRUE | FALSE   resend what has not arrived
  Buffer,       \* messages one stripe holds before it stops taking more
  PrimaryHelps, \* TRUE | FALSE   the primary resends even if it carries no new bulk
  PrimarySteps, \* TRUE | FALSE   the primary carries new bulk when no extra stripe can
  Dedupe,       \* TRUE | FALSE   page drops a message it already has
  AckAgain      \* TRUE | FALSE   page acknowledges again when it sees a duplicate

Stripe == {0} \cup Aux
VARIABLES issued, path, alive, hung, copies, acked, ackWay,   \* agent and network
          have, next, delivered, said                          \* page
net  == <<issued, path, alive, hung, copies>>
page == <<have, next, delivered>>
vars == <<net, acked, ackWay, page, said>>

Init == /\ issued = 0 /\ path = [s \in Stripe |-> <<>>]
        /\ alive = [s \in Stripe |-> TRUE] /\ hung = {} /\ copies = [i \in 1..N |-> 0]
        /\ acked = 0 /\ ackWay = {} /\ said = 0 /\ have = {} /\ next = 1 /\ delivered = <<>>

LiveAux == {s \in Aux : alive[s]}
Room(s) == alive[s] /\ Len(path[s]) < Buffer
\* On long links the primary leaves new bulk to two or more extra stripes,
\* unless they all stopped taking it.
MayCarry(s) == /\ Room(s)
               /\ s = 0 => (Cardinality(LiveAux) < 2 \/ (PrimarySteps /\ \A a \in LiveAux : ~Room(a)))
MayResend(s) == IF PrimaryHelps THEN Room(s) ELSE MayCarry(s)

Put(s, i) == /\ path' = [path EXCEPT ![s] = Append(@, i)]
             /\ copies' = [copies EXCEPT ![i] = IF @ < MaxCopies THEN @ + 1 ELSE @]

Send(s) == /\ MayCarry(s) /\ issued < N /\ issued - acked < Window
           /\ issued' = issued + 1 /\ Put(s, issued + 1)
           /\ UNCHANGED <<alive, hung, acked, ackWay, page, said>>

Coming(i) == \E s \in Stripe \ hung : alive[s] /\ \E j \in 1..Len(path[s]) : path[s][j] = i

\* A timeout may resend a message that is still on its way. The bound applies
\* only to those copies.
Resend(s, i) == /\ Hedge /\ MayResend(s) /\ i \in (acked+1)..issued /\ i <= acked + Frontier
                /\ copies[i] < MaxCopies \/ (~Coming(i) /\ s \notin hung)
                /\ Put(s, i) /\ UNCHANGED <<issued, alive, hung, acked, ackWay, page, said>>

\* The sender retries every overdue message, each on its own clock.
Rescue(i) == \E s \in Stripe \ hung : ~Coming(i) /\ Resend(s, i)

Die(s) == /\ s \in Aux /\ alive[s]
          /\ alive' = [alive EXCEPT ![s] = FALSE] /\ path' = [path EXCEPT ![s] = <<>>]
          /\ ackWay' = {a \in ackWay : a[1] # s}
          /\ UNCHANGED <<issued, hung, copies, acked, page, said>>

Hang(s) == /\ s \in Aux /\ alive[s] /\ s \notin hung /\ hung' = hung \cup {s}
           /\ ackWay' = {a \in ackWay : a[1] # s}
           /\ UNCHANGED <<issued, path, alive, copies, acked, page, said>>

RECURSIVE Run(_, _)
Run(set, i) == IF i \in set THEN <<i>> \o Run(set, i + 1) ELSE <<>>

Receive(s) ==
  /\ s \notin hung /\ path[s] # <<>> /\ path' = [path EXCEPT ![s] = Tail(@)]
  /\ LET i == Head(path[s]) IN
     /\ said' = IF i < next /\ AckAgain THEN 0 ELSE said
     /\ IF Dedupe /\ (i < next \/ i \in have)
        THEN UNCHANGED page
        ELSE IF i < next THEN delivered' = Append(delivered, i) /\ UNCHANGED <<have, next>>
        ELSE LET run == Run(have \cup {i}, next) IN
             /\ delivered' = delivered \o run
             /\ next' = next + Len(run)
             /\ have' = {j \in have \cup {i} : j >= next + Len(run)}
  /\ UNCHANGED <<issued, alive, hung, copies, acked, ackWay>>

\* Acknowledgements rotate over the open stripes and die with them.
SayAck == /\ said < next - 1 /\ said' = next - 1
          /\ \E s \in Stripe : alive[s] /\ ackWay' = IF s \in hung THEN ackWay ELSE ackWay \cup {<<s, next - 1>>}
          /\ UNCHANGED <<net, acked, page>>
HearAck == \E a \in ackWay : /\ ackWay' = ackWay \ {a}
                             /\ acked' = IF a[2] > acked THEN a[2] ELSE acked
                             /\ UNCHANGED <<net, page, said>>

Next == \/ SayAck \/ HearAck
        \/ \E s \in Stripe : Send(s) \/ Receive(s) \/ Die(s) \/ Hang(s) \/ \E i \in 1..N : Resend(s, i)
\* Rotation reaches a working stripe again and again.
SayAckPrimary == said < next - 1 /\ said' = next - 1 /\ ackWay' = ackWay \cup {<<0, next - 1>>} /\ UNCHANGED <<net, acked, page>>
Spec == /\ Init /\ [][Next]_vars /\ WF_vars(HearAck) /\ WF_vars(SayAck)
        /\ \A i \in 1..N : SF_vars(Rescue(i))
        /\ SF_vars(SayAckPrimary) /\ WF_vars(\E s \in Stripe : Send(s))
        /\ \A s \in Stripe : WF_vars(Receive(s))

InOrderOnce == delivered = [i \in 1..Len(delivered) |-> i]
ReorderBounded == Cardinality(have) <= Window
AckSane == acked <= next - 1
AllArrive == <>(Len(delivered) >= N)
\* The sender may forget everything in the end.
AllForgotten == <>[](acked = N)
=============================================================================
