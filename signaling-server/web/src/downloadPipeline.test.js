import { test } from 'node:test'
import assert from 'node:assert/strict'
import { createDownloadPipeline } from './downloadPipeline.js'
import { createBlobSink } from './downloadSinks.js'

function makeTestPipeline({ header, sink = {}, ...options }) {
  return createDownloadPipeline({
    header,
    sinkFactory: async () => ({
      append() {},
      finalize: async () => ({ ok: true, code: 'done', computedSha1: null }),
      abort() {},
      ...sink,
    }),
    now: () => 1000,
    scheduleTimeout: () => 1,
    clearScheduledTimeout: () => {},
    ...options,
  })
}

test('small files that fit entirely inside the tail are not written before validation', async () => {
  const events = []
  const pipeline = await makeTestPipeline({
    header: { name: 'tiny.txt', size: 3, mimeType: 'text/plain', sha1: 'a9993e364706816aba3e25717850c26c9cd0d89d' },
    sink: {
      append(bytes) { events.push({ type: 'buffer', size: bytes.length }) },
      finalize: async () => {
        events.push({ type: 'flush' })
        return { ok: true, code: 'intact' }
      },
    },
  })

  await pipeline.append(new Uint8Array([97, 98, 99]))
  assert.deepEqual(events, [{ type: 'buffer', size: 3 }])
  const result = await pipeline.complete()

  assert.equal(result.code, 'intact')
  assert.deepEqual(events, [{ type: 'buffer', size: 3 }, { type: 'flush' }])
})

test('checksum mismatch fails closed', async () => {
  const pipeline = await makeTestPipeline({
    header: { name: 'bad.bin', size: 4, mimeType: 'application/octet-stream', sha1: 'deadbeef' },
    sink: { finalize: async () => ({ ok: false, code: 'checksum-mismatch', computedSha1: 'cafebabe' }) },
  })

  await pipeline.append(new Uint8Array([1, 2, 3, 4]))
  const result = await pipeline.complete()

  assert.equal(result.statusClass, 'corrupted')
})

test('missing checksum still resolves as done when byte count matches', async () => {
  const pipeline = await makeTestPipeline({
    header: { name: 'plain.bin', size: 2, mimeType: 'application/octet-stream', sha1: '' },
  })

  await pipeline.append(new Uint8Array([9, 9]))
  const result = await pipeline.complete()

  assert.equal(result.statusText, '✓ done')
})

test('streamed downloads use the exact size provided at completion', async () => {
  let finalizeOptions = null
  const pipeline = await makeTestPipeline({
    header: { name: 'album.zip', batch_id: 'batch', size: 0, mimeType: 'application/zip', sha1: '' },
    sink: {
      finalize: async (options) => {
        finalizeOptions = options
        return options.receivedBytes === options.expectedSize
          ? { ok: true, code: 'done', computedSha1: null }
          : { ok: false, code: 'size-mismatch', computedSha1: null }
      },
    },
  })

  await pipeline.append(new Uint8Array([1, 2, 3]))
  const result = await pipeline.complete({ expectedSize: 3 })

  assert.equal(finalizeOptions.expectedSize, 3)
  assert.equal(result.ok, true)
})

test('streamed downloads fail when the exact completion size does not match', async () => {
  let finalizeOptions = null
  const pipeline = await makeTestPipeline({
    header: { name: 'album.zip', batch_id: 'batch', size: 0, mimeType: 'application/zip', sha1: '' },
    sink: {
      finalize: async (options) => {
        finalizeOptions = options
        return options.receivedBytes === options.expectedSize
          ? { ok: true, code: 'done', computedSha1: null }
          : { ok: false, code: 'size-mismatch', computedSha1: null }
      },
    },
  })

  await pipeline.append(new Uint8Array([1, 2, 3]))
  const result = await pipeline.complete({ expectedSize: 4 })

  assert.equal(finalizeOptions.expectedSize, 4)
  assert.equal(result.ok, false)
  assert.equal(result.code, 'size-mismatch')
})

