export const WT_BULK_STREAM_KIND = 0x14
export const WT_BULK_STREAM_VERSION = 0x01
export const WT_BULK_HEADER_BYTES = 10

function createNoopClient() {
  return {
    ready: false,
    isReady: () => false,
    close: () => {},
  }
}

function decodeBase64(b64) {
  if (typeof b64 !== 'string' || b64.length === 0) return null
  try {
    if (typeof atob === 'function') {
      const bin = atob(b64)
      const out = new Uint8Array(bin.length)
      for (let i = 0; i < bin.length; i += 1) {
        out[i] = bin.charCodeAt(i)
      }
      return out
    }
    if (typeof Buffer !== 'undefined') {
      const buf = Buffer.from(b64, 'base64')
      return new Uint8Array(buf.buffer, buf.byteOffset, buf.byteLength)
    }
  } catch {
    return null
  }
  return null
}

function decodeHex32(hex) {
  if (typeof hex !== 'string' || hex.length !== 64 || !/^[0-9a-fA-F]{64}$/.test(hex)) {
    return null
  }
  const out = new Uint8Array(32)
  for (let i = 0; i < 32; i += 1) {
    out[i] = parseInt(hex.slice(i * 2, i * 2 + 2), 16)
  }
  return out
}

function toUint8Array(value) {
  if (value instanceof Uint8Array) return value
  if (ArrayBuffer.isView(value)) {
    return new Uint8Array(value.buffer, value.byteOffset, value.byteLength)
  }
  return new Uint8Array(value)
}

function decodeWTOperationId(data) {
  const hi = ((data[2] << 24) | (data[3] << 16) | (data[4] << 8) | data[5]) >>> 0
  const lo = ((data[6] << 24) | (data[7] << 16) | (data[8] << 8) | data[9]) >>> 0
  if (hi === 0 && lo === 0) {
    throw new Error('webtransport bulk stream operation id must be nonzero')
  }
  return ((BigInt(hi) << 32n) | BigInt(lo)).toString(10)
}

function parseWTBulkHeader(data) {
  if (data[0] !== WT_BULK_STREAM_KIND) {
    throw new Error(`unexpected webtransport stream kind: 0x${(data[0] ?? 0).toString(16).padStart(2, '0')}`)
  }
  if (data[1] !== WT_BULK_STREAM_VERSION) {
    throw new Error(`unsupported webtransport stream version: ${data[1]}`)
  }
  return decodeWTOperationId(data)
}

function safeCloseWT(wt) {
  if (!wt) return
  try {
    wt.close?.()
  } catch {
    // Best-effort transport close.
  }
}

