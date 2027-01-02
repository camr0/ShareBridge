----------------------------- MODULE Transfers -----------------------------
(* Transfers over flow-controlled channels, from the page's request to its   *)
(* last byte. Chunks carry no id on the wire: a chunk belongs to the newest  *)
(* header on its channel. The r field on chunks is a ghost used for checking.*)
(* Wire = "shared" is relay: one socket carries every channel.               *)
(* Wire = "split" is direct: each channel has its own ordered path. Striped  *)
(* bulk is shown to be such a path by StripedBulk.tla.                       *)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
  Chan,           \* data channels, e.g. {"bulk", "media"}
  Limited,        \* channels whose transfers count against the share's limit
  Wire,           \* "shared" or "split"
  Window,         \* unconsumed cost allowed per channel
  CreditStep,     \* consumed cost between credit reports
  ChunkCost,      \* cost of a data message; headers and ends cost 1
  Chunks,         \* data messages per transfer
  MaxReq,         \* requests the page makes per channel
  Stuck,          \* channels whose consumer never accepts a chunk
  \* Design choices. The first value is the design, the other a known mistake.
  ReadLoop,       \* "demux" | "waits for handler"
  Busy,           \* "queue" | "refuse"   request while the last one unwinds
  CancelSettles,  \* TRUE | FALSE         cancel releases a blocked handler
  HeaderOn,       \* "channel" | "control"
  CountOn         \* "last byte sent" | "end sent" | "page confirms"

Wires == IF Wire = "shared" THEN {"ws"} ELSE Chan
WireOf(c) == IF Wire = "shared" THEN "ws" ELSE c
None == [t |-> "none", c |-> "none", r |-> 0, k |-> 0]

VARIABLES
  up,                                  \* control, page to agent, ordered
  wire, headers,                       \* data in flight; headers sent on control
  sent, granted, want, op, counted,    \* agent, per channel
  queue, busy, consumed, reported,     \* page channel layer
  cur, recv, got, asked, finished, dropped,  \* page application
  have,                                \* ghost: transfers whose last byte reached the page
  bad                                  \* wrong attribution, gap or early end

agent == <<sent, granted, want, op, counted>>
layer == <<queue, busy, consumed, reported>>
app   == <<cur, recv, got, asked, finished, dropped, bad>>
vars  == <<up, wire, headers, agent, layer, app, have>>

Idle == [r |-> 0, k |-> 0, live |-> FALSE]
Last == Chunks + 1                     \* k = 0 header, 1..Chunks data, Last end
Kind(k) == IF k = 0 THEN "header" ELSE IF k = Last THEN "end" ELSE "chunk"
Cost(k) == IF k \in 1..Chunks THEN ChunkCost ELSE 1

Init ==
  /\ up = <<>> /\ wire = [w \in Wires |-> <<>>] /\ headers = {}
  /\ sent = [c \in Chan |-> 0] /\ granted = [c \in Chan |-> 0]
  /\ want = [c \in Chan |-> <<>>] /\ op = [c \in Chan |-> Idle]
  /\ counted = [c \in Chan |-> {}] /\ have = [c \in Chan |-> {}]
  /\ queue = [c \in Chan |-> <<>>] /\ busy = [c \in Chan |-> None]
  /\ consumed = [c \in Chan |-> 0] /\ reported = [c \in Chan |-> 0]
  /\ cur = [c \in Chan |-> 0] /\ recv = [c \in Chan |-> 0]
  /\ got = [c \in Chan |-> 0] /\ asked = [c \in Chan |-> 0]
  /\ finished = [c \in Chan |-> {}] /\ dropped = [c \in Chan |-> {}]
  /\ bad = {}

Msg(t, c, r) == [t |-> t, c |-> c, r |-> r, k |-> 0]

\* --- page application --------------------------------------------------
Request(c) ==
  /\ cur[c] = 0 /\ asked[c] < MaxReq
  /\ asked' = [asked EXCEPT ![c] = @ + 1]
  /\ cur' = [cur EXCEPT ![c] = asked[c] + 1]
  /\ up' = Append(up, Msg("request", c, asked[c] + 1))
  /\ UNCHANGED <<wire, headers, agent, layer, recv, got, finished, dropped, bad, have>>

\* Names the request, so it also works before the header has arrived.
Cancel(c) ==
  /\ cur[c] # 0
  /\ up' = Append(up, Msg("cancel", c, cur[c]))
  /\ dropped' = [dropped EXCEPT ![c] = @ \cup {cur[c]}]
  /\ cur' = [cur EXCEPT ![c] = 0] /\ recv' = [recv EXCEPT ![c] = 0]
  /\ UNCHANGED <<wire, headers, agent, layer, got, asked, finished, bad, have>>

\* Saving the file fails on the page, at any point up to the end.
Fail(c) ==
  /\ recv[c] # 0
  /\ up' = Append(up, Msg("cancel", c, cur[c]))
  /\ dropped' = [dropped EXCEPT ![c] = @ \cup {cur[c]}]
  /\ cur' = [cur EXCEPT ![c] = 0] /\ recv' = [recv EXCEPT ![c] = 0]
  /\ UNCHANGED <<wire, headers, agent, layer, got, asked, finished, bad, have>>

\* --- agent --------------------------------------------------------------
Without(s, r) == SelectSeq(s, LAMBDA x : x # r)

\* The control handler never sends on a data channel, so it never blocks.
AgentControl ==
  /\ up # <<>> /\ up' = Tail(up)
  /\ LET m == Head(up) c == Head(up).c IN
     CASE m.t = "cancel" ->
            /\ op' = [op EXCEPT ![c].live = @ /\ op[c].r # m.r]
            /\ want' = [want EXCEPT ![c] = Without(@, m.r)]
            /\ UNCHANGED counted
       [] m.t = "done" ->
            /\ counted' = [counted EXCEPT ![c] = @ \cup {m.r}]
            /\ UNCHANGED <<want, op>>
       [] OTHER ->
            /\ want' = [want EXCEPT ![c] =
                 IF Busy = "refuse" /\ op[c].r # 0 THEN @ ELSE Append(@, m.r)]
            /\ UNCHANGED <<op, counted>>
  /\ UNCHANGED <<wire, headers, sent, granted, layer, app, have>>

\* One worker per channel does all of its sending.
Start(c) ==
  /\ op[c].r = 0 /\ want[c] # <<>>
  /\ op' = [op EXCEPT ![c] = [r |-> Head(want[c]), k |-> 0, live |-> TRUE]]
  /\ want' = [want EXCEPT ![c] = Tail(@)]
  /\ UNCHANGED <<up, wire, headers, sent, granted, counted, layer, app, have>>

Send(c) ==
  /\ op[c].r # 0 /\ op[c].live /\ op[c].k <= Last
  /\ sent[c] + Cost(op[c].k) - granted[c] <= Window
  /\ LET k == op[c].k
         m == [t |-> Kind(k), c |-> c, r |-> op[c].r, k |-> k] IN
     /\ IF k = 0 /\ HeaderOn = "control"
        THEN /\ headers' = headers \cup {m} /\ UNCHANGED <<wire, sent>>
        ELSE /\ wire' = [wire EXCEPT ![WireOf(c)] = Append(@, m)]
             /\ sent' = [sent EXCEPT ![c] = @ + Cost(k)] /\ UNCHANGED headers
     /\ op' = [op EXCEPT ![c] = IF k = Last THEN Idle
                                ELSE [@ EXCEPT !.k = k + 1]]
     /\ counted' = [counted EXCEPT ![c] =
          IF c \in Limited /\ k = (IF CountOn = "last byte sent" THEN Chunks ELSE Last)
                           /\ CountOn # "page confirms"
          THEN @ \cup {op[c].r} ELSE @]
  /\ UNCHANGED <<up, granted, want, layer, app, have>>

