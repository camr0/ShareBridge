import { test } from 'node:test'
import assert from 'node:assert/strict'
import { TestNKResponder } from './noiseNkTestResponder.js'
import { FRAME_HANDSHAKE, FRAME_TEXT, FRAME_BINARY, writeFrame, FrameDecoder } from './frame.js'
import { FragmentAssembler, MAX_RECORD_PAYLOAD_BYTES, MAX_RELAY_PAYLOAD_BYTES, SecureRelayChannel } from './secureRelayChannel.js'
import {
  LANE_CONTROL,
  LANE_BULK,
  LANE_MEDIA,
  decodeLaneEnvelope,
  encodeLaneEnvelope,
} from './multiLaneProtocol.js'

function createMockRelaySocket() {
  const sent = []
  const listeners = { open: [], message: [], close: [], error: [] }
  const sendWaiters = []
  return {
    sent,
    readyState: 0,
    addEventListener(type, fn) { listeners[type].push(fn) },
    removeEventListener(type, fn) {
      listeners[type] = listeners[type].filter((candidate) => candidate !== fn)
    },
    send(bytes) {
      sent.push(bytes)
      while (sendWaiters.length > 0 && sent.length >= sendWaiters[0].count) {
        sendWaiters.shift().resolve()
      }
    },
    close() {
      this.readyState = 3
      for (const fn of listeners.close) fn()
    },
    open() {
      this.readyState = 1
      for (const fn of listeners.open) fn()
    },
    pushMessage(bytes) {
      for (const fn of listeners.message) fn({ data: bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength) })
    },
    fail(err) {
      for (const fn of listeners.error) fn(err)
    },
    waitForSentCount(count) {
      if (sent.length >= count) return Promise.resolve()
      return new Promise((resolve) => sendWaiters.push({ count, resolve }))
    },
  }
}

const TEXT = (value) => new TextEncoder().encode(value)
const READY = TEXT(JSON.stringify({ type: 'transport_ready', version: 2 }))

// Runs the browser side of the handshake against a test responder and returns the peer's ciphers.
async function openChannel() {
  const socket = createMockRelaySocket()
  const responder = new TestNKResponder()
  const channel = new SecureRelayChannel({
    relayURL: 'ws://relay.test/ws/relay',
    relayToken: 'browser-jwt',
    expectedStaticPub: responder.publicKey,
    websocketFactory: () => socket,
  })
  socket.readyState = 1
  const started = channel.start()
  await socket.waitForSentCount(2)
  const decoder = new FrameDecoder()
  const [{ kind, payload: msg1 }] = [...decoder.push(socket.sent[1])]
  assert.equal(kind, FRAME_HANDSHAKE)
  const { msg2, send, recv } = responder.respond(msg1)
  socket.pushMessage(writeFrame(FRAME_HANDSHAKE, msg2))
  await socket.waitForSentCount(3)
  const [{ payload: helloCiphertext }] = [...decoder.push(socket.sent[2])]
  const helloEnvelope = decodeLaneEnvelope(recv.decrypt(helloCiphertext))
  assert.deepEqual(JSON.parse(new TextDecoder().decode(helloEnvelope.payload)), { type: 'transport_hello', version: 2 })
  const readyFrame = writeFrame(FRAME_TEXT, send.encrypt(encodeLaneEnvelope(LANE_CONTROL, READY)))
  socket.pushMessage(readyFrame)
  await started
  return { socket, channel, decoder, readyFrame, rSend: send, rRecv: recv }
}

// Groups encrypted records back into logical messages.
function assemble(records) {
  const assembler = new FragmentAssembler()
  return records.map((record) => assembler.add(FRAME_BINARY, record)).filter(Boolean)
}

test('SecureRelayChannel performs Noise NK handshake and exchanges framed messages', async () => {
  const { socket, channel, decoder, rRecv } = await openChannel()
  assert.equal(socket.binaryType, 'arraybuffer')
  assert.match(new TextDecoder().decode(socket.sent[0]), /browser-jwt/)
  assert.equal(channel.readyState, 'open')

  await channel.send(JSON.stringify({ type: 'ping' }))
  const [{ kind, payload: ciphertext }] = [...decoder.push(socket.sent[3])]
  assert.equal(kind, FRAME_TEXT)
  const envelope = decodeLaneEnvelope(rRecv.decrypt(ciphertext))
  assert.equal(envelope.lane, LANE_CONTROL)
  assert.equal(new TextDecoder().decode(envelope.payload), '{"type":"ping"}')
})

