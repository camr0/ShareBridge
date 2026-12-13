import { test } from 'node:test'
import assert from 'node:assert/strict'
import { createDirectStripeManager } from './directStripeManager.js'

function createFakeChannel(initialState = 'open', { useSendBinary = false } = {}) {
  const sent = []
  const ch = {
    readyState: initialState,
    binaryType: 'blob',
    onopen: null,
    onmessage: null,
    onclose: null,
    onerror: null,
    closed: false,
    sent,
    send(data) {
      if (this.shouldThrow) throw new Error('send failed')
      sent.push(data)
    },
    close() {
      this.closed = true
      this.readyState = 'closed'
    },
  }
  if (useSendBinary) {
    ch.sendBinary = function (bytes) {
      if (this.shouldThrow) throw new Error('sendBinary failed')
      sent.push(bytes)
    }
  }
  return ch
}

function createFakePeerConnection({ failOffer = false, deferRemoteDesc = false } = {}) {
  let releaseRemoteDesc = null
  const pc = {
    connectionState: 'new',
    remoteDescription: null,
    localDescription: null,
    addedCandidates: [],
    onicecandidate: null,
    ondatachannel: null,
    onconnectionstatechange: null,
    closed: false,
    async setRemoteDescription(desc) {
      if (failOffer) throw new Error('bad offer sdp')
      if (deferRemoteDesc) {
        await new Promise((resolve) => { releaseRemoteDesc = resolve })
      }
      this.remoteDescription = desc
    },
    releaseRemoteDesc() {
      releaseRemoteDesc?.()
    },
    async addIceCandidate(candidate) {
      this.addedCandidates.push(candidate)
    },
    async createAnswer() {
      return { type: 'answer', sdp: 'v=0\r\nanswer-sdp' }
    },
    async setLocalDescription(desc) {
      this.localDescription = desc
    },
    close() {
      this.closed = true
      this.connectionState = 'closed'
    },
  }
  return pc
}

test('sends direct_caps on start and replies with measured direct_rtt on direct_caps_ack', () => {
  const control = createFakeChannel('open')
  const primaryBulk = createFakeChannel('open', { useSendBinary: true })
  let clock = 1000
  const mgr = createDirectStripeManager({
    controlChannel: control,
    primaryBulkChannel: primaryBulk,
    iceServers: [{ urls: ['stun:stun.example:3478'] }],
    maxStripes: 4,
    now: () => clock,
  })

  mgr.start()
  assert.equal(control.sent.length, 1)
  const caps = JSON.parse(control.sent[0])
  assert.deepEqual(caps, {
    type: 'direct_caps',
    striped_bulk: true,
    max_stripes: 4,
    ts: 1000,
  })

  clock = 1037.4
  assert.equal(mgr.handleControlMessage({ type: 'direct_caps_ack', ts: 1000 }), true)
  const rtt = JSON.parse(control.sent[1])
  assert.deepEqual(rtt, { type: 'direct_rtt', rtt_ms: 37 })

  // Clamps sub-millisecond RTT to >= 1ms
  assert.equal(mgr.handleControlMessage({ type: 'direct_caps_ack', ts: 1037.4 }), true)
  assert.deepEqual(JSON.parse(control.sent[2]), { type: 'direct_rtt', rtt_ms: 1 })

  // Non-stripe messages return false
  assert.equal(mgr.handleControlMessage({ type: 'file_list', files: [] }), false)
  mgr.close()
})

