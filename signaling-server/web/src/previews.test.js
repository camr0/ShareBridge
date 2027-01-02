import { test } from 'node:test'
import assert from 'node:assert/strict'
import { createPreviews } from './previews.js'

function setup(t, { workerReady = () => null } = {}) {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  const sent = []
  const worker = []
  const shown = []
  const forgotten = []
  const errors = []
  let requests = 0
  const document = globalThis.document
  globalThis.document = { querySelector: () => null }
  t.after(() => { globalThis.document = document })
  const previews = createPreviews({
    send: (message) => sent.push(message),
    nextRequestId: () => `r${++requests}`,
    gallery: {
      handlePreviewData: (id, data, mimeType) => shown.push([id, data, mimeType]),
      forgetPreview: (id) => forgotten.push(id),
    },
    workerReady,
    postToWorker: (message) => worker.push(message),
    onError: (message) => errors.push(message),
    showWarning() {},
    hideWarning() {},
  })
  const json = (message) => previews.handleMessage(JSON.stringify(message))
  const header = (id, extra) => json({ type: 'asset_preview_header', request_id: id, mimeType: 'image/jpeg', byte_offset: 0, size: 100, ...extra })
  const bytes = (...values) => previews.handleMessage(Uint8Array.from(values))
  const end = (id) => json({ type: 'end', request_id: id })
  const fail = (id, message = 'preview failed') => json({ type: 'error', request_id: id, message })
  return { previews, sent, worker, shown, forgotten, errors, header, bytes, end, fail }
}

const video = { mimeType: 'video/mp4' }
const brief = (sent) => sent.map(({ type, id, start_offset, request_id }) => [type.replace('asset_preview_', ''), id ?? start_offset, start_offset ?? request_id])

test('photos load one at a time, the one on screen first', async (t) => {
  const { previews, sent, shown, forgotten, header, bytes, end } = setup(t)
  previews.request('a', {})
  previews.request('b', { priority: 'preload' })
  previews.request('c', { priority: 'preload' })
  header('r1')
  bytes(1, 2)
  previews.request('c', {}) // swiped there before a was complete
  previews.request('c', {})
  bytes(3) // still a's
  header('r2')
  bytes(7)
  bytes(8)
  end('r2')
  assert.deepEqual(brief(sent), [['request', 'a', 'r1'], ['request', 'c', 'r2'], ['request', 'a', 'r3']])
  assert.deepEqual([shown[0][0], shown[0][2], ...new Uint8Array(await shown[0][1].arrayBuffer())], ['c', 'image/jpeg', 7, 8])
  assert.deepEqual(forgotten, ['a'])
  end('r3')
  assert.deepEqual(brief(sent).at(-1), ['request', 'b', 'r4'])
})

test('swiping through many photos leaves only a few to load behind them', (t) => {
  const { previews, sent, end } = setup(t)
  for (let photo = 1; photo <= 10; photo += 1) previews.request(`p${photo}`, {})
  for (let request = 10; request <= 20; request += 1) end(`r${request}`)
  assert.deepEqual(brief(sent).slice(9).map(([, id]) => id), ['p10', 'p9', 'p8'])
})

test('a video waits for the media worker, and is not requested if closed meanwhile', async (t) => {
  let ready
  const { previews, sent } = setup(t, { workerReady: () => new Promise((resolve) => { ready = resolve }) })
  previews.request('closed', video)
  ready()
  previews.close('closed')
  previews.request('v', video)
  await null
  assert.deepEqual(brief(sent), [])
  ready()
  await null
  assert.deepEqual(brief(sent), [['request', 'v', 'r1']])
})

test('a photo that fails can be asked for again and does not hold up the next', (t) => {
  const { previews, sent, forgotten, errors, fail } = setup(t)
  previews.request('a', {})
  previews.request('b', { priority: 'preload' })
  fail('r1')
  assert.deepEqual([forgotten, errors], [['a'], ['preview failed']])
  assert.deepEqual(brief(sent).at(-1), ['request', 'b', 'r2'])
})

test('video bytes reach the worker, and the player appears after the size did', (t) => {
  const { previews, worker, shown, header, bytes, end } = setup(t)
  previews.request('v', video)
  header('r1', { ...video, size: 50 })
  bytes(1)
  assert.deepEqual(shown, [])
  t.mock.timers.tick(100)
  assert.deepEqual(shown, [['v', null, 'video/mp4']])
  end('r1')
  assert.deepEqual(worker, [
    { mediaId: 'v', freshPreview: true, size: 50, startOffset: 0 },
    { mediaId: 'v', chunk: Uint8Array.of(1) },
    { mediaId: 'v', chunk: null },
  ])
})

