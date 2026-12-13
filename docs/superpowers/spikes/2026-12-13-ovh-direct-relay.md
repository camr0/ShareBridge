# OVH browser download comparison, December 13, 2026

The agent served the same 754 MiB file over home NAT to two OVH browser clients. The browser divides by 1024 but labels the result MB. Payload Mbps below uses 754 × 1048576 × 8 / seconds / 1000000. Network interface counters include overhead and other traffic and are excluded from this calculation.

## Method

- Run one Chromium download at a time. Start timing at the file click after joining and poll every 500 ms until the UI reports verified integrity. This excludes connection setup and includes final verification. It does not independently verify a saved file on disk.
- For Relay, restrict browser ICE to relay candidates with the application's STUN-only ICE list. Confirm that WebRTC carries no data and the agent completes the Noise relay handshake. For Direct, check the per-connection byte counters and the integrity result.
- Use the agent code in `a97fcf3` with `SB_PACER_HIGH_RTT_MBPS=252` for the final Direct runs. At 71 ms, four auxiliary connections carried bulk traffic and the primary yielded once two were available. At 12 ms the ceiling was inactive and all four connections carried bulk data.
- Results apply to this route and time of day. Browser polling adds up to roughly half a second of uncertainty per run. Relay and Direct used the same share and browser harness. The pacing setting affects only WebRTC.

## Measurements

| Route | Transport | Verified seconds | Aggregate payload Mbps |
|---|---|---:|---:|
| 12 ms | Direct | 23.19 | 272.7 |
| 12 ms | Relay | 27.39 | 230.9 |
| 71 ms | Direct | 30.62, 31.61 | 203.3 |
| 71 ms | Relay | 27.38, 29.43 | 222.7 |

Aggregate throughput divides all verified payload bits by total wall time per row. Direct led on the short route and reached 91% of Relay on the longer one. The 71 ms Relay measurements preceded the final Direct build and used the same relay code. The application had already joined when timing began, so the delay to fall back from WebRTC is excluded.

## Tuning notes

On the 71 ms route the initial uncapped repeat took 35.13 s. Lowering the cruise gain took 44.67 s. A four-window delivery filter slowed startup and took 44.29 s. A smaller queue took 41.20 s. Those exploratory single runs do not establish a stable ranking.

A 242 Mbps pacing ceiling took 32.61 s. A 252 Mbps ceiling took 30.64 s and kept measured RTT near baseline for most of the transfer. At 256 Mbps the transfer took 30.65 s with some RTT samples above 100 ms. The final two runs used 252 Mbps. This ceiling is specific to the measured path. It stays opt-in because the same value could restrict a faster route. An automatic sustained-rate estimate that preserves fast startup remains open.