test('SecureRelayChannel exposes the required logical lane endpoints', () => {
  const socket = createMockRelaySocket()
  const channel = new SecureRelayChannel({
    relayURL: 'ws://relay.test/ws/relay',
    relayToken: 'browser-jwt',
    expectedStaticPub: new Uint8Array(32),
    websocketFactory: () => socket,
  })

  assert.ok(channel.control)
  assert.ok(channel.media)
  assert.ok(channel.bulk)
  assert.notEqual(channel.control, channel.media)
  assert.notEqual(channel.media, channel.bulk)
})

test('relay endpoints enforce the message cap before encryption and keep the session usable', async () => {
  const socket = createMockRelaySocket()
  socket.readyState = 1
  let encryptCalls = 0
  const channel = new SecureRelayChannel({
    relayURL: 'ws://relay.test', relayToken: 'token', expectedStaticPub: new Uint8Array(32), websocketFactory: () => socket,
  })
  channel._socket = socket
  channel._sendCipher = { async encrypt() { encryptCalls++; return new Uint8Array([1]) } }

  assert.throws(() => channel.control.send(new Uint8Array(MAX_RELAY_PAYLOAD_BYTES + 1)), /maximum/i)
  assert.equal(encryptCalls, 0)
  await channel.control.send(new Uint8Array(MAX_RELAY_PAYLOAD_BYTES))
  assert.equal(encryptCalls, Math.ceil(MAX_RELAY_PAYLOAD_BYTES / MAX_RECORD_PAYLOAD_BYTES))
  await channel.control.send(new Uint8Array([1]))
  assert.equal(encryptCalls, Math.ceil(MAX_RELAY_PAYLOAD_BYTES / MAX_RECORD_PAYLOAD_BYTES) + 1)
  assert.notEqual(channel.readyState, 'closed')
  channel.close()
})

test('media endpoint schedules interactive and thumbnail traffic three to one on the media lane', async () => {
  const socket = createMockRelaySocket()
  socket.readyState = 1
  const records = []
  const channel = new SecureRelayChannel({
    relayURL: 'ws://relay.test', relayToken: 'token', expectedStaticPub: new Uint8Array(32), websocketFactory: () => socket,
  })
  channel._socket = socket
  channel._sendCipher = { async encrypt(record) { records.push(new Uint8Array(record)); return new Uint8Array([1]) } }
  const interactive = Array.from({ length: 6 }, () => channel.media.send(new Uint8Array(64 * 1024).fill(0x10)))
  const thumbnails = Array.from({ length: 2 }, () => channel.media.sendThumbnail(new Uint8Array(64 * 1024).fill(0x20)))
  await Promise.all([...interactive, ...thumbnails])
  const decoded = assemble(records)
  assert.ok(decoded.every(({ lane }) => lane === LANE_MEDIA))
  assert.deepEqual(decoded.slice(0, 4).map(({ payload }) => payload[0]), [0x10, 0x10, 0x10, 0x20])
  assert.throws(() => channel.media.sendBinaryClass('bulk', new Uint8Array([1])), /does not map/i)
  channel.close()
})

test('relay adapter backpressure and writer failure reject every sender', async () => {
  const socket = createMockRelaySocket()
  socket.readyState = 1
  let rejectWriter
  const blocked = new Promise((_resolve, reject) => { rejectWriter = reject })
  let encryptCalls = 0
  const channel = new SecureRelayChannel({
    relayURL: 'ws://relay.test', relayToken: 'token', expectedStaticPub: new Uint8Array(32), websocketFactory: () => socket,
  })
  channel._socket = socket
  channel._sendCipher = { encrypt() { encryptCalls++; return blocked } }
  const sends = Array.from({ length: 5 }, () => channel.bulk.send(new Uint8Array(32 * 1024)))
  await new Promise((resolve) => setTimeout(resolve, 0))
  assert.equal(encryptCalls, 1)
  rejectWriter(new Error('writer failed'))
  const results = await Promise.allSettled(sends)
  assert.ok(results.every(({ status }) => status === 'rejected'))
  assert.equal(channel.readyState, 'closed')
})

test('start failure cleans socket, scheduler, timer, and close callback exactly once', async () => {
  let closes = 0
  const channel = new SecureRelayChannel({
    relayURL: 'ws://relay.test',
    relayToken: 'token',
    expectedStaticPub: new Uint8Array(32).fill(1),
    websocketFactory: () => { throw new Error('factory failed') },
  })
  channel.onclose = () => { closes++ }
  await assert.rejects(() => channel.start(), /factory failed/i)
  channel.close()
  assert.equal(closes, 1)
  assert.equal(channel.readyState, 'closed')
  await assert.rejects(() => channel.control.send(new Uint8Array([1])), /closed/i)
})

