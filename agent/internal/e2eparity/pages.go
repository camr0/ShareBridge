//go:build e2eparity

package e2eparity

const benchCommonJS = `
import {
  decodeBinaryEnvelope,
  encodeBulkAck,
  FRAME_FILE_CHUNK,
  FRAME_INDEXED_FILE_CHUNK,
} from '/src/binaryEnvelope.js'
import { createBulkReorderBuffer } from '/src/bulkReorder.js'
import { createDownloadPipeline } from '/src/downloadPipeline.js'
import { createStreamingSinkFixed, createWorkerSha1 } from '/src/downloadSinks.js'

window.__e2eErrors = []
window.__e2eResult = null

const origConsoleError = console.error.bind(console)
console.error = (...args) => {
  window.__e2eErrors.push(args.map((a) => (a instanceof Error ? a.stack || a.message : String(a))).join(' '))
  origConsoleError(...args)
}
window.addEventListener('error', (e) => {
  window.__e2eErrors.push(e.error?.stack || e.message || String(e))
})
window.addEventListener('unhandledrejection', (e) => {
  window.__e2eErrors.push(e.reason?.stack || String(e.reason))
})

export function hexToBytes(hex) {
  const out = new Uint8Array(hex.length / 2)
  for (let i = 0; i < out.length; i += 1) {
    out[i] = parseInt(hex.slice(i * 2, i * 2 + 2), 16)
  }
  return out
}

export function createTransferRunner({
  expectedSha1,
  expectedSize,
  onHello = null,
  onControlFallback = null,
  sendBulkAck = null,
  onDoneCleanup = null,
}) {
  let settled = false
  let startedRequest = false
  let startTs = 0
  let pipeline = null
  let activeOperationId = null
  let reorderBuffer = null
  let earlyFrames = []
  let earlyWTChunks = []
  let wtStreamEndedOps = new Set()
  let wtStreamWaiters = new Map()
  let bulkChain = null
  let controlChain = Promise.resolve()
  let pendingEnd = null
  let wireBytes = 0
  let writtenBytes = 0
  let writerClosed = false
  let completing = false
  let activeChannel = null

  function reportResult(result) {
    if (settled) return
    settled = true
    try { reorderBuffer?.close?.() } catch {}
    try { onDoneCleanup?.() } catch {}
    window.__e2eResult = result
    fetch('/done', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(result),
    }).catch(() => {})
  }

  function failRun(err) {
    const msg = err instanceof Error ? (err.stack || err.message) : String(err)
    window.__e2eErrors.push(msg)
    reportResult({
      ok: false,
      intact: false,
      code: 'error',
      sha1: '',
      received_bytes: wireBytes,
      written_bytes: writtenBytes,
      writer_closed: writerClosed,
      secs: startTs > 0 ? (performance.now() - startTs) / 1000 : 0,
      error: msg,
    })
  }

  function finishPipeline(expected) {
    if (settled || completing) return
    completing = true
    pipeline.complete({ expectedSize: expected })
      .then((terminal) => {
        const secs = (performance.now() - startTs) / 1000
        const intact = Boolean(terminal && terminal.ok && terminal.code === 'intact')
        const sha1 = terminal?.computedSha1 || ''
        const ok = intact &&
          (!expectedSha1 || sha1.toLowerCase() === expectedSha1.toLowerCase()) &&
          wireBytes === expected &&
          writtenBytes === expected &&
          writerClosed &&
          (!expectedSize || expected === expectedSize)
        reportResult({
          ok,
          intact,
          code: terminal?.code || 'unknown',
          sha1,
          received_bytes: wireBytes,
          written_bytes: writtenBytes,
          writer_closed: writerClosed,
          secs,
          error: ok ? '' : (
            'verification failed: code=' + (terminal?.code || 'unknown') +
            ' sha1=' + sha1 +
            ' expectedSha1=' + expectedSha1 +
            ' wire=' + wireBytes +
            ' written=' + writtenBytes +
            ' expected=' + expected +
            ' closed=' + writerClosed
          ),
        })
      })
      .catch(failRun)
  }

  function maybeComplete() {
    if (settled || completing || !pipeline || !pendingEnd) return
    if (pendingEnd.transport === 'webtransport') {
      if (pendingEnd.awaitingWT) return
      pendingEnd.awaitingWT = true
      const expected = pendingEnd.expectedSize
      const opId = pendingEnd.operationId
      const waitWT = wtStreamEndedOps.has(opId)
        ? Promise.resolve()
        : new Promise((resolve, reject) => {
            wtStreamWaiters.set(opId, { resolve, reject })
          })
      waitWT
        .then(() => {
          if (bulkChain) return bulkChain
          return undefined
        })
        .then(() => finishPipeline(expected))
        .catch(failRun)
      return
    }
    if (reorderBuffer && typeof pendingEnd.totalChunks === 'number') {
      if (pendingEnd.awaitingReorder) return
      pendingEnd.awaitingReorder = true
      const expected = pendingEnd.expectedSize
      reorderBuffer.waitForTotalChunks(pendingEnd.totalChunks)
        .then(() => {
          if (bulkChain) return bulkChain
          return undefined
        })
        .then(() => finishPipeline(expected))
        .catch(failRun)
      return
    }
    if (wireBytes > pendingEnd.expectedSize) {
      failRun(new Error('received more bytes than chunk_end bytes_sent: ' + wireBytes + ' > ' + pendingEnd.expectedSize))
      return
    }
    if (wireBytes < pendingEnd.expectedSize) return
    if (bulkChain) return
    finishPipeline(pendingEnd.expectedSize)
  }

  function enqueueLegacyAppend(payload) {
    wireBytes += payload.byteLength
    if (!bulkChain) {
      try {
        const res = pipeline.append(payload)
        if (res && typeof res.then === 'function') {
          const chained = res.then(() => {
            if (bulkChain === chained) bulkChain = null
            maybeComplete()
          }).catch(failRun)
          bulkChain = chained
        } else {
          maybeComplete()
        }
      } catch (err) {
        failRun(err)
      }
      return
    }
    const chained = bulkChain
      .then(() => {
        const res = pipeline.append(payload)
        if (res && typeof res.then === 'function') return res
        return undefined
      })
      .then(() => {
        if (bulkChain === chained) bulkChain = null
        maybeComplete()
      })
      .catch(failRun)
    bulkChain = chained
  }

  function getOrCreateReorderBuffer() {
    if (reorderBuffer) return reorderBuffer
    const opId = activeOperationId
    reorderBuffer = createBulkReorderBuffer({
      operationId: opId,
      onChunk: (payload) => {
        wireBytes += payload.byteLength
        return pipeline.append(payload)
      },
      onAck: (nextIndex, uniqueBytes) => {
        const ackFrame = encodeBulkAck(opId, nextIndex, uniqueBytes)
        if (sendBulkAck) {
          sendBulkAck(ackFrame)
        } else if (activeChannel?.bulk) {
          if (typeof activeChannel.bulk.sendBinary === 'function') {
            activeChannel.bulk.sendBinary(ackFrame)
          } else {
            activeChannel.bulk.send(ackFrame)
          }
        }
      },
    })
    return reorderBuffer
  }

  function routeDecodedFrame(frame) {
    if (frame.type === FRAME_INDEXED_FILE_CHUNK) {
      const rb = getOrCreateReorderBuffer()
      const pushed = rb.push(frame.chunkIndex, frame.payload)
      if (pushed && typeof pushed.then === 'function') {
        pushed.catch(failRun)
      }
      return
    }
    if (frame.type === FRAME_FILE_CHUNK) {
      enqueueLegacyAppend(frame.payload)
      return
    }
    throw new Error('unexpected bulk frame type: ' + frame.type)
  }

  function handleWTStreamChunk(opId, bytes) {
    if (settled) return
    if (!pipeline) {
      earlyWTChunks.push({ opId, bytes })
      return
    }
    enqueueLegacyAppend(bytes)
  }

  function handleWTStreamEnd(opId) {
    if (settled) return
    wtStreamEndedOps.add(opId)
    const waiter = wtStreamWaiters.get(opId)
    if (waiter) {
      wtStreamWaiters.delete(opId)
      waiter.resolve()
    }
  }

  function handleWTStreamError(opId, err) {
    if (settled) return
    const waiter = wtStreamWaiters.get(opId)
    if (waiter) {
      wtStreamWaiters.delete(opId)
      waiter.reject(err)
    }
    failRun(err)
  }

  function handleBulkMessage(event) {
    if (settled) return
    try {
      const frame = decodeBinaryEnvelope(event.data)
      if (frame.type !== FRAME_FILE_CHUNK && frame.type !== FRAME_INDEXED_FILE_CHUNK) {
        throw new Error('unexpected bulk frame type: ' + frame.type)
      }
      if (frame.generation !== 0) {
        throw new Error('unexpected bulk frame generation: ' + frame.generation)
      }
      if (!pipeline) {
        earlyFrames.push(frame)
        return
      }
      routeDecodedFrame(frame)
    } catch (err) {
      failRun(err)
    }
  }

  async function handleControlMessage(msg) {
    if (settled) return
    switch (msg.type) {
      case 'hello':
        if (startedRequest) return
        startedRequest = true
        void (async () => {
          try {
            if (onHello) {
              await onHello(activeChannel)
            }
            if (settled) return
            await fetch('/activate-transfer', { method: 'POST' })
            if (settled) return
            startTs = performance.now()
            activeChannel.control.send(JSON.stringify({
              type: 'file_request',
              path: '/bench.bin',
              request_id: 'r1',
            }))
          } catch (err) {
            failRun(err)
          }
        })()
        break
      case 'file_header': {
        activeOperationId = msg.operation_id
        const p = await createDownloadPipeline({
          header: {
            name: msg.name,
            size: msg.size,
            mimeType: msg.mimeType || 'application/octet-stream',
            sha1: msg.sha1,
          },
          sinkFactory: async (header) => createStreamingSinkFixed({
            fileName: header.name,
            mimeType: header.mimeType,
            tailBytes: 1024 * 1024,
            createWriter: async () => ({
              write(chunk) {
                writtenBytes += chunk.byteLength
              },
              close() {
                writerClosed = true
              },
              abort() {},
            }),
            createHasher: () => createWorkerSha1(),
          }),
        })
        pipeline = p
        while (earlyFrames.length > 0) {
          const batch = earlyFrames
          earlyFrames = []
          for (const frame of batch) {
            routeDecodedFrame(frame)
          }
        }
        while (earlyWTChunks.length > 0) {
          const batch = earlyWTChunks
          earlyWTChunks = []
          for (const item of batch) {
            enqueueLegacyAppend(item.bytes)
          }
        }
        maybeComplete()
        break
      }
      case 'chunk_end': {
        const expected = Number(msg.bytes_sent)
        if (!Number.isFinite(expected) || expected < 0) {
          throw new Error('invalid chunk_end bytes_sent: ' + msg.bytes_sent)
        }
        pendingEnd = {
          expectedSize: expected,
          operationId: msg.operation_id,
          transport: msg.transport || '',
          totalChunks: typeof msg.total_chunks === 'number' ? msg.total_chunks : undefined,
          awaitingReorder: false,
          awaitingWT: false,
        }
        maybeComplete()
        break
      }
      case 'error':
        throw new Error('agent error (' + (msg.scope || 'unknown') + '): ' + (msg.message || 'unknown'))
      default:
        break
    }
  }

  function attach(channel) {
    activeChannel = channel
    channel.control.onmessage = (event) => {
      if (settled) return
      let msg
      try {
        const text = typeof event.data === 'string' ? event.data : new TextDecoder().decode(event.data)
        msg = JSON.parse(text)
      } catch (err) {
        failRun(err)
        return
      }
      if (onControlFallback && onControlFallback(msg)) {
        return
      }
      controlChain = controlChain
        .then(() => handleControlMessage(msg))
        .catch(failRun)
    }
    channel.bulk.onmessage = handleBulkMessage
    channel.onclose = (err) => {
      if (!settled) {
        failRun(err || new Error('transfer channel closed before completion'))
      }
    }
  }

  return { attach, handleBulkMessage, handleWTStreamChunk, handleWTStreamEnd, handleWTStreamError, failRun }
}
`

