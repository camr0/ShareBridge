import { createDownloadPipeline } from './downloadPipeline.js'

// Runs one download at a time over the bulk channel. Everything about it arrives
// there in order: a header, the bytes, an end, and for an album the next part.
//
// A download that ends early sends cancel, which frees its place under the share's
// download limit. The agent counts it by itself once all of it was sent.
export function createDownloads({ send, nextRequestId, getSupport, createSink, view, createPipeline = createDownloadPipeline }) {
  let current = null // { requestId, isAlbum, header, pipeline }
  let receiving = null // the pipeline that gets the next bytes, null to drop them
  let listRequestId = ''
  let stopped = false

  function request(message, { isAlbum = false } = {}) {
    if (stopped || current) return false
    const download = { requestId: nextRequestId(), isAlbum, header: null, pipeline: null }
    download.ended = new Promise((resolve) => { download.settle = resolve })
    current = download
    send({ ...message, request_id: download.requestId })
    return current === download // sending may find the connection gone
  }

  function list(path) {
    listRequestId = nextRequestId()
    send({ type: 'list_request', path, request_id: listRequestId })
  }

  // The returned promise holds back the next message until the file writer keeps up.
  function handleMessage(data) {
    if (typeof data !== 'string') return receiving?.append(data)
    const message = JSON.parse(data)
    if (message.type === 'file_header') receiving = null
    if (message.request_id === listRequestId) {
      if (message.type === 'file_list') view.list(message.files)
      else view.error(message.message)
      return undefined
    }
    if (!current || message.request_id !== current.requestId) return undefined // cancelled earlier
    switch (message.type) {
      case 'file_header':
        // Setting up a file writer may never answer, so the end settles this too.
        return Promise.race([startPart(current, message), current.ended])
      case 'end':
        return current.pipeline?.complete({ expectedSize: current.isAlbum ? message.bytes_sent : undefined })
      case 'error':
        return fail(current, 'transfer-error', message.message)
      default:
        return undefined
    }
  }

  async function startPart(download, header) {
    download.header = header
    view.started(header)
    try {
      const support = await getSupport(header)
      if (current !== download) return
      view.warn(support.warning)
      if (support.mode === 'fail') {
        fail(download, 'unsupported', 'experimental download unavailable')
        return
      }
      const pipeline = await createPipeline({
        header,
        sinkFactory: () => createSink(header, support),
        onStateChange: (state) => { if (current === download) view.progress(header, state) },
        onTerminalState: (result) => endPart(download, result),
      })
      if (current !== download) {
        pipeline.fail('cancelled', 'Cancelled')
        return
      }
      download.pipeline = receiving = pipeline
    } catch (error) {
      console.error('[sharebridge] download could not start:', error)
      fail(download, 'init-failed', 'failed')
    }
  }

  function fail(download, code, message) {
    if (download.pipeline) download.pipeline.fail(code, message)
    else endPart(download, { ok: false, code, message, statusClass: 'failed', statusText: `✗ ${message}`, avgBytesPerSecond: 0, computedSha1: null })
  }

  function endPart(download, result) {
    if (current !== download) return
    const { header, isAlbum } = download
    const isLast = !isAlbum || header?.part_index === header?.part_count
    download.pipeline = receiving = null
    if (result.ok && !isLast && !stopped) {
      view.ended(header, result, { isAlbum, isLast })
      return
    }
    current = null
    download.settle()
    if (!result.ok || !isLast) send({ type: 'cancel', request_id: download.requestId })
    view.ended(header, result.ok && !isLast ? { ...result, ok: false } : result, { isAlbum, isLast })
  }

  return {
    request,
    list,
    handleMessage,
    get busy() { return current !== null },
    // The connection is gone. A file that arrived in full is still saved.
    stop() {
      stopped = true
      if (current) fail(current, 'disconnected', 'Connection closed before completion')
    },
  }
}