export function createDirectWebTransportClient({
  offer,
  onStreamChunk,
  onStreamEnd,
  onStreamError,
  onReady,
  onClose,
  timeoutMs = 2000,
  WebTransportCtor = globalThis.WebTransport,
} = {}) {
  if (
    typeof WebTransportCtor !== 'function' ||
    !offer ||
    !Array.isArray(offer.urls) ||
    offer.urls.length === 0 ||
    !offer.cert_sha256 ||
    !offer.token
  ) {
    return createNoopClient()
  }

  const urls = offer.urls.filter((url) => typeof url === 'string' && url.length > 0)
  if (urls.length === 0) {
    return createNoopClient()
  }

  const certHashBytes = decodeBase64(offer.cert_sha256)
  if (!certHashBytes || certHashBytes.byteLength !== 32) {
    return createNoopClient()
  }

  const tokenBytes = decodeHex32(offer.token)
  if (!tokenBytes) {
    return createNoopClient()
  }

  const probes = new Set()
  const activeStreamReaders = new Set()
  let winner = null
  let activeWT = null
  let incomingReader = null
  let probeTimer = null
  let probeDone = false
  let connected = false
  let closed = false
  let closeNotified = false
  let remaining = urls.length

  function notifyCloseOnce() {
    if (closeNotified) return
    closeNotified = true
    try {
      onClose?.()
    } catch {
      // Best-effort close callback.
    }
  }

  function clearProbeTimer() {
    if (probeTimer !== null) {
      clearTimeout(probeTimer)
      probeTimer = null
    }
  }

  function closeAllProbes(except = null) {
    for (const wt of probes) {
      if (wt !== except) {
        safeCloseWT(wt)
      }
    }
    probes.clear()
  }

  function handleTransportClosed(wt) {
    if (closed) return
    if (activeWT !== wt) return
    activeWT = null
    winner = null
    connected = false
    notifyCloseOnce()
  }

  async function readSingleIncomingStream(stream) {
    let reader
    try {
      reader = stream.getReader()
    } catch (err) {
      if (!closed) onStreamError?.(null, err)
      return
    }

    activeStreamReaders.add(reader)
    const headerBuf = new Uint8Array(WT_BULK_HEADER_BYTES)
    let headerOffset = 0
    let operationId = null

    try {
      while (!closed) {
        const { value, done } = await reader.read()
        if (done || closed) break
        if (!value) continue

        const bytes = toUint8Array(value)
        if (bytes.byteLength === 0) continue

        let payload = null
        if (operationId === null) {
          if (headerOffset === 0 && bytes.byteLength >= WT_BULK_HEADER_BYTES) {
            operationId = parseWTBulkHeader(bytes)
            if (bytes.byteLength > WT_BULK_HEADER_BYTES) {
              payload = bytes.subarray(WT_BULK_HEADER_BYTES)
            }
          } else {
            const needed = WT_BULK_HEADER_BYTES - headerOffset
            const take = Math.min(needed, bytes.byteLength)
            headerBuf.set(bytes.subarray(0, take), headerOffset)
            headerOffset += take
            if (headerOffset < WT_BULK_HEADER_BYTES) {
              continue
            }
            operationId = parseWTBulkHeader(headerBuf)
            if (take < bytes.byteLength) {
              payload = bytes.subarray(take)
            }
          }
        } else {
          payload = bytes
        }

        if (payload && payload.byteLength > 0) {
          const res = onStreamChunk?.(operationId, payload)
          if (res && typeof res.then === 'function') {
            await res
          }
        }
      }

      if (closed) return
      if (operationId === null) {
        if (headerOffset > 0) {
          onStreamError?.(null, new Error('webtransport stream closed before 10-byte header'))
        }
        return
      }
      onStreamEnd?.(operationId)
    } catch (err) {
      if (!closed) {
        try {
          Promise.resolve(reader.cancel?.(err)).catch(() => {})
        } catch {}
        onStreamError?.(operationId, err)
      }
    } finally {
      activeStreamReaders.delete(reader)
      try {
        reader.releaseLock?.()
      } catch {}
    }
  }

  async function readIncomingStreams(wt) {
    if (!wt?.incomingUnidirectionalStreams?.getReader) return
    const reader = wt.incomingUnidirectionalStreams.getReader()
    incomingReader = reader
    try {
      while (!closed) {
        const { value: stream, done } = await reader.read()
        if (done || closed) break
        if (!stream) continue
        void readSingleIncomingStream(stream)
      }
    } catch {
      // Accept loop terminates cleanly when transport closes or reader is canceled.
    } finally {
      if (incomingReader === reader) incomingReader = null
      try {
        reader.releaseLock?.()
      } catch {}
    }
  }

  async function activateWinner(wt) {
    try {
      const authStream = await wt.createUnidirectionalStream()
      if (closed) {
        safeCloseWT(wt)
        return
      }
      const writer = authStream.getWriter()
      try {
        await writer.write(tokenBytes)
        if (closed) {
          try {
            await writer.abort?.()
          } catch {}
          safeCloseWT(wt)
          return
        }
        await writer.close()
      } finally {
        try {
          writer.releaseLock?.()
        } catch {}
      }
      if (closed) {
        safeCloseWT(wt)
        return
      }

      activeWT = wt
      connected = true
      onReady?.()

      if (wt.closed && typeof wt.closed.then === 'function') {
        Promise.resolve(wt.closed).then(
          () => handleTransportClosed(wt),
          () => handleTransportClosed(wt),
        )
      }

      await readIncomingStreams(wt)
    } catch {
      const wasConnected = connected
      if (activeWT === wt) activeWT = null
      if (winner === wt) winner = null
      connected = false
      safeCloseWT(wt)
      if (wasConnected && !closed) {
        notifyCloseOnce()
      }
    }
  }

  if (Number.isFinite(timeoutMs) && timeoutMs > 0) {
    probeTimer = setTimeout(() => {
      probeTimer = null
      if (probeDone || closed) return
      probeDone = true
      closeAllProbes()
    }, timeoutMs)
    probeTimer.unref?.()
  }

  for (const url of urls) {
    let wt
    try {
      wt = new WebTransportCtor(url, {
        serverCertificateHashes: [{ algorithm: 'sha-256', value: certHashBytes }],
      })
    } catch {
      remaining -= 1
      if (remaining <= 0 && !probeDone) {
        probeDone = true
        clearProbeTimer()
      }
      continue
    }

    probes.add(wt)
    if (wt.closed && typeof wt.closed.then === 'function') {
      Promise.resolve(wt.closed).catch(() => {})
    }

    Promise.resolve(wt.ready).then(
      () => {
        if (closed || probeDone) {
          probes.delete(wt)
          safeCloseWT(wt)
          return
        }
        probeDone = true
        clearProbeTimer()
        winner = wt
        closeAllProbes(wt)
        void activateWinner(wt)
      },
      () => {
        probes.delete(wt)
        safeCloseWT(wt)
        remaining -= 1
        if (remaining <= 0 && !probeDone) {
          probeDone = true
          clearProbeTimer()
        }
      },
    )
  }

  function close() {
    if (closed) return
    closed = true
    probeDone = true
    connected = false
    clearProbeTimer()
    closeAllProbes()

    const currentActive = activeWT
    const currentWinner = winner
    activeWT = null
    winner = null

    if (incomingReader) {
      const reader = incomingReader
      incomingReader = null
      try {
        Promise.resolve(reader.cancel?.()).catch(() => {})
      } catch {}
    }
    for (const reader of activeStreamReaders) {
      try {
        Promise.resolve(reader.cancel?.()).catch(() => {})
      } catch {}
    }
    activeStreamReaders.clear()

    if (currentActive) safeCloseWT(currentActive)
    if (currentWinner && currentWinner !== currentActive) safeCloseWT(currentWinner)
    notifyCloseOnce()
  }

  return {
    get ready() {
      return connected
    },
    isReady: () => connected,
    close,
  }
}
