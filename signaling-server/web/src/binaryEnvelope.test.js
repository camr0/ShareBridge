import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  decodeBinaryEnvelope,
  decodeBulkAck,
  encodeBulkAck,
  encodeChunkEnvelope,
  encodeIndexedChunkEnvelope,
  encodeThumbnailEnvelope,
  FRAME_BULK_ACK,
  FRAME_FILE_CHUNK,
  FRAME_INDEXED_FILE_CHUNK,
  FRAME_THUMBNAIL,
} from './binaryEnvelope.js'

test('decodes typed thumbnail envelope', () => {
  const encoded = encodeThumbnailEnvelope(258, new Uint8Array([1, 2, 3]))
  const decoded = decodeBinaryEnvelope(encoded)
  assert.equal(decoded.type, FRAME_THUMBNAIL)
  assert.equal(decoded.index, 258)
  assert.deepEqual([...decoded.payload], [1, 2, 3])
})

test('rejects untyped binary under protocol v2', () => {
  assert.throws(() => decodeBinaryEnvelope(new Uint8Array([9, 8, 7])), /unknown binary frame kind/i)
})

test('decodes v1 file chunk envelope without losing uint64 precision', () => {
  const encoded = encodeChunkEnvelope('18446744073709551615', 0xfedcba98, new Uint8Array([4, 5, 6]))
  const decoded = decodeBinaryEnvelope(encoded)
  assert.equal(decoded.type, FRAME_FILE_CHUNK)
  assert.equal(decoded.operationId, '18446744073709551615')
  assert.equal(decoded.generation, 0xfedcba98)
  assert.deepEqual([...decoded.payload], [4, 5, 6])
  assert.equal(decoded.payload.buffer, encoded.buffer)
  assert.equal(decoded.payload.byteOffset, 14)

  // Cache hit and cache miss across distinct uint64 ids sharing high or low 32-bit halves.
  for (const id of ['18446744073709551615', '18446744073709551614', '4294967295', '4294967296', '4294967296']) {
    assert.equal(decodeBinaryEnvelope(encodeChunkEnvelope(id, 0, new Uint8Array([1]))).operationId, id)
  }
})

test('rejects malformed and unsupported file chunk envelopes', () => {
  assert.throws(() => decodeBinaryEnvelope(new Uint8Array([0x10, 0x01])), /too short/i)
  assert.throws(() => decodeBinaryEnvelope(new Uint8Array(14).fill(0).map((value, index) => index === 0 ? 0x10 : index === 1 ? 0x02 : value)), /version/i)
  assert.throws(() => encodeChunkEnvelope('0', 0, new Uint8Array()), /operation/i)
})


test('encodes and decodes 0x12 indexed file chunk envelope with zero-copy payload and safe chunkIndex', () => {
  const payload = new Uint8Array([10, 20, 30, 40])
  const encoded = encodeIndexedChunkEnvelope('18446744073709551615', 0, Number.MAX_SAFE_INTEGER, payload)
  assert.equal(encoded.byteLength, 22 + payload.byteLength)
  assert.equal(encoded[0], 0x12)
  assert.equal(encoded[1], 0x01)

  const decoded = decodeBinaryEnvelope(encoded)
  assert.equal(decoded.type, FRAME_INDEXED_FILE_CHUNK)
  assert.equal(decoded.operationId, '18446744073709551615')
  assert.equal(decoded.generation, 0)
  assert.equal(decoded.chunkIndex, Number.MAX_SAFE_INTEGER)
  assert.deepEqual([...decoded.payload], [10, 20, 30, 40])
  assert.equal(decoded.payload.buffer, encoded.buffer)
  assert.equal(decoded.payload.byteOffset, 22)

  // Verify chunkIndex = 0 and operationId cache reuse across mixed 0x10 and 0x12 frames.
  const zeroIdx = decodeBinaryEnvelope(encodeIndexedChunkEnvelope('4294967296', 7, 0, new Uint8Array([99])))
  assert.equal(zeroIdx.operationId, '4294967296')
  assert.equal(zeroIdx.generation, 7)
  assert.equal(zeroIdx.chunkIndex, 0)
  assert.deepEqual([...zeroIdx.payload], [99])
  assert.equal(decodeBinaryEnvelope(encodeChunkEnvelope('4294967296', 0, new Uint8Array([1]))).operationId, '4294967296')
})

test('rejects malformed or out-of-range 0x12 indexed file chunk envelopes', () => {
  assert.throws(() => decodeBinaryEnvelope(new Uint8Array(21).fill(0).map((v, i) => i === 0 ? 0x12 : i === 1 ? 0x01 : v)), /too short/i)
  assert.throws(() => decodeBinaryEnvelope(new Uint8Array(22).fill(0).map((v, i) => i === 0 ? 0x12 : i === 1 ? 0x02 : v)), /version/i)
  const overflow = encodeIndexedChunkEnvelope('42', 0, BigInt(Number.MAX_SAFE_INTEGER) + 1n, new Uint8Array([1]))
  assert.throws(() => decodeBinaryEnvelope(overflow), /safe integer/i)
  assert.throws(() => encodeIndexedChunkEnvelope('42', 0, -1, new Uint8Array([1])), /chunkIndex/i)
})

test('encodes and decodes 0x13 bulk ack fixed 26-byte frame', () => {
  const encoded = encodeBulkAck('9876543210987654321', 42, 2_752_512)
  assert.equal(encoded.byteLength, 26)
  assert.equal(encoded[0], 0x13)
  assert.equal(encoded[1], 0x01)

  const decoded = decodeBulkAck(encoded)
  assert.deepEqual(decoded, {
    type: FRAME_BULK_ACK,
    operationId: '9876543210987654321',
    nextIndex: 42,
    uniqueBytes: 2_752_512,
  })
  assert.deepEqual(decodeBinaryEnvelope(encoded), decoded)

  const maxSafe = decodeBulkAck(encodeBulkAck('1', Number.MAX_SAFE_INTEGER, Number.MAX_SAFE_INTEGER))
  assert.equal(maxSafe.nextIndex, Number.MAX_SAFE_INTEGER)
  assert.equal(maxSafe.uniqueBytes, Number.MAX_SAFE_INTEGER)
})

test('rejects malformed 0x13 bulk ack frames', () => {
  assert.throws(() => decodeBulkAck(new Uint8Array([0x13, 0x01, 0x00])), /26 bytes/i)
  const extraByte = new Uint8Array(27)
  extraByte[0] = 0x13
  extraByte[1] = 0x01
  assert.throws(() => decodeBulkAck(extraByte), /26 bytes/i)
  const badVersion = encodeBulkAck('7', 1, 10)
  badVersion[1] = 0x02
  assert.throws(() => decodeBulkAck(badVersion), /version/i)
  const wrongKind = encodeChunkEnvelope('7', 0, new Uint8Array(12))
  assert.throws(() => decodeBulkAck(wrongKind), /kind/i)
  const unsafeUnique = encodeBulkAck('7', 1, BigInt(Number.MAX_SAFE_INTEGER) + 1n)
  assert.throws(() => decodeBulkAck(unsafeUnique), /safe integer/i)
})
