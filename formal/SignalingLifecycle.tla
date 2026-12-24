------------------------ MODULE SignalingLifecycle ------------------------
(*
 * TLA+ specification of ShareBridge's signaling WebSocket reconnect,
 * sendAndWait request/response matching, daemon code validation, same-code
 * stale mode acknowledgements, pendingRemoval retries, and single-slot hub
 * agent ownership.
 *
 * Models:
 *   - agent/internal/signaling/client.go (sendAndWait, Listen, RegisterShareWithOptions, UnregisterShare)
 *   - agent/internal/daemon/daemon.go (RevokeSession, applyMode, reregisterSessions, register, finalizeRemovedSession)
 *   - agent/internal/daemon/integrations.go (retryRemovals)
 *   - signaling-server/internal/hub/hub.go (RegisterAgent, UnregisterAgent, RegisterCode, UnregisterCode)
 *   - signaling-server/internal/handler/agent_ws.go (IsCurrentAgent, handleRegisterShare, handleUnregisterShare)
 *)
EXTENDS Integers, Sequences, FiniteSets

CONSTANTS
    Agents,             \* {"a1"} or {"a1", "a2"} (same api_key)
    Codes,              \* Share codes, e.g. {"c1", "c2"}
    Modes,              \* Mode payloads, e.g. {"direct", "relay"}
    MaxEpochs,          \* Bounded WebSocket connection epochs
    MaxReqID,           \* Bounded monotonic request IDs (for modeling wire reply provenance)
    TimeoutPolicy,      \* "none" | "reregister_only" (current main) | "all_ops" (fixed)
    CheckDaemonCode,    \* TRUE models daemon.go:1483-1489 (always TRUE on origin/main)
    CheckClientCode     \* TRUE models verifying resp.Code == opts.PreferredCode in client.go

NoneOp == [kind |-> "none", opClass |-> "none", code |-> "none", mode |-> "none", epoch |-> 0, reqId |-> 0]

VARIABLES
    nextEpoch,          \* Next monotonic socket epoch
    nextReqId,          \* Next monotonic request identifier (model-only ghost ID)
    agentEpoch,         \* [a \in Agents -> 0..MaxEpochs] (0 = locally disconnected)
    agentAuth,          \* [a \in Agents -> "off" | "dialed" | "welcomed"]
    agentTentative,     \* [a \in Agents -> SUBSET Codes] (attempted but not yet acked)
    agentAcked,         \* [a \in Agents -> SUBSET Codes] (acknowledged live shares)
    agentDesiredMode,   \* [a \in Agents -> [Codes -> Modes]]
    pendingRemoval,     \* [a \in Agents -> SUBSET Codes]
    pendingOp,          \* [a \in Agents -> op record]
    hubAgent,           \* Socket epoch currently stored in hub.agents[apiKey] (0 = none)
    hubAgentOwner,      \* Agent owning hubAgent ("none" if hubAgent = 0)
    hubCodes,           \* [Codes -> "none" | Agents] (persistent/hub code ownership)
    hubModes,           \* [Codes -> Modes]
    serverReqQ,         \* [e \in 1..MaxEpochs -> Seq([kind, code, mode, reqId])]
    serverRespQ,        \* [e \in 1..MaxEpochs -> Seq([kind, code, mode, reqId])]
    wrongCodeAckClient, \* TRUE if client.go returned a mismatched code to its caller
    wrongCodeAckDaemon, \* TRUE if daemon.go accepted a mismatched code
    sameCodeStaleAck,   \* TRUE if a reply with matching code but DIFFERENT reqId/mode was accepted
    silentDisplacement, \* TRUE if a welcomed agent with an ACKED share lost hubAgentOwner
    unregMismatchSeen   \* TRUE if UnregisterShare caught a mismatched share_unregistered reply

vars == <<
    nextEpoch, nextReqId, agentEpoch, agentAuth, agentTentative, agentAcked,
    agentDesiredMode, pendingRemoval, pendingOp, hubAgent, hubAgentOwner,
    hubCodes, hubModes, serverReqQ, serverRespQ,
    wrongCodeAckClient, wrongCodeAckDaemon, sameCodeStaleAck,
    silentDisplacement, unregMismatchSeen
>>