test('negotiates auxiliary stripe offer/answer/ICE, buffers early ICE, and forwards bulk frames', async () => {
  const control = createFakeChannel('open')
  const primaryBulk = createFakeChannel('open', { useSendBinary: true })
  const receivedFrames = []
  const createdPCs = []
  const iceServers = [{ urls: ['stun:stun.example:3478'] }]

  const mgr = createDirectStripeManager({
    controlChannel: control,
    primaryBulkChannel: primaryBulk,
    iceServers,
    onBulkMessage: (event) => receivedFrames.push(event.data),
    createPeerConnection: (cfg) => {
      const pc = createFakePeerConnection({ deferRemoteDesc: true })
      pc.config = cfg
      createdPCs.push(pc)
      return pc
    },
  })

  assert.equal(mgr.getOpenStripeCount(), 1)
  assert.equal(mgr.handleControlMessage({ type: 'stripe_offer', stripe_id: 1, sdp: 'v=0\r\noffer-1' }), true)
  assert.equal(createdPCs.length, 1)
  assert.deepEqual(createdPCs[0].config, { iceServers })

  // Remote ICE arrives before setRemoteDescription resolves -> buffered
  const earlyCand = { candidate: 'candidate:1 1 udp 1 1.2.3.4 5000 typ host', sdpMid: '0', sdpMLineIndex: 0 }
  assert.equal(mgr.handleControlMessage({ type: 'stripe_ice', stripe_id: 1, candidate: earlyCand }), true)
  assert.deepEqual(createdPCs[0].addedCandidates, [])

  // Release setRemoteDescription and let answer complete
  createdPCs[0].releaseRemoteDesc()
  await new Promise((resolve) => setImmediate(resolve))

  assert.deepEqual(createdPCs[0].addedCandidates, [earlyCand])
  const answerMsg = JSON.parse(control.sent[0])
  assert.deepEqual(answerMsg, {
    type: 'stripe_answer',
    stripe_id: 1,
    sdp: 'v=0\r\nanswer-sdp',
  })

  // Late remote ICE arrives after setRemoteDescription -> added directly
  const lateCand = { candidate: 'candidate:2 1 udp 1 1.2.3.4 5001 typ host', sdpMid: '0', sdpMLineIndex: 0 }
  assert.equal(mgr.handleControlMessage({ type: 'stripe_ice', stripe_id: 1, candidate: lateCand }), true)
  await new Promise((resolve) => setImmediate(resolve))
  assert.deepEqual(createdPCs[0].addedCandidates, [earlyCand, lateCand])

  // Local ICE candidate forwards as stripe_ice
  const localCand = { candidate: 'candidate:local', sdpMid: '0', sdpMLineIndex: 0 }
  createdPCs[0].onicecandidate({ candidate: { toJSON: () => localCand } })
  assert.deepEqual(JSON.parse(control.sent[1]), {
    type: 'stripe_ice',
    stripe_id: 1,
    candidate: localCand,
  })

  // Aux DataChannel arrives in connecting state, then opens
  const auxDc = createFakeChannel('connecting')
  createdPCs[0].ondatachannel({ channel: auxDc })
  assert.equal(auxDc.binaryType, 'arraybuffer')
  assert.equal(mgr.getOpenStripeCount(), 1)

  auxDc.readyState = 'open'
  auxDc.onopen()
  assert.equal(mgr.getOpenStripeCount(), 2)

  // Bulk frame arriving on aux DC forwards to onBulkMessage
  const frame = new Uint8Array([0x12, 0x01]).buffer
  auxDc.onmessage({ data: frame })
  assert.deepEqual(receivedFrames, [frame])

  mgr.close()
  assert.equal(createdPCs[0].closed, true)
  assert.equal(auxDc.closed, true)
  assert.equal(mgr.getOpenStripeCount(), 1) // primary remains open; aux stripes closed
})

