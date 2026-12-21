// Noise_NK_25519_AESGCM_SHA256 initiator on WebCrypto only (no bundled crypto).
const PROTOCOL_NAME = 'Noise_NK_25519_AESGCM_SHA256'
const subtle = globalThis.crypto?.subtle
const EMPTY = new Uint8Array(0)
const TAG_BYTES = 16
const DH_BYTES = 32
// DER prefix for wrapping a raw X25519 private key as PKCS#8 (WebCrypto has no raw private import).
const PKCS8_X25519_PREFIX = Uint8Array.from([0x30, 0x2e, 0x02, 0x01, 0x00, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x6e, 0x04, 0x22, 0x04, 0x20])

export const NOISE_PROLOGUE = new TextEncoder().encode('sharebridge-relay-v1')

export async function x25519Supported() {
  if (!subtle) return false
  if (typeof SubtleCrypto !== 'undefined' && typeof SubtleCrypto.supports === 'function') {
    return SubtleCrypto.supports('generateKey', 'X25519')
  }
  try {
    await subtle.generateKey({ name: 'X25519' }, false, ['deriveBits'])
    return true
  } catch {
    return false
  }
}

export class CipherState {
  #key
  #n = 0

  constructor(key) {
    this.#key = key
  }

  async encrypt(plaintext, additionalData = EMPTY) {
    return new Uint8Array(await subtle.encrypt({ name: 'AES-GCM', iv: this.#nextNonce(), additionalData }, this.#key, plaintext))
  }

  async decrypt(ciphertext, additionalData = EMPTY) {
    const iv = this.#nextNonce()
    try {
      return new Uint8Array(await subtle.decrypt({ name: 'AES-GCM', iv, additionalData }, this.#key, ciphertext))
    } catch {
      throw new Error('noise: AEAD authentication failed')
    }
  }

  // The counter moves before the async call so concurrent callers never share a nonce.
  #nextNonce() {
    if (this.#n >= Number.MAX_SAFE_INTEGER) throw new Error('noise: nonce exhausted')
    const iv = new Uint8Array(12)
    const view = new DataView(iv.buffer)
    view.setUint32(4, Math.floor(this.#n / 2 ** 32))
    view.setUint32(8, this.#n % 2 ** 32)
    this.#n += 1
    return iv
  }
}

const importAesKey = (raw) => subtle.importKey('raw', raw, { name: 'AES-GCM' }, false, ['encrypt', 'decrypt'])

export class NoiseNKInitiator {
  #h
  #ck
  #cipher = null
  #ephemeral
  #remoteStatic

  // ephemeralPrivate (raw 32 bytes) is only for known-answer tests.
  static async create({ remoteStaticPub, prologue = NOISE_PROLOGUE, ephemeralPrivate }) {
    if (!(remoteStaticPub instanceof Uint8Array) || remoteStaticPub.length !== DH_BYTES) {
      throw new Error('noise: remote static key must be 32 bytes')
    }
    const initiator = new NoiseNKInitiator()
    const name = new TextEncoder().encode(PROTOCOL_NAME)
    initiator.#h = new Uint8Array(32)
    initiator.#h.set(name)
    initiator.#ck = initiator.#h.slice()
    await initiator.#mixHash(prologue)
    await initiator.#mixHash(remoteStaticPub) // NK pre-message: the responder's static key
    initiator.#remoteStatic = await importPublic(remoteStaticPub)
    initiator.#ephemeral = await newEphemeral(ephemeralPrivate)
    return initiator
  }

  // -> e, es
  async writeMessage1(payload = EMPTY) {
    await this.#mixHash(this.#ephemeral.publicBytes)
    await this.#mixKey(await dh(this.#ephemeral.privateKey, this.#remoteStatic))
    return concat(this.#ephemeral.publicBytes, await this.#encryptAndHash(payload))
  }

  // <- e, ee; returns the payload and the send/receive transport ciphers.
  async readMessage2(message) {
    if (message.length < DH_BYTES + TAG_BYTES) throw new Error('noise: message is too short')
    const remoteEphemeral = message.subarray(0, DH_BYTES)
    await this.#mixHash(remoteEphemeral)
    await this.#mixKey(await dh(this.#ephemeral.privateKey, await importPublic(remoteEphemeral)))
    const payload = await this.#decryptAndHash(message.subarray(DH_BYTES))
    const [sendKey, recvKey] = await hkdf2(this.#ck, EMPTY)
    return { payload, send: new CipherState(await importAesKey(sendKey)), recv: new CipherState(await importAesKey(recvKey)) }
  }

  async #mixHash(data) {
    this.#h = new Uint8Array(await subtle.digest('SHA-256', concat(this.#h, data)))
  }

  async #mixKey(ikm) {
    const [ck, key] = await hkdf2(this.#ck, ikm)
    this.#ck = ck
    this.#cipher = new CipherState(await importAesKey(key))
  }

  async #encryptAndHash(plaintext) {
    const out = this.#cipher ? await this.#cipher.encrypt(plaintext, this.#h) : plaintext
    await this.#mixHash(out)
    return out
  }

  async #decryptAndHash(ciphertext) {
    const plaintext = this.#cipher ? await this.#cipher.decrypt(ciphertext, this.#h) : ciphertext
    await this.#mixHash(ciphertext)
    return plaintext
  }
}

async function newEphemeral(rawPrivate) {
  let privateKey
  if (rawPrivate) {
    privateKey = await subtle.importKey('pkcs8', concat(PKCS8_X25519_PREFIX, rawPrivate), { name: 'X25519' }, true, ['deriveBits'])
    const { x } = await subtle.exportKey('jwk', privateKey)
    return { privateKey, publicBytes: base64UrlToBytes(x) }
  }
  const pair = await subtle.generateKey({ name: 'X25519' }, false, ['deriveBits'])
  return { privateKey: pair.privateKey, publicBytes: new Uint8Array(await subtle.exportKey('raw', pair.publicKey)) }
}

const importPublic = (raw) => subtle.importKey('raw', raw, { name: 'X25519' }, false, [])

async function dh(privateKey, publicKey) {
  return new Uint8Array(await subtle.deriveBits({ name: 'X25519', public: publicKey }, privateKey, 256))
}

// Noise HKDF with two outputs, built from HMAC-SHA256.
async function hkdf2(chainingKey, ikm) {
  const tempKey = await hmac(chainingKey, ikm)
  const out1 = await hmac(tempKey, Uint8Array.of(1))
  const out2 = await hmac(tempKey, concat(out1, Uint8Array.of(2)))
  return [out1, out2]
}

async function hmac(key, data) {
  const imported = await subtle.importKey('raw', key, { name: 'HMAC', hash: 'SHA-256' }, false, ['sign'])
  return new Uint8Array(await subtle.sign('HMAC', imported, data))
}

function concat(...parts) {
  const out = new Uint8Array(parts.reduce((total, part) => total + part.length, 0))
  let offset = 0
  for (const part of parts) {
    out.set(part, offset)
    offset += part.length
  }
  return out
}

function base64UrlToBytes(text) {
  return Uint8Array.from(atob(text.replace(/-/g, '+').replace(/_/g, '/')), (char) => char.charCodeAt(0))
}
