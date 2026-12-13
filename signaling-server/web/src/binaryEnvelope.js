export const FRAME_FILE_CHUNK = 'file_chunk'
export const FRAME_THUMBNAIL = 'thumbnail'
export const FRAME_INDEXED_FILE_CHUNK = 'indexed_file_chunk'
export const FRAME_BULK_ACK = 'bulk_ack'

const KIND_FILE_CHUNK = 0x10
const KIND_THUMBNAIL = 0x11
const KIND_INDEXED_FILE_CHUNK = 0x12
const KIND_BULK_ACK = 0x13
const CHUNK_ENVELOPE_VERSION = 0x01
const CHUNK_ENVELOPE_BYTES = 14
const INDEXED_CHUNK_ENVELOPE_BYTES = 22
const BULK_ACK_BYTES = 26
const MAX_SAFE_UINT64_HI = 0x1fffff
// Cache the last decoded operation id so hot-path chunk decoding avoids per-frame DataView + BigInt allocations.
let lastOpHi = 0
let lastOpLo = 0
let lastOpStr = ''

function parseOperationId(operationId) {
  let operation
  try {
    operation = BigInt(operationId)
  } catch {
    throw new RangeError('operation id must be a uint64 decimal string')
  }
  if (operation <= 0n || operation > 0xffffffffffffffffn) {
    throw new RangeError('operation id must be between 1 and uint64 max')
  }
  return operation
}

function parseUint64NonNegative(value, label) {
  if (typeof value === 'bigint') {
    if (value < 0n || value > 0xffffffffffffffffn) {
      throw new RangeError(`${label} must be a uint64`)
    }
    return value
  }
  if (!Number.isSafeInteger(value) || value < 0) {
    throw new RangeError(`${label} must be a non-negative safe integer`)
  }
  return BigInt(value)
}

function decodeOperationId(data) {
  const hi = ((data[2] << 24) | (data[3] << 16) | (data[4] << 8) | data[5]) >>> 0
  const lo = ((data[6] << 24) | (data[7] << 16) | (data[8] << 8) | data[9]) >>> 0
  if (hi === 0 && lo === 0) throw new Error('file chunk operation id must be nonzero')
  if (hi === lastOpHi && lo === lastOpLo) {
    return lastOpStr
  }
  const operationId = ((BigInt(hi) << 32n) | BigInt(lo)).toString(10)
  lastOpHi = hi
  lastOpLo = lo
  lastOpStr = operationId
  return operationId
}

function decodeSafeUint64(data, offset, label) {
  const hi = ((data[offset] << 24) | (data[offset + 1] << 16) | (data[offset + 2] << 8) | data[offset + 3]) >>> 0
  const lo = ((data[offset + 4] << 24) | (data[offset + 5] << 16) | (data[offset + 6] << 8) | data[offset + 7]) >>> 0
  if (hi > MAX_SAFE_UINT64_HI) throw new RangeError(`${label} exceeds safe integer range`)
  return hi * 4294967296 + lo
}

export function encodeThumbnailEnvelope(index, payload) {
  const out = new Uint8Array(3 + payload.length)
  out[0] = KIND_THUMBNAIL
  out[1] = (index >> 8) & 0xff
  out[2] = index & 0xff
  out.set(payload, 3)
  return out
}

export function encodeChunkEnvelope(operationId, generation, payload) {
  const operation = parseOperationId(operationId)
  if (!Number.isInteger(generation) || generation < 0 || generation > 0xffffffff) {
    throw new RangeError('generation must be a uint32')
  }
  const bytes = payload instanceof Uint8Array ? payload : new Uint8Array(payload)
  const out = new Uint8Array(CHUNK_ENVELOPE_BYTES + bytes.byteLength)
  const view = new DataView(out.buffer)
  out[0] = KIND_FILE_CHUNK
  out[1] = CHUNK_ENVELOPE_VERSION
  view.setBigUint64(2, operation, false)
  view.setUint32(10, generation, false)
  out.set(bytes, CHUNK_ENVELOPE_BYTES)
  return out
}

