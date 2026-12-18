// Test-only Noise_NK_25519_AESGCM_SHA256 responder on node:crypto, independent of the browser code.
import { createCipheriv, createDecipheriv, createHash, createHmac, createPublicKey, diffieHellman, generateKeyPairSync } from 'node:crypto'
import { NOISE_PROLOGUE } from './noiseNk.js'

const sha256 = (...parts) => createHash('sha256').update(Buffer.concat(parts)).digest()
const hmac = (key, ...parts) => createHmac('sha256', key).update(Buffer.concat(parts)).digest()
const X25519_DER_PREFIX = Buffer.from('302a300506032b656e032100', 'hex')

function hkdf2(chainingKey, ikm) {
  const temp = hmac(chainingKey, ikm)
  const out1 = hmac(temp, Buffer.from([1]))
  return [out1, hmac(temp, out1, Buffer.from([2]))]
}

class Cipher {
  constructor(key) { this.key = key; this.n = 0 }
  nonce() { const iv = Buffer.alloc(12); iv.writeBigUInt64BE(BigInt(this.n++), 4); return iv }
  encrypt(plaintext, ad = Buffer.alloc(0)) {
    const cipher = createCipheriv('aes-256-gcm', this.key, this.nonce()).setAAD(ad)
    return new Uint8Array(Buffer.concat([cipher.update(plaintext), cipher.final(), cipher.getAuthTag()]))
  }
  decrypt(ciphertext, ad = Buffer.alloc(0)) {
    const data = Buffer.from(ciphertext)
    const decipher = createDecipheriv('aes-256-gcm', this.key, this.nonce()).setAAD(ad).setAuthTag(data.subarray(-16))
    return new Uint8Array(Buffer.concat([decipher.update(data.subarray(0, -16)), decipher.final()]))
  }
}

export class TestNKResponder {
  constructor() {
    const { publicKey, privateKey } = generateKeyPairSync('x25519')
    this.staticPrivate = privateKey
    this.publicKey = new Uint8Array(publicKey.export({ format: 'der', type: 'spki' }).subarray(-32))
  }

  // Consumes msg1 and returns { msg2, send, recv } from the responder's point of view.
  respond(msg1) {
    let h = Buffer.alloc(32)
    h.write('Noise_NK_25519_AESGCM_SHA256')
    let ck = h
    const mixHash = (data) => { h = sha256(h, data) }
    let cipher = null
    const mixKey = (dhOutput) => {
      let key;
      [ck, key] = hkdf2(ck, dhOutput)
      cipher = new Cipher(key)
    }
    mixHash(NOISE_PROLOGUE)
    mixHash(this.publicKey)
    const remoteEphemeral = Buffer.from(msg1.subarray(0, 32))
    mixHash(remoteEphemeral)
    const remote = createPublicKey({ key: Buffer.concat([X25519_DER_PREFIX, remoteEphemeral]), format: 'der', type: 'spki' })
    mixKey(diffieHellman({ privateKey: this.staticPrivate, publicKey: remote }))
    cipher.decrypt(msg1.subarray(32), h) // empty payload; throws on a bad tag
    mixHash(msg1.subarray(32))

    const ephemeral = generateKeyPairSync('x25519')
    const ephemeralPublic = ephemeral.publicKey.export({ format: 'der', type: 'spki' }).subarray(-32)
    mixHash(ephemeralPublic)
    mixKey(diffieHellman({ privateKey: ephemeral.privateKey, publicKey: remote }))
    const tag = cipher.encrypt(Buffer.alloc(0), h)
    mixHash(tag)
    const [recvKey, sendKey] = hkdf2(ck, Buffer.alloc(0))
    return { msg2: new Uint8Array(Buffer.concat([ephemeralPublic, tag])), send: new Cipher(sendKey), recv: new Cipher(recvKey) }
  }
}