Abort(c) ==
  /\ op[c].r # 0 /\ ~op[c].live
  /\ op' = [op EXCEPT ![c] = Idle]
  /\ UNCHANGED <<up, wire, headers, sent, granted, want, counted, layer, app, have>>

\* --- page channel layer --------------------------------------------------
Read(w) ==
  /\ wire[w] # <<>>
  /\ LET m == Head(wire[w]) IN
     /\ ReadLoop = "waits for handler" =>
          \A c \in Chan : WireOf(c) = w => queue[c] = <<>> /\ busy[c] = None
     /\ queue' = [queue EXCEPT ![m.c] = Append(@, m)]
  /\ wire' = [wire EXCEPT ![w] = Tail(@)]
  /\ have' = LET m == Head(wire[w]) IN
       [have EXCEPT ![m.c] = IF m.k = Chunks THEN @ \cup {m.r} ELSE @]
  /\ UNCHANGED <<up, headers, agent, busy, consumed, reported, app>>

\* The page may look at m.r only on a header. Everything after it belongs to
\* recv, the transfer of the newest header, or is ignored when that is 0.
See(m) ==
  LET c == m.c IN
  IF m.t = "header"
  THEN /\ recv' = [recv EXCEPT ![c] = IF m.r = cur[c] THEN m.r ELSE 0]
       /\ got' = [got EXCEPT ![c] = 1] /\ UNCHANGED <<cur, finished, up, bad>>
  ELSE IF recv[c] = 0
  THEN \* Skipping a live transfer's bytes means its header came too late.
       /\ bad' = IF m.r = cur[c] THEN bad \cup {m} ELSE bad
       /\ UNCHANGED <<cur, recv, got, finished, up>>
  ELSE IF m.r # recv[c] \/ got[c] # m.k
  THEN /\ bad' = bad \cup {m} /\ UNCHANGED <<cur, recv, got, finished, up>>
  ELSE IF m.t = "end"
  THEN UNCHANGED <<cur, recv, got, finished, up, bad>>   \* the handler now saves the file
  ELSE /\ got' = [got EXCEPT ![c] = @ + 1] /\ UNCHANGED <<cur, recv, finished, up, bad>>

