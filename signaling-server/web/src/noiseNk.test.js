import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import { NoiseNKInitiator, x25519Supported } from './noiseNk.js'

const SUITE = 'Noise_NK_25519_AESGCM_SHA256'
const hex = (text) => Uint8Array.from(Buffer.from(text, 'hex'))
const toHex = (bytes) => Buffer.from(bytes).toString('hex')

// Vectors: cacophony.txt (noiseprotocol/noise_wiki), the same file the Go responder test replays.
test('replays the official NK vector byte for byte', async () => {
  const doc = JSON.parse(await readFile(new URL('../../../testdata/external/cacophony.txt', import.meta.url), 'utf8'))
  const vector = doc.vectors.find((candidate) => candidate.name === SUITE)
  const [first, second, ...transport] = vector.messages

  const initiator = await NoiseNKInitiator.create({
    remoteStaticPub: await publicFromPrivate(hex(vector.resp_static)),
    prologue: hex(vector.init_prologue),
    ephemeralPrivate: hex(vector.init_ephemeral),
  })
  assert.equal(toHex(await initiator.writeMessage1(hex(first.payload))), first.ciphertext)
  const { payload, send, recv } = await initiator.readMessage2(hex(second.ciphertext))
  assert.equal(toHex(payload), second.payload)

  for (const [index, message] of transport.entries()) {
    if (index % 2 === 0) assert.equal(toHex(await send.encrypt(hex(message.payload))), message.ciphertext)
    else assert.equal(toHex(await recv.decrypt(hex(message.ciphertext))), message.payload)
  }
})

test('rejects a tampered handshake reply and a short one', async () => {
  const initiator = await NoiseNKInitiator.create({ remoteStaticPub: new Uint8Array(32).fill(9) })
  await assert.rejects(() => initiator.readMessage2(new Uint8Array(10)), /too short/)
  await assert.rejects(() => initiator.readMessage2(new Uint8Array(48).fill(7)))
})

test('requires a 32-byte remote static key and rejects an all-zero key', async () => {
  await assert.rejects(() => NoiseNKInitiator.create({ remoteStaticPub: new Uint8Array(65) }), /32 bytes/)
  const zero = await NoiseNKInitiator.create({ remoteStaticPub: new Uint8Array(32) })
  await assert.rejects(() => zero.writeMessage1())
})

test('detects X25519 support', async () => {
  assert.equal(await x25519Supported(), true)
})

// X25519 public key for a raw private scalar, via the WebCrypto jwk export.
async function publicFromPrivate(rawPrivate) {
  const prefix = Uint8Array.from([0x30, 0x2e, 0x02, 0x01, 0x00, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x6e, 0x04, 0x22, 0x04, 0x20])
  const key = await crypto.subtle.importKey('pkcs8', Buffer.concat([prefix, rawPrivate]), { name: 'X25519' }, true, ['deriveBits'])
  return Uint8Array.from(Buffer.from((await crypto.subtle.exportKey('jwk', key)).x, 'base64url'))
}
