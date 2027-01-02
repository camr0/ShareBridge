import { test } from 'node:test'
import assert from 'node:assert/strict'
import vm from 'node:vm'
import { readFile } from 'node:fs/promises'

async function loadServiceWorker({ matchAll } = {}) {
  const listeners = new Map()
  const clientMessages = []
  const pendingWaitUntil = []
  const clients = {
    claim: async () => {},
    get: async () => ({
      postMessage(message) {
        clientMessages.push(message)
      },
    }),
  }
  if (matchAll) clients.matchAll = matchAll
  const self = {
    skipWaiting() {},
    clients,
    addEventListener(type, handler) {
      listeners.set(type, handler)
    },
  }

  const source = await readFile(new URL('../sw.js', import.meta.url), 'utf8')
  vm.runInNewContext(source, {
    self,
    URL,
    Request,
    Response,
    ReadableStream,
    Map,
    Set,
    Promise,
    setTimeout,
    clearTimeout,
    console,
  })

  return {
    async dispatchFetch(path, headers = {}, clientId = 'test-client') {
      const request = new Request(`https://example.test${path}`, { headers })
      let responsePromise
      listeners.get('fetch')({
        request,
        clientId,
        respondWith(response) {
          responsePromise = Promise.resolve(response)
        },
        waitUntil(promise) {
          pendingWaitUntil.push(Promise.resolve(promise))
        },
      })
      return responsePromise
    },
    dispatchMessage(data, clientId = 'test-client') {
      listeners.get('message')({
        data,
        source: { id: clientId },
        waitUntil(promise) {
          pendingWaitUntil.push(Promise.resolve(promise))
        },
      })
    },
    async flushWaitUntil() {
      await Promise.all(pendingWaitUntil.splice(0))
    },
    clientMessages,
  }
}

async function readChunk(reader) {
  const { value, done } = await reader.read()
  return {
    done,
    value: value ? [...value] : value,
  }
}

const MiB = 1024 * 1024
const rangeRequests = (sw) => sw.clientMessages.map(({ type, mediaId, generation, startOffset }) => ({ type, mediaId, generation, startOffset }))
const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

test('asks the page for a new agent stream only when the current one will not reach the range', async (t) => {
  // The agent streams from 10 MiB and has sent 4 bytes.
  const cases = [
    { name: 'already received', start: 10 * MiB + 2, asks: false },
    { name: 'just ahead', start: 11 * MiB, asks: false },
    { name: 'far ahead, such as an index at the end of the file', start: 90 * MiB, asks: true },
    { name: 'before the stream', start: 10 * MiB - 1, asks: true },
    { name: 'just ahead of a finished stream', start: 11 * MiB, ended: true, asks: true },
  ]
  for (const { name, start, ended, asks } of cases) {
    await t.test(name, async () => {
      const sw = await loadServiceWorker()
      sw.dispatchMessage({ mediaId: 'video', freshPreview: true, generation: 0, startOffset: 10 * MiB, size: 100 * MiB })
      sw.dispatchMessage({ mediaId: 'video', generation: 0, chunk: new Uint8Array([1, 2, 3, 4]) })
      if (ended) sw.dispatchMessage({ mediaId: 'video', generation: 0, chunk: null })

      await sw.dispatchFetch('/media/video', { range: `bytes=${start}-` })
      await settle()

      assert.deepEqual(rangeRequests(sw), asks
        ? [{ type: 'media_range_request', mediaId: 'video', generation: 0, startOffset: start }]
        : [])
    })
  }
})

