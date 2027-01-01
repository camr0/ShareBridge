------------------------ MODULE SignalingLifecycle ------------------------
(*
 * TLA+ specification of ShareBridge's signaling WebSocket reconnect,
 * sendAndWait request/response matching, daemon code validation, same-code
 * stale mode acknowledgements, pendingRemoval retries, and single-slot hub
 * gateway ownership.
 *
 * Models:
 *   - gateway/internal/signaling/client.go (sendAndWait, Listen, RegisterShareWithOptions, UnregisterShare)
 *   - gateway/internal/daemon/daemon.go (RevokeSession, applyMode, reregisterSessions, register, finalizeRemovedSession)
 *   - gateway/internal/daemon/integrations.go (retryRemovals)
 *   - signaling-server/internal/hub/hub.go (RegisterGateway, UnregisterGateway, RegisterCode, UnregisterCode)
 *   - signaling-server/internal/handler/gateway_ws.go (IsCurrentGateway, handleRegisterShare, handleUnregisterShare)
 *)
EXTENDS Integers, Sequences, FiniteSets

CONSTANTS
    Gateways,             \* {"a1"} or {"a1", "a2"} (same api_key)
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
    gatewayEpoch,         \* [a \in Gateways -> 0..MaxEpochs] (0 = locally disconnected)
    gatewayAuth,          \* [a \in Gateways -> "off" | "dialed" | "welcomed"]
    gatewayTentative,     \* [a \in Gateways -> SUBSET Codes] (attempted but not yet acked)
    gatewayAcked,         \* [a \in Gateways -> SUBSET Codes] (acknowledged live shares)
    gatewayDesiredMode,   \* [a \in Gateways -> [Codes -> Modes]]
    pendingRemoval,     \* [a \in Gateways -> SUBSET Codes]
    pendingOp,          \* [a \in Gateways -> op record]
    hubGateway,           \* Socket epoch currently stored in hub.gateways[apiKey] (0 = none)
    hubGatewayOwner,      \* Gateway owning hubGateway ("none" if hubGateway = 0)
    hubCodes,           \* [Codes -> "none" | Gateways] (persistent/hub code ownership)
    hubModes,           \* [Codes -> Modes]
    serverReqQ,         \* [e \in 1..MaxEpochs -> Seq([kind, code, mode, reqId])]
    serverRespQ,        \* [e \in 1..MaxEpochs -> Seq([kind, code, mode, reqId])]
    wrongCodeAckClient, \* TRUE if client.go returned a mismatched code to its caller
    wrongCodeAckDaemon, \* TRUE if daemon.go accepted a mismatched code
    sameCodeStaleAck,   \* TRUE if a reply with matching code but DIFFERENT reqId/mode was accepted
    silentDisplacement, \* TRUE if a welcomed gateway with an ACKED share lost hubGatewayOwner
    unregMismatchSeen   \* TRUE if UnregisterShare caught a mismatched share_unregistered reply

vars == <<
    nextEpoch, nextReqId, gatewayEpoch, gatewayAuth, gatewayTentative, gatewayAcked,
    gatewayDesiredMode, pendingRemoval, pendingOp, hubGateway, hubGatewayOwner,
    hubCodes, hubModes, serverReqQ, serverRespQ,
    wrongCodeAckClient, wrongCodeAckDaemon, sameCodeStaleAck,
    silentDisplacement, unregMismatchSeen
>>

Init ==
    /\ nextEpoch = 1
    /\ nextReqId = 1
    /\ gatewayEpoch = [a \in Gateways |-> 0]
    /\ gatewayAuth = [a \in Gateways |-> "off"]
    /\ gatewayTentative = [a \in Gateways |-> {}]
    /\ gatewayAcked = [a \in Gateways |-> {}]
    /\ gatewayDesiredMode = [a \in Gateways |-> [c \in Codes |-> "direct"]]
    /\ pendingRemoval = [a \in Gateways |-> {}]
    /\ pendingOp = [a \in Gateways |-> NoneOp]
    /\ hubGateway = 0
    /\ hubGatewayOwner = "none"
    /\ hubCodes = [c \in Codes |-> "none"]
    /\ hubModes = [c \in Codes |-> "direct"]
    /\ serverReqQ = [e \in 1..MaxEpochs |-> <<>>]
    /\ serverRespQ = [e \in 1..MaxEpochs |-> <<>>]
    /\ wrongCodeAckClient = FALSE
    /\ wrongCodeAckDaemon = FALSE
    /\ sameCodeStaleAck = FALSE
    /\ silentDisplacement = FALSE
    /\ unregMismatchSeen = FALSE

