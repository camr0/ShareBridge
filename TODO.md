# ShareBridge TODO

[V1 is the release target](docs/V2-STATUS.md). The transport results below apply to `feat/direct-relay-parity`. Check the branch before assuming a feature has shipped.

## Direct downloads

The [December OVH tests](docs/superpowers/spikes/2026-12-13-ovh-direct-relay.md) measured verified WebRTC downloads at 273 Mbps versus 231 Mbps through Relay at 12 ms, and 203 versus 223 Mbps at 71 ms. The longer path used a manually chosen pacing ceiling. Direct WebTransport has only been measured on loopback.

### Explore where Direct WebTransport works

The [agent](agent/internal/directwt/server.go) currently advertises IPv4 interface addresses. The [browser](signaling-server/web/src/directWebTransport.js) tries those URLs after WebRTC connects. Keep WebRTC usable while probing and retain encrypted Relay when the share allows it.

- [ ] Test the existing path on a real LAN and a publicly reachable IPv4 host. Confirm which transport carried the file, measure time to first byte and verified throughput, and compare CPU use with WebRTC.
- [ ] Test Chrome's local network permission prompt, including denial, and check Safari and Firefox interoperability. Verify that blocked UDP, unreachable URLs and unsupported browsers leave WebRTC downloads working.
- [ ] Explore public IPv6 end to end, including listener binding, address selection, certificate generation, URL formatting and firewall behavior.
- [ ] Test whether agent-side STUN on the QUIC listener's UDP socket can yield a usable public endpoint. Compare the discovered mapping with an actual browser connection from a different network. Record failures under restrictive NAT, CGNAT and mapping expiry.
- [ ] Evaluate explicit port forwarding and optional PCP, NAT-PMP or UPnP mappings. Include lease renewal, cleanup and user control. Keep automatic router configuration optional.
- [ ] Compare connection success rates and added startup time across these cases before changing defaults. Preserve certificate pinning and per-session authentication.

### Improve WebRTC and validate the full download path

- [ ] Estimate the sustainable pacing ceiling automatically on long paths. Compare against uncapped operation and a manually tuned ceiling across fast, slow, lossy and shallow-queue links. Check startup time, stalls, RTT under load and verified completion time.
- [ ] Repeat the OVH comparison with independent verification of files saved via StreamSaver. Include concurrent users and constrained clients. Measure agent CPU and memory with and without the container GC settings, and evaluate `GOMAXPROCS` separately.
- [ ] Profile browser main-thread work on a four-vCPU client. If it still limits throughput, test moving `RTCDataChannel` to a Worker.

### Current implementation and tuning

- WebRTC uses up to four active bulk stripes with a 32 MiB reorder window and retries for stalled chunks. At RTT ≥30 ms the primary yields bulk work to two or more available auxiliary connections. The branch also includes sender coalescing, browser receive optimizations, early control-message buffering and a 45 s relay pending window.
- `SB_PACER_HIGH_RTT_MBPS` sets an optional per-session WebRTC UDP ceiling at RTT ≥30 ms. Set it in whole Mbps. The first six measurement windows use a floor of one third of that ceiling, subject to the configured minimum and ceiling. Unset or zero keeps adaptive pacing alone. The 252 Mbps OVH value was specific to that route.
- Pion WebRTC v4.2.30 uses a 350 ms minimum SCTP retransmission timeout here. `SB_SCTP_RTO_MIN_MS=0` restores the library default. For comparisons, `SB_PACER=0`, `SB_DIRECT_WT=0` and `SB_ICE_FILTER=0` disable pacing, Direct WebTransport and ICE interface filtering respectively.

## Correctness and verification

- [ ] Resolve [silent replacement of an agent using the same API key](docs/superpowers/spikes/2026-09-15-v1-transport-bugs.md). Define expected reconnect behavior and test how both agents and active shares are notified.
- [ ] Start with a TLA+ model of relay preparation, timeout, direct success, fallback and cleanup. Use TLC to check event orderings, then turn counterexamples into Go regression tests.
- [ ] Extend formal checks to reconnect and ownership, lane backpressure, stripe failure and reordering, download quotas and revocation drain. Evaluate Lean where proofs would add value.