test('failure of one auxiliary stripe cleans up only that stripe without affecting primary or other stripes', async () => {
  const control = createFakeChannel('open')
  const primaryBulk = createFakeChannel('open', { useSendBinary: true })
  const receivedFrames = []
  const pcs = []

  const mgr = createDirectStripeManager({
    controlChannel: control,
    primaryBulkChannel: primaryBulk,
    onBulkMessage: (e) => receivedFrames.push(e.data),
    createPeerConnection: () => {
      const pc = createFakePeerConnection({ failOffer: pcs.length === 2 })
      pcs.push(pc)
      return pc
    },
  })

  mgr.handleControlMessage({ type: 'stripe_offer', stripe_id: 1, sdp: 'offer-1' })
  mgr.handleControlMessage({ type: 'stripe_offer', stripe_id: 2, sdp: 'offer-2' })
  mgr.handleControlMessage({ type: 'stripe_offer', stripe_id: 3, sdp: 'offer-3-fails' })
  await new Promise((resolve) => setImmediate(resolve))

  // Stripe 3 failed during setRemoteDescription -> cleaned up automatically
  assert.equal(pcs[2].closed, true)
  assert.equal(pcs[0].closed, false)
  assert.equal(pcs[1].closed, false)

  const dc1 = createFakeChannel('open')
  const dc2 = createFakeChannel('open')
  pcs[0].ondatachannel({ channel: dc1 })
  pcs[1].ondatachannel({ channel: dc2 })
  assert.equal(mgr.getOpenStripeCount(), 3)

  // Stripe 1 PC fails -> only stripe 1 is cleaned up
  pcs[0].connectionState = 'failed'
  pcs[0].onconnectionstatechange()
  assert.equal(pcs[0].closed, true)
  assert.equal(dc1.closed, true)
  assert.equal(pcs[1].closed, false)
  assert.equal(primaryBulk.closed, false)
  assert.equal(mgr.getOpenStripeCount(), 2)

  // Stripe 2 still delivers frames cleanly
  dc2.onmessage({ data: 'from-stripe-2' })
  assert.deepEqual(receivedFrames, ['from-stripe-2'])

  mgr.close()
})

test('sendBulkAck rotates across open stripes and falls through when a stripe throws', async () => {
  const control = createFakeChannel('open')
  const primaryBulk = createFakeChannel('open', { useSendBinary: true })
  const pcs = []

  const mgr = createDirectStripeManager({
    controlChannel: control,
    primaryBulkChannel: primaryBulk,
    createPeerConnection: () => {
      const pc = createFakePeerConnection()
      pcs.push(pc)
      return pc
    },
  })

  mgr.handleControlMessage({ type: 'stripe_offer', stripe_id: 1, sdp: 'offer-1' })
  mgr.handleControlMessage({ type: 'stripe_offer', stripe_id: 2, sdp: 'offer-2' })
  await new Promise((resolve) => setImmediate(resolve))

  const dc1 = createFakeChannel('open')
  const dc2 = createFakeChannel('open')
  pcs[0].ondatachannel({ channel: dc1 })
  pcs[1].ondatachannel({ channel: dc2 })

  const ack1 = new Uint8Array([1])
  const ack2 = new Uint8Array([2])
  const ack3 = new Uint8Array([3])
  const ack4 = new Uint8Array([4])

  assert.equal(mgr.sendBulkAck(ack1), true)
  assert.equal(mgr.sendBulkAck(ack2), true)
  assert.equal(mgr.sendBulkAck(ack3), true)
  assert.deepEqual(primaryBulk.sent, [ack1])
  assert.deepEqual(dc1.sent, [ack2])
  assert.deepEqual(dc2.sent, [ack3])

  // Make primary throw -> ack4 should fall through to dc1
  primaryBulk.shouldThrow = true
  assert.equal(mgr.sendBulkAck(ack4), true)
  assert.deepEqual(dc1.sent, [ack2, ack4])

  mgr.close()
})