Deliver(c) ==
  /\ busy[c] = None /\ queue[c] # <<>>
  /\ busy' = [busy EXCEPT ![c] = Head(queue[c])]
  /\ queue' = [queue EXCEPT ![c] = Tail(@)]
  /\ See(Head(queue[c]))
  /\ UNCHANGED <<wire, headers, agent, consumed, reported, asked, dropped, have>>

SeeHeader ==
  \E m \in headers :
    /\ headers' = headers \ {m} /\ See(m)
    /\ UNCHANGED <<wire, agent, layer, asked, dropped, have>>

Settled(c) ==
  LET m == busy[c] IN
  \/ c \notin Stuck \/ m.t = "header"
  \/ CancelSettles /\ m.r # cur[c]

HandlerDone(c) ==
  /\ busy[c] # None /\ Settled(c)
  /\ busy' = [busy EXCEPT ![c] = None]
  /\ consumed' = [consumed EXCEPT ![c] = @ + Cost(busy[c].k)]
  /\ LET r == busy[c].r IN
     IF busy[c].t = "end" /\ recv[c] = r     \* saved, and not cancelled meanwhile
     THEN /\ finished' = [finished EXCEPT ![c] = @ \cup {r}]
          /\ cur' = [cur EXCEPT ![c] = 0] /\ recv' = [recv EXCEPT ![c] = 0]
          /\ up' = IF c \in Limited /\ CountOn = "page confirms" THEN Append(up, Msg("done", c, r)) ELSE up
     ELSE UNCHANGED <<finished, cur, recv, up>>
  /\ UNCHANGED <<wire, headers, agent, queue, reported, got, asked, dropped, bad, have>>

\* Credit is cumulative, so only the newest report matters.
Report(c) ==
  /\ consumed[c] - reported[c] >= CreditStep
  /\ reported' = [reported EXCEPT ![c] = consumed[c]]
  /\ UNCHANGED <<up, wire, headers, agent, queue, busy, consumed, app, have>>

CreditArrives(c) ==
  /\ granted[c] # reported[c]
  /\ granted' = [granted EXCEPT ![c] = reported[c]]
  /\ UNCHANGED <<up, wire, headers, sent, want, op, counted, layer, app, have>>

System(c) == Start(c) \/ Send(c) \/ Abort(c) \/ Deliver(c) \/ HandlerDone(c)
             \/ Report(c) \/ CreditArrives(c)

Next == \/ AgentControl \/ SeeHeader
        \/ \E w \in Wires : Read(w)
        \/ \E c \in Chan : Request(c) \/ Cancel(c) \/ Fail(c) \/ System(c)

Fair == /\ WF_vars(AgentControl) /\ WF_vars(SeeHeader)
        /\ \A w \in Wires : WF_vars(Read(w))
        /\ \A c \in Chan : /\ WF_vars(Start(c)) /\ WF_vars(Send(c)) /\ WF_vars(Abort(c))
                           /\ WF_vars(Deliver(c)) /\ WF_vars(HandlerDone(c))
                           /\ WF_vars(Report(c)) /\ WF_vars(CreditArrives(c))

Spec == Init /\ [][Next]_vars /\ Fair

\* --- what must hold ------------------------------------------------------
\* Header first, every chunk once, in order and to the right transfer.
NoProtocolError == bad = {}
\* The page never holds more than a window per channel, so it need not close.
Bounded == \A c \in Chan : sent[c] - consumed[c] <= Window
CreditSane == \A c \in Chan : granted[c] <= reported[c] /\ reported[c] <= consumed[c]
                              /\ consumed[c] <= sent[c]
\* A page that has a whole download cannot avoid that it counts, whatever it
\* sends or withholds afterwards. Saving it is the page's own business.
NoFreeCopy == \A c \in Limited : have[c] \subseteq counted[c]
\* Every request on a channel whose consumer works is finished or cancelled,
\* whatever any other channel's consumer does.
Progress == \A c \in Chan \ Stuck : \A r \in 1..MaxReq :
              (cur[c] = r) ~> (r \in finished[c] \cup dropped[c])
\* Cancelling a stuck transfer frees its channel and its place under the limit.
Frees == \A c \in Chan : (cur[c] = 0 /\ asked[c] = MaxReq) ~> (consumed[c] = sent[c] /\ op[c].r = 0)
=============================================================================
