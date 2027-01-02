// The agent may take this long between two messages of a download, and the browser
// to save a file that arrived in full.
const STALL_TIMEOUT_MS = 60_000

// Writes one file. Whatever ends it also settles the append or finalize that is
// running, since a file writer may never answer.
export async function createDownloadPipeline({
  header,
  sinkFactory,
  now = () => Date.now(),
  scheduleTimeout = (fn, ms) => setTimeout(fn, ms),
  clearScheduledTimeout = (id) => clearTimeout(id),
  onStateChange = () => {},
  onTerminalState = () => {},
}) {
  const sink = await sinkFactory(header)
  const startedAt = now()
  let lastActivityAt = startedAt
  let receivedBytes = 0
  let receivedChunkCount = 0
  let finished = false
  let completing = false
  let release = null // settles the running append or finalize
  let timeoutId = null

  // Re-armed when it fires instead of on every chunk, which costs less.
  const armTimeout = (delayMs) => {
    timeoutId = scheduleTimeout(() => {
      if (finished) return
      // A slow writer is not a stalled transfer.
      const remaining = release && !completing ? STALL_TIMEOUT_MS : STALL_TIMEOUT_MS - (now() - lastActivityAt)
      if (remaining > 0) armTimeout(remaining)
      // It may still be saved, for example once the user answers a dialog, so leave it be.
      else if (completing) end({ ok: false, code: 'save-timeout', statusClass: 'failed', statusText: '✗ The browser has not finished saving this file' })
      else fail('timeout', 'Transfer stalled before completion')
    }, delayMs)
  }

  const releasable = (promise) => new Promise((resolve, reject) => {
    release = resolve
    promise.then(resolve, reject)
  }).finally(() => {
    release = null
    lastActivityAt = now()
  })

  const progress = (phase) => onStateChange({ phase, receivedBytes, expectedBytes: header.size, receivedChunkCount })

  const end = (result) => {
    finished = true
    clearScheduledTimeout(timeoutId)
    onTerminalState({
      avgBytesPerSecond: computeAverageBytesPerSecond({ receivedBytes, startedAt, finishedAt: now() }),
      computedSha1: null,
      ...result,
    })
    release?.()
  }

  // Cleaning up can take forever too, so nothing waits for it.
  function fail(code, message) {
    // The whole file is here already, so it can still be saved.
    if (finished || (completing && code === 'disconnected')) return
    Promise.resolve().then(() => sink.abort(code)).catch(() => {})
    end({ ok: false, code, statusClass: 'failed', statusText: `✗ ${message}` })
  }

  armTimeout(STALL_TIMEOUT_MS)
  progress('downloading')

  return {
    append(bytes) {
      if (finished) return undefined
      receivedBytes += bytes.length
      receivedChunkCount += 1
      lastActivityAt = now()
      const appended = () => { if (!finished) progress('downloading') }
      const failed = (error) => fail('append-failed', buildOperationFailureMessage(error))
      try {
        const pending = sink.append(bytes)
        if (pending && typeof pending.then === 'function') return releasable(pending).then(appended, failed)
      } catch (error) {
        return failed(error)
      }
      return appended()
    },
    async complete({ expectedSize = header.size } = {}) {
      if (finished) return
      completing = true
      lastActivityAt = now()
      progress('verifying')
      try {
        const result = await releasable(sink.finalize({
          expectedSha1: header.sha1 || null,
          expectedSize,
          receivedBytes,
        }))
        if (!finished) end(mapFinalizeResult(result))
      } catch (error) {
        fail('finalize-failed', buildOperationFailureMessage(error))
      }
    },
    fail,
  }
}

function buildOperationFailureMessage(err) {
  const detail = err instanceof Error ? err.message : String(err)
  return detail ? `Download failed: ${detail}` : 'Download failed'
}

function mapFinalizeResult({ ok, code, computedSha1 = null }) {
  if (!ok) {
    const corrupted = code === 'checksum-mismatch'
    return { ok, code, computedSha1, statusClass: corrupted ? 'corrupted' : 'failed', statusText: corrupted ? '✗ corrupted' : '✗ failed' }
  }
  const intact = code === 'intact'
  return { ok, code, computedSha1, statusClass: intact ? 'verified' : 'done', statusText: intact ? '✓ intact' : '✓ done' }
}

function computeAverageBytesPerSecond({ receivedBytes, startedAt, finishedAt }) {
  const elapsedSeconds = Math.max(1, (finishedAt - startedAt) / 1000)
  return receivedBytes / elapsedSeconds
}