const benchRelayHTML = `<!doctype html>
<html>
<head><meta charset="utf-8"><title>ShareBridge E2E Relay Parity</title></head>
<body>
<script type="module">
import { SecureRelayChannel } from '/src/secureRelayChannel.js'
import { createTransferRunner, hexToBytes } from '/bench-common.js'

async function main() {
  const cfg = await (await fetch('/config')).json()
  const runner = createTransferRunner({
    expectedSha1: cfg.expected_sha1,
    expectedSize: cfg.size_bytes,
  })
  try {
    const relayURL = 'ws://' + location.host + '/ws/relay'
    const channel = new SecureRelayChannel({
      relayURL,
      relayToken: cfg.browser_token,
      expectedStaticPub: hexToBytes(cfg.static_pub_hex),
    })
    channel.onopen = () => runner.attach(channel)
    await channel.start()
  } catch (err) {
    runner.failRun(err)
  }
}

main()
</script>
</body>
</html>
`

const benchDirectHTML = `<!doctype html>
<html>
<head><meta charset="utf-8"><title>ShareBridge E2E Direct Parity</title></head>
<body>
<script type="module">
import { createDirectChannelSet } from '/src/directChannel.js'
import { createDirectStripeManager } from '/src/directStripeManager.js'
import { createTransferRunner } from '/bench-common.js'

async function waitForIceGatheringComplete(pc, timeoutMs = 5000) {
  if (pc.iceGatheringState === 'complete') return
  await new Promise((resolve) => {
    const timer = setTimeout(() => {
      pc.removeEventListener('icegatheringstatechange', onState)
      resolve()
    }, timeoutMs)
    function onState() {
      if (pc.iceGatheringState === 'complete') {
        clearTimeout(timer)
        pc.removeEventListener('icegatheringstatechange', onState)
        resolve()
      }
    }
    pc.addEventListener('icegatheringstatechange', onState)
  })
}

async function main() {
  const cfg = await (await fetch('/config')).json()
  let stripeMgr = null
  const runner = createTransferRunner({
    expectedSha1: cfg.expected_sha1,
    expectedSize: cfg.size_bytes,
    onHello: async (directSet) => {
      if (!cfg.striped) return
      let targetStripes = null
      // In shaped loopback mode, drop outgoing trickle stripe_ice so aux
      // stripes negotiate solely via gathered stripe_answer rewritten by
      // peer.NewOptions.OnAuxAnswer onto ShimLink.
      const stripeControl = {
        get readyState() { return directSet.control.readyState },
        send(text) {
          const msg = JSON.parse(text)
          if (cfg.shaped && msg.type === 'stripe_ice') return
          if (msg.type === 'direct_rtt') {
            targetStripes = Math.min(cfg.max_stripes, msg.rtt_ms < 30 ? 4 : 5)
          }
          directSet.control.send(text)
        },
      }
      stripeMgr = createDirectStripeManager({
        controlChannel: stripeControl,
        primaryBulkChannel: directSet.bulk,
        iceServers: [],
        maxStripes: cfg.max_stripes,
        onBulkMessage: (event) => runner.handleBulkMessage(event),
        onWTStreamChunk: (opId, bytes) => runner.handleWTStreamChunk(opId, bytes),
        onWTStreamEnd: (opId) => runner.handleWTStreamEnd(opId),
        onWTStreamError: (opId, err) => runner.handleWTStreamError(opId, err),
        waitForIceGathering: Boolean(cfg.shaped),
      })
      stripeMgr.start()

      const waitMs = Math.max(2500, (cfg.rtt_ms || 0) * 12)
      const deadline = performance.now() + waitMs
      if (cfg.enable_wt) {
        while (!stripeMgr.isWebTransportReady() && performance.now() < deadline) {
          await new Promise((r) => setTimeout(r, 20))
        }
        if (!stripeMgr.isWebTransportReady()) {
          throw new Error('direct WebTransport did not become ready within timeout')
        }
      } else {
        while ((!targetStripes || stripeMgr.getOpenStripeCount() < targetStripes) && performance.now() < deadline) {
          await new Promise((r) => setTimeout(r, 25))
        }
        if (!targetStripes || stripeMgr.getOpenStripeCount() !== targetStripes) {
          throw new Error('unexpected stripe count: ' + stripeMgr.getOpenStripeCount() + ', expected ' + targetStripes)
        }
      }
    },
    onControlFallback: (msg) => {
      if (stripeMgr && stripeMgr.handleControlMessage(msg)) {
        return true
      }
      return false
    },
    sendBulkAck: (ackBytes) => {
      if (stripeMgr) {
        stripeMgr.sendBulkAck(ackBytes)
      }
    },
    onDoneCleanup: () => {
      stripeMgr?.close?.()
    },
  })

  try {
    const pc = new RTCPeerConnection({ iceServers: [] })
    const directSet = createDirectChannelSet()
    directSet.onopen = () => runner.attach(directSet)
    directSet.ready.catch((err) => runner.failRun(err))

    pc.ondatachannel = (event) => {
      try {
        directSet.accept(event.channel)
      } catch (err) {
        runner.failRun(err)
      }
    }
    pc.onconnectionstatechange = () => {
      if (pc.connectionState === 'failed' || pc.connectionState === 'closed') {
        if (!window.__e2eResult) {
          runner.failRun(new Error('RTCPeerConnection ' + pc.connectionState))
        }
      }
    }

    const { offer } = await (await fetch('/offer')).json()
    await pc.setRemoteDescription({ type: 'offer', sdp: offer })
    const answer = await pc.createAnswer()
    await pc.setLocalDescription(answer)
    await waitForIceGatheringComplete(pc)
    const resp = await fetch('/answer', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ sdp: pc.localDescription.sdp }),
    })
    if (!resp.ok) {
      throw new Error('POST /answer failed: ' + resp.status)
    }
  } catch (err) {
    runner.failRun(err)
  }
}

main()
</script>
</body>
</html>
`
