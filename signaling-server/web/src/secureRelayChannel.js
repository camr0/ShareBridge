import { NoiseNKInitiator, x25519Supported } from './noiseNk.js'
import { FRAME_HANDSHAKE, FRAME_TEXT, FRAME_BINARY, MAX_FRAME_PAYLOAD, writeFrame } from './frame.js'
import { createChannelSet } from './channelSet.js'
import { LaneScheduler } from './laneScheduler.js'
import {
  LANE_BULK,
  LANE_CONTROL,
  LANE_MEDIA,
  TRAFFIC_CLASS_BULK,
  TRAFFIC_CLASS_CONTROL,
  TRAFFIC_CLASS_INTERACTIVE_MEDIA,
  TRAFFIC_CLASS_THUMBNAIL,
} from './multiLaneProtocol.js'

const DEBUG = typeof location !== 'undefined' && (
  location.search.includes('debug=1') ||
  (typeof localStorage !== 'undefined' && localStorage.getItem('sharebridge_debug'))
)

const NOISE_AEAD_OVERHEAD_BYTES = 16
// One logical message may span several Noise records.
export const MAX_RELAY_PAYLOAD_BYTES = MAX_FRAME_PAYLOAD - 1 - NOISE_AEAD_OVERHEAD_BYTES
// A Noise message is at most 65535 bytes including the tag; one byte is the lane header.
export const MAX_RECORD_PAYLOAD_BYTES = 65535 - NOISE_AEAD_OVERHEAD_BYTES - 1
export const MAX_PENDING_RECEIVE_BYTES = 16 * 1024 * 1024
const MAX_FRAGMENTS = Math.ceil(MAX_RELAY_PAYLOAD_BYTES / MAX_RECORD_PAYLOAD_BYTES)
const MORE_FRAGMENTS = 0x80

function debugLog(...args) {
  if (DEBUG) console.log('[secure-relay]', ...args)
}

export class SecureRelayChannel {
  constructor({
    relayURL,
    relayToken,
    expectedStaticPub,
    websocketFactory = (url) => new WebSocket(url),
    maxPendingReceiveBytes = MAX_PENDING_RECEIVE_BYTES,
  }) {
    this._relayURL = relayURL
    this._relayToken = relayToken
    this._expectedStaticPub = expectedStaticPub
    this._websocketFactory = websocketFactory
    this._socket = null
    this._noise = null
    this._assembler = new FragmentAssembler()
    this._sendCipher = null
    this._recvCipher = null
    this._scheduler = new LaneScheduler({ write: (request) => this._writeScheduled(request) })
    this.control = new RelayLaneEndpoint(this, LANE_CONTROL, TRAFFIC_CLASS_CONTROL)
    this.media = new RelayLaneEndpoint(this, LANE_MEDIA, TRAFFIC_CLASS_INTERACTIVE_MEDIA)
    this.bulk = new RelayLaneEndpoint(this, LANE_BULK, TRAFFIC_CLASS_BULK)
    this._endpoints = new Map([
      [LANE_CONTROL, this.control],
      [LANE_MEDIA, this.media],
      [LANE_BULK, this.bulk],
    ])
    this._channelSet = null
    this.ready = null
    this._closed = false
    this._receiveChain = Promise.resolve()
    this._pendingReceiveBytes = 0
    this._maxPendingReceiveBytes = maxPendingReceiveBytes
    this.readyState = 'connecting'
    this.bufferedAmount = 0
    this.onopen = null
    this.onmessage = null
    this.onclose = null
  }

  async start() {
    try {
      return await this._start()
    } catch (error) {
      this._closeAll(error?.message ?? 'relay start failed')
      throw error
    }
  }

  async _start() {
    debugLog('SecureRelayChannel.start() called')
    if (!(await x25519Supported())) {
      throw new Error('Relay needs a browser with X25519 support in WebCrypto; update your browser to use Relay')
    }
    this._noise = await NoiseNKInitiator.create({ remoteStaticPub: this._expectedStaticPub })
    if (this._closed) throw new Error('relay closed during handshake')
    this._socket = this._websocketFactory(this._relayURL)
    this._channelSet = createChannelSet()
    this._channelSet.onclose = (error) => this._closeAll(error?.message ?? 'channel set closed')
    this._channelSet.attach('control', this.control)
    this._channelSet.attach('media', this.media)
    this._channelSet.attach('bulk', this.bulk)
    this.ready = this._channelSet.ready
    this._socket.binaryType = 'arraybuffer'
    debugLog('WebSocket created, url:', this._relayURL, 'readyState:', this._socket.readyState)
    this._socket.addEventListener('error', () => {
      this._closeAll('relay websocket error')
    })
    this._socket.addEventListener('close', (event) => {
      this._closeAll(event?.reason || 'relay websocket closed')
    })
    this._socket.addEventListener('message', this._handleMessage)
    const handleOpen = async () => {
      if (this._closed) return
      try {
        this._socket.send(new TextEncoder().encode(JSON.stringify({ token: this._relayToken })))
        const msg1 = await this._noise.writeMessage1()
        if (this._closed) return
        this._sentMessage1 = true
        this._socket.send(writeFrame(FRAME_HANDSHAKE, msg1))
      } catch (error) {
        this._closeAll(error)
      }
    }
    if (this._socket.readyState === 1) handleOpen()
    else this._socket.addEventListener('open', handleOpen, { once: true })

    await this.ready
    if (this._closed) throw new Error('relay closed during handshake')
    this.readyState = 'open'
    this.onopen?.()
    debugLog('SecureRelayChannel.start() completed')
  }

