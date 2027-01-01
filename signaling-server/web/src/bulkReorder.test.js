import { test } from 'node:test'
import assert from 'node:assert/strict'
import { createBulkReorderBuffer, DEFAULT_MAX_BUFFERED_BYTES } from './bulkReorder.js'

test('in-order sync fast path delivers synchronously without buffering or allocating promises', () => {
  const delivered = []
  const rb = createBulkReorderBuffer({
    operationId: '100',
    onChunk: (payload) => {
      delivered.push([...payload])
    },
    ackIntervalMs: 0,
  })

  const r0 = rb.push(0, new Uint8Array([1, 2]))
  const r1 = rb.push(1, new Uint8Array([3, 4, 5]))
  assert.equal(r0, undefined)
  assert.equal(r1, undefined)
  assert.deepEqual(delivered, [[1, 2], [3, 4, 5]])
  assert.deepEqual(rb.getStats(), {
    nextIndex: 2,
    uniqueBytes: 5,
    bufferedBytes: 0,
    peakBufferedBytes: 0,
    pendingCount: 0,
  })
  rb.close()
})

test('out-of-order chunks buffer and drain contiguously in strict ascending order', () => {
  const delivered = []
  const rb = createBulkReorderBuffer({
    operationId: '101',
    onChunk: (payload) => {
      delivered.push([...payload])
    },
    ackIntervalMs: 0,
  })

  rb.push(2, new Uint8Array([20, 21]))
  rb.push(3, new Uint8Array([30, 31, 32]))
  assert.deepEqual(delivered, [])
  assert.deepEqual(rb.getStats(), {
    nextIndex: 0,
    uniqueBytes: 5,
    bufferedBytes: 5,
    peakBufferedBytes: 5,
    pendingCount: 2,
  })

  rb.push(0, new Uint8Array([1]))
  assert.deepEqual(delivered, [[1]])
  assert.deepEqual(rb.getStats(), {
    nextIndex: 1,
    uniqueBytes: 6,
    bufferedBytes: 5,
    peakBufferedBytes: 5,
    pendingCount: 2,
  })

  rb.push(1, new Uint8Array([10]))
  assert.deepEqual(delivered, [[1], [10], [20, 21], [30, 31, 32]])
  assert.deepEqual(rb.getStats(), {
    nextIndex: 4,
    uniqueBytes: 7,
    bufferedBytes: 0,
    peakBufferedBytes: 5,
    pendingCount: 0,
  })
  rb.close()
})

test('deduplicates already-delivered and already-pending hedged chunks', () => {
  const delivered = []
  const rb = createBulkReorderBuffer({
    operationId: '102',
    onChunk: (payload) => {
      delivered.push([...payload])
    },
    ackIntervalMs: 0,
  })

  rb.push(0, new Uint8Array([1, 2]))
  rb.push(2, new Uint8Array([5, 6]))
  // Duplicate of delivered chunk 0 and pending chunk 2
  assert.equal(rb.push(0, new Uint8Array([1, 2])), undefined)
  assert.equal(rb.push(2, new Uint8Array([5, 6])), undefined)
  assert.deepEqual(rb.getStats(), {
    nextIndex: 1,
    uniqueBytes: 4,
    bufferedBytes: 2,
    peakBufferedBytes: 2,
    pendingCount: 1,
  })

  rb.push(1, new Uint8Array([3, 4]))
  assert.equal(rb.push(1, new Uint8Array([3, 4])), undefined)
  assert.equal(rb.push(2, new Uint8Array([5, 6])), undefined)
  assert.deepEqual(delivered, [[1, 2], [3, 4], [5, 6]])
  assert.equal(rb.getStats().uniqueBytes, 6)
  rb.close()
})