(* Helper: gateway loses hub ownership AFTER already having an acknowledged share. *)
DisplacementAfter(newOwner) ==
    \E other \in Gateways :
        /\ other /= newOwner
        /\ gatewayAuth[other] = "welcomed"
        /\ gatewayAcked[other] /= {}

(* Gateway dials /ws/gateway and sends hello -> hub.RegisterGateway(apiKey, conn). *)
Connect(a) ==
    /\ gatewayEpoch[a] = 0
    /\ nextEpoch <= MaxEpochs
    /\ LET e == nextEpoch IN
        /\ nextEpoch' = nextEpoch + 1
        /\ gatewayEpoch' = [gatewayEpoch EXCEPT ![a] = e]
        /\ gatewayAuth' = [gatewayAuth EXCEPT ![a] = "dialed"]
        /\ hubGateway' = e
        /\ hubGatewayOwner' = a
        /\ silentDisplacement' = (silentDisplacement \/ DisplacementAfter(a))
    /\ UNCHANGED <<nextReqId, gatewayTentative, gatewayAcked, gatewayDesiredMode,
                   pendingRemoval, pendingOp, hubCodes, hubModes,
                   serverReqQ, serverRespQ, wrongCodeAckClient,
                   wrongCodeAckDaemon, sameCodeStaleAck, unregMismatchSeen>>

(* Server sends welcome on the current gateway socket. *)
ReceiveWelcome(a) ==
    /\ gatewayAuth[a] = "dialed"
    /\ hubGateway = gatewayEpoch[a]
    /\ gatewayAuth' = [gatewayAuth EXCEPT ![a] = "welcomed"]
    /\ UNCHANGED <<nextEpoch, nextReqId, gatewayEpoch, gatewayTentative, gatewayAcked,
                   gatewayDesiredMode, pendingRemoval, pendingOp, hubGateway,
                   hubGatewayOwner, hubCodes, hubModes, serverReqQ, serverRespQ,
                   wrongCodeAckClient, wrongCodeAckDaemon, sameCodeStaleAck,
                   silentDisplacement, unregMismatchSeen>>

(*
 * Gateway sends register_share (either opClass="applyMode" or opClass="reregister").
 * Note: production can register/restore a code even if it is still in pendingRemoval
 * (integrations.go:62-72 later clears pendingRemoval when GetSession(code) != nil).
 *)
StartRegister(a, c, m, opClass) ==
    /\ gatewayAuth[a] = "welcomed"
    /\ pendingOp[a].kind = "none"
    /\ nextReqId <= MaxReqID
    /\ (opClass /= "reregister" \/ c \in gatewayAcked[a])
    /\ LET e == gatewayEpoch[a]
           rid == nextReqId IN
        /\ nextReqId' = nextReqId + 1
        /\ pendingOp' = [pendingOp EXCEPT ![a] = [
               kind |-> "reg", opClass |-> opClass, code |-> c,
               mode |-> m, epoch |-> e, reqId |-> rid
           ]]
        /\ serverReqQ' = [serverReqQ EXCEPT ![e] = Append(@, [
               kind |-> "reg", code |-> c, mode |-> m, reqId |-> rid, owner |-> a
           ])]
        /\ gatewayDesiredMode' = [gatewayDesiredMode EXCEPT ![a][c] = m]
        /\ IF c \notin gatewayAcked[a]
              THEN gatewayTentative' = [gatewayTentative EXCEPT ![a] = @ \union {c}]
              ELSE UNCHANGED gatewayTentative
    /\ UNCHANGED <<nextEpoch, gatewayEpoch, gatewayAuth, gatewayAcked, pendingRemoval,
                   hubGateway, hubGatewayOwner, hubCodes, hubModes, serverRespQ,
                   wrongCodeAckClient, wrongCodeAckDaemon, sameCodeStaleAck,
                   silentDisplacement, unregMismatchSeen>>

(*
 * Gateway revokes a live share (RevokeSession -> finalizeRemovedSession).
 *)
StartRevoke(a, c) ==
    /\ (c \in gatewayAcked[a] \/ c \in gatewayTentative[a])
    /\ gatewayAcked' = [gatewayAcked EXCEPT ![a] = @ \ {c}]
    /\ gatewayTentative' = [gatewayTentative EXCEPT ![a] = @ \ {c}]
    /\ IF gatewayAuth[a] = "welcomed" /\ pendingOp[a].kind = "none" /\ nextReqId <= MaxReqID
          THEN LET e == gatewayEpoch[a]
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
    /\ UNCHANGED <<nextEpoch, gatewayEpoch, gatewayAuth, gatewayDesiredMode,
                   hubGateway, hubGatewayOwner, hubCodes, hubModes, serverRespQ,
                   wrongCodeAckClient, wrongCodeAckDaemon, sameCodeStaleAck,
                   silentDisplacement, unregMismatchSeen>>