test('known-size downloads use the header size when completion omits an override', async () => {
  let finalizeOptions = null
  const pipeline = await makeTestPipeline({
    header: { name: 'known.bin', size: 3, mimeType: 'application/octet-stream', sha1: '' },
    sink: {
      finalize: async (options) => {
        finalizeOptions = options
        return { ok: true, code: 'done', computedSha1: null }
      },
    },
  })

  await pipeline.append(new Uint8Array([1, 2, 3]))
  await pipeline.complete()

  assert.equal(finalizeOptions.expectedSize, 3)
})

test('zero-byte files reject data before saving', async () => {
  let saveCalls = 0
  const pipeline = await createDownloadPipeline({
    header: { name: 'album.zip', size: 0, mimeType: 'application/zip', sha1: '' },
    sinkFactory: (header) => createBlobSink({
      fileName: header.name,
      mimeType: header.mimeType,
      subtleDigest: async () => new ArrayBuffer(0),
      triggerBrowserSave: () => {
        saveCalls += 1
      },
    }),
    now: () => 1000,
    scheduleTimeout: () => 1,
    clearScheduledTimeout: () => {},
  })

  const result = await pipeline.append(new Uint8Array([1, 2, 3]))

  assert.equal(saveCalls, 0)
  assert.equal(result.ok, false)
  assert.equal(result.code, 'size-mismatch')
})

test('stalled transfers fail after 60 seconds without a new chunk', async () => {
  const timers = []
  let terminal = null
  let clock = 1000
  const pipeline = await createDownloadPipeline({
    header: { name: 'movie.mp4', size: 8, mimeType: 'video/mp4', sha1: '' },
    sinkFactory: async () => ({ append() {}, finalize() {}, abort() {} }),
    now: () => clock,
    scheduleTimeout: (fn, ms) => {
      const timer = {
        ms,
        active: true,
        async fire() {
          if (!this.active) {
            return
          }
          await fn()
        },
      }
      timers.push(timer)
      return timer
    },
    clearScheduledTimeout: (timer) => {
      timer.active = false
    },
    onTerminalState: (result) => {
      terminal = result
    },
  })

  assert.equal(timers[0].ms, 60_000)
  clock = 25_000
  await pipeline.append(new Uint8Array([1, 2, 3, 4]))
  // Active chunks must not churn setTimeout; re-arm lazily when the initial timer fires.
  assert.equal(timers.length, 1)
  clock = 61_000
  await timers[0].fire()
  assert.equal(terminal, null)
  assert.equal(timers.length, 2)
  assert.equal(timers[1].ms, 24_000)
  clock = 85_000
  await timers[1].fire()
  assert.equal(terminal.code, 'timeout')
})

test('slow append cannot re-arm the timeout or emit downloading after timeout failure', async () => {
  const timers = []
  const states = []
  let clock = 1000
  let resolveAppend = null
  const appendPromiseSignal = new Promise((resolve) => {
    resolveAppend = resolve
  })

  const pipeline = await createDownloadPipeline({
    header: { name: 'movie.mp4', size: 8, mimeType: 'video/mp4', sha1: '' },
    sinkFactory: async () => ({
      append: async () => appendPromiseSignal,
      finalize() {},
      abort() {},
    }),
    now: () => clock,
    scheduleTimeout: (fn, ms) => {
      const timer = {
        ms,
        active: true,
        async fire() {
          if (!this.active) {
            return
          }
          await fn()
        },
      }
      timers.push(timer)
      return timer
    },
    clearScheduledTimeout: (timer) => {
      timer.active = false
    },
    onStateChange: (state) => {
      states.push(state)
    },
  })

  const appendPromise = pipeline.append(new Uint8Array([1, 2, 3, 4]))
  assert.equal(timers.length, 1)

  clock = 61_000
  await timers[0].fire()
  resolveAppend()
  await appendPromise

  assert.equal(timers.length, 1)
  assert.deepEqual(states.map((state) => state.phase), ['downloading'])
})

