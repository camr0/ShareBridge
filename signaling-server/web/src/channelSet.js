// The page's side of the four channels: ordered, independent of each other and
// flow controlled. docs/channels.md is the contract for both transports.

export const PROTOCOL_VERSION = 3

export const CONTROL = 0
export const MEDIA = 1
export const THUMBS = 2
export const BULK = 3
// Hello, credit, pings and stripe setup. The application never sees it.
export const INTERNAL = 4

const NAMES = ['control', 'media', 'thumbs', 'bulk']
// What the agent may send before the page consumed it. Control has no window.
export const WINDOWS = [0, 4 << 20, 2 << 20, 32 << 20]

const TEXT = 0x40
const MORE = 0x80
const CHANNEL_MASK = 0x0f

// A frame fills one Noise record: 65535 bytes less the tag.
export const MAX_FRAME = 65535 - 16
const MAX_MESSAGE = 1 << 20
const FRAME_OVERHEAD = 256
const MAX_QUEUED_CONTROL = 16 << 20
const HANDSHAKE_TIMEOUT_MS = 10_000

const encoder = new TextEncoder()
const decoder = new TextDecoder()

// An error the sender's agent meant for the recipient to read.
export class AgentError extends Error {}

export function encodeFrame(channel, text) {
  const body = encoder.encode(text)
  if (body.length >= MAX_FRAME) throw new RangeError(`message of ${body.length} bytes is too long to send`)
  const frame = new Uint8Array(1 + body.length)
  frame[0] = channel | TEXT
  frame.set(body, 1)
  return frame
}

class Channel {
  constructor(set, id) {
    this._set = set
    this._id = id
    this._handler = null
    this._parts = []
    this._partBytes = 0
    this._queue = []
    this._busy = false
    this._received = 0
    this._consumed = 0
    this._credited = 0
  }

  // Gets a string or Uint8Array at a time. The next waits for a returned promise.
  // Messages that came before the handler was set are kept for it.
  set onmessage(handler) {
    this._handler = handler
    this._deliver()
  }

  send(text) {
    this._set._send(this._id, text)
  }

  _receive(frame) {
    const isText = (frame[0] & TEXT) !== 0
    const more = (frame[0] & MORE) !== 0
    const body = frame.subarray(1)
    this._received += body.length + FRAME_OVERHEAD
    if (this._received - this._credited > (WINDOWS[this._id] || MAX_QUEUED_CONTROL)) {
      throw new Error(`${NAMES[this._id]} channel was sent more than its window`)
    }
    if (this._parts.length > 0 && this._isText !== isText) throw new Error('message changed kind')
    if (more && frame.length !== MAX_FRAME) throw new Error('message continues after a short frame')
    if (this._partBytes + body.length > MAX_MESSAGE) throw new Error('message is too long')
    this._isText = isText
    if (more || this._parts.length > 0) {
      this._parts.push(body)
      this._partBytes += body.length
      if (more) return
    }
    const bytes = this._parts.length > 0 ? this._join() : body
    const cost = bytes.length + Math.max(1, Math.ceil(bytes.length / (MAX_FRAME - 1))) * FRAME_OVERHEAD
    this._queue.push({ data: isText ? decoder.decode(bytes) : bytes, cost })
    this._deliver()
  }

  _join() {
    const message = new Uint8Array(this._partBytes)
    let offset = 0
    for (const part of this._parts) {
      message.set(part, offset)
      offset += part.length
    }
    this._parts = []
    this._partBytes = 0
    return message
  }

  // Stays synchronous while the handler does, which most bulk messages need for speed.
  _deliver() {
    while (!this._busy && this._handler && this._queue.length > 0 && !this._set.closed) {
      const { data, cost } = this._queue.shift()
      this._busy = true
      let result
      try {
        result = this._handler(data)
      } catch (error) {
        this._set.fail(error)
        return
      }
      if (typeof result?.then === 'function') {
        result.then(() => {
          this._consume(cost)
          this._deliver()
        }).catch((error) => this._set.fail(error))
        return
      }
      this._consume(cost)
    }
  }

  _consume(cost) {
    this._busy = false
    this._consumed += cost
    const window = WINDOWS[this._id] || MAX_QUEUED_CONTROL
    if (this._set.closed || this._consumed - this._credited < window / 8) return
    this._credited = this._consumed
    if (WINDOWS[this._id]) this._set._sendCredit(this._id, this._consumed)
  }
}

// A link has send(channel, frame) and close(). It calls open() once it can send,
// and receive() with every frame.
export class ChannelSet {
  constructor(link, { handshakeTimeoutMs = HANDSHAKE_TIMEOUT_MS } = {}) {
    this._link = link
    this._channels = NAMES.map((_, id) => new Channel(this, id))
    ;[this.control, this.media, this.thumbs, this.bulk] = this._channels
    this.closed = false
    this.onclose = null // gets the error that closed it
    this.oninternal = null // gets the link's own messages
    this.ready = new Promise((resolve, reject) => {
      this._resolveReady = resolve
      this._rejectReady = reject
    })
    this.ready.catch(() => {}) // onclose reports it too
    this._timer = null
    this._handshakeTimeoutMs = handshakeTimeoutMs
  }

  // Links call this once they are talking to the agent.
  startTimeout() {
    this._timer ??= setTimeout(() => this.fail(new Error('The sender’s agent did not answer.')), this._handshakeTimeoutMs)
  }

  open() {
    this.sendInternal({ type: 'hello', version: PROTOCOL_VERSION })
  }

  sendInternal(message) {
    this._send(INTERNAL, JSON.stringify(message))
  }

  receive(frame) {
    if (this.closed) return
    try {
      if (frame.length === 0 || frame.length > MAX_FRAME) throw new Error(`frame of ${frame.length} bytes`)
      const id = frame[0] & CHANNEL_MASK
      if (id === INTERNAL) this._receiveInternal(JSON.parse(decoder.decode(frame.subarray(1))))
      else if (id < NAMES.length) this._channels[id]._receive(frame)
      else throw new Error(`unknown channel ${id}`)
    } catch (error) {
      this.fail(error)
    }
  }

  close() {
    this.fail(new Error('Connection closed'))
  }

  fail(error) {
    if (this.closed) return
    this.closed = true
    clearTimeout(this._timer)
    this._link.close()
    this._rejectReady(error)
    this.onclose?.(error)
  }

  _receiveInternal(message) {
    if (message.type === 'error') {
      this.fail(new AgentError(message.message))
    } else if (message.type === 'ready') {
      if (message.version !== PROTOCOL_VERSION) {
        throw new AgentError('This page and the sender’s agent have different versions. Reload the page.')
      }
      clearTimeout(this._timer)
      this._resolveReady(this)
    } else {
      this.oninternal?.(message)
    }
  }

  _send(channel, text) {
    if (this.closed) throw new Error('Connection closed')
    this._sendFrame(channel, encodeFrame(channel, text))
  }

  _sendCredit(channel, total) {
    const frame = new Uint8Array(10)
    frame[0] = INTERNAL
    frame[1] = channel
    new DataView(frame.buffer).setBigUint64(2, BigInt(total))
    this._sendFrame(INTERNAL, frame)
  }

  _sendFrame(channel, frame) {
    try {
      this._link.send(channel, frame)
    } catch (error) {
      this.fail(error)
    }
  }
}
