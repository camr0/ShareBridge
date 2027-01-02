// Service Worker for streaming video through the DataChannel.
// Intercepts /media/{id} fetches and answers from bytes the page posts here.
//
// The agent sends one sequential stream at a time, but browsers read a video
// from several places: the index may be at the end of the file, and every seek
// starts somewhere new. So each received byte is stored at its absolute file
// offset, and a response only ever sends the exact bytes it promised. When a
// response needs bytes the agent is not about to send, the page is asked to
// restart the agent's stream there (media_range_request).
//
// Page messages:
//   {mediaId, freshPreview, generation, startOffset, size}  new preview
//   {mediaId, generation, startOffset}                      agent stream moved
//   {mediaId, generation, chunk}                            next bytes of that stream
//   {mediaId, generation, chunk: null}                      that stream reached EOF
//   {mediaId, seekFailed: true}                             the requested restart failed
//   {mediaId, closed: true}                                 preview closed
//   {mediaId, generation, reset: true}                      seek coming, from tabs older than v0.14.1

self.addEventListener('install', () => {
  self.skipWaiting()
})

self.addEventListener('activate', event => {
  event.waitUntil(self.clients.claim())
})

// A response this close behind the agent's stream waits for it. The agent can
// have this much queued already, so restarting it would not be faster.
const READ_AHEAD_BYTES = 5 * 1024 * 1024
// How long the agent's stream may serve nobody before a waiting response takes it over.
const IDLE_SOURCE_MS = 500

// Map of `${clientId}\0${mediaId}` -> entry
const entries = new Map()

function entryKey(clientId, mediaId) {
  return `${clientId ?? ''}\0${mediaId}`
}

function newEntry(clientId, mediaId) {
  return {
    clientId,
    mediaId,
    streams: new Set(),
    chunks: [],         // {start, data}, sorted by start, never overlapping
    totalSize: 0,       // 0 until known
    generation: 0,
    writeOffset: 0,     // where the agent's next byte goes
    ended: false,       // the agent's current stream reached EOF
    requestedOffset: null, // seek asked for but not started yet
    servedAt: 0,
    oldPage: false, // opened before v0.14.1: takes one offset after each reset
    seekAnnounced: false,
    seekTimer: null,
    debug: false,
  }
}

function ensureEntry(clientId, mediaId) {
  const key = entryKey(clientId, mediaId)
  let entry = entries.get(key)
  if (!entry) {
    entry = newEntry(clientId, mediaId)
    entries.set(key, entry)
  }
  return entry
}

function closeStreams(entry) {
  for (const stream of [...entry.streams]) closeStream(entry, stream)
}

function pruneStaleClientEntries(activeClientId) {
  if (!self.clients?.matchAll) return Promise.resolve()
  return Promise.resolve(self.clients.matchAll({ includeUncontrolled: true }))
    .then((clients) => {
      const liveClientIds = new Set()
      for (const client of clients) {
        if (client?.id) liveClientIds.add(client.id)
      }
      if (activeClientId) liveClientIds.add(activeClientId)
      for (const [key, staleEntry] of entries) {
        const sep = key.indexOf('\0')
        if (sep <= 0) continue
        const clientId = key.slice(0, sep)
        if (!liveClientIds.has(clientId)) {
          closeStreams(staleEntry)
          entries.delete(key)
        }
      }
    })
    .catch(() => {})
}

function postToPage(entry, message) {
  if (!entry.clientId || !self.clients?.get) return
  self.clients.get(entry.clientId)
    .then((client) => client?.postMessage(message))
    .catch(() => {})
}

function reportDebug(stage, entry, extra = {}) {
  if (!entry.debug) return
  postToPage(entry, {
    type: 'media_debug',
    stage,
    generation: entry.generation,
    ended: entry.ended,
    writeOffset: entry.writeOffset,
    requestedOffset: entry.requestedOffset,
    streamCount: entry.streams.size,
    ...extra,
  })
}

// --- byte store --------------------------------------------------------

// Index of the first chunk that starts after offset.
function chunkIndexAfter(entry, offset) {
  let low = 0
  let high = entry.chunks.length
  while (low < high) {
    const middle = (low + high) >> 1
    if (entry.chunks[middle].start <= offset) low = middle + 1
    else high = middle
  }
  return low
}

function readAt(entry, offset) {
  const chunk = entry.chunks[chunkIndexAfter(entry, offset) - 1]
  if (!chunk || offset >= chunk.start + chunk.data.byteLength) return null
  return chunk.data.subarray(offset - chunk.start)
}

