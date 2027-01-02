import { createVideoBufferWarningMonitor } from './videoBufferWarning.js'

const MAX_PRELOADS = 2
const SEEK_RETRIES = 2
const SEEK_RETRY_MS = 1000
// Lets the worker learn the size before the player asks for its first range.
const PLAYER_DELAY_MS = 100

const isVideo = (mimeType) => Boolean(mimeType?.startsWith('video/'))

// Shows photos and videos over the media channel. The agent sends one at a time,
// and a new request replaces the one before. Video bytes go to sw.js, which
// serves the player and asks for another offset when it needs one.
export function createPreviews({ send, nextRequestId, gallery, workerReady, postToWorker, onError, showWarning, hideWarning }) {
  let image = null // { requestId, id, mimeType, chunks } while it loads
  let video = null // { requestId, id, started, seek, offset, queuedOffset, retries, broken } while it is open
  let receive = null // takes the next bytes, null to drop them
  let preloads = []

  function request(id, { priority = 'active', mimeType = '' } = {}) {
    if (image?.id === id || video?.id === id) return
    if (priority !== 'active') {
      if (!preloads.includes(id)) preloads.push(id)
      while (preloads.length > MAX_PRELOADS) gallery.forgetPreview(preloads.shift())
      loadNext()
      return
    }
    preloads = preloads.filter((preload) => preload !== id)
    if (image) {
      // The agent drops it for the new one. The gallery may ask for it again sooner.
      preloads.unshift(image.id)
      gallery.forgetPreview(image.id)
      image = receive = null
      if (preloads.length > MAX_PRELOADS) gallery.forgetPreview(preloads.pop())
    }
    closeVideo()
    if (isVideo(mimeType)) openVideo(id)
    else loadImage(id)
  }

  function loadImage(id) {
    image = { requestId: nextRequestId(), id, mimeType: '', chunks: [] }
    send({ type: 'asset_preview_request', id, quality: 'preview', request_id: image.requestId })
  }

  function openVideo(id) {
    video = { requestId: null, id, started: false, seek: null, offset: 0, queuedOffset: null, retries: 0, broken: '' }
    const opened = video
    const ask = () => {
      if (video !== opened) return
      video.requestId = nextRequestId()
      send({ type: 'asset_preview_request', id, quality: 'video', request_id: video.requestId })
    }
    // On a first visit the worker may still be starting, and bytes sent before then are lost.
    const starting = workerReady()
    if (starting) starting.then(ask, (error) => { if (video === opened) failVideo(error.message) })
    else ask()
  }

  // A preload would take the media channel from an open video, so it waits.
  function loadNext() {
    if (!image && !video && preloads.length > 0) loadImage(preloads.shift())
  }

  function handleMessage(data) {
    if (typeof data !== 'string') {
      receive?.(data)
      return
    }
    const message = JSON.parse(data)
    // Bytes belong to the newest header. A refused seek leaves the running stream alone.
    if (message.type === 'asset_preview_header') receive = null
    if (image && message.request_id === image.requestId) handleImage(message)
    else if (video && message.request_id === video.requestId) handleVideo(message)
    else if (video?.seek && message.request_id === video.seek) handleSeek(message)
  }

  function handleImage(message) {
    const { id, chunks } = image
    if (message.type === 'asset_preview_header') {
      image.mimeType = message.mimeType || 'image/jpeg'
      receive = (chunk) => chunks.push(chunk)
      return
    }
    const { mimeType } = image
    image = null
    if (message.type === 'end') {
      gallery.handlePreviewData(id, new Blob(chunks), mimeType)
    } else {
      gallery.forgetPreview(id)
      onError(message.message)
    }
    loadNext()
  }

  function handleVideo(message) {
    if (message.type === 'asset_preview_header') {
      video.started = true
      postToWorker({ mediaId: video.id, freshPreview: true, size: message.size, startOffset: 0 })
      receiveVideo()
      const opened = video
      setTimeout(() => showPlayer(opened), PLAYER_DELAY_MS)
    } else if (message.type === 'end') {
      postToWorker({ mediaId: video.id, chunk: null })
    } else if (video.seek || video.retryTimer) {
      video.broken = message.message // the seek may still bring new bytes
    } else {
      failVideo(message.message)
    }
  }

  function failVideo(reason) {
    closeVideo()
    onError(reason)
    loadNext()
  }

  function receiveVideo() {
    const { id } = video
    receive = (chunk) => postToWorker({ mediaId: id, chunk })
  }

  function showPlayer(opened) {
    if (video !== opened) return
    gallery.handlePreviewData(opened.id, null, 'video/mp4')
    const player = document.querySelector('video.lg-video')
    if (!player) return
    opened.player = player
    opened.monitor = createVideoBufferWarningMonitor({
      video: player,
      showWarning: () => showWarning(player),
      hideWarning: () => hideWarning(player),
    })
  }

  // The worker needs bytes the agent is not about to send.
  function seek({ mediaId, startOffset }) {
    if (!video?.started || video.id !== mediaId) return
    // One at a time. Of those asked for meanwhile only the newest matters.
    if (video.seek) {
      video.queuedOffset = startOffset
      return
    }
    clearTimeout(video.retryTimer)
    video.retryTimer = null
    if (video.offset !== startOffset) video.retries = 0
    video.offset = startOffset
    video.queuedOffset = null
    video.seek = nextRequestId()
    send({
      type: 'asset_preview_seek', id: video.id, quality: 'video', start_offset: startOffset, request_id: video.seek,
    })
  }

  function handleSeek(message) {
    const { id, queuedOffset } = video
    const requestId = video.seek
    video.seek = null
    if (message.type === 'asset_preview_header') {
      video.requestId = requestId
      video.broken = ''
      postToWorker({ mediaId: id, startOffset: message.byte_offset })
      receiveVideo()
    }
    if (queuedOffset !== null) seek({ mediaId: id, startOffset: queuedOffset })
    else if (message.type === 'error') retrySeek()
  }

  // Chrome gives up on a video after one failed response, so retry before failing it.
  // The agent keeps its current stream meanwhile.
  function retrySeek() {
    const { id, offset } = video
    if (video.retries < SEEK_RETRIES) {
      video.retries += 1
      video.retryTimer = setTimeout(() => seek({ mediaId: id, startOffset: offset }), SEEK_RETRY_MS)
      return
    }
    video.retries = 0
    // Without the old stream there is nothing left for the player to wait for.
    if (video.broken) failVideo(video.broken)
    else postToWorker({ mediaId: id, seekFailed: true })
  }

  function closeVideo() {
    if (!video) return
    const { id, requestId, seek: pendingSeek, retryTimer, monitor, player } = video
    video = receive = null
    clearTimeout(retryTimer)
    for (const open of [requestId, pendingSeek]) {
      if (open) send({ type: 'cancel', request_id: open })
    }
    monitor?.destroy()
    if (player) hideWarning(player)
    postToWorker({ mediaId: id, closed: true })
    gallery.forgetPreview(id)
  }

  return {
    request,
    handleMessage,
    seek,
    close(id) {
      if (video?.id !== id) return
      closeVideo()
      loadNext()
    },
    // The connection is gone.
    stop() {
      image = receive = null
      preloads = []
      closeVideo()
    },
  }
}
