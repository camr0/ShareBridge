# Transport channels

Everything above the channel layer behaves the same on direct and relay, and cannot tell which one it is using. Only the connection badge knows.

The agent and the web page are deployed together. A version mismatch closes the connection with a message; nothing else supports mixed versions.

## Contract

There are four channels: `control`, `media` (video and previews), `thumbs` and `bulk`. The page sends requests on `control`. The agent sends on all four.

1. **Order.** Messages on one channel arrive once, in order and whole. A message is text or bytes, 0 bytes to 1 MiB.
2. **Independence.** There is no order between channels. No channel waits for another channel's consumer. They still share one network link, so they share its speed.
3. **Flow control.** The page handles one message of a channel at a time and waits for its handler. The agent's `Send` waits while the channel's window is full. A slow consumer never closes the connection, however long it takes.
4. **Cancel.** A `Send` whose context ends before admission sends nothing and uses no window. After admission the message is delivered, or the connection fails.
5. **Failure.** A channel never fails alone. Closing wakes every blocked `Send` at once, without waiting for handlers.

```go
set.Send(ctx, multilane.Bulk, multilane.Text, payload) // copies payload
set.OnControl(func(message []byte))                    // one at a time
set.Context()                                          // ends when the set closes
```

```js
set.bulk.onmessage = (data) => {} // string or Uint8Array. May return a promise.
set.control.send(text)
```

Messages that arrive before a handler is set are kept.

## Transfers

A transfer uses one channel for everything: header, chunks, then end or error. Chunks are plain file bytes. They belong to the newest header on their channel, so they need no id. The page gives every request a `request_id`, and headers, ends and errors name it.

| Page sends on control | Meaning |
|---|---|
| `file_request`, `asset_request`, `album_download_request` | Queued on bulk. One download runs at a time. |
| `asset_preview_request` | Replaces everything on media. |
| `asset_preview_seek` | The page has one seek outstanding and keeps only the newest one after it. The running stream continues until the backend answers. A refused seek leaves it running. |
| `thumbnail_batch_request` | Queued on thumbs. |
| `cancel {request_id}` | Ends that request in any state, including before its header. |

The page ignores bytes that follow a header it did not ask for or has cancelled, and credits them as consumed.

A download counts against the share's limit once its last byte has gone out on the channel, before the end message. A failure, cancel or disconnect before that releases the reservation. Nothing the page sends or withholds afterwards matters, so a changed page cannot take a whole download for free. The cost is that a recipient whose connection drops while the last window (32 MiB) is still on its way, or whose browser then fails to save the file, has used up a download.

A changed page can still stop crediting just before the end and keep everything except the last chunk, or leave out the last part of an album. Counting earlier would charge honest recipients for broken transfers.

On the agent, the control handler only records and cancels. It never sends and never calls a backend. One worker per channel does that, so a full channel cannot block its own credit or cancel. No lock is held during `Send`.

On the page, cancelling or closing settles the handler that is running, even if a file writer or hash never answers.

## Layers

```
transfer.Start (agent)                  downloads.js, previews.js, gallery.js (page)
multilane.Set                           channelSet.js
  admission, windows, messages <-> frames, handshake, delivery, close
link: relaychannel | peer               link: relayLink.js | directLink.js
```

A link carries frames of at most 65,519 bytes on the agreed channels, each channel in order. It limits its own send buffer and knows nothing about windows or messages.

### Frames

A frame is one header byte and a payload. The low bits are the channel, `0x40` marks text, `0x80` marks "the message continues". Larger messages are split, and every frame but the last is full, so control waits behind at most one frame per channel. An empty message is one frame. The kind may not change within a message. A full frame is 65,519 bytes, which fills one Noise record on relay.

The page's messages fit in one frame each. The agent keeps up to 256 control messages waiting for its handler and closes the connection on more.

A fifth channel id, `internal`, carries the layer's own messages: hello, ready, credit, ping and stripe setup. They never wait for application code.

### Windows

- Each frame costs its payload plus 256 bytes, which bounds the number of messages as well as the bytes.
- A message is admitted when its whole cost fits: `sent + cost - credited <= window`. Admission is first come, first served per channel.
- The page reports the total cost it has consumed, after each 1/8 of a window. A largest message plus one step fits in every window, so the sender cannot get stuck between reports and no timer is needed.
- Credit is `channel u8 | total u64`, big-endian. The agent ignores a lower total and closes on one above what it sent.
- Windows: bulk 32 MiB, media 4 MiB, thumbs 2 MiB. Control has none. Its messages are small, and a long gallery list is sent in parts.

This limits the channel's memory only. The service worker still keeps a whole video, and browsers without streaming saves still keep a whole file.

### Relay link

One WebSocket. The agent queues frames per channel, up to 256 KiB each. Control goes first, but at most 8 frames in a row while data waits. Data is shared by weight: media 12, thumbs 6, bulk 4. The relay server forwards bytes in order as before. The page limits undecrypted frames to all windows plus 16 MiB for control, as a guard against a broken peer.

### Direct link

Control, media and thumbs have a DataChannel each. `internal` frames use the control DataChannel. The link waits while a DataChannel has too much buffered.

Bulk is spread over up to five PeerConnections. A bulk frame is sent as `sequence u64 | frame`, 8 bytes more than a frame on relay. Sequences count over the whole connection. The page puts frames back in order and acknowledges what has arrived as `next sequence u64 | received bytes u64`, rotating over the open stripes. It does so every 8 frames or 15 ms.

- An acknowledgement means received, credit means consumed. Acknowledgements drive the pacer and resends only.
- The agent keeps unacknowledged frames, never more than the bulk window.
- When acknowledgements stop moving, the 4 frames from the oldest missing one are resent, since later ones have mostly arrived. With nothing new to send, all frames of the missing one's stripe are. The wait doubles with each attempt, up to 2 s. A closed stripe's frames are resent at once.
- Another stripe than the last one takes a resend first. The same one may after the resend delay.
- On long links the primary leaves new frames to the extra stripes, unless they leave one waiting for the resend delay.
- The page acknowledges again when it sees a duplicate, since an acknowledgement dies with its stripe.
- The pacer runs while frames are unacknowledged. After a pause it starts a new rate sample, and after a second of idling it starts over.
- The agent measures the round trip once at the start, then opens the extra stripes.
- Losing an extra stripe costs nothing but speed. Losing the primary closes the set.

## Formal checks

`formal/` holds TLA+ models of transfers over channels, seeks and striped bulk. `check.py` checks each and then confirms that known mistakes are caught. They check this design in small cases. They do not check the code or speed.