test('a response keeps its own offset however the agent stream moves', async () => {
  const sw = await loadServiceWorker()
  sw.dispatchMessage({ mediaId: 'video', freshPreview: true, generation: 0, startOffset: 0, size: 1000 })
  const response = await sw.dispatchFetch('/media/video', { range: 'bytes=100-' })
  const read = readChunk(response.body.getReader())

  for (const [generation, startOffset, bytes] of [[1, 500, [5, 5]], [2, 97, [7, 8, 9, 1, 2]]]) {
    sw.dispatchMessage({ mediaId: 'video', generation, startOffset })
    // One byte at a time: chunks that hold nothing for this response must not end its wait.
    for (const byte of bytes) {
      sw.dispatchMessage({ mediaId: 'video', generation, chunk: new Uint8Array([byte]) })
      await settle()
    }
  }
  sw.dispatchMessage({ mediaId: 'video', generation: 1, chunk: new Uint8Array([6]) })

  assert.deepEqual(await read, { done: false, value: [1] })
})

test('overlapping agent streams are stored once and read back in order', async () => {
  const sw = await loadServiceWorker()
  sw.dispatchMessage({ mediaId: 'video', freshPreview: true, generation: 0, startOffset: 0, size: 8 })
  for (const [generation, startOffset, bytes] of [[0, 0, [0, 1]], [1, 5, [5, 6]], [2, 1, [1, 2, 3, 4, 5, 6, 7]]]) {
    if (generation) sw.dispatchMessage({ mediaId: 'video', generation, startOffset })
    sw.dispatchMessage({ mediaId: 'video', generation, chunk: new Uint8Array(bytes) })
  }

  const response = await sw.dispatchFetch('/media/video', { range: 'bytes=0-' })
  assert.deepEqual([...new Uint8Array(await response.arrayBuffer())], [0, 1, 2, 3, 4, 5, 6, 7])
})

test('a response left waiting gets the agent stream once the newer one is done', async () => {
  const sw = await loadServiceWorker()
  sw.dispatchMessage({ mediaId: 'video', freshPreview: true, generation: 0, startOffset: 0, size: 100 * MiB })
  await sw.dispatchFetch('/media/video', { range: `bytes=${50 * MiB}-` })
  const newer = await sw.dispatchFetch('/media/video', { range: `bytes=${20 * MiB}-` })
  await settle()
  await newer.body.cancel()
  await settle()

  assert.deepEqual(rangeRequests(sw).map(({ startOffset }) => startOffset / MiB), [50, 20, 50])
})

test('asks a tab opened before this version once per seek, for the newest position', async (t) => {
  const wait = (ms) => new Promise((resolve) => setTimeout(resolve, ms))
  // Each case ends with a response waiting at 40 MiB. Older ones wait at 1 and 61 MiB.
  const cases = {
    'fetch before reset': async ({ open, reset }) => { const target = await open(40); reset(1); return target },
    'fetch after reset': async ({ open, reset }) => { reset(1); await wait(60); return open(40) },
    'second seek before the first is sent': async ({ open, reset }) => {
      reset(1); await wait(100); reset(2); await wait(100); return open(40)
    },
    'older response cancelled after reset': async ({ open, reset, older }) => {
      reset(1); await older.cancel(); await wait(60); return open(40)
    },
  }
  for (const [name, seek] of Object.entries(cases)) {
    await t.test(name, async () => {
      const sw = await loadServiceWorker()
      let generation = 0
      const open = async (offset) =>
        (await sw.dispatchFetch('/media/video', { range: `bytes=${offset * MiB}-` })).body.getReader()
      const reset = (next) => sw.dispatchMessage({ mediaId: 'video', reset: true, generation: generation = next })
      sw.dispatchMessage({ mediaId: 'video', freshPreview: true, generation, startOffset: 0 })
      sw.dispatchMessage({ mediaId: 'video', size: 100 * MiB })
      const older = await open(1)
      await open(61)
      await settle()
      assert.deepEqual(rangeRequests(sw), [])

      const target = await seek({ open, reset, older })
      await wait(200)
      assert.deepEqual(rangeRequests(sw), [{ type: 'media_range_request', mediaId: 'video', generation, startOffset: 40 * MiB }])

      sw.dispatchMessage({ mediaId: 'video', generation, startOffset: 40 * MiB })
      sw.dispatchMessage({ mediaId: 'video', generation, chunk: new Uint8Array([1, 2]) })
      assert.deepEqual(await readChunk(target), { done: false, value: [1, 2] })
    })
  }
})