test('starts WebTransport on direct_caps_ack with webtransport offer, tracks wt_ready, forwards callbacks, and closes cleanly', () => {
  const control = createFakeChannel('open')
  const primaryBulk = createFakeChannel('open', { useSendBinary: true })
  const wtOffer = {
    urls: ['https://192.168.1.20:4433/sb'],
    cert_sha256: Buffer.alloc(32, 7).toString('base64'),
    token: 'ab'.repeat(32),
  }

  let capturedWTArgs = null
  let wtClosed = 0
  const chunks = []
  const ends = []
  const errors = []

  let clock = 500
  const mgr = createDirectStripeManager({
    controlChannel: control,
    primaryBulkChannel: primaryBulk,
    now: () => clock,
    onWTStreamChunk: (opId, bytes) => {
      chunks.push({ opId, bytes: [...bytes] })
      return 'sync-ok'
    },
    onWTStreamEnd: (opId) => ends.push(opId),
    onWTStreamError: (opId, err) => errors.push({ opId, message: err.message }),
    createWebTransportClient: (args) => {
      capturedWTArgs = args
      return {
        isReady: () => false,
        close: () => { wtClosed += 1 },
      }
    },
  })

  assert.equal(mgr.isWebTransportReady(), false)

  clock = 512
  assert.equal(mgr.handleControlMessage({
    type: 'direct_caps_ack',
    ts: 500,
    webtransport: wtOffer,
  }), true)

  // Still sends direct_rtt so WebRTC stripes warm up as fallback
  assert.deepEqual(JSON.parse(control.sent[0]), { type: 'direct_rtt', rtt_ms: 12 })
  assert.ok(capturedWTArgs)
  assert.deepEqual(capturedWTArgs.offer, wtOffer)
  assert.equal(mgr.isWebTransportReady(), false)

  // Client auth completes -> not ready until server sends wt_ready
  capturedWTArgs.onReady()
  assert.equal(mgr.isWebTransportReady(), false)

  // Server sends wt_ready -> handled (returns true) and WT becomes ready
  assert.equal(mgr.handleControlMessage({ type: 'wt_ready' }), true)
  assert.equal(mgr.isWebTransportReady(), true)

  // Callbacks forward cleanly preserving sync return value
  assert.equal(capturedWTArgs.onStreamChunk('101', new Uint8Array([9, 8, 7])), 'sync-ok')
  capturedWTArgs.onStreamEnd('101')
  capturedWTArgs.onStreamError('102', new Error('stream aborted'))
  assert.deepEqual(chunks, [{ opId: '101', bytes: [9, 8, 7] }])
  assert.deepEqual(ends, ['101'])
  assert.deepEqual(errors, [{ opId: '102', message: 'stream aborted' }])

  // Close shuts down WT client and suppresses late callbacks
  mgr.close()
  assert.equal(wtClosed, 1)
  assert.equal(mgr.isWebTransportReady(), false)
  capturedWTArgs.onStreamChunk('103', new Uint8Array([1]))
  capturedWTArgs.onStreamEnd('103')
  assert.equal(chunks.length, 1)
  assert.equal(ends.length, 1)
})

test('only consume the legacy direct_caps rejection once during negotiation', () => {
  const legacy = { type: 'error', scope: 'connection', message: 'unknown message type: direct_caps' }
  const mgr = createDirectStripeManager({ controlChannel: createFakeChannel() })
  assert.equal(mgr.handleControlMessage(legacy), false)
  mgr.start()
  assert.equal(mgr.handleControlMessage({ ...legacy, message: 'other error' }), false)
  assert.equal(mgr.handleControlMessage({ ...legacy, scope: 'bulk' }), false)
  assert.equal(mgr.handleControlMessage(legacy), true)
  assert.equal(mgr.handleControlMessage(legacy), false)
  mgr.close()

  const current = createDirectStripeManager({ controlChannel: createFakeChannel() })
  current.start()
  current.handleControlMessage({ type: 'direct_caps_ack', ts: 1 })
  assert.equal(current.handleControlMessage(legacy), false)
  current.close()
})

test('only send operation-specific cancellation after the agent advertises it', () => {
  const controlChannel = createFakeChannel()
  const mgr = createDirectStripeManager({ controlChannel })
  mgr.start()
  assert.equal(mgr.cancelBulk('42'), false)
  mgr.handleControlMessage({ type: 'direct_caps_ack', ts: 1, bulk_cancel: true })
  assert.equal(mgr.cancelBulk('42'), true)
  assert.deepEqual(JSON.parse(controlChannel.sent.at(-1)), { type: 'bulk_cancel', operation_id: '42' })
  mgr.close()
})
