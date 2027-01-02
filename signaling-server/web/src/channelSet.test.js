import { test } from 'node:test'
import assert from 'node:assert/strict'
import { AgentError, BULK, ChannelSet, CONTROL, INTERNAL, MAX_FRAME, MEDIA, WINDOWS } from './channelSet.js'

const TEXT = 0x40
const MORE = 0x80

const frame = (header, body = new Uint8Array(0)) => {
  const bytes = typeof body === 'string' ? new TextEncoder().encode(body) : body
  const out = new Uint8Array(1 + bytes.length)
  out[0] = header
  out.set(bytes, 1)
  return out
}
const internal = (message) => frame(INTERNAL | TEXT, JSON.stringify(message))
const tick = () => new Promise((resolve) => setImmediate(resolve))

function openSet() {
  const sent = []
  const link = { closed: 0, send: (channel, bytes) => sent.push({ channel, bytes }), close() { this.closed += 1 } }
  const set = new ChannelSet(link)
  set.open()
  set.receive(internal({ type: 'ready', version: 3 }))
  sent.length = 0
  const closedWith = []
  set.onclose = (error) => closedWith.push(error)
  return { set, link, sent, closedWith }
}

test('the handshake decides when the channels are ready', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  for (const [reply, expected] of [
    [{ type: 'ready', version: 3 }, null],
    [{ type: 'ready', version: 4 }, /different versions/],
    [{ type: 'error', message: 'share has been removed' }, /share has been removed/],
    [null, /did not answer/],
  ]) {
    const sent = []
    const set = new ChannelSet({ send: (_channel, bytes) => sent.push(bytes), close() {} })
    set.startTimeout()
    set.open()
    assert.deepEqual(sent, [internal({ type: 'hello', version: 3 })])
    if (reply) set.receive(internal(reply))
    else t.mock.timers.tick(10_000)
    if (!expected) {
      assert.equal(await set.ready, set)
      t.mock.timers.tick(10_000)
      assert.equal(set.closed, false)
    } else {
      await assert.rejects(set.ready, expected)
      assert.equal(set.closed, true)
    }
  }
})

test('each channel delivers whole messages in order, one at a time, without waiting for another', async () => {
  const { set } = openSet()
  const got = []
  let release
  set.receive(frame(MEDIA | TEXT, 'early')) // before the handler is set
  set.media.onmessage = (data) => {
    got.push(data)
    return data === 'early' ? new Promise((resolve) => { release = resolve }) : undefined
  }
  set.bulk.onmessage = (data) => { got.push(data) }
  const start = new Uint8Array(MAX_FRAME - 1).fill(7)
  set.receive(frame(MEDIA | MORE, start))
  set.receive(frame(BULK | TEXT, 'bulk'))
  set.receive(frame(MEDIA, new Uint8Array([8, 9])))
  set.receive(frame(MEDIA))
  assert.deepEqual(got, ['early', 'bulk'])
  release()
  await tick()
  assert.equal(got[2].length, start.length + 2)
  assert.deepEqual([...got[2].slice(-3)], [7, 8, 9])
  assert.equal(got[3].length, 0)
})

test('the page reports consumed messages after each eighth of a window', async () => {
  const { set, sent } = openSet()
  const body = new Uint8Array(MAX_FRAME - 1)
  const cost = body.length + 256
  let release
  let held = false
  set.media.onmessage = () => (held ? new Promise((resolve) => { release = resolve }) : undefined)
  const step = Math.ceil(WINDOWS[MEDIA] / 8 / cost)
  for (let i = 1; i < step; i += 1) set.receive(frame(MEDIA, body))
  assert.equal(sent.length, 0)
  held = true
  set.receive(frame(MEDIA, body))
  assert.equal(sent.length, 0, 'not consumed while its handler runs')
  release()
  await tick()
  assert.equal(sent.length, 1)
  const credit = new DataView(sent[0].bytes.buffer)
  assert.deepEqual([credit.getUint8(0), credit.getUint8(1), credit.getBigUint64(2)], [INTERNAL, MEDIA, BigInt(step * cost)])
})

test('a slow consumer may hold a full window, and more than that closes the connection', () => {
  const { set, closedWith } = openSet()
  set.media.onmessage = () => new Promise(() => {})
  const body = new Uint8Array(MAX_FRAME - 1)
  for (let used = body.length + 256; used <= WINDOWS[MEDIA]; used += body.length + 256) set.receive(frame(MEDIA, body))
  assert.equal(set.closed, false)
  set.receive(frame(MEDIA, body))
  assert.match(closedWith[0].message, /window/)
})

test('broken frames and failing handlers close the connection once', async () => {
  const full = new Uint8Array(MAX_FRAME - 1)
  for (const frames of [
    [new Uint8Array(0)],
    [frame(7)],
    [frame(BULK | MORE, 'short')],
    [frame(BULK | MORE, full), frame(BULK | TEXT, 'text')],
    Array(17).fill(frame(BULK | MORE, full)),
    [frame(INTERNAL | TEXT, 'not json')],
    [frame(CONTROL | TEXT, 'throws')],
    [frame(CONTROL | TEXT, 'rejects')],
  ]) {
    const { set, link, closedWith } = openSet()
    set.control.onmessage = (data) => {
      if (data === 'throws') throw new Error('handler')
      return Promise.reject(new Error('handler'))
    }
    frames.forEach((each) => set.receive(each))
    await tick()
    set.close()
    assert.equal(closedWith.length, 1)
    assert.equal(link.closed, 1)
    assert.throws(() => set.control.send('{}'), /closed/)
  }
})

test('a link that cannot send closes the connection', () => {
  const { set, link, closedWith } = openSet()
  link.send = () => { throw new Error('buffer full') }
  set.control.send('{}')
  assert.match(closedWith[0].message, /buffer full/)
})

test('the reason the agent gives for closing reaches the application', () => {
  const { set, closedWith } = openSet()
  set.receive(internal({ type: 'error', message: 'share has been paused' }))
  assert.ok(closedWith[0] instanceof AgentError)
  assert.equal(closedWith[0].message, 'share has been paused')
})