## Transfer roadmap

- [ ] Queue browser download requests in order while the bulk lane is busy. Preserve the existing Immich Download All behavior, which streams ordered ZIP parts serially and counts a successful batch as one download.
- [ ] Design parallel file downloads using per-transfer IDs and a higher bulk concurrency limit. Current striping accelerates a single file.
- [ ] Evaluate WebTransport between the browser and the relay as a separate experiment behind the three-lane API. Measure it against the current encrypted WebSocket relay.
- [ ] Redesign the download metric. An album ZIP, one photo and one file all count as 1.

## Share discovery

- [ ] Discover individual Immich links. Only album links are found today.
- [ ] Discover OpenCloud and Nextcloud shares from the agent, as with Immich. This replaces the browser extensions. The dashboard no longer creates shares.

## Recipient access policies

See [Recipient access rules](docs/recipient-access.md) for the proposed setup flow, examples, and acceptance tests. These policies govern people opening links. Agent dashboard login is separate.

- [x] Add an optional **Global access password** in agent settings for new connections to all shares, including Immich quick shares. Keep **Anyone with the link** as the default when the source has no password.
- [ ] Offer the policy choice during initial setup. Show the effective policy on each link and explain when two passwords are required.
- [x] Add **Verified accounts** in agent settings. Anyone with the link can open it after signing in with a verified Google, GitHub, or ShareBridge account.
- [ ] Build **Owner approval** on Verified accounts. Require a verified email address on a per-share invite list set by the agent.
- [ ] Investigate whether Immich, OpenCloud, and Nextcloud expose explicit recipients and revocations that ShareBridge can keep in sync.

## Agent container and authentication

- [ ] Explore configurable OpenID Connect (OIDC) so self-hosters can sign in through their own identity provider, such as Authentik. Check how account linking and provider discovery would work without contacting the provider before a user chooses it.
- [ ] Add a stable unauthenticated agent health endpoint and container health check.
- [ ] Handle `SIGTERM` for graceful daemon shutdown.
- [ ] Pin the runtime image currently using `alpine:latest`.
- [ ] Run the agent as a non-root user and safely migrate persistent data ownership.
- [ ] Replace the API-key/manual dashboard flow with authenticated ShareBridge server login. Keep passwordless local UI available until then.

## Delivery and website

- [ ] Add a private GHCR build workflow for the signaling server following the agent image pattern.
- [ ] Later: add a **Retro** option next to the light, dark and system themes, styled like a hardware control panel. See the [screenshot](docs/design/retro-theme.png) and [interactive mock-up](docs/design/retro-theme.html). It needs its own version of every page.
- [ ] Reuse the [three-lane transport diagram](docs/diagrams/multilane-transport.html) when documenting media and download concurrency on the website.

## Refactor and cleanup

- [ ] Review responsibilities in [daemon.go](agent/internal/daemon/daemon.go), [manager.go](agent/internal/transfer/manager.go) and [app.js](signaling-server/web/src/app.js). Split them along tested boundaries and assess how much duplication can be removed before setting a line-count target.
- [ ] Audit `agent/forks/_bbr` and other Pion fork remnants for removal. Once transport investigations finish, archive reproducible results and retire unused `benchdirect` code, `agent/run_*.sh` scripts and `*_results.jsonl` files.
- [ ] Remove the deprecated Nextcloud and OpenCloud agent settings and the `/api/v1` endpoints only they use (`extensions/opencloud` and `extensions/nextcloud` are already removed).
- [ ] Consolidate the identical `signaling-server/web/sw.js` and `web/src/sw.js` files while preserving their deployment paths.
- [ ] Review smaller alternatives to vendored `hash-wasm` and compare hashing speed and integrity checks.