Init ==
    /\ nextEpoch = 1
    /\ nextReqId = 1
    /\ agentEpoch = [a \in Agents |-> 0]
    /\ agentAuth = [a \in Agents |-> "off"]
    /\ agentTentative = [a \in Agents |-> {}]
    /\ agentAcked = [a \in Agents |-> {}]
    /\ agentDesiredMode = [a \in Agents |-> [c \in Codes |-> "direct"]]
    /\ pendingRemoval = [a \in Agents |-> {}]
    /\ pendingOp = [a \in Agents |-> NoneOp]
    /\ hubAgent = 0
    /\ hubAgentOwner = "none"
    /\ hubCodes = [c \in Codes |-> "none"]
    /\ hubModes = [c \in Codes |-> "direct"]
    /\ serverReqQ = [e \in 1..MaxEpochs |-> <<>>]
    /\ serverRespQ = [e \in 1..MaxEpochs |-> <<>>]
    /\ wrongCodeAckClient = FALSE
    /\ wrongCodeAckDaemon = FALSE
    /\ sameCodeStaleAck = FALSE
    /\ silentDisplacement = FALSE
    /\ unregMismatchSeen = FALSE

(* Helper: agent loses hub ownership AFTER already having an acknowledged share. *)
DisplacementAfter(newOwner) ==
    \E other \in Agents :
        /\ other /= newOwner
        /\ agentAuth[other] = "welcomed"
        /\ agentAcked[other] /= {}

(* Agent dials /ws/agent and sends hello -> hub.RegisterAgent(apiKey, conn). *)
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
    /\ UNCHANGED <<nextReqId, agentTentative, agentAcked, agentDesiredMode,
                   pendingRemoval, pendingOp, hubCodes, hubModes,
                   serverReqQ, serverRespQ, wrongCodeAckClient,
                   wrongCodeAckDaemon, sameCodeStaleAck, unregMismatchSeen>>

(* Server sends welcome on the current agent socket. *)
ReceiveWelcome(a) ==
    /\ agentAuth[a] = "dialed"
    /\ hubAgent = agentEpoch[a]
    /\ agentAuth' = [agentAuth EXCEPT ![a] = "welcomed"]
    /\ UNCHANGED <<nextEpoch, nextReqId, agentEpoch, agentTentative, agentAcked,
                   agentDesiredMode, pendingRemoval, pendingOp, hubAgent,
                   hubAgentOwner, hubCodes, hubModes, serverReqQ, serverRespQ,
                   wrongCodeAckClient, wrongCodeAckDaemon, sameCodeStaleAck,
                   silentDisplacement, unregMismatchSeen>>

(*
 * Agent sends register_share (either opClass="applyMode" or opClass="reregister").
 * Note: production can register/restore a code even if it is still in pendingRemoval
 * (integrations.go:62-72 later clears pendingRemoval when GetSession(code) != nil).
 *)
StartRegister(a, c, m, opClass) ==
    /\ agentAuth[a] = "welcomed"
    /\ pendingOp[a].kind = "none"
    /\ nextReqId <= MaxReqID
    /\ (opClass /= "reregister" \/ c \in agentAcked[a])
    /\ LET e == agentEpoch[a]
           rid == nextReqId IN
        /\ nextReqId' = nextReqId + 1
        /\ pendingOp' = [pendingOp EXCEPT ![a] = [
               kind |-> "reg", opClass |-> opClass, code |-> c,
               mode |-> m, epoch |-> e, reqId |-> rid
           ]]
        /\ serverReqQ' = [serverReqQ EXCEPT ![e] = Append(@, [
               kind |-> "reg", code |-> c, mode |-> m, reqId |-> rid, owner |-> a
           ])]
        /\ agentDesiredMode' = [agentDesiredMode EXCEPT ![a][c] = m]
        /\ IF c \notin agentAcked[a]
              THEN agentTentative' = [agentTentative EXCEPT ![a] = @ \union {c}]
              ELSE UNCHANGED agentTentative
    /\ UNCHANGED <<nextEpoch, agentEpoch, agentAuth, agentAcked, pendingRemoval,
                   hubAgent, hubAgentOwner, hubCodes, hubModes, serverRespQ,
                   wrongCodeAckClient, wrongCodeAckDaemon, sameCodeStaleAck,
                   silentDisplacement, unregMismatchSeen>>

(*
 * Agent revokes a live share (RevokeSession -> finalizeRemovedSession).
 *)
