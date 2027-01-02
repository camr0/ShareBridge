import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  createBlobSink,
  createBrowserStreamWriter,
  createSafariBrowserStreamWriter,
  createStreamingSink,
  createStreamingSinkFixed,
} from './downloadSinks.js'

function makeTestStreamingSink({ writer = {}, digest = 'abc123', ...options } = {}) {
  return createStreamingSink({
    fileName: 'video.mov',
    mimeType: 'video/quicktime',
    tailBytes: 4,
    createWriter: async () => ({
      async write() {},
      async close() {},
      async abort() {},
      ...writer,
    }),
    createHasher: async () => ({
      update() {},
      digest: () => digest,
    }),
    ...options,
  })
}

test('createStreamingSink writes all but the held-back tail before finalize', async () => {
  const writes = []
  const sink = await makeTestStreamingSink({
    writer: { async write(chunk) { writes.push([...chunk]) } },
  })

  await sink.append(new Uint8Array([1, 2, 3]))
  await sink.append(new Uint8Array([4, 5, 6, 7]))

  assert.deepEqual(writes, [[1, 2, 3]])
  assert.equal(sink.bufferedTailSize(), 4)
})

test('createStreamingSink retains the last tailBytes when a single append exceeds the tail window', async () => {
  const writes = []
  const sink = await makeTestStreamingSink({
    writer: { async write(chunk) { writes.push([...chunk]) } },
  })

  await sink.append(new Uint8Array([1, 2, 3, 4, 5, 6]))

  assert.deepEqual(writes, [[1, 2]])
  assert.equal(sink.bufferedTailSize(), 4)
})

test('createStreamingSink finalizes as intact when SHA-1 matches', async () => {
  const writes = []
  let closed = false
  const sink = await makeTestStreamingSink({
    writer: {
      async write(chunk) { writes.push([...chunk]) },
      async close() { closed = true },
    },
  })

  await sink.append(new Uint8Array([1, 2, 3]))
  await sink.append(new Uint8Array([4, 5, 6, 7]))
  const result = await sink.finalize({ expectedSha1: 'abc123', expectedSize: 7, receivedBytes: 7 })

  assert.deepEqual(writes, [[1, 2, 3], [4, 5, 6, 7]])
  assert.equal(closed, true)
  assert.deepEqual(result, { ok: true, code: 'intact', computedSha1: 'abc123' })
})

test('createStreamingSink can finalize without waiting for writer close settlement', async () => {
  let closeCalls = 0
  const sink = await makeTestStreamingSink({
    fileName: 'album.zip',
    mimeType: 'application/zip',
    deferCloseSettlement: true,
    writer: {
      close() {
        closeCalls += 1
        return new Promise(() => {})
      },
    },
  })

  await sink.append(new Uint8Array([1, 2, 3, 4]))
  const result = await Promise.race([
    sink.finalize({ expectedSha1: null, expectedSize: 4, receivedBytes: 4 }),
    new Promise((_, reject) => setTimeout(() => reject(new Error('finalize stayed pending')), 20)),
  ])

  assert.equal(closeCalls, 1)
  assert.deepEqual(result, { ok: true, code: 'done', computedSha1: null })
})

test('createStreamingSink consumes and reports a deferred writer close rejection', async () => {
  const closeErrors = []
  const sink = await makeTestStreamingSink({
    fileName: 'album.zip',
    mimeType: 'application/zip',
    deferCloseSettlement: true,
    onDeferredCloseError(error) { closeErrors.push(error.message) },
    writer: { close: () => Promise.reject(new Error('late close failure')) },
  })

  await sink.append(new Uint8Array([1, 2, 3, 4]))
  const result = await sink.finalize({ expectedSha1: null, expectedSize: 4, receivedBytes: 4 })
  await new Promise((resolve) => setImmediate(resolve))

  assert.deepEqual(result, { ok: true, code: 'done', computedSha1: null })
  assert.deepEqual(closeErrors, ['late close failure'])
})