export function encodeIndexedChunkEnvelope(operationId, generation, chunkIndex, payload) {
  const operation = parseOperationId(operationId)
  if (!Number.isInteger(generation) || generation < 0 || generation > 0xffffffff) {
    throw new RangeError('generation must be a uint32')
  }
  const index = parseUint64NonNegative(chunkIndex, 'chunkIndex')
  const bytes = payload instanceof Uint8Array ? payload : new Uint8Array(payload)
  const out = new Uint8Array(INDEXED_CHUNK_ENVELOPE_BYTES + bytes.byteLength)
  const view = new DataView(out.buffer)
  out[0] = KIND_INDEXED_FILE_CHUNK
  out[1] = CHUNK_ENVELOPE_VERSION
  view.setBigUint64(2, operation, false)
  view.setUint32(10, generation, false)
  view.setBigUint64(14, index, false)
  out.set(bytes, INDEXED_CHUNK_ENVELOPE_BYTES)
  return out
}

export function encodeBulkAck(operationId, nextIndex, uniqueBytes) {
  const operation = parseOperationId(operationId)
  const next = parseUint64NonNegative(nextIndex, 'nextIndex')
  const unique = parseUint64NonNegative(uniqueBytes, 'uniqueBytes')
  const out = new Uint8Array(BULK_ACK_BYTES)
  const view = new DataView(out.buffer)
  out[0] = KIND_BULK_ACK
  out[1] = CHUNK_ENVELOPE_VERSION
  view.setBigUint64(2, operation, false)
  view.setBigUint64(10, next, false)
  view.setBigUint64(18, unique, false)
  return out
}

export function decodeBulkAck(input) {
  const data = input instanceof Uint8Array ? input : new Uint8Array(input)
  if (data[0] !== KIND_BULK_ACK) {
    throw new Error(`unexpected bulk ack frame kind: 0x${(data[0] ?? 0).toString(16).padStart(2, '0')}`)
  }
  if (data.byteLength !== BULK_ACK_BYTES) {
    throw new Error(`bulk ack envelope must be ${BULK_ACK_BYTES} bytes`)
  }
  if (data[1] !== CHUNK_ENVELOPE_VERSION) {
    throw new Error(`unsupported bulk ack version: ${data[1]}`)
  }
  const operationId = decodeOperationId(data)
  const nextIndex = decodeSafeUint64(data, 10, 'nextIndex')
  const uniqueBytes = decodeSafeUint64(data, 18, 'uniqueBytes')
  return {
    type: FRAME_BULK_ACK,
    operationId,
    nextIndex,
    uniqueBytes,
  }
}

export function decodeBinaryEnvelope(input) {
  const data = input instanceof Uint8Array ? input : new Uint8Array(input)
  if (data[0] === KIND_THUMBNAIL) {
    if (data.byteLength < 3) throw new Error('thumbnail envelope too short')
    return { type: FRAME_THUMBNAIL, index: (data[1] << 8) | data[2], payload: data.slice(3) }
  }
  if (data[0] === KIND_FILE_CHUNK) {
    if (data.byteLength < CHUNK_ENVELOPE_BYTES) throw new Error('file chunk envelope too short')
    if (data[1] !== CHUNK_ENVELOPE_VERSION) throw new Error(`unsupported chunk envelope version: ${data[1]}`)
    const operationId = decodeOperationId(data)
    const generation = ((data[10] << 24) | (data[11] << 16) | (data[12] << 8) | data[13]) >>> 0
    return {
      type: FRAME_FILE_CHUNK,
      operationId,
      generation,
      // Zero-copy view over the single-use incoming message buffer; avoids one full-file copy + GC pressure.
      payload: data.subarray(CHUNK_ENVELOPE_BYTES),
    }
  }
  if (data[0] === KIND_INDEXED_FILE_CHUNK) {
    if (data.byteLength < INDEXED_CHUNK_ENVELOPE_BYTES) throw new Error('indexed file chunk envelope too short')
    if (data[1] !== CHUNK_ENVELOPE_VERSION) throw new Error(`unsupported chunk envelope version: ${data[1]}`)
    const operationId = decodeOperationId(data)
    const generation = ((data[10] << 24) | (data[11] << 16) | (data[12] << 8) | data[13]) >>> 0
    const chunkIndex = decodeSafeUint64(data, 14, 'chunkIndex')
    return {
      type: FRAME_INDEXED_FILE_CHUNK,
      operationId,
      generation,
      chunkIndex,
      // Zero-copy view over the single-use incoming message buffer; avoids one full-file copy + GC pressure.
      payload: data.subarray(INDEXED_CHUNK_ENVELOPE_BYTES),
    }
  }
  if (data[0] === KIND_BULK_ACK) {
    return decodeBulkAck(data)
  }
  throw new Error(`unknown binary frame kind: 0x${(data[0] ?? 0).toString(16).padStart(2, '0')}`)
}
