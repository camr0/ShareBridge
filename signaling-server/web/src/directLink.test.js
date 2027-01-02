import { test } from 'node:test'
import assert from 'node:assert/strict'
import { BULK, INTERNAL, WINDOWS } from './channelSet.js'
import { DirectLink } from './directLink.js'

const TEXT = 0x40
const tick = () => new Promise((resolve) => setImmediate(resolve))

function dataChannel(label) {
  return {
    label, readyState: 'connecting', sent: [],
    send(data) { this.sent.push(new Uint8Array(data.buffer ?? data)) },
    close() { this.readyState = 'closed' },
    open() { this.readyState = 'open'; this.onopen?.() },
  }
}

const bytes = (...parts) => Uint8Array.from(parts.flatMap((part) => [...(typeof part === 'string' ? new TextEncoder().encode(part) : part)])).buffer
const internal = (message) => bytes([INTERNAL | TEXT], JSON.stringify(message))
const readInternal = (sent) => JSON.parse(new TextDecoder().decode(sent.slice(1)))
function bulk(sequence, body) {
  const header = new DataView(new ArrayBuffer(8))
  header.setBigUint64(0, BigInt(sequence))
  return bytes(new Uint8Array(header.buffer), [BULK], body)
}
const readAck = (sent) => {
  const view = new DataView(sent.buffer)
  return [Number(view.getBigUint64(0)), Number(view.getBigUint64(8))]
}

function connect() {
  const peers = []
  const link = new DirectLink({
    createPeerConnection: () => {
      const peer = {
        candidates: [],
        async setRemoteDescription({ sdp }) { if (sdp === 'bad') throw new Error('bad offer') },
        async createAnswer() { return { type: 'answer', sdp: 'answer' } },
        async setLocalDescription() {},
        async addIceCandidate(candidate) { this.candidates.push(candidate) },
        close() { this.closed = true },
      }
      peers.push(peer)
      return peer
    },
  })
  const lanes = Object.fromEntries(['bulk', 'control', 'media', 'thumbs'].map((label) => [label, dataChannel(label)]))
  for (const lane of Object.values(lanes)) link.accept(lane)
  const got = []
  link.channels.bulk.onmessage = (data) => { got.push(...data) }
  return { link, channels: link.channels, lanes, peers, got }
}

async function openStripe({ lanes, peers }, id) {
  lanes.control.onmessage({ data: internal({ type: 'stripe_offer', stripe_id: id, sdp: 'offer' }) })
  await tick()
  const channel = dataChannel(`bulk-stripe-${id}`)
  channel.readyState = 'open'
  peers.at(-1).ondatachannel({ channel })
  return channel
}

test('the channels open once every data channel has, and close with any of them', async () => {
  const { channels, lanes } = connect()
  for (const label of ['bulk', 'media', 'control']) lanes[label].open()
  assert.equal(lanes.control.sent.length, 0)
  lanes.thumbs.open()
  assert.deepEqual(readInternal(lanes.control.sent[0]), { type: 'hello', version: 3 })
  lanes.control.onmessage({ data: internal({ type: 'ready', version: 3 }) })
  await channels.ready
  lanes.media.onclose()
  assert.equal(channels.closed, true)
  assert.ok(Object.values(lanes).every((lane) => lane.readyState === 'closed'))
})

test('bulk from several stripes is delivered once and in order', async () => {
  const connection = connect()
  const { lanes, got } = connection
  Object.values(lanes).forEach((lane) => lane.open())
  const stripe = await openStripe(connection, 1)
  stripe.onmessage({ data: bulk(1, [1]) })
  stripe.onmessage({ data: bulk(3, [3]) })
  assert.deepEqual(got, [])
  lanes.bulk.onmessage({ data: bulk(0, [0]) })
  lanes.bulk.onmessage({ data: bulk(1, [1]) })
  stripe.onmessage({ data: bulk(2, [2]) })
  assert.deepEqual(got, [0, 1, 2, 3])
})

test('acknowledgements report what arrived, repeat on duplicates and avoid closed stripes', async (t) => {
  const connection = connect()
  const { lanes } = connection
  Object.values(lanes).forEach((lane) => lane.open())
  const stripe = await openStripe(connection, 1)
  t.mock.timers.enable({ apis: ['setTimeout'] })
  const acks = () => [...lanes.bulk.sent, ...stripe.sent].map(readAck).sort((a, b) => a[1] - b[1])

  lanes.bulk.onmessage({ data: bulk(0, [0]) })
  lanes.bulk.onmessage({ data: bulk(2, [2, 2]) }) // early, so it counts as arrived only
  assert.deepEqual(acks(), [])
  t.mock.timers.tick(15)
  assert.deepEqual(acks(), [[1, 5]])
  for (let sequence = 3; sequence < 11; sequence += 1) lanes.bulk.onmessage({ data: bulk(sequence, [1]) })
  assert.deepEqual(acks().at(-1), [1, 21])
  assert.equal(stripe.sent.length, 1, 'stripes take turns')

  lanes.bulk.sent.length = stripe.sent.length = 0
  stripe.readyState = 'closing'
  for (let i = 0; i < 2; i += 1) lanes.bulk.onmessage({ data: bulk(0, [0]) })
  assert.deepEqual(lanes.bulk.sent.map(readAck), [[1, 21], [1, 21]])
})

test('bulk that never becomes complete is limited to the window', async () => {
  const { lanes, channels } = connect()
  Object.values(lanes).forEach((lane) => lane.open())
  const body = new Uint8Array(8 << 20)
  const view = new DataView(new ArrayBuffer(9 + body.length))
  for (let sequence = 1; sequence <= WINDOWS[BULK] / body.length; sequence += 1) {
    assert.equal(channels.closed, false)
    view.setBigUint64(0, BigInt(sequence))
    lanes.bulk.onmessage({ data: view.buffer.slice(0) })
  }
  assert.equal(channels.closed, true)
})

test('a stripe is negotiated over control, and losing it costs nothing', async () => {
  const connection = connect()
  const { channels, lanes, peers } = connection
  Object.values(lanes).forEach((lane) => lane.open())
  lanes.control.onmessage({ data: internal({ type: 'ping', id: 7 }) })
  lanes.control.onmessage({ data: internal({ type: 'stripe_offer', stripe_id: 1, sdp: 'offer' }) })
  lanes.control.onmessage({ data: internal({ type: 'stripe_ice', stripe_id: 1, candidate: { candidate: 'a' } }) })
  await tick()
  peers[0].onicecandidate({ candidate: { candidate: 'b' } })
  assert.deepEqual(lanes.control.sent.slice(1).map(readInternal), [
    { type: 'pong', id: 7 },
    { type: 'stripe_answer', stripe_id: 1, sdp: 'answer' },
    { type: 'stripe_ice', stripe_id: 1, candidate: { candidate: 'b' } },
  ])
  assert.deepEqual(peers[0].candidates, [{ candidate: 'a' }])

  peers[0].connectionState = 'failed'
  peers[0].onconnectionstatechange()
  lanes.control.onmessage({ data: internal({ type: 'stripe_offer', stripe_id: 2, sdp: 'bad' }) })
  await tick()
  assert.deepEqual(peers.map((peer) => peer.closed), [true, true])
  assert.equal(channels.closed, false)

  await openStripe(connection, 3)
  channels.close()
  assert.equal(peers[2].closed, true)
})