test('start reports a clear error when WebCrypto has no X25519', async () => {
  const supports = SubtleCrypto.supports
  SubtleCrypto.supports = () => false
  try {
    const channel = new SecureRelayChannel({ relayURL: 'ws://relay.test', relayToken: 'token', expectedStaticPub: new Uint8Array(32), websocketFactory: () => createMockRelaySocket() })
    await assert.rejects(() => channel.start(), /X25519 support in WebCrypto/)
    assert.equal(channel.readyState, 'closed')
  } finally {
    SubtleCrypto.supports = supports
  }
})

test('SecureRelayChannel fails closed when msg2 does not authenticate under the pinned key', async () => {
  const socket = createMockRelaySocket()
  const channel = new SecureRelayChannel({
    relayURL: 'ws://relay.test/ws/relay',
    relayToken: 'browser-jwt',
    expectedStaticPub: new TestNKResponder().publicKey,
    websocketFactory: () => socket,
  })
  let closeCalls = 0
  channel.onclose = () => { closeCalls++ }

  socket.readyState = 1
  const started = channel.start()
  await socket.waitForSentCount(2)
  // A server that lacks the agent's private key cannot answer msg1 correctly.
  const impostor = new TestNKResponder()
  const [{ payload: msg1 }] = [...new FrameDecoder().push(socket.sent[1])]
  assert.throws(() => impostor.respond(msg1))
  socket.pushMessage(writeFrame(FRAME_HANDSHAKE, new Uint8Array(48).fill(5)))

  await assert.rejects(() => started, /authentication failed/i)
  channel.close()
  assert.equal(closeCalls, 1)
})

test('SecureRelayChannel reports one close after websocket opens', async () => {
  const { socket, channel } = await openChannel()
  let closeCalls = 0
  channel.onclose = () => { closeCalls += 1 }
  socket.close()
  assert.equal(closeCalls, 1)
})

test('SecureRelayChannel encrypts lane ids and dispatches decrypted media', async () => {
  const { socket, channel, decoder, rSend, rRecv } = await openChannel()

  const received = new Promise((resolve) => { channel.media.onmessage = (event) => resolve(new Uint8Array(event.data)) })
  const inbound = encodeLaneEnvelope(LANE_MEDIA, new Uint8Array([7, 8, 9]))
  socket.pushMessage(writeFrame(FRAME_BINARY, rSend.encrypt(inbound)))
  assert.deepEqual(await received, new Uint8Array([7, 8, 9]))

  await channel.media.send(new Uint8Array([4, 5]))
  const [{ kind, payload: outboundCiphertext }] = [...decoder.push(socket.sent[3])]
  assert.equal(kind, FRAME_BINARY)
  const outbound = decodeLaneEnvelope(rRecv.decrypt(outboundCiphertext))
  assert.equal(outbound.lane, LANE_MEDIA)
  assert.deepEqual(outbound.payload, new Uint8Array([4, 5]))

  const firstConcurrentFrame = socket.sent.length
  const mediaSends = Array.from({ length: 6 }, (_, index) => {
    const bytes = new Uint8Array(64 * 1024)
    bytes[0] = index
    return channel.media.send(bytes)
  })
  const bulkSends = Array.from({ length: 2 }, (_, index) => {
    const bytes = new Uint8Array(64 * 1024)
    bytes[0] = index
    return channel.bulk.send(bytes)
  })
  await Promise.all([...mediaSends, ...bulkSends])
  const records = socket.sent.slice(firstConcurrentFrame).map((frameBytes) => {
    const [{ payload }] = [...decoder.push(frameBytes)]
    return rRecv.decrypt(payload)
  })
  assert.deepEqual(assemble(records).slice(0, 4).map(({ lane }) => lane), [LANE_MEDIA, LANE_MEDIA, LANE_MEDIA, LANE_BULK])

  let postErrorDeliveries = 0
  channel.media.onmessage = () => { postErrorDeliveries++ }
  const recvCipher = channel._recvCipher
  let terminalDecryptCalls = 0
  channel._recvCipher = {
    decrypt(...args) {
      terminalDecryptCalls++
      return recvCipher.decrypt(...args)
    },
  }
  const closed = new Promise((resolve) => { channel.onclose = resolve })
  const invalid = rSend.encrypt(new Uint8Array([0x03, 1]))
  const validAfterInvalid = rSend.encrypt(encodeLaneEnvelope(LANE_MEDIA, new Uint8Array([99])))
  const invalidFrame = writeFrame(FRAME_BINARY, invalid)
  const validFrame = writeFrame(FRAME_BINARY, validAfterInvalid)
  socket.pushMessage(invalidFrame)
  socket.pushMessage(validFrame)
  await closed
  const later = rSend.encrypt(encodeLaneEnvelope(LANE_MEDIA, new Uint8Array([100])))
  socket.pushMessage(writeFrame(FRAME_BINARY, later))
  await new Promise((resolve) => setTimeout(resolve, 0))
  assert.equal(postErrorDeliveries, 0)
  assert.equal(terminalDecryptCalls, 1)
  assert.equal(channel.readyState, 'closed')
  assert.equal(channel.control.readyState, 'closed')
  assert.equal(channel.media.readyState, 'closed')
  assert.equal(channel.bulk.readyState, 'closed')
})

