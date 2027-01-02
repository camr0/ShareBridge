export const DEFAULT_MAX_PENDING_GAP = 1024
export const DEFAULT_MAX_BUFFERED_BYTES = 33 * 1024 * 1024

export function createBulkReorderBuffer({
  operationId,
  onChunk,
  onAck,
  ackChunkInterval = 8,
  ackByteInterval = 512 * 1024,
  ackIntervalMs = 15,
  maxPendingGap = DEFAULT_MAX_PENDING_GAP,
  maxBufferedBytes = DEFAULT_MAX_BUFFERED_BYTES,
} = {}) {
  if (typeof onChunk !== 'function') {
    throw new TypeError('onChunk must be a function')
  }

  const pending = new Map()
  let nextIndex = 0
  let uniqueBytes = 0
  let bufferedBytes = 0
  let peakBufferedBytes = 0
  let lastAckedIndex = 0
  let lastAckedBytes = 0
  let ackTimer = null
  let deliveryChain = null
  let deliveryError = null
  let closed = false
  let closeError = null
  const waiters = []

  function stopAckTimer() {
    if (ackTimer !== null) {
      clearInterval(ackTimer)
      ackTimer = null
    }
  }

  function emitAck() {
    if (closed) return
    lastAckedIndex = nextIndex
    lastAckedBytes = uniqueBytes
    if (typeof onAck === 'function') {
      onAck(nextIndex, uniqueBytes)
    }
  }

  function ensureAckTimer() {
    if (closed || ackTimer !== null || !onAck) return
    if (!Number.isFinite(ackIntervalMs) || ackIntervalMs <= 0) return
    ackTimer = setInterval(() => {
      if (closed) {
        stopAckTimer()
        return
      }
      if (nextIndex !== lastAckedIndex || uniqueBytes !== lastAckedBytes) {
        emitAck()
      }
    }, ackIntervalMs)
    ackTimer.unref?.()
  }

  function maybeSendAck() {
    if (closed || !onAck) return
    const indexDelta = nextIndex - lastAckedIndex
    const byteDelta = uniqueBytes - lastAckedBytes
    if (indexDelta >= ackChunkInterval || byteDelta >= ackByteInterval) {
      emitAck()
    }
  }

  function rejectWaiters(err) {
    while (waiters.length > 0) {
      const waiter = waiters.shift()
      waiter.reject(err)
    }
  }

  function settleWaiter(waiter) {
    if (nextIndex !== lastAckedIndex || uniqueBytes !== lastAckedBytes) {
      emitAck()
    }
    stopAckTimer()
    if (!deliveryChain) {
      if (deliveryError) waiter.reject(deliveryError)
      else if (closed) waiter.reject(closeError)
      else waiter.resolve()
      return
    }
    const chain = deliveryChain
    chain.then(() => {
      if (deliveryError) waiter.reject(deliveryError)
      else if (closed) waiter.reject(closeError)
      else waiter.resolve()
    })
  }

  function maybeResolveWaiters() {
    if (waiters.length === 0) return
    for (let i = waiters.length - 1; i >= 0; i -= 1) {
      if (nextIndex >= waiters[i].totalChunks) {
        const [waiter] = waiters.splice(i, 1)
        settleWaiter(waiter)
      }
    }
  }

  function deliverChunk(chunk) {
    if (deliveryChain) {
      const next = deliveryChain.then(() => {
        if (closed || deliveryError) return undefined
        return onChunk(chunk)
      })
      const tracked = next.then(
        () => {},
        (err) => {
          if (!deliveryError) deliveryError = err
          rejectWaiters(err)
        },
      ).finally(() => {
        if (deliveryChain === tracked) deliveryChain = null
      })
      deliveryChain = tracked
      return next
    }
    const result = onChunk(chunk)
    if (result && typeof result.then === 'function') {
      const tracked = Promise.resolve(result).then(
        () => {},
        (err) => {
          if (!deliveryError) deliveryError = err
          rejectWaiters(err)
        },
      ).finally(() => {
        if (deliveryChain === tracked) deliveryChain = null
      })
      deliveryChain = tracked
      return result
    }
    return undefined
  }

  function push(chunkIndex, payload) {
    if (!Number.isSafeInteger(chunkIndex) || chunkIndex < 0) {
      throw new RangeError('chunkIndex must be a non-negative safe integer')
    }
    if (closed || deliveryError) return undefined
    if (chunkIndex < nextIndex) {
      // The previous cumulative ACK may have been lost with a closing stripe.
      // A hedged retry must confirm progress even after the last chunk.
      emitAck()
      return undefined
    }
    if (pending.has(chunkIndex)) {
      return undefined
    }

    ensureAckTimer()
    uniqueBytes += payload.byteLength

    // Zero-allocation sync fast path when chunks arrive in order and nothing is buffered.
    if (chunkIndex === nextIndex && pending.size === 0) {
      nextIndex += 1
      const result = deliverChunk(payload)
      maybeSendAck()
      maybeResolveWaiters()
      return result
    }

    let lastResult
    if (chunkIndex === nextIndex) {
      nextIndex += 1
      lastResult = deliverChunk(payload)
    } else {
      const gap = chunkIndex - nextIndex
      if (gap > maxPendingGap) {
        const err = new RangeError(`out-of-order chunk gap ${gap} exceeds maximum ${maxPendingGap}`)
        terminate(err)
        throw err
      }
      if (bufferedBytes + payload.byteLength > maxBufferedBytes) {
        const err = new RangeError(`reorder buffer bytes ${bufferedBytes + payload.byteLength} exceeds maximum ${maxBufferedBytes}`)
        terminate(err)
        throw err
      }
      pending.set(chunkIndex, payload)
      bufferedBytes += payload.byteLength
      if (bufferedBytes > peakBufferedBytes) {
        peakBufferedBytes = bufferedBytes
      }
    }

    while (pending.has(nextIndex)) {
      const nextPayload = pending.get(nextIndex)
      pending.delete(nextIndex)
      bufferedBytes -= nextPayload.byteLength
      nextIndex += 1
      const res = deliverChunk(nextPayload)
      if (res !== undefined) lastResult = res
    }

    maybeSendAck()
    maybeResolveWaiters()
    return lastResult
  }

  function waitForTotalChunks(totalChunks) {
    if (!Number.isSafeInteger(totalChunks) || totalChunks < 0) {
      return Promise.reject(new RangeError('totalChunks must be a non-negative safe integer'))
    }
    if (deliveryError) return Promise.reject(deliveryError)
    if (closed) return Promise.reject(closeError || new Error('bulk reorder buffer closed'))
    if (nextIndex >= totalChunks) {
      if (nextIndex !== lastAckedIndex || uniqueBytes !== lastAckedBytes) {
        emitAck()
      }
      stopAckTimer()
      if (!deliveryChain) return Promise.resolve()
      return deliveryChain.then(() => {
        if (deliveryError) throw deliveryError
        if (closed) throw closeError || new Error('bulk reorder buffer closed')
      })
    }
    return new Promise((resolve, reject) => {
      waiters.push({ totalChunks, resolve, reject })
    })
  }

  function terminate(err) {
    if (closed) return
    closed = true
    closeError = err instanceof Error ? err : new Error(err ? String(err) : 'bulk reorder buffer closed')
    stopAckTimer()
    pending.clear()
    bufferedBytes = 0
    rejectWaiters(closeError)
  }

  function getStats() {
    return {
      nextIndex,
      uniqueBytes,
      bufferedBytes,
      peakBufferedBytes,
      pendingCount: pending.size,
    }
  }

  return {
    operationId,
    push,
    waitForTotalChunks,
    close: terminate,
    abort: terminate,
    getStats,
  }
}