test('a failed seek fails only the responses the running stream will not reach', async () => {
  const sw = await loadServiceWorker()
  sw.dispatchMessage({ mediaId: 'video', freshPreview: true, generation: 0, startOffset: 20 * MiB, size: 100 * MiB })
  const open = async (start) =>
    (await sw.dispatchFetch('/media/video', { range: `bytes=${start}-` })).body.getReader()
  const behind = await open(10 * MiB)
  const ahead = await open(30 * MiB)
  await settle()
  sw.dispatchMessage({ mediaId: 'video', seekFailed: true })
  await assert.rejects(behind.read(), /media range unavailable/)

  const asked = rangeRequests(sw).length
  for (let sent = 0; sent <= 10; sent += 1) {
    sw.dispatchMessage({ mediaId: 'video', generation: 0, chunk: new Uint8Array(MiB).fill(sent) })
  }
  assert.equal((await ahead.read()).value[0], 10)
  assert.equal(rangeRequests(sw).length, asked)
})

test('backward seek within buffered range is served from buffered chunks without a reset', async () => {
  const sw = await loadServiceWorker()
  sw.dispatchMessage({ mediaId: 'video', size: 1000 })

  const response = await sw.dispatchFetch('/media/video')
  const reader = response.body.getReader()
  sw.dispatchMessage({ mediaId: 'video', chunk: new Uint8Array([10, 11, 12, 13, 14]) })

  assert.deepEqual(await readChunk(reader), { done: false, value: [10, 11, 12, 13, 14] })

  const seekResponse = await sw.dispatchFetch('/media/video', { range: 'bytes=2-' })
  const seekReader = seekResponse.body.getReader()

  assert.deepEqual(await readChunk(seekReader), { done: false, value: [12, 13, 14] })
})

test('normal sequential playback streams chunks in order until EOF', async () => {
  const sw = await loadServiceWorker()
  sw.dispatchMessage({ mediaId: 'video', size: 1000 })

  const response = await sw.dispatchFetch('/media/video')
  const reader = response.body.getReader()

  sw.dispatchMessage({ mediaId: 'video', chunk: new Uint8Array([1, 2]) })
  sw.dispatchMessage({ mediaId: 'video', chunk: new Uint8Array([3, 4]) })
  sw.dispatchMessage({ mediaId: 'video', chunk: null })

  assert.deepEqual(await readChunk(reader), { done: false, value: [1, 2] })
  assert.deepEqual(await readChunk(reader), { done: false, value: [3, 4] })
  assert.deepEqual(await readChunk(reader), { done: true, value: undefined })
})

test('a tab opened before this version ends a reopened video of unknown size', async () => {
  const sw = await loadServiceWorker()
  sw.dispatchMessage({ mediaId: 'video', freshPreview: true, generation: 4, startOffset: 0, size: 0 })
  const reader = (await sw.dispatchFetch('/media/video')).body.getReader()
  sw.dispatchMessage({ mediaId: 'video', chunk: new Uint8Array([1]), generation: 4 })
  sw.dispatchMessage({ mediaId: 'video', chunk: null })
  await reader.read()
  const last = await Promise.race([reader.read(), new Promise((resolve) => setTimeout(resolve, 200, 'waits'))])
  assert.equal(last.done, true)
})