StartRevoke(a, c) ==
    /\ (c \in agentAcked[a] \/ c \in agentTentative[a])
    /\ agentAcked' = [agentAcked EXCEPT ![a] = @ \ {c}]
    /\ agentTentative' = [agentTentative EXCEPT ![a] = @ \ {c}]
    /\ IF agentAuth[a] = "welcomed" /\ pendingOp[a].kind = "none" /\ nextReqId <= MaxReqID
          THEN LET e == agentEpoch[a]
                   rid == nextReqId IN
                /\ nextReqId' = nextReqId + 1
                /\ pendingOp' = [pendingOp EXCEPT ![a] = [
                       kind |-> "unreg", opClass |-> "revoke", code |-> c,
                       mode |-> "none", epoch |-> e, reqId |-> rid
                   ]]
                /\ serverReqQ' = [serverReqQ EXCEPT ![e] = Append(@, [
                       kind |-> "unreg", code |-> c, mode |-> "none", reqId |-> rid, owner |-> a
                   ])]
                /\ UNCHANGED pendingRemoval
          ELSE /\ pendingRemoval' = [pendingRemoval EXCEPT ![a] = @ \union {c}]
               /\ UNCHANGED <<nextReqId, pendingOp, serverReqQ>>
    /\ UNCHANGED <<nextEpoch, agentEpoch, agentAuth, agentDesiredMode,
                   hubAgent, hubAgentOwner, hubCodes, hubModes, serverRespQ,
                   wrongCodeAckClient, wrongCodeAckDaemon, sameCodeStaleAck,
                   silentDisplacement, unregMismatchSeen>>

(*
 * integrations.go:62-72: retryRemovals drops pendingRemoval if the share is active again,
 * otherwise sends unregister_share on the welcomed connection.
 *)
RetryRemoval(a, c) ==
    /\ c \in pendingRemoval[a]
    /\ agentAuth[a] = "welcomed"
    /\ pendingOp[a].kind = "none"
    /\ IF c \in agentAcked[a] \/ c \in agentTentative[a]
          THEN /\ pendingRemoval' = [pendingRemoval EXCEPT ![a] = @ \ {c}]
               /\ UNCHANGED <<nextReqId, pendingOp, serverReqQ>>
          ELSE /\ nextReqId <= MaxReqID
               /\ LET e == agentEpoch[a]
                      rid == nextReqId IN
                    /\ nextReqId' = nextReqId + 1
                    /\ pendingOp' = [pendingOp EXCEPT ![a] = [
                           kind |-> "unreg", opClass |-> "retry_removal", code |-> c,
                           mode |-> "none", epoch |-> e, reqId |-> rid
                       ]]
                    /\ serverReqQ' = [serverReqQ EXCEPT ![e] = Append(@, [
                           kind |-> "unreg", code |-> c, mode |-> "none", reqId |-> rid, owner |-> a
                       ])]
                    /\ UNCHANGED pendingRemoval
    /\ UNCHANGED <<nextEpoch, agentEpoch, agentAuth, agentTentative, agentAcked,
                   agentDesiredMode, hubAgent, hubAgentOwner, hubCodes, hubModes,
                   serverRespQ, wrongCodeAckClient, wrongCodeAckDaemon,
                   sameCodeStaleAck, silentDisplacement, unregMismatchSeen>>

(*
 * Server processes head request on socket e.
 * Mirrors agent_ws.go:93 (IsCurrentAgent) and agent_ws.go:410-415 (ownership check).
 *)
ServerProcess(e) ==
    /\ e \in 1..MaxEpochs
    /\ Len(serverReqQ[e]) > 0
    /\ LET req == Head(serverReqQ[e]) IN
        /\ serverReqQ' = [serverReqQ EXCEPT ![e] = Tail(@)]
        /\ IF hubAgent /= e
              THEN UNCHANGED <<serverRespQ, hubCodes, hubModes>>
              ELSE IF req.kind = "reg"
                      THEN IF hubCodes[req.code] \in {"none", req.owner}
                              THEN /\ hubCodes' = [hubCodes EXCEPT ![req.code] = req.owner]
                                   /\ hubModes' = [hubModes EXCEPT ![req.code] = req.mode]
                                   /\ serverRespQ' = [serverRespQ EXCEPT ![e] = Append(@, [
                                          kind |-> "reg", code |-> req.code,
                                          mode |-> req.mode, reqId |-> req.reqId
                                      ])]
                              ELSE \* Owned by another agent: server returns error (not share_registered)
                                   UNCHANGED <<serverRespQ, hubCodes, hubModes>>
                      ELSE \* unreg
                           /\ IF hubCodes[req.code] = req.owner
                                 THEN hubCodes' = [hubCodes EXCEPT ![req.code] = "none"]
                                 ELSE UNCHANGED hubCodes
                           /\ serverRespQ' = [serverRespQ EXCEPT ![e] = Append(@, [
                                  kind |-> "unreg", code |-> req.code,
                                  mode |-> "none", reqId |-> req.reqId
                              ])]
                           /\ UNCHANGED hubModes
    /\ UNCHANGED <<nextEpoch, nextReqId, agentEpoch, agentAuth, agentTentative,
                   agentAcked, agentDesiredMode, pendingRemoval, pendingOp,
                   hubAgent, hubAgentOwner, wrongCodeAckClient,
                   wrongCodeAckDaemon, sameCodeStaleAck, silentDisplacement,
                   unregMismatchSeen>>