test('async onChunk chaining preserves strict ascending delivery order', async () => {
  const delivered = []
  let releaseChunk1 = null
  const rb = createBulkReorderBuffer({
    operationId: '103',
    onChunk: (payload) => {
      const value = payload[0]
      if (value === 1) {
        return new Promise((resolve) => {
          releaseChunk1 = () => {
            delivered.push(value)
            resolve()
          }
        })
      }
      delivered.push(value)
      return undefined
    },
    ackIntervalMs: 0,
  })

  rb.push(2, new Uint8Array([2]))
  rb.push(0, new Uint8Array([0]))
  assert.deepEqual(delivered, [0])

  const drainPromise = rb.push(1, new Uint8Array([1]))
  assert.ok(drainPromise && typeof drainPromise.then === 'function')
  const waitPromise = rb.waitForTotalChunks(3)

  await new Promise((resolve) => setImmediate(resolve))
  assert.deepEqual(delivered, [0]) // chunk 2 must wait for chunk 1's async completion

  releaseChunk1()
  await drainPromise
  await waitPromise
  assert.deepEqual(delivered, [0, 1, 2])
  rb.close()
})

test('waitForTotalChunks resolves after late tail chunks arrive and rejects on abort', async () => {
  const delivered = []
  const rb = createBulkReorderBuffer({
    operationId: '104',
    onChunk: (payload) => delivered.push(payload[0]),
    ackIntervalMs: 0,
  })

  rb.push(0, new Uint8Array([0]))
  rb.push(2, new Uint8Array([2]))

  let resolved = false
  const waiting = rb.waitForTotalChunks(3).then(() => { resolved = true })
  await new Promise((resolve) => setImmediate(resolve))
  assert.equal(resolved, false)

  rb.push(1, new Uint8Array([1]))
  await waiting
  assert.equal(resolved, true)
  assert.deepEqual(delivered, [0, 1, 2])

  // Immediate resolution when already complete
  await rb.waitForTotalChunks(3)
  rb.close()

  // Abort rejects waiting promise
  const rb2 = createBulkReorderBuffer({
    operationId: '105',
    onChunk: () => {},
    ackIntervalMs: 0,
  })
  rb2.push(0, new Uint8Array([0]))
  const abortedWait = rb2.waitForTotalChunks(5)
  rb2.abort(new Error('peer disconnected'))
  await assert.rejects(abortedWait, /peer disconnected/)
  assert.equal(rb2.getStats().pendingCount, 0)
})

test('ack throttling fires on chunk interval, byte interval, and periodic timer', async () => {
  const acks = []
  const rb = createBulkReorderBuffer({
    operationId: '106',
    onChunk: () => {},
    onAck: (nextIndex, uniqueBytes) => acks.push({ nextIndex, uniqueBytes }),
    ackChunkInterval: 4,
    ackByteInterval: 100,
    ackIntervalMs: 25,
  })

  // 3 small chunks: below both thresholds
  rb.push(0, new Uint8Array(10))
  rb.push(1, new Uint8Array(10))
  rb.push(2, new Uint8Array(10))
  assert.equal(acks.length, 0)

  // 4th chunk hits ackChunkInterval (4)
  rb.push(3, new Uint8Array(10))
  assert.deepEqual(acks, [{ nextIndex: 4, uniqueBytes: 40 }])

  // Large out-of-order chunk hits ackByteInterval (100) even though nextIndex didn't move
  rb.push(5, new Uint8Array(100))
  assert.deepEqual(acks, [
    { nextIndex: 4, uniqueBytes: 40 },
    { nextIndex: 4, uniqueBytes: 140 },
  ])

  // Small chunk below thresholds triggers via periodic timer
  rb.push(4, new Uint8Array(10))
  assert.equal(acks.length, 2)
  await new Promise((resolve) => setTimeout(resolve, 45))
  assert.equal(acks.length, 3)
  assert.deepEqual(acks[2], { nextIndex: 6, uniqueBytes: 150 })

  // Idle period after ack should not spam redundant acks
  await new Promise((resolve) => setTimeout(resolve, 45))
  assert.equal(acks.length, 3)

  rb.close()
})

test('validates chunkIndex input', () => {
  const rb = createBulkReorderBuffer({ operationId: '107', onChunk: () => {}, ackIntervalMs: 0 })
  assert.throws(() => rb.push(-1, new Uint8Array([1])), /chunkIndex/i)
  assert.throws(() => rb.push(1.5, new Uint8Array([1])), /chunkIndex/i)
  rb.close()
})