  _handleMessage = (event) => {
    if (this._closed) return
    const queuedBytes = event?.data?.byteLength ?? event?.data?.length ?? 0
    if (this._pendingReceiveBytes + queuedBytes > this._maxPendingReceiveBytes) {
      this._closeAll(new RangeError(`relay receive queue exceeds ${this._maxPendingReceiveBytes} bytes`))
      return
    }
    this._pendingReceiveBytes += queuedBytes
    this._receiveChain = this._receiveChain
      .then(() => {
        if (this._closed) return undefined
        return this._processMessage(event)
      })
      .catch((error) => {
        if (this._closed) return
        console.error('[secure-relay] receive sequence error:', error)
        this._closeAll(error)
      })
      .finally(() => {
        this._pendingReceiveBytes = Math.max(0, this._pendingReceiveBytes - queuedBytes)
      })
  }

  _processMessage = async (event) => {
    if (this._closed) return
    const { data } = event
    if (!(data instanceof ArrayBuffer) || data.byteLength < 5) throw new Error('expected binary relay frame')
    const view = new DataView(data)
    const kind = view.getUint8(0)
    const length = view.getUint32(1)
    if (length !== data.byteLength - 5) throw new Error('expected one complete relay frame')
    const ciphertext = new Uint8Array(data, 5)
    if (!this._recvCipher) {
      if (kind !== FRAME_HANDSHAKE || length !== 48) throw new Error('expected 48-byte Noise handshake')
      if (!this._sentMessage1) throw new Error('unexpected early handshake reply')
      return this._handleHandshakeFrame(ciphertext)
    }
    if (kind !== FRAME_TEXT && kind !== FRAME_BINARY) throw new Error('invalid relay transport kind')
    if (length < 1 + NOISE_AEAD_OVERHEAD_BYTES || length > 65535) throw new Error('invalid Noise record length')
    const record = await this._recvCipher.decrypt(ciphertext)
    if (this._closed) return
    const message = this._assembler.add(kind, record)
    if (!message) return
    const { lane, payload } = message
    const endpoint = this._endpoints.get(lane)
    if (!endpoint) throw new Error(`unknown relay lane: ${lane}`)
    if (kind === FRAME_TEXT) {
      debugLog('relay text frame decrypted', { byteLength: payload.length })
      endpoint._deliver(new TextDecoder().decode(payload))
    } else {
      debugLog('relay binary frame decrypted', { byteLength: payload.length })
      const arrayBuffer = new ArrayBuffer(payload.length)
      new Uint8Array(arrayBuffer).set(payload)
      endpoint._deliver(arrayBuffer)
    }
    if (lane === LANE_CONTROL && this.readyState === 'open') {
      this.onmessage?.({ data: kind === FRAME_TEXT ? new TextDecoder().decode(payload) : payload.buffer })
    }
  }

  async _handleHandshakeFrame(msg2) {
    debugLog('Processing msg2 from responder')
    // NK pins the agent key in the handshake: a wrong key fails to decrypt msg2.
    const { send, recv } = await this._noise.readMessage2(msg2)
    if (this._closed) return
    ;[this._sendCipher, this._recvCipher] = [send, recv]
    for (const endpoint of this._endpoints.values()) endpoint._open()
    debugLog('Noise handshake complete; waiting for transport version acknowledgement')
  }

  // Compatibility shim while application callers migrate to the control endpoint.
  async send(text) {
    return this.control.send(text)
  }

  async sendBinary(bytes) {
    return this.control.send(bytes)
  }

  close(reason = 'local close') {
    debugLog('SecureRelayChannel.close()', {
      reason,
      readyState: this.readyState,
      socketReadyState: this._socket?.readyState,
    })
    this._closeAll(reason)
  }

  async _writeScheduled({ className, kind, payload }) {
    try {
      const lane = laneForClass(className)
      let offset = 0
      do {
        const size = Math.min(payload.length - offset, MAX_RECORD_PAYLOAD_BYTES)
        const more = offset + size < payload.length
        const record = new Uint8Array(1 + size)
        record[0] = lane | (more ? MORE_FRAGMENTS : 0)
        record.set(payload.subarray(offset, offset + size), 1)
        const encrypted = await this._sendCipher.encrypt(record)
        if (this._closed) throw new Error('relay closed')
        this._socket.send(writeFrame(kind, encrypted))
        offset += size
      } while (offset < payload.length)
    } catch (error) {
      this._closeAll('relay write failed')
      throw error
    }
  }

