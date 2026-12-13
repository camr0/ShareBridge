import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  createDirectWebTransportClient,
  WT_BULK_STREAM_KIND,
  WT_BULK_STREAM_VERSION,
} from './directWebTransport.js'

function deferred() {
  let resolve, reject
  const promise = new Promise((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

function makeOffer(urls) {
  const certBytes = new Uint8Array(32)
  for (let i = 0; i < 32; i += 1) certBytes[i] = i + 1
  const cert_sha256 = Buffer.from(certBytes).toString('base64')
  const tokenBytes = new Uint8Array(32)
  for (let i = 0; i < 32; i += 1) tokenBytes[i] = 0xa0 + i
  const token = Buffer.from(tokenBytes).toString('hex')
  return {
    offer: { urls, cert_sha256, token },
    certBytes,
    tokenBytes,
  }
}

function encodeWTHeader(operationId, kind = WT_BULK_STREAM_KIND, version = WT_BULK_STREAM_VERSION) {
  const out = new Uint8Array(10)
  out[0] = kind
  out[1] = version
  const view = new DataView(out.buffer)
  view.setBigUint64(2, BigInt(operationId), false)
  return out
}

function createFakeReadableStream() {
  const queue = []
  let waiter = null
  let closed = false
  let error = null
  let canceled = false

  const stream = {
    canceled: false,
    push(value) {
      if (closed || canceled) return
      if (waiter) {
        const w = waiter
        waiter = null
        w.resolve({ value, done: false })
        return
      }
      queue.push(value)
    },
    end() {
      if (closed) return
      closed = true
      if (waiter) {
        const w = waiter
        waiter = null
        w.resolve({ value: undefined, done: true })
      }
    },
    fail(err) {
      error = err
      if (waiter) {
        const w = waiter
        waiter = null
        w.reject(err)
      }
    },
    getReader() {
      return {
        read() {
          if (queue.length > 0) {
            return Promise.resolve({ value: queue.shift(), done: false })
          }
          if (error) {
            const err = error
            error = null
            return Promise.reject(err)
          }
          if (closed || canceled) {
            return Promise.resolve({ value: undefined, done: true })
          }
          return new Promise((resolve, reject) => {
            waiter = { resolve, reject }
          })
        },
        cancel() {
          canceled = true
          stream.canceled = true
          if (waiter) {
            const w = waiter
            waiter = null
            w.resolve({ value: undefined, done: true })
          }
          return Promise.resolve()
        },
        releaseLock() {},
      }
    },
  }
  return stream
}

function createFakeWebTransportCtor(onConstruct) {
  const instances = []
  class FakeWebTransport {
    constructor(url, options) {
      this.url = url
      this.options = options
      this.closedCalls = 0
      this.authWrites = []
      this.authClosed = false
      this._ready = deferred()
      this._closed = deferred()
      this.ready = this._ready.promise
      this.closed = this._closed.promise
      this.incomingUnidirectionalStreams = createFakeReadableStream()
      instances.push(this)
      onConstruct?.(this)
    }

    async createUnidirectionalStream() {
      return {
        getWriter: () => ({
          write: async (bytes) => {
            this.authWrites.push(new Uint8Array(bytes))
          },
          close: async () => {
            this.authClosed = true
          },
          abort: async () => {},
          releaseLock() {},
        }),
      }
    }

    close() {
      this.closedCalls += 1
      this._closed.resolve()
      this.incomingUnidirectionalStreams.end()
    }
  }
  return { FakeWebTransport, instances }
}

test('returns silent no-op when WebTransport is unavailable or offer is missing/malformed', () => {
  const { offer } = makeOffer(['https://192.168.1.10:4433/sb'])

  const cases = [
    { offer, WebTransportCtor: undefined },
    { offer: null, WebTransportCtor: class {} },
    { offer: { ...offer, urls: [] }, WebTransportCtor: class {} },
    { offer: { ...offer, cert_sha256: 'not-valid-b64!' }, WebTransportCtor: class {} },
    { offer: { ...offer, cert_sha256: Buffer.from([1, 2, 3]).toString('base64') }, WebTransportCtor: class {} },
    { offer: { ...offer, token: 'abcd' }, WebTransportCtor: class {} },
    { offer: { ...offer, token: 'z'.repeat(64) }, WebTransportCtor: class {} },
  ]

  for (const args of cases) {
    const client = createDirectWebTransportClient(args)
    assert.equal(client.ready, false)
    assert.equal(client.isReady(), false)
    assert.doesNotThrow(() => client.close())
  }
})

test('races URLs in parallel, verifies SHA-256 cert hash + 32-byte auth token, and closes losers', async () => {
  const { offer, certBytes, tokenBytes } = makeOffer([
    'https://10.0.0.1:4433/sb',
    'https://192.168.1.50:4433/sb',
    'https://172.16.0.9:4433/sb',
  ])
  const { FakeWebTransport, instances } = createFakeWebTransportCtor()
  let readyCalls = 0
  let closeCalls = 0
  const readyDone = deferred()

  const client = createDirectWebTransportClient({
    offer,
    timeoutMs: 2000,
    WebTransportCtor: FakeWebTransport,
    onReady: () => {
      readyCalls += 1
      readyDone.resolve()
    },
    onClose: () => {
      closeCalls += 1
    },
  })

  assert.equal(instances.length, 3)
  assert.equal(client.isReady(), false)

  for (const inst of instances) {
    assert.equal(inst.options.serverCertificateHashes.length, 1)
    assert.equal(inst.options.serverCertificateHashes[0].algorithm, 'sha-256')
    assert.deepEqual(inst.options.serverCertificateHashes[0].value, certBytes)
  }

  // First URL fails fast; second URL wins; third URL is still pending when second wins.
  instances[0]._ready.reject(new Error('unreachable'))
  instances[1]._ready.resolve()

  await readyDone.promise
  assert.equal(readyCalls, 1)
  assert.equal(client.isReady(), true)
  assert.equal(client.ready, true)

  // Losers are closed; winner stays open and sent the 32-byte auth token.
  assert.equal(instances[0].closedCalls, 1)
  assert.equal(instances[1].closedCalls, 0)
  assert.equal(instances[2].closedCalls, 1)
  assert.equal(instances[1].authClosed, true)
  assert.equal(instances[1].authWrites.length, 1)
  assert.deepEqual(instances[1].authWrites[0], tokenBytes)

  // Late resolution of loser does not disturb winner.
  instances[2]._ready.resolve()
  await new Promise((resolve) => setImmediate(resolve))
  assert.equal(readyCalls, 1)
  assert.equal(instances[2].closedCalls, 2)

  // close() cleans up winner and notifies onClose once.
  client.close()
  client.close()
  assert.equal(client.isReady(), false)
  assert.equal(instances[1].closedCalls, 1)
  assert.equal(instances[1].incomingUnidirectionalStreams.canceled, true)
  assert.equal(closeCalls, 1)
})

test('parses split and coalesced 10-byte headers, preserves zero-copy chunks, handles async backpressure and EOF', async () => {
  const { offer } = makeOffer(['https://192.168.1.50:4433/sb'])
  const { FakeWebTransport, instances } = createFakeWebTransportCtor()
  const readyDone = deferred()

  const chunksByOp = new Map()
  const endedOps = []
  const errors = []
  let asyncGate = null
  const stream1Done = deferred()
  const stream2Done = deferred()
  const stream3Done = deferred()

  const client = createDirectWebTransportClient({
    offer,
    WebTransportCtor: FakeWebTransport,
    onReady: () => readyDone.resolve(),
    onStreamChunk: (opId, chunk) => {
      if (!chunksByOp.has(opId)) chunksByOp.set(opId, [])
      chunksByOp.get(opId).push(chunk)
      if (asyncGate && opId === '9007199254740995') {
        const gate = asyncGate
        asyncGate = null
        return gate.promise
      }
      return undefined
    },
    onStreamEnd: (opId) => {
      endedOps.push(opId)
      if (opId === '42') stream1Done.resolve()
      if (opId === '9007199254740995') stream2Done.resolve()
      if (opId === '77') stream3Done.resolve()
    },
    onStreamError: (opId, err) => {
      errors.push({ opId, err })
    },
  })

  instances[0]._ready.resolve()
  await readyDone.promise

  // Stream 1: coalesced 10-byte header + trailing payload in single read, plus zero-copy second chunk.
  const s1 = createFakeReadableStream()
  const combined = new Uint8Array(14)
  combined.set(encodeWTHeader('42'), 0)
  combined.set([10, 20, 30, 40], 10)
  const secondChunk = new Uint8Array([50, 60, 70])
  s1.push(combined)
  s1.push(secondChunk)
  s1.end()
  instances[0].incomingUnidirectionalStreams.push(s1)
  await stream1Done.promise

  const s1Chunks = chunksByOp.get('42')
  assert.equal(s1Chunks.length, 2)
  assert.equal(s1Chunks[0].buffer, combined.buffer) // zero-copy subarray
  assert.deepEqual([...s1Chunks[0]], [10, 20, 30, 40])
  assert.equal(s1Chunks[1], secondChunk) // zero-copy direct reference

  // Stream 2: header split across 3 tiny reads (2 + 5 + 3+payload), > MAX_SAFE_INTEGER opId, + async backpressure.
  const bigOpId = '9007199254740995'
  const header2 = encodeWTHeader(bigOpId)
  const part1 = header2.subarray(0, 2)
  const part2 = header2.subarray(2, 7)
  const part3 = new Uint8Array(6)
  part3.set(header2.subarray(7, 10), 0)
  part3.set([1, 2, 3], 3)
  const tailChunk = new Uint8Array([4, 5])

  const gate = deferred()
  asyncGate = gate
  const s2 = createFakeReadableStream()
  s2.push(part1)
  s2.push(part2)
  s2.push(part3)
  s2.push(tailChunk)
  s2.end()
  instances[0].incomingUnidirectionalStreams.push(s2)

  // Reader pauses on asyncGate before delivering tailChunk or EOF.
  await new Promise((resolve) => setImmediate(resolve))
  await new Promise((resolve) => setImmediate(resolve))
  assert.equal(chunksByOp.get(bigOpId).length, 1)
  assert.deepEqual([...chunksByOp.get(bigOpId)[0]], [1, 2, 3])
  assert.equal(endedOps.includes(bigOpId), false)

  gate.resolve()
  await stream2Done.promise
  assert.equal(chunksByOp.get(bigOpId).length, 2)
  assert.equal(chunksByOp.get(bigOpId)[1], tailChunk)

  // Stream 3: 0-byte file (10-byte header followed immediately by EOF).
  const s3 = createFakeReadableStream()
  s3.push(encodeWTHeader('77'))
  s3.end()
  instances[0].incomingUnidirectionalStreams.push(s3)
  await stream3Done.promise
  assert.equal(chunksByOp.has('77'), false)
  assert.deepEqual(endedOps, ['42', bigOpId, '77'])
  assert.deepEqual(errors, [])

  client.close()
})

test('reports stream errors on malformed header or mid-stream failure', async () => {
  const { offer } = makeOffer(['https://192.168.1.50:4433/sb'])
  const { FakeWebTransport, instances } = createFakeWebTransportCtor()
  const readyDone = deferred()
  const errors = []
  const err1 = deferred()
  const err2 = deferred()

  const client = createDirectWebTransportClient({
    offer,
    WebTransportCtor: FakeWebTransport,
    onReady: () => readyDone.resolve(),
    onStreamError: (opId, err) => {
      errors.push({ opId, message: err.message })
      if (errors.length === 1) err1.resolve()
      if (errors.length === 2) err2.resolve()
    },
  })

  instances[0]._ready.resolve()
  await readyDone.promise

  // Bad kind byte
  const badStream = createFakeReadableStream()
  badStream.push(encodeWTHeader('5', 0x99, 0x01))
  instances[0].incomingUnidirectionalStreams.push(badStream)
  await err1.promise
  assert.equal(errors[0].opId, null)
  assert.match(errors[0].message, /unexpected webtransport stream kind/i)

  // Mid-stream transport read failure after valid header
  const failingStream = createFakeReadableStream()
  failingStream.push(encodeWTHeader('88'))
  failingStream.fail(new Error('QUIC stream reset'))
  instances[0].incomingUnidirectionalStreams.push(failingStream)
  await err2.promise
  assert.equal(errors[1].opId, '88')
  assert.match(errors[1].message, /QUIC stream reset/)

  client.close()
})

test('silently cleans up without unhandled rejections when all probes time out or reject', async () => {
  // 1. Timeout case
  {
    const { offer } = makeOffer(['https://10.0.0.1:4433/sb', 'https://10.0.0.2:4433/sb'])
    const { FakeWebTransport, instances } = createFakeWebTransportCtor()
    let readyCalls = 0

    const client = createDirectWebTransportClient({
      offer,
      timeoutMs: 25,
      WebTransportCtor: FakeWebTransport,
      onReady: () => { readyCalls += 1 },
    })

    await new Promise((resolve) => setTimeout(resolve, 60))
    assert.equal(client.isReady(), false)
    assert.equal(readyCalls, 0)
    assert.equal(instances[0].closedCalls, 1)
    assert.equal(instances[1].closedCalls, 1)

    // Late rejection after timeout must stay silent
    instances[0]._ready.reject(new Error('late failure'))
    await new Promise((resolve) => setImmediate(resolve))
    client.close()
  }

  // 2. All probes reject case
  {
    const { offer } = makeOffer(['https://10.0.0.1:4433/sb', 'https://10.0.0.2:4433/sb'])
    const { FakeWebTransport, instances } = createFakeWebTransportCtor()

    const client = createDirectWebTransportClient({
      offer,
      timeoutMs: 2000,
      WebTransportCtor: FakeWebTransport,
    })

    instances[0]._ready.reject(new Error('conn refused 1'))
    instances[1]._ready.reject(new Error('conn refused 2'))
    await new Promise((resolve) => setImmediate(resolve))
    await new Promise((resolve) => setImmediate(resolve))
    assert.equal(client.isReady(), false)
    assert.equal(instances[0].closedCalls, 1)
    assert.equal(instances[1].closedCalls, 1)
    client.close()
  }
})
