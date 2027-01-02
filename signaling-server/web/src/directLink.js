import { BULK, ChannelSet, WINDOWS } from './channelSet.js'

const LABELS = ['control', 'media', 'thumbs', 'bulk']
const MAX_EXTRA_STRIPES = 4
const SEQUENCE_BYTES = 8
const ACK_EVERY_FRAMES = 8
const ACK_AFTER_MS = 15

// Puts the bulk frames of all stripes back in order and acknowledges what arrived.
class BulkReceiver {
  constructor(deliver, sendAck) {
    this._deliver = deliver
    this._sendAck = sendAck
    this._next = 0
    this._received = 0 // frame bytes, each frame once
    this._early = new Map()
    this._earlyBytes = 0
    this._unacked = 0 // frames
    this._timer = null
  }

  receive(data) {
    if (data.byteLength <= SEQUENCE_BYTES) throw new Error('malformed bulk frame')
    const sequence = Number(new DataView(data).getBigUint64(0))
    const frame = new Uint8Array(data, SEQUENCE_BYTES)
    if (sequence < this._next || this._early.has(sequence)) {
      // An acknowledgement can be lost with its stripe, so repeat it.
      this._acknowledge()
      return
    }
    this._received += frame.length
    if (sequence > this._next) {
      this._earlyBytes += frame.length
      if (this._earlyBytes > WINDOWS[BULK]) throw new Error('too much bulk arrived out of order')
      this._early.set(sequence, frame)
    } else {
      this._next += 1
      this._deliver(frame)
      for (let early; (early = this._early.get(this._next)); this._next += 1) {
        this._early.delete(this._next)
        this._earlyBytes -= early.length
        this._deliver(early)
      }
    }
    // Early frames count too, since the agent's pacer follows what arrived.
    this._unacked += 1
    if (this._unacked >= ACK_EVERY_FRAMES) this._acknowledge()
    else this._timer ??= setTimeout(() => this._acknowledge(), ACK_AFTER_MS)
  }

  close() {
    clearTimeout(this._timer)
    this._early.clear()
  }

  _acknowledge() {
    clearTimeout(this._timer)
    this._timer = null
    this._unacked = 0
    const ack = new DataView(new ArrayBuffer(16))
    ack.setBigUint64(0, BigInt(this._next))
    ack.setBigUint64(8, BigInt(this._received))
    this._sendAck(ack.buffer)
  }
}

// Carries the channels over the agent's primary connection, which the caller
// negotiates and passes to accept(), plus the extra connections it offers for bulk.
export class DirectLink {
  constructor({ iceServers = [], createPeerConnection = (config) => new RTCPeerConnection(config), onClose = () => {} } = {}) {
    this._config = { iceServers }
    this._createPeerConnection = createPeerConnection
    this._onClose = onClose
    this._lanes = new Map()
    this._stripes = new Map()
    this._ackTurn = 0
    this.channels = new ChannelSet(this)
    this.channels.oninternal = (message) => this._receiveInternal(message)
    this._bulk = new BulkReceiver((frame) => this.channels.receive(frame), (ack) => this._sendAck(ack))
  }

  accept(dataChannel) {
    const { label } = dataChannel
    this.channels.startTimeout()
    if (!LABELS.includes(label) || this._lanes.has(label)) {
      dataChannel.close()
      this.channels.fail(new Error(`unexpected data channel: ${label}`))
      return
    }
    this._lanes.set(label, dataChannel)
    dataChannel.binaryType = 'arraybuffer'
    dataChannel.onmessage = ({ data }) => {
      if (label === 'bulk') this._receiveBulk(data)
      else if (data instanceof ArrayBuffer) this.channels.receive(new Uint8Array(data))
      else this.channels.fail(new Error('The sender’s agent needs an update.'))
    }
    dataChannel.onclose = () => this.channels.fail(new Error('Connection closed'))
    dataChannel.onopen = () => this._openWhenComplete()
    this._openWhenComplete()
  }

  // ChannelSet calls these two.
  send(_channel, frame) {
    this._lanes.get('control').send(frame)
  }

  close() {
    this._bulk.close()
    for (const id of [...this._stripes.keys()]) this._closeStripe(id)
    for (const dataChannel of this._lanes.values()) {
      dataChannel.onclose = null
      dataChannel.close()
    }
    this._onClose()
  }

  _openWhenComplete() {
    if (this._opened || this.channels.closed) return
    if (!LABELS.every((label) => this._lanes.get(label)?.readyState === 'open')) return
    this._opened = true
    this.channels.open()
  }

  _receiveBulk(data) {
    if (this.channels.closed) return
    try {
      this._bulk.receive(data)
    } catch (error) {
      this.channels.fail(error)
    }
  }

  // Takes turns, so that one stuck stripe cannot hold every acknowledgement.
  _sendAck(ack) {
    const open = [this._lanes.get('bulk'), ...[...this._stripes.values()].map((stripe) => stripe.dataChannel)]
      .filter((dataChannel) => dataChannel?.readyState === 'open')
    for (let tries = 0; tries < open.length; tries += 1) {
      try {
        open[this._ackTurn++ % open.length].send(ack)
        return
      } catch {
        // It is closing. The next one can carry it.
      }
    }
  }

  _receiveInternal(message) {
    switch (message.type) {
      case 'ping':
        this.channels.sendInternal({ type: 'pong', id: message.id })
        break
      case 'stripe_offer':
        void this._answerStripe(message.stripe_id, message.sdp)
        break
      case 'stripe_ice':
        this._stripes.get(message.stripe_id)?.addCandidate(message.candidate)
        break
    }
  }

  // Extra stripes only add speed, so one that fails is dropped without a word.
  async _answerStripe(id, sdp) {
    if (this._stripes.has(id) || this._stripes.size >= MAX_EXTRA_STRIPES) return
    let peer
    try {
      peer = this._createPeerConnection(this._config)
    } catch {
      return // browsers limit how many can exist
    }
    const waiting = []
    const stripe = {
      peer,
      dataChannel: null,
      addCandidate: (candidate) => waiting.push(candidate),
    }
    this._stripes.set(id, stripe)
    const isCurrent = () => this._stripes.get(id) === stripe
    const drop = () => { if (isCurrent()) this._closeStripe(id) }
    peer.onicecandidate = ({ candidate }) => {
      if (candidate && isCurrent()) this.channels.sendInternal({ type: 'stripe_ice', stripe_id: id, candidate })
    }
    peer.onconnectionstatechange = () => {
      if (peer.connectionState === 'failed' || peer.connectionState === 'closed') drop()
    }
    peer.ondatachannel = ({ channel }) => {
      stripe.dataChannel = channel
      channel.binaryType = 'arraybuffer'
      channel.onmessage = ({ data }) => this._receiveBulk(data)
      channel.onclose = drop
    }
    const addCandidate = (candidate) => peer.addIceCandidate(candidate).catch(() => {})
    try {
      await peer.setRemoteDescription({ type: 'offer', sdp })
      stripe.addCandidate = addCandidate
      waiting.forEach(addCandidate)
      const answer = await peer.createAnswer()
      await peer.setLocalDescription(answer)
      if (isCurrent()) this.channels.sendInternal({ type: 'stripe_answer', stripe_id: id, sdp: answer.sdp })
    } catch {
      drop()
    }
  }

  _closeStripe(id) {
    const { peer, dataChannel } = this._stripes.get(id)
    this._stripes.delete(id)
    if (dataChannel) dataChannel.onmessage = dataChannel.onclose = null
    peer.onicecandidate = peer.ondatachannel = peer.onconnectionstatechange = null
    peer.close()
  }
}