  _closeAll(reason) {
    if (this._closed) return
    this._closed = true
    this.readyState = 'closed'
    this._channelSet?.fail(reason)
    this._socket?.removeEventListener?.('message', this._handleMessage)
    this._assembler = new FragmentAssembler()
    this._receiveChain = Promise.resolve()
    this._pendingReceiveBytes = 0
    void this._scheduler.close()
    for (const endpoint of this._endpoints.values()) endpoint._closeFromOwner()
    this._socket?.close()
    this.onclose?.(reason instanceof Error ? reason : new Error(String(reason)))
  }
}

class RelayLaneEndpoint {
  constructor(owner, lane, className) {
    this._owner = owner
    this.lane = lane
    this.className = className
    this.readyState = 'connecting'
    this.bufferedAmount = 0
    this.onopen = null
    this.onmessage = null
    this.onclose = null
  }

  send(value) {
    const isText = typeof value === 'string'
    const payload = isText ? new TextEncoder().encode(value) : toUint8Array(value)
    if (payload.byteLength > MAX_RELAY_PAYLOAD_BYTES) {
      throw new RangeError(`relay payload is ${payload.byteLength} bytes; maximum is ${MAX_RELAY_PAYLOAD_BYTES}`)
    }
    const completion = this._owner._scheduler.send({
      className: this.className,
      kind: isText ? FRAME_TEXT : FRAME_BINARY,
      payload,
    })
    completion.catch(() => this._owner._closeAll('relay lane write failed'))
    return completion
  }

  sendThumbnail(value) {
    return this.sendBinaryClass(TRAFFIC_CLASS_THUMBNAIL, value)
  }

  sendBinaryClass(className, value) {
    if (laneForClass(className) !== this.lane) {
      throw new RangeError(`traffic class ${className} does not map to relay lane ${this.lane}`)
    }
    const payload = toUint8Array(value)
    if (payload.byteLength > MAX_RELAY_PAYLOAD_BYTES) {
      throw new RangeError(`relay payload is ${payload.byteLength} bytes; maximum is ${MAX_RELAY_PAYLOAD_BYTES}`)
    }
    const completion = this._owner._scheduler.send({
      className,
      kind: FRAME_BINARY,
      payload,
    })
    completion.catch(() => this._owner._closeAll('relay thumbnail write failed'))
    return completion
  }

  close() { this._owner._closeAll(`required relay lane closed: ${this.lane}`) }

  _open() {
    if (this.readyState !== 'connecting') return
    this.readyState = 'open'
    this.onopen?.()
  }

  _deliver(data) {
    if (this.readyState === 'closed' || this._owner._closed) return
    this.onmessage?.({ data })
  }

  _closeFromOwner() {
    if (this.readyState === 'closed') return
    this.readyState = 'closed'
    this.onclose?.()
  }
}

function laneForClass(className) {
  if (className === TRAFFIC_CLASS_CONTROL) return LANE_CONTROL
  if (className === TRAFFIC_CLASS_INTERACTIVE_MEDIA || className === TRAFFIC_CLASS_THUMBNAIL) return LANE_MEDIA
  if (className === TRAFFIC_CLASS_BULK) return LANE_BULK
  throw new RangeError(`unknown traffic class: ${className}`)
}

function toUint8Array(value) {
  if (value instanceof Uint8Array) return value
  if (value instanceof ArrayBuffer) return new Uint8Array(value)
  if (ArrayBuffer.isView(value)) return new Uint8Array(value.buffer, value.byteOffset, value.byteLength)
  throw new TypeError('relay lane payload must be text or bytes')
}

// Rebuilds logical messages that were split across Noise records.
export class FragmentAssembler {
  constructor() {
    this._parts = []
    this._length = 0
    this._first = null
  }

  // Returns { lane, payload } once the final fragment arrives, otherwise null.
  add(kind, record) {
    if (record.length === 0) throw new RangeError('empty lane envelope')
    const lane = record[0] & ~MORE_FRAGMENTS
    const more = (record[0] & MORE_FRAGMENTS) !== 0
    if (lane !== LANE_CONTROL && lane !== LANE_MEDIA && lane !== LANE_BULK) throw new RangeError('invalid relay lane')
    if (more && record.length - 1 !== MAX_RECORD_PAYLOAD_BYTES) throw new RangeError('non-final fragment must fill a Noise record')
    if (more && this._parts.length + 1 >= MAX_FRAGMENTS) throw new RangeError('too many relay fragments')
    if (this._first && (this._first.lane !== lane || this._first.kind !== kind)) {
      throw new RangeError('fragment lane or kind changed mid-message')
    }
    if (this._length + record.length - 1 > MAX_RELAY_PAYLOAD_BYTES) {
      throw new RangeError(`relay message exceeds ${MAX_RELAY_PAYLOAD_BYTES} bytes`)
    }
    if (!this._first && !more) return { lane, payload: record.slice(1) }
    this._first ??= { lane, kind }
    this._parts.push(record.subarray(1))
    this._length += record.length - 1
    if (more) return null
    const payload = new Uint8Array(this._length)
    let offset = 0
    for (const part of this._parts) {
      payload.set(part, offset)
      offset += part.length
    }
    this._parts = []
    this._length = 0
    this._first = null
    return { lane, payload }
  }
}
