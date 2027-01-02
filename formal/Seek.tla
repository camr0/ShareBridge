-------------------------------- MODULE Seek --------------------------------
(* The media channel: a newer request replaces an older one, but a seek      *)
(* keeps the running stream until the backend has answered it. Chunks carry  *)
(* no id, as in Transfers.tla; their r field is a ghost.                     *)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
  MaxReq, Chunks,
  WaitOld,       \* TRUE | FALSE   a new stream waits for the old sender to stop
  KeepOld,       \* TRUE | FALSE   a rejected seek leaves the old stream running
  OneSeek        \* TRUE | FALSE   the page waits for an answer before it seeks again

VARIABLES
  up, down,      \* control to the agent, media channel to the page, both ordered
  kind,          \* "none", "open" or "seek", per request
  st,            \* agent, per request: none, asking, waiting, sending, over
  pos,           \* next message of each sender
  live,          \* requests whose context is not cancelled
  cur, pend, recv, got, full, refused, bad  \* page

vars == <<up, down, kind, st, pos, live, cur, pend, recv, got, full, refused, bad>>
Req == 1..MaxReq
Last == Chunks + 1
Made == Cardinality({r \in Req : kind[r] # "none"})

Init ==
  /\ up = <<>> /\ down = <<>> /\ kind = [r \in Req |-> "none"]
  /\ st = [r \in Req |-> "none"] /\ pos = [r \in Req |-> 0] /\ live = {}
  /\ cur = 0 /\ pend = 0 /\ recv = 0 /\ got = 0 /\ full = {} /\ refused = {} /\ bad = {}

\* --- page ----------------------------------------------------------------
\* Opening an item drops whatever was shown or asked for before it.
Open == /\ Made < MaxReq
        /\ LET r == Made + 1 IN
           /\ kind' = [kind EXCEPT ![r] = "open"] /\ up' = Append(up, r)
           /\ pend' = r /\ cur' = 0 /\ recv' = 0
        /\ UNCHANGED <<down, st, pos, live, got, full, refused, bad>>

\* One seek at a time, and only once the item is showing.
Seek == /\ Made < MaxReq /\ cur # 0 /\ (OneSeek => pend = 0)
        /\ LET r == Made + 1 IN
           /\ kind' = [kind EXCEPT ![r] = "seek"] /\ up' = Append(up, r) /\ pend' = r
        /\ UNCHANGED <<down, st, pos, live, cur, recv, got, full, refused, bad>>

See == /\ down # <<>> /\ down' = Tail(down)
       /\ LET m == Head(down) IN
          IF m.k = 0
          THEN /\ got' = 1
               /\ IF m.r = pend THEN cur' = m.r /\ pend' = 0 /\ recv' = m.r
                  ELSE recv' = 0 /\ UNCHANGED <<cur, pend>>
               /\ UNCHANGED <<full, refused, bad>>
          ELSE IF m.k > Last     \* refusal, names its request
          THEN /\ IF m.r = pend THEN pend' = 0 /\ refused' = refused \cup {m.r}
                  ELSE UNCHANGED <<pend, refused>>
               /\ UNCHANGED <<cur, recv, got, full, bad>>
          ELSE IF recv = 0 THEN UNCHANGED <<cur, pend, recv, got, full, refused, bad>>
          ELSE IF m.r # recv \/ m.k # got
          THEN bad' = bad \cup {m} /\ UNCHANGED <<cur, pend, recv, got, full, refused>>
          ELSE /\ got' = got + 1 /\ full' = IF m.k = Last THEN full \cup {m.r} ELSE full
               /\ UNCHANGED <<cur, pend, recv, refused, bad>>
       /\ UNCHANGED <<up, kind, st, pos, live>>

\* --- agent ---------------------------------------------------------------
Streams == {r \in Req : st[r] \in {"waiting", "sending"}}

Control == /\ up # <<>> /\ up' = Tail(up)
           /\ LET r == Head(up) IN
              IF kind[r] = "open"
              THEN st' = [st EXCEPT ![r] = "waiting"] /\ live' = {r}
              ELSE /\ st' = [st EXCEPT ![r] = "asking"]
                   /\ live' = {r} \cup (live \cap (IF KeepOld THEN Streams ELSE {}))
           /\ UNCHANGED <<down, kind, pos, cur, pend, recv, got, full, refused, bad>>

Accept(r) == /\ st[r] = "asking" /\ r \in live
             /\ st' = [st EXCEPT ![r] = "waiting"] /\ live' = {r}
             /\ UNCHANGED <<up, down, kind, pos, cur, pend, recv, got, full, refused, bad>>

Refuse(r) == /\ st[r] = "asking" /\ r \in live
             /\ st' = [st EXCEPT ![r] = "over"] /\ down' = Append(down, [r |-> r, k |-> Last + 1])
             /\ UNCHANGED <<up, kind, pos, live, cur, pend, recv, got, full, refused, bad>>

\* Senders of older requests must have stopped before this one's header.
Begin(r) == /\ st[r] = "waiting" /\ r \in live
            /\ WaitOld => \A o \in Req : o < r => st[o] # "sending"
            /\ st' = [st EXCEPT ![r] = "sending"]
            /\ UNCHANGED <<up, down, kind, pos, live, cur, pend, recv, got, full, refused, bad>>

\* A message already admitted goes out even if the cancel lands meanwhile.
Send(r) == /\ st[r] = "sending" /\ (r \in live \/ pos[r] > 0) /\ pos[r] <= Last
           /\ down' = Append(down, [r |-> r, k |-> pos[r]]) /\ pos' = [pos EXCEPT ![r] = @ + 1]
           /\ st' = IF pos[r] = Last THEN [st EXCEPT ![r] = "over"] ELSE st
           /\ UNCHANGED <<up, kind, live, cur, pend, recv, got, full, refused, bad>>

Stop(r) == /\ st[r] \in {"asking", "waiting", "sending"} /\ r \notin live
           /\ st' = [st EXCEPT ![r] = "over"]
           /\ UNCHANGED <<up, down, kind, pos, live, cur, pend, recv, got, full, refused, bad>>

Next == Open \/ Seek \/ See \/ Control
        \/ \E r \in Req : Accept(r) \/ Refuse(r) \/ Begin(r) \/ Send(r) \/ Stop(r)
Spec == /\ Init /\ [][Next]_vars /\ WF_vars(See) /\ WF_vars(Control)
        /\ \A r \in Req : WF_vars(Accept(r) \/ Refuse(r)) /\ WF_vars(Begin(r))
                          /\ WF_vars(Send(r)) /\ SF_vars(Stop(r))

NoProtocolError == bad = {}
\* Every request is answered or replaced by a newer one.
Answered == \A r \in Req : (pend = r) ~> (pend # r)
\* A shown stream arrives in full unless something newer was accepted,
\* so a refused seek never costs the page its picture.
Keeps == \A r \in Req : (cur = r) ~> (r \in full \/ cur # r)
=============================================================================
