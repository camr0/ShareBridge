import { test } from 'node:test'
import assert from 'node:assert/strict'
import { createDownloads } from './downloads.js'
import { createBlobSink } from './downloadSinks.js'

const tick = () => new Promise((resolve) => setImmediate(resolve))
const never = () => new Promise(() => {})

// The page's downloads with the real pipeline. Sinks collect into files.
function setup({ support = { mode: 'blob' }, sink = {}, onSend } = {}) {
  const sent = []
  const events = []
  const files = []
  const aborted = []
  let requests = 0
  const downloads = createDownloads({
    send: (message) => { sent.push(message); onSend?.(downloads) },
    nextRequestId: () => `r${++requests}`,
    getSupport: async () => support,
    createSink: async (header) => {
      if (sink.create) return sink.create()
      const file = await createBlobSink({
        fileName: header.name, mimeType: '', expectedSize: header.part_index ? null : header.size,
        triggerBrowserSave: async (blob, name) => { files.push([name, ...new Uint8Array(await blob.arrayBuffer())]) },
      })
      const { abort } = file
      return Object.assign(file, { abort(code) { aborted.push(code); return abort() } }, sink)
    },
    view: {
      list: (items) => events.push(['list', items]),
      error: (message) => events.push(['error', message]),
      warn() {},
      started: (header) => events.push(['started', header.name]),
      progress() {},
      ended: (header, { ok, code }, { isLast }) => events.push(['ended', header?.name, ok, code, isLast]),
    },
  })
  const json = (message) => downloads.handleMessage(JSON.stringify(message))
  const header = (id, extra) => json({ type: 'file_header', request_id: id, name: `${id}.bin`, size: 3, mimeType: '', ...extra })
  const bytes = (...values) => downloads.handleMessage(Uint8Array.from(values))
  const end = (id, size) => json({ type: 'end', request_id: id, bytes_sent: size })
  return { downloads, sent, events, files, aborted, json, header, bytes, end }
}

const cancels = (sent) => sent.filter(({ type }) => type === 'cancel')

test('a download is saved when it ends, and only one runs at a time', async () => {
  const { downloads, sent, events, files, header, bytes, end } = setup()
  assert.equal(downloads.request({ type: 'asset_request', id: 'a' }), true)
  assert.equal(downloads.request({ type: 'asset_request', id: 'b' }), false)
  await header('r1')
  await bytes(1, 2)
  await bytes(3)
  assert.deepEqual(files, [])
  await end('r1', 3)
  assert.deepEqual(files, [['r1.bin', 1, 2, 3]])
  assert.deepEqual(events, [['started', 'r1.bin'], ['ended', 'r1.bin', true, 'done', true]])
  assert.deepEqual(sent, [{ type: 'asset_request', id: 'a', request_id: 'r1' }])
  assert.equal(downloads.busy, false)
})

test('an album ends after its last part is saved', async () => {
  const { downloads, sent, events, files, header, bytes, end } = setup()
  downloads.request({ type: 'album_download_request' }, { isAlbum: true })
  for (const part of [1, 2]) {
    await header('r1', { name: `${part}.zip`, size: 0, estimated_size: 9, part_index: part, part_count: 2 })
    await bytes(part, part)
    await end('r1', 2)
  }
  assert.deepEqual(files, [['1.zip', 1, 1], ['2.zip', 2, 2]])
  assert.deepEqual(cancels(sent), [])
  assert.deepEqual(events.filter(([type]) => type === 'ended'), [['ended', '1.zip', true, 'done', false], ['ended', '2.zip', true, 'done', true]])
})

