import { test } from 'node:test'
import assert from 'node:assert/strict'
import { createDownloadPipeline } from './downloadPipeline.js'

const tick = () => new Promise((resolve) => setImmediate(resolve))

async function setup({ size = 4, sink = {} } = {}) {
  const clock = { now: 0 }
  const results = []
  const phases = []
  const aborted = []
  const finalized = []
  let timer
  const pipeline = await createDownloadPipeline({
    header: { name: 'file', size, sha1: 'abc' },
    sinkFactory: async () => ({
      append() {},
      finalize: async (options) => { finalized.push(options); return { ok: true, code: 'intact', computedSha1: 'abc' } },
      abort: (code) => { aborted.push(code) },
      ...sink,
    }),
    now: () => clock.now,
    scheduleTimeout: (fire, ms) => { timer = { fire, at: clock.now + ms }; return timer },
    clearScheduledTimeout: (cleared) => { if (cleared === timer) timer = null },
    onStateChange: ({ phase, receivedBytes }) => phases.push([phase, receivedBytes]),
    onTerminalState: (result) => results.push(result),
  })
  return {
    pipeline, results, phases, aborted, finalized,
    async advance(ms) {
      for (const end = clock.now + ms; ;) {
        if (!timer || timer.at > end) { clock.now = end; break }
        clock.now = timer.at
        timer.fire()
      }
      await tick()
    },
  }
}

test('a saved file is checked against the header and reported with its speed', async () => {
  const { pipeline, results, phases, finalized, advance } = await setup()
  pipeline.append(new Uint8Array(4))
  await advance(2000)
  await pipeline.complete()
  assert.deepEqual(finalized, [{ expectedSha1: 'abc', expectedSize: 4, receivedBytes: 4 }])
  assert.deepEqual(results, [{
    ok: true, code: 'intact', computedSha1: 'abc', statusClass: 'verified', statusText: '✓ intact', avgBytesPerSecond: 2,
  }])
  assert.deepEqual(phases, [['downloading', 0], ['downloading', 4], ['verifying', 4]])
})

test('an exact size given at the end replaces the estimate, also for an empty file', async () => {
  for (const size of [7, 0]) {
    const { pipeline, finalized } = await setup({ size: 100 })
    await pipeline.complete({ expectedSize: size })
    assert.equal(finalized[0].expectedSize, size)
  }
})

for (const [code, statusClass] of [['checksum-mismatch', 'corrupted'], ['size-mismatch', 'failed']]) {
  test(`${code} is reported as ${statusClass}`, async () => {
    const { pipeline, results } = await setup({ sink: { finalize: async () => ({ ok: false, code }) } })
    await pipeline.complete()
    assert.deepEqual([results[0].ok, results[0].code, results[0].statusClass], [false, code, statusClass])
  })
}

test('a transfer stalls after 60 seconds without a message, however long the file writer took', async () => {
  let written
  const { pipeline, results, aborted, advance } = await setup({
    sink: { append: (bytes) => bytes.length > 1 ? new Promise((resolve) => { written = resolve }) : undefined },
  })
  await advance(59_000)
  pipeline.append(new Uint8Array(1))
  await advance(59_000)
  const pending = pipeline.append(new Uint8Array(2))
  await advance(600_000)
  written()
  await pending
  await advance(59_000)
  assert.deepEqual(results, [])
  await advance(1_000)
  assert.equal(results[0].code, 'timeout')
  assert.deepEqual(aborted, ['timeout'])
})

test('a save that never ends is given up after 60 seconds but not aborted, also without a connection', async () => {
  const { pipeline, results, aborted, advance } = await setup({ sink: { finalize: () => new Promise(() => {}) } })
  const saving = pipeline.complete()
  pipeline.fail('disconnected', 'Connection closed')
  await advance(59_000)
  assert.deepEqual(results, [])
  await advance(1_000)
  await saving
  assert.equal(results[0].code, 'save-timeout')
  assert.deepEqual(aborted, [])
})

test('a failure settles the running write and is final', async () => {
  const { pipeline, results, phases } = await setup({ sink: { append: () => new Promise(() => {}), abort: () => new Promise(() => {}) } })
  const pending = pipeline.append(new Uint8Array(1))
  pipeline.fail('disconnected', 'Connection closed')
  await pending
  pipeline.append(new Uint8Array(1))
  await pipeline.complete()
  pipeline.fail('timeout', 'late')
  assert.deepEqual(results.map(({ code, statusText }) => [code, statusText]), [['disconnected', '✗ Connection closed']])
  assert.deepEqual(phases, [['downloading', 0]])
})
