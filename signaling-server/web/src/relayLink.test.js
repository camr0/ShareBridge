import { test } from 'node:test'
import assert from 'node:assert/strict'
import { BULK, INTERNAL } from './channelSet.js'
import { TestNKResponder } from './noiseNkTestResponder.js'
import { connectRelay } from './relayLink.js'

const TEXT = 0x40
const tick = () => new Promise((resolve) => setTimeout(resolve, 5))
const until = async (done) => { while (!done()) await tick() }
const text = (value) => new TextEncoder().encode(value)
const frame = (header, body) => Uint8Array.from([header, ...body])

function record(kind, payload) {
  const out = new Uint8Array(5 + payload.length)
  out[0] = kind
  new DataView(out.buffer).setUint32(1, payload.length)
  out.set(payload, 5)
  return out.buffer
}

// Starts the page's side and answers its handshake as the agent would.
async function start({ forged = false } = {}) {
  const agent = new TestNKResponder()
  const listeners = {}
  const sent = []
  const socket = {
    readyState: 0,
    addEventListener: (type, listener) => { listeners[type] = listener },
    send: (data) => sent.push(data),
    close() { this.closed = true },
  }
  let channels = null
  const result = connectRelay({
    relayURL: 'ws://relay.test', relayToken: 'token', expectedStaticPub: agent.publicKey, websocketFactory: () => socket,
  }).then((set) => { channels = set; return set })
  result.catch(() => {})
  await until(() => listeners.open)
  listeners.open()
  await until(() => sent.length === 2)
  const { msg2, send, recv } = agent.respond(sent[1].subarray(5))
  const push = (kind, payload) => listeners.message({ data: record(kind, payload) })
  push(0, forged ? msg2.fill(1, 32) : msg2)
  await until(() => sent.length === 3 || socket.closed)
  return {
    socket, listeners, sent, result, push,
    get channels() { return channels },
    receive: (header, body) => push(2, send.encrypt(frame(header, body))),
    read: () => sent.splice(0).map((data) => new TextDecoder().decode(recv.decrypt(data.subarray(5)).subarray(1))),
    async ready() {
      this.receive(INTERNAL | TEXT, text('{"type":"ready","version":3}'))
      return result
    },
  }
}

test('the channels run encrypted over the relay after the handshake', async () => {
  const relay = await start()
  assert.equal(new TextDecoder().decode(relay.sent[0]), '{"token":"token"}')
  relay.sent.splice(0, 2)
  assert.deepEqual(relay.read(), ['{"type":"hello","version":3}'])
  const channels = await relay.ready()
  const got = []
  channels.bulk.onmessage = (data) => { got.push(...data) }
  for (const value of [1, 2, 3]) relay.receive(BULK, [value])
  for (const message of ['a', 'b']) channels.control.send(message)
  await until(() => got.length === 3 && relay.sent.length === 2)
  assert.deepEqual(got, [1, 2, 3])
  assert.deepEqual(relay.read(), ['a', 'b'])
})

test('an agent that cannot prove its key is rejected', async () => {
  const { result, socket } = await start({ forged: true })
  await assert.rejects(result, /authentication failed/)
  assert.equal(socket.closed, true)
})

test('tampering and a lost socket close the channels', async (t) => {
  for (const [name, breakIt, expected] of [
    ['tampering', ({ push }) => push(2, new Uint8Array(40)), /authentication failed/],
    ['a second handshake', ({ push }) => push(0, new Uint8Array(48)), /unexpected relay message/],
    ['a lost socket', ({ listeners }) => listeners.close({ reason: 'agent gone' }), /agent gone/],
  ]) {
    await t.test(name, async () => {
      const relay = await start()
      const channels = await relay.ready()
      let reason
      channels.onclose = (error) => { reason = error }
      breakIt(relay)
      await until(() => reason)
      assert.match(reason.message, expected)
      assert.equal(relay.socket.closed, true)
    })
  }
})

test('a socket that closes before the agent answers rejects with its reason', async () => {
  const relay = await start()
  relay.listeners.close({ reason: 'relay quota exceeded' })
  await assert.rejects(relay.result, /relay quota exceeded/)
})

test('the reason the agent sent just before the socket closed is still read', async () => {
  const relay = await start()
  const channels = await relay.ready()
  let reason
  channels.onclose = (error) => { reason = error }
  relay.receive(INTERNAL | TEXT, text('{"type":"error","message":"share has been removed"}'))
  relay.listeners.close({ reason: '' })
  await until(() => reason)
  assert.equal(reason.message, 'share has been removed')
})
