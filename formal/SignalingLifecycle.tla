------------------------ MODULE SignalingLifecycle ------------------------
(*
 * TLA+ specification of ShareBridge's signaling WebSocket reconnect,
 * sendAndWait request/response matching, pendingRemoval tracking, and
 * single-slot hub agent ownership.
 *
 * Models:
 *   - agent/internal/signaling/client.go (sendAndWait, Listen, RegisterShareWithOptions, UnregisterShare)
 *   - agent/internal/daemon/daemon.go (RevokeSession, applyMode, reregisterSessions, finalizeRemovedSession)
 *   - agent/internal/daemon/integrations.go (retryRemovals)
 *   - signaling-server/internal/hub/hub.go (RegisterAgent, UnregisterAgent, RegisterCode, UnregisterCode)
 *   - signaling-server/internal/handler/agent_ws.go (IsCurrentAgent check, handleRegisterShare, handleUnregisterShare)
 *)
EXTENDS Integers, Sequences, FiniteSets

CONSTANTS
    Agents,             \* Set of agent IDs sharing one api_key ({"a1"} or {"a1", "a2"})
    Codes,              \* Set of share codes (e.g., {"c1", "c2"})
    MaxEpochs,          \* Bounded number of WebSocket connection epochs
    CloseOnTimeout,     \* TRUE models closing socket on DeadlineExceeded (PR #92 reregisterSessions)
    CheckRegisterCode   \* TRUE models verifying resp.Code == opts.PreferredCode in RegisterShareWithOptions

NoneOp == [kind |-> "none", code |-> "none", epoch |-> 0]

VARIABLES
    nextEpoch,          \* Next monotonic socket epoch ID
    agentEpoch,         \* [a \in Agents -> 0..MaxEpochs] (0 = disconnected)
    agentAuth,          \* [a \in Agents -> "off" | "dialed" | "welcomed"]
    agentShares,        \* [a \in Agents -> SUBSET Codes]
    pendingRemoval,     \* [a \in Agents -> SUBSET Codes]
    pendingOp,          \* [a \in Agents -> record]
    hubAgent,           \* Current socket epoch in hub.agents[apiKey] (0 = none)
    hubAgentOwner,      \* Agent ID owning hubAgent ("none" if hubAgent = 0)
    hubCodes,           \* SUBSET Codes registered in hub.codes
    serverReqQ,         \* [e \in 1..MaxEpochs -> Seq([kind, code])]
    serverRespQ,        \* [e \in 1..MaxEpochs -> Seq([kind, code])]
    mismatchedAck,      \* TRUE if agent accepted a reply whose code != pendingOp.code
    silentDisplacement, \* TRUE if a welcomed agent with shares is no longer hubAgentOwner
    unregMismatchSeen   \* TRUE if UnregisterShare caught a mismatched share_unregistered reply

vars == <<
    nextEpoch, agentEpoch, agentAuth, agentShares, pendingRemoval, pendingOp,
    hubAgent, hubAgentOwner, hubCodes, serverReqQ, serverRespQ,
    mismatchedAck, silentDisplacement, unregMismatchSeen
>>

Init ==
    /\ nextEpoch = 1
    /\ agentEpoch = [a \in Agents |-> 0]
    /\ agentAuth = [a \in Agents |-> "off"]
    /\ agentShares = [a \in Agents |-> {}]
    /\ pendingRemoval = [a \in Agents |-> {}]
    /\ pendingOp = [a \in Agents |-> NoneOp]
    /\ hubAgent = 0
    /\ hubAgentOwner = "none"
    /\ hubCodes = {}
    /\ serverReqQ = [e \in 1..MaxEpochs |-> <<>>]
    /\ serverRespQ = [e \in 1..MaxEpochs |-> <<>>]
    /\ mismatchedAck = FALSE
    /\ silentDisplacement = FALSE
    /\ unregMismatchSeen = FALSE

(* Helper: record silent displacement if an existing welcomed agent loses hub ownership. *)
DisplacementAfter(newOwner) ==
    \E other \in Agents :
        /\ other /= newOwner
        /\ agentAuth[other] = "welcomed"
        /\ agentShares[other] /= {}

(*
 * Agent dials /ws/agent and sends hello.
 * Mirrors hub.RegisterAgent(apiKey, conn): overwrites h.agents[apiKey] silently!
 *)
Connect(a) ==
    /\ agentEpoch[a] = 0
    /\ nextEpoch <= MaxEpochs
    /\ LET e == nextEpoch IN
        /\ nextEpoch' = nextEpoch + 1
        /\ agentEpoch' = [agentEpoch EXCEPT ![a] = e]
        /\ agentAuth' = [agentAuth EXCEPT ![a] = "dialed"]
        /\ hubAgent' = e
        /\ hubAgentOwner' = a
        /\ silentDisplacement' = (silentDisplacement \/ DisplacementAfter(a))
    /\ UNCHANGED <<agentShares, pendingRemoval, pendingOp, hubCodes,
                   serverReqQ, serverRespQ, mismatchedAck, unregMismatchSeen>>

(* Server sends welcome on the current agent socket. *)
ReceiveWelcome(a) ==
    /\ agentAuth[a] = "dialed"
    /\ hubAgent = agentEpoch[a]
    /\ agentAuth' = [agentAuth EXCEPT ![a] = "welcomed"]
    /\ UNCHANGED <<nextEpoch, agentEpoch, agentShares, pendingRemoval, pendingOp,
                   hubAgent, hubAgentOwner, hubCodes, serverReqQ, serverRespQ,
                   mismatchedAck, silentDisplacement, unregMismatchSeen>>

(*
 * Agent starts register_share(c) — e.g., new share, applyMode, or reregisterSessions.
 * Uses sendAndWait expecting "share_registered".
 *)
StartRegister(a, c) ==
    /\ agentAuth[a] = "welcomed"
    /\ pendingOp[a].kind = "none"
    /\ c \notin pendingRemoval[a]
    /\ LET e == agentEpoch[a] IN
        /\ pendingOp' = [pendingOp EXCEPT ![a] = [kind |-> "reg", code |-> c, epoch |-> e]]
        /\ serverReqQ' = [serverReqQ EXCEPT ![e] = Append(@, [kind |-> "reg", code |-> c])]
    /\ agentShares' = [agentShares EXCEPT ![a] = @ \union {c}]
    /\ UNCHANGED <<nextEpoch, agentEpoch, agentAuth, pendingRemoval,
                   hubAgent, hubAgentOwner, hubCodes, serverRespQ,
                   mismatchedAck, silentDisplacement, unregMismatchSeen>>

(*
 * Agent revokes share c (RevokeSession -> finalizeRemovedSession).
 * Removes c locally; if connected and idle, sends unregister_share(c);
 * otherwise queues c in pendingRemoval for retry on reconnect.
 *)
StartRevoke(a, c) ==
    /\ c \in agentShares[a]
    /\ agentShares' = [agentShares EXCEPT ![a] = @ \ {c}]
    /\ IF agentAuth[a] = "welcomed" /\ pendingOp[a].kind = "none"
          THEN LET e == agentEpoch[a] IN
                /\ pendingOp' = [pendingOp EXCEPT ![a] = [kind |-> "unreg", code |-> c, epoch |-> e]]
                /\ serverReqQ' = [serverReqQ EXCEPT ![e] = Append(@, [kind |-> "unreg", code |-> c])]
                /\ UNCHANGED pendingRemoval
          ELSE /\ pendingRemoval' = [pendingRemoval EXCEPT ![a] = @ \union {c}]
               /\ UNCHANGED <<pendingOp, serverReqQ>>
    /\ UNCHANGED <<nextEpoch, agentEpoch, agentAuth, hubAgent, hubAgentOwner,
                   hubCodes, serverRespQ, mismatchedAck, silentDisplacement,
                   unregMismatchSeen>>

(*
 * Agent retries a queued pendingRemoval on a welcomed connection.
 * Mirrors integrations.go:retryRemovals.
 *)
RetryRemoval(a, c) ==
    /\ c \in pendingRemoval[a]
    /\ c \notin agentShares[a]
    /\ agentAuth[a] = "welcomed"
    /\ pendingOp[a].kind = "none"
    /\ LET e == agentEpoch[a] IN
        /\ pendingOp' = [pendingOp EXCEPT ![a] = [kind |-> "unreg", code |-> c, epoch |-> e]]
        /\ serverReqQ' = [serverReqQ EXCEPT ![e] = Append(@, [kind |-> "unreg", code |-> c])]
    /\ UNCHANGED <<nextEpoch, agentEpoch, agentAuth, agentShares, pendingRemoval,
                   hubAgent, hubAgentOwner, hubCodes, serverRespQ,
                   mismatchedAck, silentDisplacement, unregMismatchSeen>>

(*
 * Server processes head request on socket e.
 * Mirrors agent_ws.go:93: superseded sockets (!h.IsCurrentAgent) are ignored.
 *)
ServerProcess(e) ==
    /\ e \in 1..MaxEpochs
    /\ Len(serverReqQ[e]) > 0
    /\ LET req == Head(serverReqQ[e]) IN
        /\ serverReqQ' = [serverReqQ EXCEPT ![e] = Tail(@)]
        /\ IF hubAgent = e
              THEN /\ serverRespQ' = [serverRespQ EXCEPT ![e] = Append(@, req)]
                   /\ IF req.kind = "reg"
                         THEN hubCodes' = hubCodes \union {req.code}
                         ELSE hubCodes' = hubCodes \ {req.code}
              ELSE UNCHANGED <<serverRespQ, hubCodes>>
    /\ UNCHANGED <<nextEpoch, agentEpoch, agentAuth, agentShares, pendingRemoval,
                   pendingOp, hubAgent, hubAgentOwner,
                   mismatchedAck, silentDisplacement, unregMismatchSeen>>

(*
 * Agent's sendAndWait hits ctx.Done() (DeadlineExceeded).
 * When CloseOnTimeout = TRUE (PR #92 reregisterSessions), the socket is closed.
 * When CloseOnTimeout = FALSE (applyMode / unregisterShare / restoreSessions),
 * the socket stays open and the delayed reply remains in serverReqQ / serverRespQ!
 *)
TimeoutOp(a) ==
    /\ pendingOp[a].kind /= "none"
    /\ LET op == pendingOp[a]
           e == op.epoch IN
        /\ pendingOp' = [pendingOp EXCEPT ![a] = NoneOp]
        /\ IF op.kind = "unreg"
              THEN pendingRemoval' = [pendingRemoval EXCEPT ![a] = @ \union {op.code}]
              ELSE UNCHANGED pendingRemoval
        /\ IF CloseOnTimeout
              THEN /\ agentEpoch' = [agentEpoch EXCEPT ![a] = 0]
                   /\ agentAuth' = [agentAuth EXCEPT ![a] = "off"]
                   /\ IF hubAgent = e
                         THEN /\ hubAgent' = 0
                              /\ hubAgentOwner' = "none"
                         ELSE UNCHANGED <<hubAgent, hubAgentOwner>>
              ELSE UNCHANGED <<agentEpoch, agentAuth, hubAgent, hubAgentOwner>>
    /\ UNCHANGED <<nextEpoch, agentShares, hubCodes, serverReqQ, serverRespQ,
                   mismatchedAck, silentDisplacement, unregMismatchSeen>>

(*
 * Agent Listen loop consumes head reply from serverRespQ[e].
 * Mirrors client.go:399-413 (matches ONLY msg.Type == c.pendingType).
 * - RegisterShareWithOptions does NOT check resp.Code when CheckRegisterCode = FALSE.
 * - UnregisterShare DOES check resp.Code != "" && resp.Code != code (client.go:303).
 *)
ReceiveReply(a) ==
    /\ agentEpoch[a] /= 0
    /\ LET e == agentEpoch[a] IN
        /\ Len(serverRespQ[e]) > 0
        /\ LET resp == Head(serverRespQ[e])
               op == pendingOp[a] IN
            /\ serverRespQ' = [serverRespQ EXCEPT ![e] = Tail(@)]
            /\ IF op.kind = resp.kind /\ op.epoch = e
                  THEN /\ pendingOp' = [pendingOp EXCEPT ![a] = NoneOp]
                       /\ IF resp.code /= op.code
                             THEN IF resp.kind = "reg"
                                     THEN IF CheckRegisterCode
                                             THEN UNCHANGED <<mismatchedAck, pendingRemoval, unregMismatchSeen>>
                                             ELSE /\ mismatchedAck' = TRUE
                                                  /\ UNCHANGED <<pendingRemoval, unregMismatchSeen>>
                                     ELSE \* UnregisterShare detects mismatch and queues op.code for retry
                                          /\ unregMismatchSeen' = TRUE
                                          /\ pendingRemoval' = [pendingRemoval EXCEPT ![a] = @ \union {op.code}]
                                          /\ UNCHANGED mismatchedAck
                             ELSE IF resp.kind = "unreg"
                                     THEN /\ pendingRemoval' = [pendingRemoval EXCEPT ![a] = @ \ {op.code}]
                                          /\ UNCHANGED <<mismatchedAck, unregMismatchSeen>>
                                     ELSE UNCHANGED <<mismatchedAck, pendingRemoval, unregMismatchSeen>>
                  ELSE UNCHANGED <<pendingOp, pendingRemoval, mismatchedAck, unregMismatchSeen>>
    /\ UNCHANGED <<nextEpoch, agentEpoch, agentAuth, agentShares,
                   hubAgent, hubAgentOwner, hubCodes, serverReqQ,
                   silentDisplacement>>

(*
 * Socket disconnects (EOF / ping failure / server restart).
 * Mirrors client.go:failPendingReg + hub.UnregisterAgent(apiKey, expected).
 *)
Disconnect(a) ==
    /\ agentEpoch[a] /= 0
    /\ LET e == agentEpoch[a]
           op == pendingOp[a] IN
        /\ agentEpoch' = [agentEpoch EXCEPT ![a] = 0]
        /\ agentAuth' = [agentAuth EXCEPT ![a] = "off"]
        /\ pendingOp' = [pendingOp EXCEPT ![a] = NoneOp]
        /\ IF op.kind = "unreg"
              THEN pendingRemoval' = [pendingRemoval EXCEPT ![a] = @ \union {op.code}]
              ELSE UNCHANGED pendingRemoval
        /\ IF hubAgent = e
              THEN /\ hubAgent' = 0
                   /\ hubAgentOwner' = "none"
              ELSE UNCHANGED <<hubAgent, hubAgentOwner>>
    /\ UNCHANGED <<nextEpoch, agentShares, hubCodes, serverReqQ, serverRespQ,
                   mismatchedAck, silentDisplacement, unregMismatchSeen>>

Next ==
    \/ \E a \in Agents : Connect(a)
    \/ \E a \in Agents : ReceiveWelcome(a)
    \/ \E a \in Agents, c \in Codes : StartRegister(a, c)
    \/ \E a \in Agents, c \in Codes : StartRevoke(a, c)
    \/ \E a \in Agents, c \in Codes : RetryRemoval(a, c)
    \/ \E e \in 1..MaxEpochs : ServerProcess(e)
    \/ \E a \in Agents : TimeoutOp(a)
    \/ \E a \in Agents : ReceiveReply(a)
    \/ \E a \in Agents : Disconnect(a)

Spec == Init /\ [][Next]_vars

(* --- Invariants --- *)

TypeOK ==
    /\ nextEpoch \in 1..(MaxEpochs + 1)
    /\ agentEpoch \in [Agents -> 0..MaxEpochs]
    /\ agentAuth \in [Agents -> {"off", "dialed", "welcomed"}]
    /\ hubAgent \in 0..MaxEpochs
    /\ hubCodes \subseteq Codes

\* Violated when CloseOnTimeout = FALSE and CheckRegisterCode = FALSE:
\* a timed-out register_share(c1) leaves its reply on the wire, which is then
\* silently consumed as the ack for register_share(c2) in RegisterShareWithOptions.
NoMismatchedRegisterAck ==
    ~mismatchedAck

\* Violated when Agents has >1 agent sharing the same API key (Bug 2):
\* hub.RegisterAgent overwrites hub.agents[apiKey] silently.
NoSilentDisplacement ==
    ~silentDisplacement

\* Safety check: a revoked share cannot be silently dropped from pendingRemoval
\* if unregister_share did not succeed on the server (single-agent check).
NoLostPendingRemoval ==
    \A a \in Agents, c \in Codes :
        (c \in hubCodes /\ c \notin agentShares[a] /\ pendingOp[a].code /= c)
        => (c \in pendingRemoval[a]
            \/ \E e \in 1..MaxEpochs :
                \E i \in 1..Len(serverReqQ[e]) :
                    serverReqQ[e][i].kind = "unreg" /\ serverReqQ[e][i].code = c)

=============================================================================
