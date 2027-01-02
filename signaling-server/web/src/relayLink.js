import { ChannelSet, WINDOWS } from './channelSet.js'
import { NoiseNKInitiator, x25519Supported } from './noiseNk.js'

// Every WebSocket message is kind u8, length u32 and a Noise message.
const FRAME_HANDSHAKE = 0x00
const FRAME_RECORD = 0x02
const HEADER_BYTES = 5
const TAG_BYTES = 16
// The windows limit what the agent sends. This only guards against a broken peer.
const MAX_UNDECRYPTED_BYTES = WINDOWS.reduce((total, window) => total + window, 16 << 20)

function encodeRecord(kind, payload) {
  const record = new Uint8Array(HEADER_BYTES + payload.length)
  record[0] = kind
  new DataView(record.buffer).setUint32(1, payload.length)
  record.set(payload, HEADER_BYTES)
  return record
}

function decodeRecord(data, kind) {
  if (!(data instanceof ArrayBuffer) || data.byteLength < HEADER_BYTES + TAG_BYTES) throw new Error('malformed relay message')
  const view = new DataView(data)
  if (view.getUint8(0) !== kind || view.getUint32(1) !== data.byteLength - HEADER_BYTES) throw new Error('unexpected relay message')
  return new Uint8Array(data, HEADER_BYTES)
}

// Resolves with the ChannelSet once the agent, which the key names, has answered.
export async function connectRelay({
  relayURL, relayToken, expectedStaticPub, websocketFactory = (url) => new WebSocket(url),
}) {
  if (!(await x25519Supported())) {
    throw new Error('Relay needs a browser with X25519 support in WebCrypto; update your browser to use Relay')
  }
  const noise = await NoiseNKInitiator.create({ remoteStaticPub: expectedStaticPub })
  const socket = websocketFactory(relayURL)
  socket.binaryType = 'arraybuffer'

  let sendCipher = null
  let receiveCipher = null
  let sending = Promise.resolve()
  let receiving = Promise.resolve()
  let undecrypted = 0

  const channels = new ChannelSet({
    send(_channel, frame) {
      sending = sending.then(async () => {
        const record = encodeRecord(FRAME_RECORD, await sendCipher.encrypt(frame))
        if (!channels.closed) socket.send(record)
      }).catch((error) => channels.fail(error))
    },
    close: () => socket.close(),
  })
  channels.startTimeout()

  const receive = async (data) => {
    if (channels.closed) return
    if (receiveCipher) {
      const frame = await receiveCipher.decrypt(decodeRecord(data, FRAME_RECORD))
      channels.receive(frame)
      return
    }
    // A wrong agent key fails here.
    const { send, recv } = await noise.readMessage2(decodeRecord(data, FRAME_HANDSHAKE))
    ;[sendCipher, receiveCipher] = [send, recv]
    if (!channels.closed) channels.open()
  }

  socket.addEventListener('message', ({ data }) => {
    const size = data.byteLength ?? 0
    undecrypted += size
    if (undecrypted > MAX_UNDECRYPTED_BYTES) {
      channels.fail(new Error('relay sent more than the windows allow'))
      return
    }
    receiving = receiving.then(() => receive(data)).catch((error) => channels.fail(error)).then(() => { undecrypted -= size })
  })
  socket.addEventListener('error', () => channels.fail(new Error('relay websocket error')))
  // What came before the close may still be decrypting, such as why the agent closed.
  socket.addEventListener('close', (event) => {
    receiving = receiving.then(() => channels.fail(new Error(event.reason || 'relay websocket closed')))
  })

  const open = async () => {
    try {
      socket.send(new TextEncoder().encode(JSON.stringify({ token: relayToken })))
      const message = await noise.writeMessage1()
      if (!channels.closed) socket.send(encodeRecord(FRAME_HANDSHAKE, message))
    } catch (error) {
      channels.fail(error)
    }
  }
  if (socket.readyState === 1) void open()
  else socket.addEventListener('open', open, { once: true })
  return channels.ready
}