(*
 * Agent sendAndWait hits ctx.Done().
 * Socket closes locally based on TimeoutPolicy:
 *   - "none":            never closes
 *   - "reregister_only": closes ONLY for opClass="reregister" (origin/main after PR #92)
 *   - "all_ops":         closes on every timeout
 * Note: closing locally does NOT atomically clear hubAgent — ServerDisconnect happens async!
 *)
TimeoutOp(a) ==
    /\ pendingOp[a].kind /= "none"
    /\ LET op == pendingOp[a]
           closeSock == TimeoutPolicy = "all_ops"
                        \/ (TimeoutPolicy = "reregister_only" /\ op.opClass = "reregister") IN
        /\ pendingOp' = [pendingOp EXCEPT ![a] = NoneOp]
        /\ IF op.kind = "unreg"
              THEN pendingRemoval' = [pendingRemoval EXCEPT ![a] = @ \union {op.code}]
              ELSE UNCHANGED pendingRemoval
        /\ IF closeSock
              THEN /\ agentEpoch' = [agentEpoch EXCEPT ![a] = 0]
                   /\ agentAuth' = [agentAuth EXCEPT ![a] = "off"]
              ELSE UNCHANGED <<agentEpoch, agentAuth>>
    /\ UNCHANGED <<nextEpoch, nextReqId, agentTentative, agentAcked,
                   agentDesiredMode, hubAgent, hubAgentOwner, hubCodes, hubModes,
                   serverReqQ, serverRespQ, wrongCodeAckClient,
                   wrongCodeAckDaemon, sameCodeStaleAck, silentDisplacement,
                   unregMismatchSeen>>

(*
 * Agent Listen consumes head reply from serverRespQ[e].
 * Models BOTH client.go (CheckClientCode) and daemon.go:1483-1489 (CheckDaemonCode).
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
                       /\ IF resp.kind = "reg"
                             THEN IF resp.code /= op.code
                                     THEN /\ IF ~CheckClientCode
                                                THEN wrongCodeAckClient' = TRUE
                                                ELSE UNCHANGED wrongCodeAckClient
                                          /\ IF ~CheckClientCode /\ ~CheckDaemonCode
                                                THEN wrongCodeAckDaemon' = TRUE
                                                ELSE UNCHANGED wrongCodeAckDaemon
                                          /\ UNCHANGED <<agentTentative, agentAcked, sameCodeStaleAck, pendingRemoval, unregMismatchSeen>>
                                     ELSE \* resp.code = op.code: daemon accepts it even if reqId/mode are stale!
                                          /\ agentAcked' = [agentAcked EXCEPT ![a] = @ \union {op.code}]
                                          /\ agentTentative' = [agentTentative EXCEPT ![a] = @ \ {op.code}]
                                          /\ IF resp.reqId /= op.reqId \/ resp.mode /= op.mode
                                                THEN sameCodeStaleAck' = TRUE
                                                ELSE UNCHANGED sameCodeStaleAck
                                          /\ UNCHANGED <<wrongCodeAckClient, wrongCodeAckDaemon, pendingRemoval, unregMismatchSeen>>
                             ELSE \* unreg: client.go:314-316 always validates resp.Code == op.code
                                  /\ IF resp.code /= op.code
                                        THEN /\ unregMismatchSeen' = TRUE
                                             /\ pendingRemoval' = [pendingRemoval EXCEPT ![a] = @ \union {op.code}]
                                        ELSE /\ pendingRemoval' = [pendingRemoval EXCEPT ![a] = @ \ {op.code}]
                                             /\ UNCHANGED unregMismatchSeen
                                  /\ UNCHANGED <<agentTentative, agentAcked, wrongCodeAckClient, wrongCodeAckDaemon, sameCodeStaleAck>>
                  ELSE UNCHANGED <<pendingOp, agentTentative, agentAcked, pendingRemoval,
                                   wrongCodeAckClient, wrongCodeAckDaemon, sameCodeStaleAck,
                                   unregMismatchSeen>>
    /\ UNCHANGED <<nextEpoch, nextReqId, agentEpoch, agentAuth, agentDesiredMode,
                   hubAgent, hubAgentOwner, hubCodes, hubModes, serverReqQ,
                   silentDisplacement>>

(* Local socket drop (EOF / ping failure). Server observes it asynchronously in ServerDisconnect. *)
ClientDisconnect(a) ==
    /\ agentEpoch[a] /= 0
    /\ LET op == pendingOp[a] IN
        /\ agentEpoch' = [agentEpoch EXCEPT ![a] = 0]
        /\ agentAuth' = [agentAuth EXCEPT ![a] = "off"]
        /\ pendingOp' = [pendingOp EXCEPT ![a] = NoneOp]
        /\ IF op.kind = "unreg"
              THEN pendingRemoval' = [pendingRemoval EXCEPT ![a] = @ \union {op.code}]
              ELSE UNCHANGED pendingRemoval
    /\ UNCHANGED <<nextEpoch, nextReqId, agentTentative, agentAcked,
                   agentDesiredMode, hubAgent, hubAgentOwner, hubCodes, hubModes,
                   serverReqQ, serverRespQ, wrongCodeAckClient,
                   wrongCodeAckDaemon, sameCodeStaleAck, silentDisplacement,
                   unregMismatchSeen>>

(* Server observes socket closure and runs hub.UnregisterAgent(apiKey, expected). *)
ServerDisconnect ==
    /\ hubAgent /= 0
    /\ \A a \in Agents : agentEpoch[a] /= hubAgent
    /\ hubAgent' = 0
    /\ hubAgentOwner' = "none"
    /\ UNCHANGED <<nextEpoch, nextReqId, agentEpoch, agentAuth, agentTentative,
                   agentAcked, agentDesiredMode, pendingRemoval, pendingOp,
                   hubCodes, hubModes, serverReqQ, serverRespQ,
                   wrongCodeAckClient, wrongCodeAckDaemon, sameCodeStaleAck,
                   silentDisplacement, unregMismatchSeen>>

Next ==
    \/ \E a \in Agents : Connect(a)
    \/ \E a \in Agents : ReceiveWelcome(a)
    \/ \E a \in Agents, c \in Codes, m \in Modes, oc \in {"applyMode", "reregister"} :
           StartRegister(a, c, m, oc)
    \/ \E a \in Agents, c \in Codes : StartRevoke(a, c)
    \/ \E a \in Agents, c \in Codes : RetryRemoval(a, c)
    \/ \E e \in 1..MaxEpochs : ServerProcess(e)
    \/ \E a \in Agents : TimeoutOp(a)
    \/ \E a \in Agents : ReceiveReply(a)
    \/ \E a \in Agents : ClientDisconnect(a)
    \/ ServerDisconnect

Spec == Init /\ [][Next]_vars

(* --- Invariants --- *)

TypeOK ==
    /\ nextEpoch \in 1..(MaxEpochs + 1)
    /\ agentEpoch \in [Agents -> 0..MaxEpochs]
    /\ agentAuth \in [Agents -> {"off", "dialed", "welcomed"}]
    /\ hubAgent \in 0..MaxEpochs

\* Client layer check: client.go:299 returns mismatched share code without checking.
NoWrongCodeReturnedByClient ==
    ~wrongCodeAckClient

\* Daemon layer check: daemon.go:1483-1489 rejects mismatched share codes.
NoWrongCodeAcceptedByDaemon ==
    ~wrongCodeAckDaemon

\* Real bug on origin/main: even WITH daemon.go:1483-1489, a timed-out applyMode(c1, relay)
\* leaves its reply on the wire, which satisfies a subsequent applyMode(c1, direct)!
NoSameCodeStaleAck ==
    ~sameCodeStaleAck

\* Bug 2: a second agent displaces an agent with an ACKNOWLEDGED share.
NoSilentDisplacement ==
    ~silentDisplacement

\* Single-agent check: a revoked share owned by a is not dropped without either
\* pendingRemoval or an in-flight current-epoch unregister_share request.
NoLostPendingRemoval ==
    \A a \in Agents, c \in Codes :
        (hubCodes[c] = a /\ c \notin agentAcked[a] /\ c \notin agentTentative[a]
         /\ ~(pendingOp[a].kind = "unreg" /\ pendingOp[a].code = c))
        => (c \in pendingRemoval[a]
            \/ (agentEpoch[a] /= 0
                /\ \E i \in 1..Len(serverReqQ[agentEpoch[a]]) :
                    /\ serverReqQ[agentEpoch[a]][i].kind = "unreg"
                    /\ serverReqQ[agentEpoch[a]][i].code = c))

=============================================================================