// Store the agent's next bytes, skipping any part that is already stored.
function storeChunk(entry, data) {
  let start = entry.writeOffset
  const end = start + data.byteLength
  entry.writeOffset = end
  while (start < end) {
    const stored = readAt(entry, start)
    if (stored) {
      start += stored.byteLength
      continue
    }
    const index = chunkIndexAfter(entry, start)
    const gapEnd = Math.min(end, entry.chunks[index]?.start ?? end)
    const offset = start - (end - data.byteLength)
    entry.chunks.splice(index, 0, { start, data: data.subarray(offset, offset + gapEnd - start) })
    start = gapEnd
  }
}

// --- responses ---------------------------------------------------------

function sourceWillReach(entry, offset, readAhead = READ_AHEAD_BYTES) {
  const from = entry.requestedOffset ?? entry.writeOffset
  if (entry.requestedOffset === null && entry.ended) return false
  return offset >= from && offset - from <= readAhead
}

// Once a seek has failed, a response waits for the running stream however far ahead it is.
function sourceWillServe(entry, stream) {
  return sourceWillReach(entry, stream.position, stream.seekFailed ? Infinity : READ_AHEAD_BYTES)
}

function atSourceEnd(entry, stream) {
  return entry.ended && stream.position === entry.writeOffset
}

function requestSource(entry, offset) {
  // Without a total size the agent cannot seek, so wait for the sequential stream.
  if (!entry.totalSize || sourceWillReach(entry, offset)) return
  if (entry.oldPage) {
    if (!entry.seekAnnounced || entry.seekTimer) return
    entry.seekAnnounced = false
  }
  entry.requestedOffset = offset
  entry.servedAt = Date.now()
  // Tabs opened before this worker version only accept their current generation.
  postToPage(entry, {
    type: 'media_range_request', mediaId: entry.mediaId, generation: entry.generation, startOffset: offset,
  })
}

function waitingStreams(entry) {
  return [...entry.streams].filter((stream) => stream.wake &&
    !readAt(entry, stream.position) && !atSourceEnd(entry, stream))
}

// Point the agent's stream at the newest waiting response if it serves none of them.
function serveWaitingStreams(entry) {
  const waiting = waitingStreams(entry)
  if (!waiting.length || waiting.some((stream) => sourceWillServe(entry, stream))) return
  requestSource(entry, waiting[waiting.length - 1].position)
}

function closeStream(entry, stream) {
  entry.streams.delete(stream)
  try { stream.controller.close() } catch (_) {}
  stream.wake?.()
}

// Fail the responses nothing will serve now. The browser retries them or reports the error.
function failUnservedStreams(entry) {
  entry.requestedOffset = null
  for (const stream of waitingStreams(entry)) {
    stream.seekFailed = true
    if (sourceWillServe(entry, stream)) continue
    entry.streams.delete(stream)
    stream.controller.error(new Error('media range unavailable'))
    stream.wake()
  }
}

function wakeStreams(entry) {
  for (const stream of entry.streams) stream.wake?.()
}

function createStream(entry, position, end) {
  const stream = { controller: null, position, end, wake: null, seekFailed: false }
  const readable = new ReadableStream({
    start(controller) {
      stream.controller = controller
    },
    async pull(controller) {
      // Resolving without enqueuing would end the pull for good, so keep
      // waiting here until there are bytes or the response is over.
      let waited = false
      while (entry.streams.has(stream)) {
        if (stream.end !== null && stream.position >= stream.end) {
          closeStream(entry, stream)
          return
        }
        let data = readAt(entry, stream.position)
        if (data) {
          if (stream.end !== null) data = data.subarray(0, stream.end - stream.position)
          stream.position += data.byteLength
          if (waited) entry.servedAt = Date.now()
          controller.enqueue(data)
          return
        }
        if (atSourceEnd(entry, stream)) {
          closeStream(entry, stream)
          return
        }
        if (!waited) requestSource(entry, stream.position)
        waited = true
        await new Promise((resolve) => { stream.wake = resolve })
        stream.wake = null
      }
    },
    cancel() {
      entry.streams.delete(stream)
      stream.wake?.()
      serveWaitingStreams(entry)
    },
  })
  entry.streams.add(stream)
  return readable
}

function parseRangeHeader(rangeHeader) {
  if (!rangeHeader) return null
  const match = rangeHeader.match(/bytes=(\d+)-(\d+)?/)
  if (!match) return null

  return {
    start: parseInt(match[1], 10) || 0,
    end: match[2] !== undefined ? (parseInt(match[2], 10) || 0) : null,
  }
}