// Whatever fails, the agent hears it once, the page can retry, and bytes that were
// already on their way cannot end up in the next file.
const failures = {
  'the file cannot be opened': { sink: { create: () => Promise.reject(new Error('blocked')) } },
  'the browser cannot save it': { support: { mode: 'fail' } },
  'a write fails': { sink: { append: () => Promise.reject(new Error('disk full')) }, aborts: 'append-failed' },
  'a write fails and cleaning up never ends': { sink: { append: () => Promise.reject(new Error('disk full')), abort: never } },
  'saving fails': { sink: { finalize: () => Promise.reject(new Error('close failed')) }, aborts: 'finalize-failed' },
  'the size is wrong': { size: 4 },
  'the agent reports an error': { error: true, aborts: 'transfer-error' },
}
for (const [name, { support, sink, size = 3, error, aborts }] of Object.entries(failures)) {
  test(`retrying works when ${name}`, async (t) => {
    t.mock.method(console, 'error', () => {})
    const { downloads, sent, events, files, aborted, json, header, bytes, end } = setup({ support, sink })
    downloads.request({ type: 'asset_request', id: 'a' })
    await header('r1', { size })
    await bytes(9, 9, 9)
    if (error) await json({ type: 'error', request_id: 'r1', message: 'transfer failed' })
    else await end('r1', 3)
    assert.deepEqual(cancels(sent), [{ type: 'cancel', request_id: 'r1' }])
    assert.equal(events.at(-1)[2], false)
    await tick()
    if (aborts) assert.deepEqual(aborted, [aborts])

    for (const key of Object.keys(sink ?? {})) delete sink[key]
    if (support) support.mode = 'blob'
    assert.equal(downloads.request({ type: 'asset_request', id: 'a' }), true)
    await bytes(9)
    await end('r1', 1)
    await header('r2')
    await bytes(1, 2, 3)
    await end('r2', 3)
    assert.deepEqual(files, [['r2.bin', 1, 2, 3]])
    assert.equal(cancels(sent).length, 1)
  })
}

test('a refused request shows the reason and leaves the page free', async () => {
  const { downloads, events, json } = setup()
  downloads.request({ type: 'asset_request', id: 'a' })
  await json({ type: 'error', request_id: 'r1', message: 'share has reached its download limit' })
  assert.deepEqual(events, [['ended', undefined, false, 'transfer-error', true]])
  assert.equal(downloads.busy, false)
})

test('losing the connection ends a download at every stage, even if the writer never answers', async (t) => {
  for (const [stage, sink] of Object.entries({ request: {}, create: { create: never }, append: { append: never } })) {
    await t.test(stage, async () => {
      const { downloads, events, header, bytes } = setup({ sink })
      downloads.request({ type: 'asset_request', id: 'a' })
      const starting = stage === 'request' ? undefined : header('r1')
      await tick()
      const writing = stage === 'append' ? bytes(1) : undefined
      downloads.stop()
      await Promise.all([starting, writing])
      assert.equal(events.at(-1)[3], 'disconnected')
      assert.equal(downloads.busy, false)
      assert.equal(downloads.request({ type: 'asset_request', id: 'a' }), false)
    })
  }
  await t.test('saving continues, since all of the file is here', async () => {
    let save
    const { downloads, events, header, bytes, end } = setup({
      sink: { finalize: () => new Promise((resolve) => { save = () => resolve({ ok: true, code: 'done' }) }) },
    })
    downloads.request({ type: 'asset_request', id: 'a' })
    await header('r1')
    await bytes(1, 2, 3)
    const saved = end('r1', 3)
    await tick()
    downloads.stop()
    save()
    await saved
    assert.deepEqual(events.at(-1), ['ended', 'r1.bin', true, 'done', true])
  })
})

test('a request that finds the connection gone reports that it did not start', () => {
  const { downloads, events } = setup({ onSend: (each) => each.stop() })
  assert.equal(downloads.request({ type: 'album_download_request' }, { isAlbum: true }), false)
  assert.deepEqual(events, [['ended', undefined, false, 'disconnected', true]])
})

test('only the newest folder list is shown', async () => {
  const { downloads, events, json } = setup()
  downloads.list('a')
  downloads.list('b')
  await json({ type: 'file_list', request_id: 'r1', files: ['old'] })
  await json({ type: 'file_list', request_id: 'r2', files: ['new'] })
  assert.deepEqual(events, [['list', ['new']]])
})