test('large messages are split into Noise records that fit 65535 bytes and reassemble both ways', async () => {
  const { socket, channel, decoder, rSend, rRecv } = await openChannel()
  const outboundBytes = Uint8Array.from({ length: 3 * MAX_RECORD_PAYLOAD_BYTES + 7 }, (_, index) => index % 251)
  const firstFrame = socket.sent.length
  await channel.bulk.send(outboundBytes)
  const frames = socket.sent.slice(firstFrame).map((frameBytes) => [...decoder.push(frameBytes)][0])
  assert.equal(frames.length, 4)
  assert.ok(frames.every(({ payload }) => payload.length <= 65535))
  assert.equal(frames[0].payload.length, 65535) // the largest record exactly fills a Noise message
  const [message] = assemble(frames.map(({ payload }) => rRecv.decrypt(payload)))
  assert.deepEqual(message.payload, outboundBytes)

  const received = new Promise((resolve) => { channel.bulk.onmessage = (event) => resolve(new Uint8Array(event.data)) })
  const inboundBytes = outboundBytes.toReversed()
  for (let offset = 0; offset < inboundBytes.length; offset += MAX_RECORD_PAYLOAD_BYTES) {
    const part = inboundBytes.subarray(offset, offset + MAX_RECORD_PAYLOAD_BYTES)
    const more = offset + part.length < inboundBytes.length ? 0x80 : 0
    const record = new Uint8Array([LANE_BULK | more, ...part])
    socket.pushMessage(writeFrame(FRAME_BINARY, rSend.encrypt(record)))
  }
  assert.deepEqual(await received, inboundBytes)
})

test('FragmentAssembler rejects fragments that change lane or kind and oversized messages', () => {
  const record = new Uint8Array(MAX_RECORD_PAYLOAD_BYTES + 1)
  record[0] = LANE_BULK | 0x80
  const start = (assembler) => assembler.add(FRAME_BINARY, record)
  assert.throws(() => new FragmentAssembler().add(FRAME_BINARY, record.subarray(0, 2)), /non-final/)
  assert.throws(() => {
    const assembler = new FragmentAssembler()
    for (let i = 0; i < 129; i++) start(assembler)
  }, /too many/)
  assert.throws(() => { const assembler = new FragmentAssembler(); start(assembler); assembler.add(FRAME_BINARY, new Uint8Array([LANE_MEDIA, 1])) }, /changed/)
  assert.throws(() => { const assembler = new FragmentAssembler(); start(assembler); assembler.add(FRAME_TEXT, new Uint8Array([LANE_BULK, 1])) }, /changed/)
  assert.throws(() => {
    const assembler = new FragmentAssembler()
    assembler._first = { lane: LANE_BULK, kind: FRAME_BINARY }
    assembler._length = MAX_RELAY_PAYLOAD_BYTES
    assembler.add(FRAME_BINARY, new Uint8Array([LANE_BULK, 1]))
  }, /exceeds/)
})

for (const [size, sent, pattern] of [
  [47, 1, /48-byte Noise handshake/],
  [48, 1, /unexpected early handshake reply/],
  [47, 2, /48-byte Noise handshake/],
  [49, 2, /48-byte Noise handshake/],
]) {
  test(`rejects ${size}-byte handshake after ${sent} socket writes`, { timeout: 2000 }, async () => {
    const socket = createMockRelaySocket()
    socket.readyState = 1
    const channel = new SecureRelayChannel({
      relayURL: 'ws://relay.test', relayToken: 'token', expectedStaticPub: new TestNKResponder().publicKey, websocketFactory: () => socket,
    })
    const started = channel.start()
    await socket.waitForSentCount(sent)
    socket.pushMessage(writeFrame(FRAME_HANDSHAKE, new Uint8Array(size)))
    await assert.rejects(started, pattern)
    assert.equal(socket.sent.length, sent)
    assert.equal(channel.readyState, 'closed')
  })
}