test('rapid seeks wait for the one under way and keep only the newest', (t) => {
  const { previews, sent, worker, header, bytes } = setup(t)
  previews.request('v', video)
  previews.seek({ mediaId: 'v', startOffset: 10 }) // nothing to seek in yet
  header('r1', video)
  for (const startOffset of [20, 30, 40]) previews.seek({ mediaId: 'v', startOffset })
  previews.seek({ mediaId: 'other', startOffset: 50 })
  bytes(1) // the old stream until the seek is answered
  header('r2', { ...video, byte_offset: 20 })
  bytes(2)
  header('r3', { ...video, byte_offset: 40 })
  bytes(4)
  assert.deepEqual(brief(sent).slice(1), [['seek', 'v', 20], ['seek', 'v', 40]])
  assert.deepEqual(worker.slice(1), [
    { mediaId: 'v', chunk: Uint8Array.of(1) },
    { mediaId: 'v', startOffset: 20 }, { mediaId: 'v', chunk: Uint8Array.of(2) },
    { mediaId: 'v', startOffset: 40 }, { mediaId: 'v', chunk: Uint8Array.of(4) },
  ])
})

test('a refused seek keeps the running stream and is retried before the worker hears of it', (t) => {
  const { previews, sent, worker, header, bytes, fail } = setup(t)
  previews.request('v', video)
  header('r1', video)
  previews.seek({ mediaId: 'v', startOffset: 20 })
  for (const id of ['r2', 'r3', 'r4']) {
    fail(id)
    bytes(1)
    assert.equal(worker.some(({ seekFailed }) => seekFailed), id === 'r4')
    t.mock.timers.tick(1000)
  }
  assert.deepEqual(brief(sent).slice(1), Array(3).fill(['seek', 'v', 20]))
  assert.equal(worker.filter(({ chunk }) => chunk).length, 3)
})

test('closing a video stops its stream and its seek, and then preloads go on', (t) => {
  const { previews, sent, worker, shown, forgotten, header, bytes } = setup(t)
  previews.request('v', video)
  header('r1', video)
  previews.request('a', { priority: 'preload' }) // would end the video's stream
  previews.seek({ mediaId: 'v', startOffset: 20 })
  assert.equal(sent.length, 2)
  previews.close('v')
  assert.deepEqual(brief(sent).slice(2), [['cancel', undefined, 'r1'], ['cancel', undefined, 'r2'], ['request', 'a', 'r3']])
  assert.deepEqual(worker.at(-1), { mediaId: 'v', closed: true })
  bytes(1)
  header('r2', { ...video, byte_offset: 20 })
  bytes(2)
  t.mock.timers.tick(5000)
  assert.deepEqual([worker.at(-1).closed, shown, forgotten], [true, [], ['v']])
})

test('another item replaces a video that is still loading', (t) => {
  const { previews, sent } = setup(t)
  previews.request('v', video)
  previews.request('w', video)
  assert.deepEqual(brief(sent), [['request', 'v', 'r1'], ['cancel', undefined, 'r1'], ['request', 'w', 'r2']])
})

test('a stream that breaks ends the video unless a seek is replacing it', (t) => {
  const { previews, worker, errors, header, fail } = setup(t)
  previews.request('v', video)
  header('r1', video)
  previews.seek({ mediaId: 'v', startOffset: 20 })
  fail('r1')
  assert.deepEqual(errors, [])
  header('r2', { ...video, byte_offset: 20 })
  fail('r2')
  assert.deepEqual(errors, ['preview failed'])
  assert.equal(worker.at(-1).closed, true)
})

test('a video ends when its stream broke and every seek is refused', (t) => {
  const { previews, worker, errors, header, fail } = setup(t)
  previews.request('v', video)
  header('r1', video)
  previews.seek({ mediaId: 'v', startOffset: 20 })
  fail('r1', 'connection to Immich lost')
  fail('r2')
  for (const id of ['r3', 'r4']) {
    t.mock.timers.tick(1000)
    fail(id)
  }
  assert.deepEqual(errors, ['connection to Immich lost'])
  assert.equal(worker.at(-1).closed, true)
})
