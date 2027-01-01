function defaultNow() {
  return typeof performance !== 'undefined' && typeof performance.now === 'function'
    ? performance.now()
    : Date.now()
}

export function createDirectStripeManager({
  controlChannel,
  primaryBulkChannel,
  iceServers = [],
  maxStripes = 5,
  onBulkMessage,
  createPeerConnection = (cfg) => new RTCPeerConnection(cfg),
  now = defaultNow,
  waitForIceGathering = false,
} = {}) {
  const stripes = new Map() // stripeId -> { id, pc, dc, remoteDescSet, pendingCandidates, active }
  const openAuxChannels = new Set()
  let closed = false
  let capsPending = false
  let supportsCancel = false
  let ackCursor = 0

  function sendControl(payload) {
    if (closed || !controlChannel) return false
    if (controlChannel.readyState && controlChannel.readyState !== 'open') return false
    try {
      controlChannel.send(JSON.stringify(payload))
      return true
    } catch {
      return false
    }
  }

  function cleanupStripe(stripeId) {
    const stripe = stripes.get(stripeId)
    if (!stripe) return
    stripes.delete(stripeId)
    stripe.active = false
    stripe.pendingCandidates.length = 0

    if (stripe.dc) {
      openAuxChannels.delete(stripe.dc)
      stripe.dc.onopen = null
      stripe.dc.onmessage = null
      stripe.dc.onclose = null
      stripe.dc.onerror = null
      try {
        stripe.dc.close?.()
      } catch {
        // Best-effort cleanup of auxiliary DataChannel.
      }
      stripe.dc = null
    }

    if (stripe.pc) {
      stripe.pc.onicecandidate = null
      stripe.pc.ondatachannel = null
      stripe.pc.onconnectionstatechange = null
      try {
        stripe.pc.close?.()
      } catch {
        // Best-effort cleanup of auxiliary PeerConnection.
      }
      stripe.pc = null
    }
  }

  function handleStripeOffer(msg) {
    const stripeId = msg.stripe_id
    if (!Number.isSafeInteger(stripeId) || stripeId < 1 || stripeId >= maxStripes || typeof msg.sdp !== 'string') return

    // Replace any stale stripe with the same ID before creating a fresh one.
    if (stripes.has(stripeId)) {
      cleanupStripe(stripeId)
    }

    let pc
    try {
      pc = createPeerConnection({ iceServers })
    } catch {
      return
    }

    const stripe = {
      id: stripeId,
      pc,
      dc: null,
      remoteDescSet: false,
      pendingCandidates: [],
      active: true,
    }
    stripes.set(stripeId, stripe)

    pc.onicecandidate = (e) => {
      if (closed || !stripe.active || !e?.candidate) return
      const candidate = typeof e.candidate.toJSON === 'function' ? e.candidate.toJSON() : e.candidate
      sendControl({
        type: 'stripe_ice',
        stripe_id: stripeId,
        candidate,
      })
    }

    pc.ondatachannel = (e) => {
      if (closed || !stripe.active || stripe.dc) {
        try { e?.channel?.close?.() } catch {}
        return
      }
      const dc = e?.channel
      if (!dc) return
      stripe.dc = dc
      dc.binaryType = 'arraybuffer'
      dc.onmessage = (event) => {
        if (closed || !stripe.active) return
        onBulkMessage?.(event)
      }
      dc.onopen = () => {
        if (closed || !stripe.active) return
        openAuxChannels.add(dc)
      }
      dc.onclose = () => {
        cleanupStripe(stripeId)
      }
      dc.onerror = () => {
        cleanupStripe(stripeId)
      }
      if (dc.readyState === 'open') {
        openAuxChannels.add(dc)
      } else if (dc.readyState === 'closing' || dc.readyState === 'closed') {
        cleanupStripe(stripeId)
      }
    }

    pc.onconnectionstatechange = () => {
      if (closed || !stripe.active) return
      if (pc.connectionState === 'failed' || pc.connectionState === 'closed') {
        cleanupStripe(stripeId)
      }
    }

    void (async () => {
      try {
        await pc.setRemoteDescription({ type: 'offer', sdp: msg.sdp })
        if (closed || !stripe.active) return
        stripe.remoteDescSet = true

        while (stripe.pendingCandidates.length > 0) {
          const candidate = stripe.pendingCandidates.shift()
          await pc.addIceCandidate(candidate)
          if (closed || !stripe.active) return
        }

        const answer = await pc.createAnswer()
        if (closed || !stripe.active) return
        await pc.setLocalDescription(answer)
        if (closed || !stripe.active) return

        if (waitForIceGathering && pc.iceGatheringState !== 'complete') {
          await new Promise((resolve) => {
            const done = () => {
              if (pc.iceGatheringState === 'complete') {
                pc.removeEventListener?.('icegatheringstatechange', done)
                resolve()
              }
            }
            pc.addEventListener?.('icegatheringstatechange', done)
            setTimeout(resolve, 3000)
          })
          if (closed || !stripe.active) return
        }

        sendControl({
          type: 'stripe_answer',
          stripe_id: stripeId,
          sdp: (waitForIceGathering && pc.localDescription?.sdp) ? pc.localDescription.sdp : answer.sdp,
        })
      } catch {
        // Auxiliary stripe negotiation failure never fails the primary connection.
        if (stripe.active) cleanupStripe(stripeId)
      }
    })()
  }

  function handleStripeIce(msg) {
    const stripe = stripes.get(msg.stripe_id)
    if (!stripe || !stripe.active || !msg.candidate) return
    if (!stripe.remoteDescSet) {
      if (stripe.pendingCandidates.length >= 128) {
        cleanupStripe(msg.stripe_id)
        return
      }
      stripe.pendingCandidates.push(msg.candidate)
      return
    }
    void Promise.resolve()
      .then(() => stripe.pc?.addIceCandidate(msg.candidate))
      .catch(() => {
        // Best-effort ICE candidate addition; terminal failure surfaces via connectionState.
      })
  }

  function start() {
    if (closed) return false
    capsPending = sendControl({
      type: 'direct_caps',
      striped_bulk: true,
      max_stripes: maxStripes,
      ts: now(),
    })
    return capsPending
  }

  function handleControlMessage(msg) {
    if (!msg || typeof msg.type !== 'string') return false
    switch (msg.type) {
      case 'error':
        // Pre-striping agents reject this optional probe as a connection error.
        if (!closed && capsPending && msg.scope === 'connection' &&
            msg.message === 'unknown message type: direct_caps' && !msg.request_id) {
          capsPending = false
          return true
        }
        return false
      case 'direct_caps_ack': {
        supportsCancel = msg.bulk_cancel === true
        capsPending = false
        if (closed) return true
        const sentTs = typeof msg.ts === 'number' && Number.isFinite(msg.ts) ? msg.ts : now()
        const rttMs = Math.max(1, Math.round(now() - sentTs))
        sendControl({ type: 'direct_rtt', rtt_ms: rttMs })
        return true
      }
      case 'stripe_offer': {
        if (!closed) handleStripeOffer(msg)
        return true
      }
      case 'stripe_ice': {
        if (!closed) handleStripeIce(msg)
        return true
      }
      default:
        return false
    }
  }

  function getOpenChannels() {
    const open = []
    if (primaryBulkChannel && primaryBulkChannel.readyState === 'open') {
      open.push(primaryBulkChannel)
    }
    for (const ch of openAuxChannels) {
      if (ch && ch.readyState === 'open') {
        open.push(ch)
      }
    }
    return open
  }

  function sendBulkAck(bytes) {
    if (closed) return false
    const openChannels = getOpenChannels()
    const count = openChannels.length
    if (count === 0) return false
    const startIdx = ackCursor % count
    for (let i = 0; i < count; i += 1) {
      const idx = (startIdx + i) % count
      const ch = openChannels[idx]
      try {
        if (typeof ch.sendBinary === 'function') {
          ch.sendBinary(bytes)
        } else {
          ch.send(bytes)
        }
        ackCursor = (idx + 1) % count
        return true
      } catch {
        // Fall through to the next open stripe.
      }
    }
    return false
  }

  function getOpenStripeCount() {
    return getOpenChannels().length
  }

  function close() {
    if (closed) return
    closed = true
    for (const stripeId of [...stripes.keys()]) {
      cleanupStripe(stripeId)
    }
    openAuxChannels.clear()
  }

  return {
    start,
    handleControlMessage,
    sendBulkAck,
    cancelBulk(operationId) {
      if (!supportsCancel || !operationId) return false
      return sendControl({ type: 'bulk_cancel', operation_id: String(operationId) })
    },
    close,
    getOpenStripeCount,
  }
}
