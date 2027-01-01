const STALL_TIMEOUT_MS = 60_000

export async function createDownloadPipeline({
  header,
  sinkFactory,
  now = () => Date.now(),
  scheduleTimeout = (fn, ms) => setTimeout(fn, ms),
  clearScheduledTimeout = (id) => clearTimeout(id),
  onStateChange = () => {},
  onTerminalState = () => {},
}) {
  if (!Number.isSafeInteger(header.size) || header.size < 0) throw new RangeError('invalid download size')
  // Album archives are generated on demand. Only the end frame has their exact size.
  const streamedArchive = header.batch_id && header.size === 0
  const sink = await sinkFactory(header)
  const startedAt = now()
  let lastActivityAt = startedAt
  let receivedBytes = 0
  let receivedChunkCount = 0
  let finished = false
  let timeoutId = null

  // Re-arm lazily when the timer fires instead of churning clearTimeout+setTimeout on every chunk.
  const armTimeout = (delayMs) => {
    if (finished) {
      return
    }
    if (timeoutId) {
      clearScheduledTimeout(timeoutId)
    }
    timeoutId = scheduleTimeout(() => {
      timeoutId = null
      if (finished) {
        return
      }
      const remaining = STALL_TIMEOUT_MS - (now() - lastActivityAt)
      if (remaining > 0) {
        armTimeout(remaining)
        return
      }
      void fail('timeout', 'Transfer stalled before completion')
    }, delayMs)
  }

  armTimeout(STALL_TIMEOUT_MS)
  onStateChange({
    phase: 'downloading',
    receivedBytes,
    expectedBytes: header.size,
    receivedChunkCount,
  })

  return {
    append(bytes) {
      if (finished) {
        return
      }

      if (!streamedArchive && bytes.byteLength > header.size - receivedBytes) {
        return fail('size-mismatch', 'Download exceeded advertised size')
      }
      receivedBytes += bytes.byteLength
      receivedChunkCount += 1
      lastActivityAt = now()
      let appendResult
      try {
        appendResult = sink.append(bytes)
      } catch (err) {
        return fail('append-failed', buildOperationFailureMessage(err))
      }
      if (appendResult && typeof appendResult.then === 'function') {
        return appendResult.then(
          () => {
            if (finished) {
              return { ok: false, code: 'already-finished' }
            }
            onStateChange(buildProgressState('downloading', { header, receivedBytes, receivedChunkCount }))
          },
          (err) => fail('append-failed', buildOperationFailureMessage(err)),
        )
      }
      if (finished) {
        return { ok: false, code: 'already-finished' }
      }

      onStateChange(buildProgressState('downloading', { header, receivedBytes, receivedChunkCount }))
    },
    async complete({ expectedSize = header.size } = {}) {
      if (finished) {
        return { ok: false, code: 'already-finished' }
      }

      finished = true
      if (timeoutId) {
        clearScheduledTimeout(timeoutId)
      }

      onStateChange(buildProgressState('verifying', { header, receivedBytes, receivedChunkCount }))

      let result
      try {
        result = await sink.finalize({
          expectedSha1: header.sha1 || null,
          expectedSize,
          receivedBytes,
        })
      } catch (err) {
        return abortAndEmitFailure('finalize-failed', buildOperationFailureMessage(err))
      }
      const terminal = mapFinalizeResult({
        result,
        receivedBytes,
        startedAt,
        finishedAt: now(),
      })

      onTerminalState(terminal)
      return terminal
    },
    async fail(code, message) {
      return fail(code, message)
    },
    async failForDisconnect() {
      return fail('disconnected', 'Connection closed before completion')
    },
  }

  async function fail(code, message) {
    if (finished) {
      return { ok: false, code: 'already-finished' }
    }

    finished = true
    return abortAndEmitFailure(code, message)
  }

  async function abortAndEmitFailure(code, message) {
    if (timeoutId) {
      clearScheduledTimeout(timeoutId)
      timeoutId = null
    }

    try {
      await sink.abort(code)
    } catch {}
    const terminal = {
      ok: false,
      code,
      statusClass: 'failed',
      statusText: `✗ ${message}`,
      avgBytesPerSecond: computeAverageBytesPerSecond({
        receivedBytes,
        startedAt,
        finishedAt: now(),
      }),
      computedSha1: null,
    }
    onTerminalState(terminal)
    return terminal
  }
}

function buildProgressState(phase, { header, receivedBytes, receivedChunkCount }) {
  return {
    phase,
    receivedBytes,
    expectedBytes: header.size,
    receivedChunkCount,
  }
}

function buildOperationFailureMessage(err) {
  const detail = err instanceof Error ? err.message : String(err)
  return detail ? `Download failed: ${detail}` : 'Download failed'
}

function mapFinalizeResult({ result, receivedBytes, startedAt, finishedAt }) {
  const avgBytesPerSecond = computeAverageBytesPerSecond({
    receivedBytes,
    startedAt,
    finishedAt,
  })

  if (!result.ok) {
    return {
      ok: false,
      code: result.code,
      statusClass: result.code === 'checksum-mismatch' ? 'corrupted' : 'failed',
      statusText: result.code === 'checksum-mismatch' ? '✗ corrupted' : '✗ failed',
      avgBytesPerSecond,
      computedSha1: result.computedSha1 || null,
    }
  }

  return {
    ok: true,
    code: result.code,
    statusClass: result.code === 'intact' ? 'verified' : 'done',
    statusText: result.code === 'intact' ? '✓ intact' : '✓ done',
    avgBytesPerSecond,
    computedSha1: result.computedSha1 || null,
  }
}

function computeAverageBytesPerSecond({ receivedBytes, startedAt, finishedAt }) {
  const elapsedSeconds = Math.max(1, (finishedAt - startedAt) / 1000)
  return receivedBytes / elapsedSeconds
}
