// Browser half of TestBrowserJSOverRelay: the page's own relay link against the Go agent.
import { connectRelay } from '../../../../signaling-server/web/src/relayLink.js'

const [relayURL, agentKeyHex, sizeText] = process.argv.slice(2)
const channels = await connectRelay({ relayURL, relayToken: 'jwt', expectedStaticPub: Uint8Array.from(Buffer.from(agentKeyHex, 'hex')) })
const arrivals = [channels.media, channels.thumbs, channels.bulk].map((channel) => new Promise((resolve) => {
  let received = 0
  channel.onmessage = (data) => {
    if (typeof data === 'string') {
      resolve(received)
      return
    }
    if (!data.every((byte, index) => byte === index % 251)) throw new Error('wrong bytes')
    received += data.length
  }
}))
channels.onclose = (error) => { console.error(error); process.exit(1) }
channels.control.send('send')
for (const received of await Promise.all(arrivals)) {
  if (received !== Number(sizeText)) throw new Error(`received ${received} of ${sizeText} bytes`)
}
process.exit(0)