test('append rejection becomes a terminal failure', async () => {
  let terminal = null
  let abortReason = null
  const pipeline = await createDownloadPipeline({
    header: { name: 'bad.bin', size: 4, mimeType: 'application/octet-stream', sha1: '' },
    sinkFactory: async () => ({
      async append() {
        throw new Error('writer exploded')
      },
      finalize() {},
      abort(reason) {
        abortReason = reason
      },
    }),
    now: () => 1000,
    scheduleTimeout: () => 1,
    clearScheduledTimeout: () => {},
    onTerminalState: (result) => {
      terminal = result
    },
  })

  const result = await pipeline.append(new Uint8Array([1, 2, 3, 4]))

  assert.equal(abortReason, 'append-failed')
  assert.deepEqual(result, terminal)
  assert.equal(result.code, 'append-failed')
  assert.equal(result.statusClass, 'failed')
})

test('finalize rejection becomes a terminal failure', async () => {
  let terminal = null
  let abortReason = null
  const pipeline = await createDownloadPipeline({
    header: { name: 'bad.bin', size: 4, mimeType: 'application/octet-stream', sha1: '' },
    sinkFactory: async () => ({
      append() {},
      async finalize() {
        throw new Error('finalize exploded')
      },
      abort(reason) {
        abortReason = reason
      },
    }),
    now: () => 1000,
    scheduleTimeout: () => 1,
    clearScheduledTimeout: () => {},
    onTerminalState: (result) => {
      terminal = result
    },
  })

  await pipeline.append(new Uint8Array([1, 2, 3, 4]))
  const result = await pipeline.complete()

  assert.equal(abortReason, 'finalize-failed')
  assert.deepEqual(result, terminal)
  assert.equal(result.code, 'finalize-failed')
  assert.equal(result.statusClass, 'failed')
})

test('connection closure fails the pipeline before completion', async () => {
  let abortReason = null
  let terminal = null
  const timestamps = [1000, 3000]
  const pipeline = await createDownloadPipeline({
    header: { name: 'movie.mp4', size: 8, mimeType: 'video/mp4', sha1: '' },
    sinkFactory: async () => ({
      append() {},
      finalize() {},
      abort(reason) {
        abortReason = reason
      },
    }),
    now: () => timestamps.shift() ?? 3000,
    scheduleTimeout: () => 1,
    clearScheduledTimeout: () => {},
    onTerminalState: (result) => {
      terminal = result
    },
  })

  await pipeline.append(new Uint8Array([1, 2, 3, 4]))
  const result = await pipeline.failForDisconnect()

  assert.equal(abortReason, 'disconnected')
  assert.equal(result.code, 'disconnected')
  assert.equal(result.avgBytesPerSecond, 2)
  assert.equal(terminal.code, 'disconnected')
})

test('explicit failure reports the provided code and message', async () => {
  let abortReason = null
  const pipeline = await createDownloadPipeline({
    header: { name: 'movie.mp4', size: 8, mimeType: 'video/mp4', sha1: '' },
    sinkFactory: async () => ({
      append() {},
      finalize() {},
      abort(reason) {
        abortReason = reason
      },
    }),
    now: () => 1000,
    scheduleTimeout: () => 1,
    clearScheduledTimeout: () => {},
  })

  const result = await pipeline.fail('transfer-error', 'Agent reported an error')

  assert.equal(abortReason, 'transfer-error')
  assert.equal(result.code, 'transfer-error')
  assert.equal(result.statusText, '✗ Agent reported an error')
})

test('an oversized chunk aborts before any of its bytes reach the sink', async () => {
  const events = []
  const pipeline = await makeTestPipeline({
    header: { size: 3 },
    sink: {
      append(bytes) { events.push([...bytes]) },
      abort(code) { events.push(code) },
    },
  })
  await pipeline.append(new Uint8Array([1, 2]))
  const result = await pipeline.append(new Uint8Array([3, 4]))
  await pipeline.append(new Uint8Array([5]))
  assert.equal(result.code, 'size-mismatch')
  assert.deepEqual(events, [[1, 2], 'size-mismatch'])
})

test('invalid size headers fail before opening a download sink', async () => {
  for (const size of [undefined, -1, 1.2, '3', 2 ** 53]) {
    await assert.rejects(createDownloadPipeline({ header: { size }, sinkFactory: () => assert.fail() }), RangeError)
  }
})