test('a hedged last chunk repeats a lost ACK without repeating delivery', () => {
  const acks = []
  let deliveries = 0
  const rb = createBulkReorderBuffer({
    onChunk: () => { deliveries++ },
    onAck: (...ack) => acks.push(ack),
    ackChunkInterval: 1,
    ackIntervalMs: 0,
  })
  rb.push(0, new Uint8Array([42]))
  acks.length = 0 // the stripe carrying the ACK closed
  rb.push(0, new Uint8Array([42]))
  assert.deepEqual(acks, [[1, 1]])
  assert.equal(deliveries, 1)
  rb.close()
})

test('rejects out-of-order chunk gap beyond maxPendingGap and clears state', async () => {
  const rb = createBulkReorderBuffer({
    onChunk: () => {},
    maxPendingGap: 4,
    ackIntervalMs: 0,
  })
  rb.push(4, new Uint8Array([4]))
  const waiter = rb.waitForTotalChunks(5)
  assert.throws(() => rb.push(5, new Uint8Array([5])), /gap/i)
  await assert.rejects(waiter, /gap/i)
  assert.equal(rb.getStats().pendingCount, 0)
  assert.equal(rb.getStats().bufferedBytes, 0)
})

test('rejects out-of-order chunks exceeding maxBufferedBytes and clears state', async () => {
  const rb = createBulkReorderBuffer({
    onChunk: () => {},
    maxBufferedBytes: 5,
    ackIntervalMs: 0,
  })
  rb.push(1, new Uint8Array([1, 2, 3]))
  const waiter = rb.waitForTotalChunks(3)
  assert.throws(() => rb.push(2, new Uint8Array([4, 5, 6])), /buffer bytes/i)
  await assert.rejects(waiter, /buffer bytes/i)
  assert.equal(rb.getStats().pendingCount, 0)
  assert.equal(rb.getStats().bufferedBytes, 0)
})

test('default budget accommodates a full 32 MiB out-of-order window and rejects above 33 MiB', async () => {
  assert.equal(DEFAULT_MAX_BUFFERED_BYTES, 33 * 1024 * 1024)

  const chunkSize = 64 * 1024
  const windowChunks = (32 * 1024 * 1024) / chunkSize // 512 chunks <= DEFAULT_MAX_PENDING_GAP (1024)
  let deliveredCount = 0
  let deliveredBytes = 0
  const rb = createBulkReorderBuffer({
    onChunk: (payload) => {
      deliveredCount += 1
      deliveredBytes += payload.byteLength
    },
    ackIntervalMs: 0,
  })

  for (let i = 1; i <= windowChunks; i += 1) {
    rb.push(i, new Uint8Array(chunkSize))
  }
  assert.equal(deliveredCount, 0)
  assert.equal(rb.getStats().bufferedBytes, 32 * 1024 * 1024)

  rb.push(0, new Uint8Array(chunkSize))
  assert.equal(deliveredCount, windowChunks + 1)
  assert.equal(deliveredBytes, (windowChunks + 1) * chunkSize)
  assert.equal(rb.getStats().bufferedBytes, 0)
  rb.close()

  // Exceeding 33 MiB (within the 1024-chunk gap limit) still terminates cleanly.
  const overflow = createBulkReorderBuffer({
    onChunk: () => {},
    ackIntervalMs: 0,
  })
  const overflowChunkSize = 64 * 1024
  const maxFitChunks = (33 * 1024 * 1024) / overflowChunkSize // 528 chunks <= 1024
  for (let i = 1; i <= maxFitChunks; i += 1) {
    overflow.push(i, new Uint8Array(overflowChunkSize))
  }
  const waiter = overflow.waitForTotalChunks(maxFitChunks + 2)
  assert.throws(() => overflow.push(maxFitChunks + 1, new Uint8Array(1)), /buffer bytes/i)
  await assert.rejects(waiter, /buffer bytes/i)
  assert.equal(overflow.getStats().pendingCount, 0)
  assert.equal(overflow.getStats().bufferedBytes, 0)
})
