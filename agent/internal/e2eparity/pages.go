//go:build e2eparity

package e2eparity

const benchCommonJS = `
import { createDownloads } from '/src/downloads.js'
import { createStreamingSinkFixed, createWorkerSha1 } from '/src/downloadSinks.js'

window.__e2eErrors = []
window.__e2eResult = null
const describe = (error) => error?.stack || error?.message || String(error)
const consoleError = console.error.bind(console)
console.error = (...args) => {
  window.__e2eErrors.push(args.map(describe).join(' '))
  consoleError(...args)
}
window.addEventListener('error', (event) => window.__e2eErrors.push(describe(event.error ?? event.message)))
window.addEventListener('unhandledrejection', (event) => window.__e2eErrors.push(describe(event.reason)))

export function report(result) {
  if (window.__e2eResult) return
  window.__e2eResult = { ok: false, intact: false, code: 'error', sha1: '', received_bytes: 0, written_bytes: 0, writer_closed: false, secs: 0, error: '', ...result }
  fetch('/done', { method: 'POST', body: JSON.stringify(window.__e2eResult) }).catch(() => {})
}

export const fail = (error) => report({ error: describe(error) })

// Runs the page's own download code over channels, with a writer that only counts.
export async function download(channels) {
  let startedAt = 0
  let received = 0
  let written = 0
  let writerClosed = false
  let requests = 0
  const downloads = createDownloads({
    send: (message) => channels.control.send(JSON.stringify(message)),
    nextRequestId: () => String(++requests),
    getSupport: async () => ({ mode: 'stream' }),
    createSink: (header) => createStreamingSinkFixed({
      fileName: header.name,
      mimeType: header.mimeType,
      tailBytes: 1024 * 1024,
      createWriter: async () => ({
        write(chunk) { written += chunk.byteLength },
        close() { writerClosed = true },
        abort() {},
      }),
      createHasher: () => createWorkerSha1(),
    }),
    view: {
      started() {},
      warn() {},
      progress(_header, state) { received = state.receivedBytes },
      error: fail,
      ended(_header, result) {
        report({
          ok: result.ok && writerClosed,
          intact: result.code === 'intact',
          code: result.code,
          sha1: result.computedSha1 ?? '',
          received_bytes: received,
          written_bytes: written,
          writer_closed: writerClosed,
          secs: (performance.now() - startedAt) / 1000,
          error: result.ok ? '' : result.statusText,
        })
      },
    },
  })
  channels.bulk.onmessage = (data) => downloads.handleMessage(data)
  channels.onclose = fail
  await fetch('/activate-transfer', { method: 'POST' })
  startedAt = performance.now()
  downloads.request({ type: 'file_request', path: '/bench.bin' })
}
`

const benchRelayHTML = `<!doctype html>
<meta charset="utf-8"><title>ShareBridge relay parity</title>
<script type="module">
import { connectRelay } from '/src/relayLink.js'
import { download, fail } from '/bench-common.js'

try {
  const cfg = await (await fetch('/config')).json()
  const channels = await connectRelay({
    relayURL: 'ws://' + location.host + '/ws/relay',
    relayToken: cfg.browser_token,
    expectedStaticPub: Uint8Array.from(cfg.static_pub_hex.match(/../g), (byte) => parseInt(byte, 16)),
  })
  await download(channels)
} catch (error) {
  fail(error)
}
</script>
`

const benchDirectHTML = `<!doctype html>
<meta charset="utf-8"><title>ShareBridge direct parity</title>
<script type="module">
import { DirectLink } from '/src/directLink.js'
import { download, fail } from '/bench-common.js'

// Answers with its candidates included, which the shaped link rewrites.
class GatheredPeerConnection extends RTCPeerConnection {
  async createAnswer() {
    await super.setLocalDescription(await super.createAnswer())
    while (this.iceGatheringState !== 'complete') await new Promise((resolve) => setTimeout(resolve, 5))
    return this.localDescription
  }
  async setLocalDescription() {}
}

try {
  const cfg = await (await fetch('/config')).json()
  const peer = new GatheredPeerConnection()
  const link = new DirectLink({
    createPeerConnection: (config) => (cfg.shaped ? new GatheredPeerConnection(config) : new RTCPeerConnection(config)),
    onClose: () => peer.close(),
  })
  if (cfg.shaped) {
    // Trickled candidates would go around the shaped link.
    const { channels } = link
    const sendInternal = channels.sendInternal.bind(channels)
    channels.sendInternal = (message) => { if (message.type !== 'stripe_ice') sendInternal(message) }
  }
  peer.ondatachannel = ({ channel }) => link.accept(channel)
  const { offer } = await (await fetch('/offer')).json()
  await peer.setRemoteDescription({ type: 'offer', sdp: offer })
  const answer = await peer.createAnswer()
  const response = await fetch('/answer', { method: 'POST', body: JSON.stringify({ sdp: answer.sdp }) })
  if (!response.ok) throw new Error('POST /answer failed: ' + response.status)
  const channels = await link.channels.ready

  const wanted = cfg.rtt_ms < 30 ? 3 : 4
  const openStripes = () => [...link._stripes.values()].filter((stripe) => stripe.dataChannel?.readyState === 'open').length
  const deadline = performance.now() + Math.max(2500, cfg.rtt_ms * 12)
  while (!cfg.cold && openStripes() !== wanted) {
    if (performance.now() > deadline) throw new Error('extra stripes: ' + openStripes() + ', expected ' + wanted)
    await new Promise((resolve) => setTimeout(resolve, 25))
  }
  await download(channels)
} catch (error) {
  fail(error)
}
</script>
`
