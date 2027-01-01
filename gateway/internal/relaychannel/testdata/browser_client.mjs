// Browser-side half of interop_test.go: the real SecureRelayChannel against the Go gateway.
import { SecureRelayChannel } from '../../../../signaling-server/web/src/secureRelayChannel.js'

const [relayURL, relayToken, gatewayPubHex] = process.argv.slice(2)
const pattern = (length, seed) => Uint8Array.from({ length }, (_, index) => (index * seed) % 251)
const sameBytes = (left, right) => left.length === right.length && left.every((byte, index) => byte === right[index])

const channel = new SecureRelayChannel({ relayURL, relayToken, expectedStaticPub: Uint8Array.from(Buffer.from(gatewayPubHex, 'hex')) })
const bulk = []
const bulkSeen = new Promise((resolve) => {
  channel.bulk.onmessage = (event) => {
    bulk.push(new Uint8Array(event.data))
    if (bulk.length === 2) resolve()
  }
})

await channel.start()
// The channel set owns control.onmessage until the transport handshake completes.
const pong = new Promise((resolve) => { channel.control.onmessage = (event) => resolve(event.data) })
await channel.control.send('ping')
await channel.bulk.send(pattern(200_000, 3))
const timeout = setTimeout(() => { console.error('timed out'); process.exit(1) }, 10_000)
if ((await pong) !== 'pong') throw new Error('bad control reply')
await bulkSeen
const echo = bulk.find((bytes) => bytes.length === 200_000)
const fromGateway = bulk.find((bytes) => bytes.length === 150_000)
if (!echo || !sameBytes(echo, pattern(200_000, 3))) throw new Error('bulk echo mismatch')
if (!fromGateway || !sameBytes(fromGateway, pattern(150_000, 5))) throw new Error('gateway bulk mismatch')
clearTimeout(timeout)
console.log('OK')
channel.close()
process.exit(0)