(*
 * integrations.go:62-72: retryRemovals drops pendingRemoval if the share is active again,
 * otherwise sends unregister_share on the welcomed connection.
 *)
RetryRemoval(a, c) ==
    /\ c \in pendingRemoval[a]
    /\ gatewayAuth[a] = "welcomed"
    /\ pendingOp[a].kind = "none"
    /\ IF c \in gatewayAcked[a] \/ c \in gatewayTentative[a]
          THEN /\ pendingRemoval' = [pendingRemoval EXCEPT ![a] = @ \ {c}]
               /\ UNCHANGED <<nextReqId, pendingOp, serverReqQ>>
          ELSE /\ nextReqId <= MaxReqID
               /\ LET e == gatewayEpoch[a]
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
    /\ UNCHANGED <<nextEpoch, gatewayEpoch, gatewayAuth, gatewayTentative, gatewayAcked,
                   gatewayDesiredMode, hubGateway, hubGatewayOwner, hubCodes, hubModes,
                   serverRespQ, wrongCodeAckClient, wrongCodeAckDaemon,
                   sameCodeStaleAck, silentDisplacement, unregMismatchSeen>>

(*
 * Server processes head request on socket e.
 * Mirrors gateway_ws.go:93 (IsCurrentGateway) and gateway_ws.go:410-415 (ownership check).
 *)
ServerProcess(e) ==
    /\ e \in 1..MaxEpochs
    /\ Len(serverReqQ[e]) > 0
    /\ LET req == Head(serverReqQ[e]) IN
        /\ serverReqQ' = [serverReqQ EXCEPT ![e] = Tail(@)]
        /\ IF hubGateway /= e
              THEN UNCHANGED <<serverRespQ, hubCodes, hubModes>>
              ELSE IF req.kind = "reg"
                      THEN IF hubCodes[req.code] \in {"none", req.owner}
                              THEN /\ hubCodes' = [hubCodes EXCEPT ![req.code] = req.owner]
                                   /\ hubModes' = [hubModes EXCEPT ![req.code] = req.mode]
                                   /\ serverRespQ' = [serverRespQ EXCEPT ![e] = Append(@, [
                                          kind |-> "reg", code |-> req.code,
                                          mode |-> req.mode, reqId |-> req.reqId
                                      ])]
                              ELSE \* Owned by another gateway: server returns error (not share_registered)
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
    /\ UNCHANGED <<nextEpoch, nextReqId, gatewayEpoch, gatewayAuth, gatewayTentative,
                   gatewayAcked, gatewayDesiredMode, pendingRemoval, pendingOp,
                   hubGateway, hubGatewayOwner, wrongCodeAckClient,
                   wrongCodeAckDaemon, sameCodeStaleAck, silentDisplacement,
                   unregMismatchSeen>>

