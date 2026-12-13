# ShareBridge TODO

## Agent container and authentication

- Add a stable unauthenticated agent health endpoint and container health check.
- Handle `SIGTERM` so container stops complete graceful daemon shutdown.
- Pin the runtime container base image instead of using a moving `alpine:latest` tag.
- Run the agent as a non-root user and migrate the persistent data directory ownership safely.
- Replace the API-key/manual dashboard authentication flow with authenticated ShareBridge server login. Passwordless local UI remains allowed until that design is implemented.

## Signaling server delivery

- Add a private GHCR build workflow for the signaling server, following the agent image pattern.

## Direct transport (v1 WebRTC + Direct WebTransport)

- Completed (uncommitted): Fixed unreachable relay fallback (`RELAY_PENDING_WAIT_WINDOW` default 7 s → 45 s), fixed the agent 3-lane WebRTC handshake race (buffered early control messages in `directEndpoint`), added virtual-interface ICE candidate filtering (`SB_ICE_FILTER=0` opt-out), landed browser receive `E1–E6` + sender coalescing `E1`/`E3`, implemented zero-fork adaptive UDP pacing (`SettingEngine.SetNet`) + RTT-gated `cwndCAStep` + adaptive N=4 WebRTC bulk striping with 32 MiB bounded reorder buffer and frontier tail-hedging, and implemented Tier-1 Direct WebTransport (`quic-go` HTTP/3 + `serverCertificateHashes` + per-session token auth) for LAN/open-NAT fast path with automatic WebRTC fallback.
- Real-network validation remaining: confirm striped + paced WebRTC direct, Direct WebTransport LAN/open-NAT (including Chrome LNA prompt and Safari/Firefox interop), `GOGC=400 GOMEMLIMIT=256MiB`, and `GOMAXPROCS` on real WAN/OVH hardware with real StreamSaver disk writes.
- Optional follow-up: upgrade `pion/webrtc` to `v4.2.30+` (`SetSCTPRTOMin(400ms)`), evaluate Worker-transferred `RTCDataChannel` if 4-vCPU field runs still show main-thread contention, and delete `agent/forks/_bbr` and the pion fork remnants.
- Fix bug 2 from `docs/superpowers/spikes/2026-09-15-v1-transport-bugs.md`: one agent connection per API key is accepted silently.

## Refactor

- Cut code size, targeting a large reduction: split `agent/internal/daemon/daemon.go` (1,650 lines) and `agent/internal/transfer/manager.go` (1,633 lines), and break up `signaling-server/web/src/app.js` (2,642 lines). Needs a real read first; the half-the-lines target is unverified.
- Remove dead weight: `agent/cmd/benchdirect` once the investigation ends (about 1.3k non-test lines, keep the results docs), the `agent/run_*.sh` scripts and `*_results.jsonl` files, and the duplicate `signaling-server/web/sw.js` vs `web/src/sw.js` (516 lines each).
- Review the vendored `hash-wasm` (2,672 lines) for a smaller alternative.

## Correctness and verification

- Formally model the concurrency-heavy parts (TLA+ or Lean) and check them against the Go code: session/relay lifecycle and pending-wait timing, agent reconnect and ownership, lane scheduler backpressure, download-limit/quota accounting, and revocation drain. Start with TLA+/TLC on the relay session state machine, which has already produced real timing bugs (see `docs/superpowers/spikes/2026-09-15-v1-transport-bugs.md`).

## Website

- Reuse the revised [three-lane transport diagram](docs/diagrams/multilane-transport.html) on the ShareBridge website when documenting direct and relay media/download concurrency.

## Transfer roadmap

- Completed: Immich `Download All` implements Immich's ordered `/api/download/info` and `/api/download/archive` ZIP flow and streams each ZIP through the serial bulk lane. A successful multi-part album batch counts as one ShareBridge download.
- Add a serial browser download-job queue so user requests made during an active download wait in order instead of being rejected.
- Design parallel bulk downloads later using transfer IDs and a higher bulk concurrency limit.
- Revisit WebTransport as a relay adapter behind the three-lane API once its browser and deployment ecosystem is mature enough; retain WebRTC for direct peer-to-peer sessions.