test('createStreamingSink waits for writer close by default', async () => {
  const sink = await makeTestStreamingSink({
    fileName: 'ordinary.bin',
    mimeType: 'application/octet-stream',
    writer: { close: () => Promise.reject(new Error('close failed')) },
  })

  await sink.append(new Uint8Array([1, 2, 3, 4]))
  await assert.rejects(
    () => sink.finalize({ expectedSha1: null, expectedSize: 4, receivedBytes: 4 }),
    /close failed/,
  )
})

test('createStreamingSink aborts when SHA-1 validation fails', async () => {
  let abortReason = null
  const sink = await makeTestStreamingSink({
    digest: 'badbad',
    writer: { async abort(reason) { abortReason = reason } },
  })

  await sink.append(new Uint8Array([1, 2, 3, 4]))
  const result = await sink.finalize({ expectedSha1: 'abc123', expectedSize: 4, receivedBytes: 4 })

  assert.equal(abortReason, 'checksum-mismatch')
  assert.deepEqual(result, { ok: false, code: 'checksum-mismatch', computedSha1: 'badbad' })
})

test('createBlobSink does not call subtle.digest when no sha1 is expected', async () => {
  let digestCalls = 0
  const sink = await createBlobSink({
    fileName: 'archive.bin',
    mimeType: 'application/octet-stream',
    subtleDigest: async () => {
      digestCalls += 1
      return new Uint8Array([0xaa]).buffer
    },
    triggerBrowserSave: () => {},
  })

  await sink.append(new Uint8Array([1, 2, 3]))
  await sink.finalize({ expectedSha1: null, expectedSize: 3, receivedBytes: 3 })

  assert.equal(digestCalls, 0)
})

test('createBlobSink fails when SHA-1 validation does not match', async () => {
  let saveCalls = 0
  const sink = await createBlobSink({
    fileName: 'archive.bin',
    mimeType: 'application/octet-stream',
    subtleDigest: async () => new Uint8Array([0xaa]).buffer,
    triggerBrowserSave: () => {
      saveCalls += 1
    },
  })

  await sink.append(new Uint8Array([1, 2, 3]))
  const result = await sink.finalize({ expectedSha1: 'ffffffff', expectedSize: 3, receivedBytes: 3 })

  assert.equal(saveCalls, 0)
  assert.equal(result.ok, false)
  assert.equal(result.code, 'checksum-mismatch')
})

test('createBlobSink fails on size mismatch before saving', async () => {
  let saveCalls = 0
  const sink = await createBlobSink({
    fileName: 'archive.bin',
    mimeType: 'application/octet-stream',
    subtleDigest: async () => new Uint8Array([0xaa]).buffer,
    triggerBrowserSave: () => {
      saveCalls += 1
    },
  })

  await sink.append(new Uint8Array([1, 2, 3]))
  const result = await sink.finalize({ expectedSha1: null, expectedSize: 4, receivedBytes: 3 })

  assert.equal(saveCalls, 0)
  assert.deepEqual(result, { ok: false, code: 'size-mismatch' })
})

test('createBrowserStreamWriter validates the imported StreamSaver global and forwards mimeType', async (t) => {
  const originalStreamSaver = globalThis.streamSaver
  const writer = { label: 'writer' }
  let captured = null

  t.after(() => {
    if (typeof originalStreamSaver === 'undefined') {
      delete globalThis.streamSaver
      return
    }

    globalThis.streamSaver = originalStreamSaver
  })

  const result = await createBrowserStreamWriter('archive.bin', 'application/octet-stream', {
    importModule: async () => {
      globalThis.streamSaver = {
        mitm: null,
        createWriteStream(fileName, options) {
          captured = { fileName, options, mitm: this.mitm }
          return {
            getWriter() {
              return writer
            },
          }
        },
      }
    },
  })

  assert.equal(result, writer)
  assert.deepEqual(captured, {
    fileName: 'archive.bin',
    options: {
      size: undefined,
      mimeType: 'application/octet-stream',
      writableStrategy: undefined,
    },
    mitm: '/src/vendor/streamsaver-mitm.html',
  })
})