// --- event listeners -------------------------------------------------

self.addEventListener('fetch', event => {
  const url = new URL(event.request.url)
  const match = url.pathname.match(/^\/media\/([^/]+)$/)
  if (!match) return
  const entry = ensureEntry(event.clientId, match[1])
  const range = parseRangeHeader(event.request.headers.get('range'))
  reportDebug('fetch', entry, { range: event.request.headers.get('range') })

  const headers = {
    'Content-Type': 'video/mp4',
    'Cache-Control': 'no-store',
  }
  const start = range?.start ?? 0
  let end = range?.end != null ? range.end + 1 : null // exclusive
  let status = 200
  if (entry.totalSize > 0) {
    end = Math.min(end ?? entry.totalSize, entry.totalSize)
    if (range && start >= end) {
      event.respondWith(new Response(null, {
        status: 416,
        headers: { 'Content-Range': `bytes */${entry.totalSize}`, 'Cache-Control': 'no-store' },
      }))
      return
    }
    headers['Accept-Ranges'] = 'bytes'
    if (range) {
      status = 206
      headers['Content-Range'] = `bytes ${start}-${end - 1}/${entry.totalSize}`
    }
  } else if (end !== null && end <= start) {
    end = null
  }
  // Safari requires Content-Length on a 206.
  if (end !== null) headers['Content-Length'] = String(end - start)

  event.respondWith(new Response(createStream(entry, start, end), { status, headers }))
})

self.addEventListener('message', event => {
  if (event.data === 'ping') return

  const { mediaId, chunk, size, generation, startOffset, freshPreview, reset, seekFailed, closed, debug } = event.data
  if (!mediaId) return
  const clientId = event.source?.id

  if (closed) {
    const key = entryKey(clientId, mediaId)
    const entry = entries.get(key)
    if (entry) closeStreams(entry)
    entries.delete(key)
    return
  }

  const entry = ensureEntry(clientId, mediaId)
  entry.debug = entry.debug || debug === true

  // A Service Worker can outlive the page that abandoned this media stream, so
  // a new preview must not inherit its bytes.
  if (freshPreview === true) {
    closeStreams(entry)
    Object.assign(entry, newEntry(clientId, mediaId), {
      debug: entry.debug,
      totalSize: size > 0 ? size : 0,
      generation: generation ?? 0,
      writeOffset: startOffset ?? 0,
    })
    event.waitUntil?.(pruneStaleClientEntries(clientId))
    return
  }

  if (seekFailed) {
    failUnservedStreams(entry)
    return
  }

  // Tabs opened before this worker version send the size on its own.
  if (size > 0 && !entry.totalSize) {
    entry.totalSize = size
    entry.oldPage = true
    return
  }

  // Those tabs announce each seek and drop the running stream. The seek's own fetch
  // can follow, so give it a moment. At 300 ms the page seeks to an estimate instead.
  if (reset) {
    if (generation <= entry.generation) return
    Object.assign(entry, { generation, writeOffset: Infinity, ended: false, requestedOffset: null, seekAnnounced: true })
    clearTimeout(entry.seekTimer)
    entry.seekTimer = setTimeout(() => {
      entry.seekTimer = null
      serveWaitingStreams(entry)
    }, 150)
    return
  }

  if (startOffset !== undefined) {
    if (generation < entry.generation) return
    entry.generation = generation
    entry.writeOffset = startOffset
    entry.ended = false
    if (entry.requestedOffset === startOffset || entry.oldPage) entry.requestedOffset = null
    entry.seekAnnounced = false
    for (const stream of entry.streams) stream.seekFailed = false
    entry.servedAt = Date.now()
    reportDebug('source-moved', entry)
    return
  }

  // Those tabs end a stream without a generation. It can only be the one there is
  // if the size is unknown, as the page cannot seek then.
  const endsOnlyStream = chunk === null && generation === undefined && !entry.totalSize
  if (chunk === undefined || ((generation ?? 0) !== entry.generation && !endsOnlyStream)) return

  if (chunk === null) {
    entry.ended = true
    // Immich may not report a size. Once everything arrived, later reads can seek.
    if (!entry.totalSize) entry.totalSize = entry.writeOffset
    reportDebug('source-ended', entry)
    wakeStreams(entry)
    serveWaitingStreams(entry)
    return
  }

  storeChunk(entry, chunk)
  wakeStreams(entry)
  if (Date.now() - entry.servedAt > IDLE_SOURCE_MS) serveWaitingStreams(entry)
})