for (const attack of ['modified', 'replayed', 'reordered']) {
  test(`rejects ${attack} transport ciphertext before delivery`, async () => {
    const { socket, channel, rSend, readyFrame } = await openChannel()
    const frame = () => writeFrame(FRAME_TEXT, rSend.encrypt(encodeLaneEnvelope(LANE_CONTROL, READY)))
    const first = frame()
    if (attack === 'modified') first[5] ^= 1
    const invalid = { modified: first, replayed: readyFrame, reordered: frame() }[attack]
    let failure
    channel.onclose = (error) => { failure = error }
    let deliveries = 0
    channel.control.onmessage = () => { deliveries++ }
    socket.pushMessage(invalid)
    socket.pushMessage(first)
    await channel._receiveChain
    assert.match(failure.message, /AEAD authentication failed/)
    assert.equal(channel.readyState, 'closed')
    assert.equal(deliveries, 0)
  })
}

for (const size of [16, 17, 65535, 65536]) {
  test(`checks ${size}-byte transport record before decryption`, async () => {
    const { socket, channel, rSend } = await openChannel()
    const ciphertext = size === 16 ? new Uint8Array(size) : rSend.encrypt(new Uint8Array(size - 16))
    let calls = 0
    const recv = channel._recvCipher
    channel._recvCipher = { decrypt(bytes) { calls++; return recv.decrypt(bytes) } }
    socket.pushMessage(writeFrame(FRAME_BINARY, ciphertext))
    await channel._receiveChain
    const valid = size === 17 || size === 65535
    assert.equal(calls, Number(valid))
    assert.equal(channel.readyState, valid ? 'open' : 'closed')
  })
}

for (const shape of ['split', 'combined', 'text', 'reserved bits']) {
  test(`rejects invalid WebSocket input with ${shape}`, async () => {
    const { socket, channel, rSend } = await openChannel()
    const frame = writeFrame(FRAME_BINARY, rSend.encrypt(Uint8Array.of(shape === 'reserved bits' ? 0x40 : 0)))
    let deliveries = 0
    channel.control.onmessage = () => { deliveries++ }
    if (shape === 'text') channel._handleMessage({ data: 'text' })
    else if (shape === 'split') socket.pushMessage(frame.slice(0, -1))
    else if (shape === 'combined') socket.pushMessage(new Uint8Array([...frame, ...frame]))
    else socket.pushMessage(frame)
    await channel._receiveChain
    assert.equal(channel.readyState, 'closed')
    assert.equal(deliveries, 0)
  })
}

test('closes on the first of 10,000 empty continuations without retaining fragments', async () => {
  const { socket, channel, rSend } = await openChannel()
  const assembler = channel._assembler
  for (let i = 0; i < 10_000; i++) {
    socket.pushMessage(writeFrame(FRAME_BINARY, rSend.encrypt(Uint8Array.of(0x80))))
    await channel._receiveChain
    if (i === 0) assert.equal(channel.readyState, 'closed')
  }
  assert.equal(assembler._parts.length, 0)
})

test('closes when pending receive queue exceeds maxPendingReceiveBytes', async () => {
  const socket = createMockRelaySocket()
  socket.readyState = 1
  const channel = new SecureRelayChannel({
    relayURL: 'ws://relay.test',
    relayToken: 'token',
    expectedStaticPub: new Uint8Array(32),
    websocketFactory: () => socket,
    maxPendingReceiveBytes: 20,
  })
  channel._socket = socket
  let releaseDecrypt
  let decryptCalls = 0
  channel._recvCipher = {
    decrypt() {
      decryptCalls += 1
      return new Promise((resolve) => { releaseDecrypt = resolve })
    },
  }
  let closeError = null
  channel.onclose = (err) => { closeError = err }

  const makeFrame = (payloadLen) => {
    const buf = new ArrayBuffer(5 + payloadLen)
    const view = new DataView(buf)
    view.setUint8(0, FRAME_BINARY)
    view.setUint32(1, payloadLen)
    return buf
  }

  channel._handleMessage({ data: makeFrame(10) })
  assert.equal(channel._pendingReceiveBytes, 15)
  assert.equal(channel.readyState, 'connecting')

  channel._handleMessage({ data: makeFrame(10) })
  assert.equal(channel.readyState, 'closed')
  assert.match(closeError.message, /receive queue exceeds 20 bytes/i)
  assert.equal(channel._pendingReceiveBytes, 0)
  releaseDecrypt?.(new Uint8Array([LANE_CONTROL]))
  await channel._receiveChain
  assert.equal(decryptCalls, 0)
})