test('a completed initial stream retains bytes for Chrome\'s later range request', async () => {
  const sw = await loadServiceWorker()
  sw.dispatchMessage({ mediaId: 'video', size: 4 })

  const initialResponse = await sw.dispatchFetch('/media/video')
  const initialReader = initialResponse.body.getReader()
  sw.dispatchMessage({ mediaId: 'video', chunk: new Uint8Array([1, 2]) })
  sw.dispatchMessage({ mediaId: 'video', chunk: new Uint8Array([3, 4]) })
  sw.dispatchMessage({ mediaId: 'video', chunk: null })

  assert.deepEqual(await readChunk(initialReader), { done: false, value: [1, 2] })
  assert.deepEqual(await readChunk(initialReader), { done: false, value: [3, 4] })
  assert.deepEqual(await readChunk(initialReader), { done: true, value: undefined })

  const continuationResponse = await sw.dispatchFetch('/media/video', { range: 'bytes=2-' })
  const continuationReader = continuationResponse.body.getReader()

  // If EOF deleted the completed entry, this replacement byte is all the new
  // stream can see. A retained entry replays the requested historical bytes.
  sw.dispatchMessage({ mediaId: 'video', chunk: new Uint8Array([9]) })
  const continuation = await Promise.race([
    readChunk(continuationReader),
    new Promise(resolve => setTimeout(() => resolve({ timedOut: true }), 50)),
  ])
  assert.deepEqual(continuation, { done: false, value: [3, 4] })
})

test('a fresh preview clears a completed Service Worker entry from a previous page load', async () => {
  const sw = await loadServiceWorker()
  sw.dispatchMessage({ mediaId: 'video', size: 1000 })

  const firstResponse = await sw.dispatchFetch('/media/video')
  const firstReader = firstResponse.body.getReader()
  sw.dispatchMessage({ mediaId: 'video', chunk: new Uint8Array([1, 2]) })
  assert.deepEqual(await readChunk(firstReader), { done: false, value: [1, 2] })
  await firstReader.cancel()

  // The abandoned stream is gone before EOF, so the completed entry remains
  // in the long-lived worker with stale chunks and no reader to delete it.
  sw.dispatchMessage({ mediaId: 'video', chunk: null })

  sw.dispatchMessage({ mediaId: 'video', freshPreview: true, generation: 0, startOffset: 0, size: 1000 })
  const secondResponse = await sw.dispatchFetch('/media/video')
  const secondReader = secondResponse.body.getReader()
  sw.dispatchMessage({ mediaId: 'video', chunk: new Uint8Array([9, 8]) })

  assert.deepEqual(await readChunk(secondReader), { done: false, value: [9, 8] })
})

test('a reopened preview can freshly reset the worker with a nonzero generation', async () => {
  const sw = await loadServiceWorker()
  sw.dispatchMessage({ mediaId: 'video', freshPreview: true, generation: 0, startOffset: 0, size: 1000 })
  sw.dispatchMessage({ mediaId: 'video', chunk: new Uint8Array([1, 2]) })
  sw.dispatchMessage({ mediaId: 'video', chunk: null })

  sw.dispatchMessage({ mediaId: 'video', freshPreview: true, generation: 4, startOffset: 0, size: 1000 })
  const response = await sw.dispatchFetch('/media/video?play=2')
  const reader = response.body.getReader()
  sw.dispatchMessage({ mediaId: 'video', generation: 4, chunk: new Uint8Array([9, 8]) })

  assert.deepEqual(await readChunk(reader), { done: false, value: [9, 8] })
})

test('bounded Safari probe Range: bytes=0-1 returns 206 with exact Content-Range, Content-Length, and 2 bytes', async () => {
  const sw = await loadServiceWorker()
  sw.dispatchMessage({ mediaId: 'video', freshPreview: true, generation: 0, startOffset: 0, size: 1000 })
  sw.dispatchMessage({ mediaId: 'video', chunk: new Uint8Array([10, 20, 30, 40, 50]) })

  const probe = await sw.dispatchFetch('/media/video?play=1', { range: 'bytes=0-1' })
  assert.equal(probe.status, 206)
  assert.equal(probe.headers.get('accept-ranges'), 'bytes')
  assert.equal(probe.headers.get('content-range'), 'bytes 0-1/1000')
  assert.equal(probe.headers.get('content-length'), '2')

  const probeBytes = new Uint8Array(await probe.arrayBuffer())
  assert.deepEqual([...probeBytes], [10, 20])

  // Follow-up bounded range spanning multiple chunks reads from retained history.
  sw.dispatchMessage({ mediaId: 'video', chunk: new Uint8Array([60, 70, 80]) })
  const next = await sw.dispatchFetch('/media/video?play=1', { range: 'bytes=3-6' })
  assert.equal(next.status, 206)
  assert.equal(next.headers.get('content-range'), 'bytes 3-6/1000')
  assert.equal(next.headers.get('content-length'), '4')
  const nextBytes = new Uint8Array(await next.arrayBuffer())
  assert.deepEqual([...nextBytes], [40, 50, 60, 70])
})