test('createSafariBrowserStreamWriter uses the Safari MITM path', async (t) => {
  const originalStreamSaver = globalThis.streamSaver
  const writer = { label: 'safari-writer' }
  let capturedMitm = null

  t.after(() => {
    if (typeof originalStreamSaver === 'undefined') {
      delete globalThis.streamSaver
      return
    }

    globalThis.streamSaver = originalStreamSaver
  })

  const result = await createSafariBrowserStreamWriter('archive.bin', 'application/octet-stream', {
    importModule: async () => {
      globalThis.streamSaver = {
        mitm: null,
        createWriteStream() {
          capturedMitm = this.mitm
          return {
            getWriter() {
              return writer
            },
          }
        },
      }
    },
  })

  assert.equal(result, writer)
  assert.equal(capturedMitm, '/src/vendor/streamsaver-safari-mitm.html')
})

test('createBrowserStreamWriter fails when the vendor module does not expose streamSaver', async (t) => {
  const originalStreamSaver = globalThis.streamSaver
  delete globalThis.streamSaver

  t.after(() => {
    if (typeof originalStreamSaver === 'undefined') {
      delete globalThis.streamSaver
      return
    }

    globalThis.streamSaver = originalStreamSaver
  })

  await assert.rejects(
    () => createBrowserStreamWriter('archive.bin', 'application/octet-stream', {
      importModule: async () => ({}),
    }),
    /StreamSaver failed to load/,
  )
})

test('createStreamingSink rejects appends exceeding expectedSize before hashing or writing', async () => {
  let hashCalls = 0
  let writeCalls = 0
  const sink = await makeTestStreamingSink({
    expectedSize: 4,
    createHasher: async () => ({
      update() { hashCalls += 1 },
      digest: () => 'abc123',
    }),
    writer: { async write() { writeCalls += 1 } },
  })

  await sink.append(new Uint8Array([1, 2, 3, 4]))
  await assert.rejects(() => sink.append(new Uint8Array([5])), /exceed advertised size/i)
  assert.equal(hashCalls, 1)
  assert.equal(writeCalls, 0)
})

test('createStreamingSinkFixed rejects appends exceeding expectedSize before buffering or writing', async () => {
  let writeCalls = 0
  const sink = await createStreamingSinkFixed({
    fileName: 'video.mov',
    mimeType: 'video/quicktime',
    tailBytes: 4,
    expectedSize: 3,
    createWriter: async () => ({
      async write() { writeCalls += 1 },
      async close() {},
      async abort() {},
    }),
    createHasher: async () => ({ update() {}, digest: () => 'abc123' }),
  })

  await sink.append(new Uint8Array([1, 2, 3]))
  assert.throws(() => sink.append(new Uint8Array([4])), /exceed advertised size/i)
  assert.equal(sink.bufferedTailSize(), 3)
  assert.equal(writeCalls, 0)
})

test('createBlobSink enforces expectedSize before retaining chunks and clears chunks on abort', async () => {
  let saveCalls = 0
  const sink = await createBlobSink({
    fileName: 'archive.bin',
    mimeType: 'application/octet-stream',
    expectedSize: 0,
    subtleDigest: async () => new Uint8Array([0xaa]).buffer,
    triggerBrowserSave: () => { saveCalls += 1 },
  })

  await assert.rejects(() => sink.append(new Uint8Array([1])), /exceed advertised size/i)
  assert.equal(saveCalls, 0)

  const sink2 = await createBlobSink({
    fileName: 'archive.bin',
    mimeType: 'application/octet-stream',
    expectedSize: 4,
    subtleDigest: async () => new Uint8Array([0xaa]).buffer,
    triggerBrowserSave: () => { saveCalls += 1 },
  })
  await sink2.append(new Uint8Array([1, 2]))
  await assert.rejects(() => sink2.append(new Uint8Array([3, 4, 5])), /exceed advertised size/i)
  await sink2.abort('size-exceeded')
  const result = await sink2.finalize({ expectedSha1: null, expectedSize: 0, receivedBytes: 0 })
  assert.equal(result.ok, true)
})