(*
 * Gateway sendAndWait hits ctx.Done().
 * Socket closes locally based on TimeoutPolicy:
 *   - "none":            never closes
 *   - "reregister_only": closes ONLY for opClass="reregister" (origin/main after PR #92)
 *   - "all_ops":         closes on every timeout
 * Note: closing locally does NOT atomically clear hubGateway — ServerDisconnect happens async!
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
              THEN /\ gatewayEpoch' = [gatewayEpoch EXCEPT ![a] = 0]
                   /\ gatewayAuth' = [gatewayAuth EXCEPT ![a] = "off"]
              ELSE UNCHANGED <<gatewayEpoch, gatewayAuth>>
    /\ UNCHANGED <<nextEpoch, nextReqId, gatewayTentative, gatewayAcked,
                   gatewayDesiredMode, hubGateway, hubGatewayOwner, hubCodes, hubModes,
                   serverReqQ, serverRespQ, wrongCodeAckClient,
                   wrongCodeAckDaemon, sameCodeStaleAck, silentDisplacement,
                   unregMismatchSeen>>

(*
 * Gateway Listen consumes head reply from serverRespQ[e].
 * Models BOTH client.go (CheckClientCode) and daemon.go:1483-1489 (CheckDaemonCode).
 *)
ReceiveReply(a) ==
    /\ gatewayEpoch[a] /= 0
    /\ LET e == gatewayEpoch[a] IN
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
                                          /\ UNCHANGED <<gatewayTentative, gatewayAcked, sameCodeStaleAck, pendingRemoval, unregMismatchSeen>>
                                     ELSE \* resp.code = op.code: daemon accepts it even if reqId/mode are stale!
                                          /\ gatewayAcked' = [gatewayAcked EXCEPT ![a] = @ \union {op.code}]
                                          /\ gatewayTentative' = [gatewayTentative EXCEPT ![a] = @ \ {op.code}]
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
                                  /\ UNCHANGED <<gatewayTentative, gatewayAcked, wrongCodeAckClient, wrongCodeAckDaemon, sameCodeStaleAck>>
                  ELSE UNCHANGED <<pendingOp, gatewayTentative, gatewayAcked, pendingRemoval,
                                   wrongCodeAckClient, wrongCodeAckDaemon, sameCodeStaleAck,
                                   unregMismatchSeen>>
    /\ UNCHANGED <<nextEpoch, nextReqId, gatewayEpoch, gatewayAuth, gatewayDesiredMode,
                   hubGateway, hubGatewayOwner, hubCodes, hubModes, serverReqQ,
                   silentDisplacement>>

(* Local socket drop (EOF / ping failure). Server observes it asynchronously in ServerDisconnect. *)
ClientDisconnect(a) ==
    /\ gatewayEpoch[a] /= 0
    /\ LET op == pendingOp[a] IN
        /\ gatewayEpoch' = [gatewayEpoch EXCEPT ![a] = 0]
        /\ gatewayAuth' = [gatewayAuth EXCEPT ![a] = "off"]
        /\ pendingOp' = [pendingOp EXCEPT ![a] = NoneOp]
        /\ IF op.kind = "unreg"
              THEN pendingRemoval' = [pendingRemoval EXCEPT ![a] = @ \union {op.code}]
              ELSE UNCHANGED pendingRemoval
    /\ UNCHANGED <<nextEpoch, nextReqId, gatewayTentative, gatewayAcked,
                   gatewayDesiredMode, hubGateway, hubGatewayOwner, hubCodes, hubModes,
                   serverReqQ, serverRespQ, wrongCodeAckClient,
                   wrongCodeAckDaemon, sameCodeStaleAck, silentDisplacement,
                   unregMismatchSeen>>

(* Server observes socket closure and runs hub.UnregisterGateway(apiKey, expected). *)
ServerDisconnect ==
    /\ hubGateway /= 0
    /\ \A a \in Gateways : gatewayEpoch[a] /= hubGateway
    /\ hubGateway' = 0
    /\ hubGatewayOwner' = "none"
    /\ UNCHANGED <<nextEpoch, nextReqId, gatewayEpoch, gatewayAuth, gatewayTentative,
                   gatewayAcked, gatewayDesiredMode, pendingRemoval, pendingOp,
                   hubCodes, hubModes, serverReqQ, serverRespQ,
                   wrongCodeAckClient, wrongCodeAckDaemon, sameCodeStaleAck,
                   silentDisplacement, unregMismatchSeen>>

Next ==
    \/ \E a \in Gateways : Connect(a)
    \/ \E a \in Gateways : ReceiveWelcome(a)
    \/ \E a \in Gateways, c \in Codes, m \in Modes, oc \in {"applyMode", "reregister"} :
           StartRegister(a, c, m, oc)
    \/ \E a \in Gateways, c \in Codes : StartRevoke(a, c)
    \/ \E a \in Gateways, c \in Codes : RetryRemoval(a, c)
    \/ \E e \in 1..MaxEpochs : ServerProcess(e)
    \/ \E a \in Gateways : TimeoutOp(a)
    \/ \E a \in Gateways : ReceiveReply(a)
    \/ \E a \in Gateways : ClientDisconnect(a)
    \/ ServerDisconnect

Spec == Init /\ [][Next]_vars

(* --- Invariants --- *)

TypeOK ==
    /\ nextEpoch \in 1..(MaxEpochs + 1)
    /\ gatewayEpoch \in [Gateways -> 0..MaxEpochs]
    /\ gatewayAuth \in [Gateways -> {"off", "dialed", "welcomed"}]
    /\ hubGateway \in 0..MaxEpochs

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

\* Bug 2: a second gateway displaces a gateway with an ACKNOWLEDGED share.
NoSilentDisplacement ==
    ~silentDisplacement

\* Single-gateway check: a revoked share owned by a is not dropped without either
\* pendingRemoval or an in-flight current-epoch unregister_share request.
NoLostPendingRemoval ==
    \A a \in Gateways, c \in Codes :
        (hubCodes[c] = a /\ c \notin gatewayAcked[a] /\ c \notin gatewayTentative[a]
         /\ ~(pendingOp[a].kind = "unreg" /\ pendingOp[a].code = c))
        => (c \in pendingRemoval[a]
            \/ (gatewayEpoch[a] /= 0
                /\ \E i \in 1..Len(serverReqQ[gatewayEpoch[a]]) :
                    /\ serverReqQ[gatewayEpoch[a]][i].kind = "unreg"
                    /\ serverReqQ[gatewayEpoch[a]][i].code = c))

=============================================================================