test('open-ended 206 Range includes Content-Length and out-of-bounds Range returns 416', async () => {
  const sw = await loadServiceWorker()
  sw.dispatchMessage({ mediaId: 'video', freshPreview: true, generation: 0, startOffset: 0, size: 100 })

  const openEnded = await sw.dispatchFetch('/media/video', { range: 'bytes=25-' })
  assert.equal(openEnded.status, 206)
  assert.equal(openEnded.headers.get('content-range'), 'bytes 25-99/100')
  assert.equal(openEnded.headers.get('content-length'), '75')

  const oob = await sw.dispatchFetch('/media/video', { range: 'bytes=100-120' })
  assert.equal(oob.status, 416)
  assert.equal(oob.headers.get('content-range'), 'bytes */100')
})

test('isolates media entries between different clients sharing the same mediaId', async () => {
  const sw = await loadServiceWorker()
  sw.dispatchMessage({ mediaId: 'shared', freshPreview: true, generation: 0, startOffset: 0, size: 3 }, 'client-a')
  sw.dispatchMessage({ mediaId: 'shared', chunk: new Uint8Array([1, 2, 3]), generation: 0 }, 'client-a')
  sw.dispatchMessage({ mediaId: 'shared', chunk: null }, 'client-a')

  const responseB = await sw.dispatchFetch('/media/shared', {}, 'client-b')
  const readerB = responseB.body.getReader()
  assert.equal(responseB.headers.get('content-length'), null)

  sw.dispatchMessage({ mediaId: 'shared', chunk: new Uint8Array([9, 8]), generation: 0 }, 'client-b')
  assert.deepEqual(await readChunk(readerB), { done: false, value: [9, 8] })

  const responseA = await sw.dispatchFetch('/media/shared', {}, 'client-a')
  const readerA = responseA.body.getReader()
  assert.equal(responseA.headers.get('content-length'), '3')
  assert.deepEqual(await readChunk(readerA), { done: false, value: [1, 2, 3] })
  assert.deepEqual(await readChunk(readerA), { done: true, value: undefined })
})

test('prunes stale closed-client entries on freshPreview while keeping live and unkeyed entries', async () => {
  let matchAllOptions = null
  const sw = await loadServiceWorker({
    matchAll: async (options) => {
      matchAllOptions = options
      return [{ id: 'live-client' }, { id: 'reloaded-client' }]
    },
  })

  sw.dispatchMessage({ mediaId: 'video', size: 1000 }, 'closed-client')
  sw.dispatchMessage({ mediaId: 'video', chunk: new Uint8Array([1, 2, 3]) }, 'closed-client')
  sw.dispatchMessage({ mediaId: 'video', size: 2000 }, 'live-client')
  sw.dispatchMessage({ mediaId: 'video', size: 3000 }, '')

  sw.dispatchMessage({ mediaId: 'video', freshPreview: true, generation: 0, startOffset: 0, size: 500 }, 'reloaded-client')
  await sw.flushWaitUntil()

  assert.deepEqual(JSON.parse(JSON.stringify(matchAllOptions)), { includeUncontrolled: true })

  const closedResponse = await sw.dispatchFetch('/media/video', {}, 'closed-client')
  assert.equal(closedResponse.headers.get('content-length'), null)

  const liveResponse = await sw.dispatchFetch('/media/video', {}, 'live-client')
  assert.equal(liveResponse.headers.get('content-length'), '2000')

  const unkeyedResponse = await sw.dispatchFetch('/media/video', {}, '')
  assert.equal(unkeyedResponse.headers.get('content-length'), '3000')
})
