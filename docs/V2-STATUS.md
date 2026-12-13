# ShareBridge v2 (direct HTTPS + FRP relay) — status

**Status: archived as a salvage source (decided 2026-12-13). `main` (v1: WebRTC DataChannels + Noise/secure-relay) is the live direction and release target.**

No v2 code has been deleted. The branches stay on `origin` for reference and for lifting pieces into `main`.

## Why

- v2 work stopped in mid-September 2026: last `v2` commit 2026-09-03, last `phase-4a` commit 2026-09-17 (a WIP commit, explicitly unverified).
- `main` kept shipping (v0.8.1, 2026-10-14; further fixes through 2026-10-24).
- The October benchdirect campaign (E40–E48) found that the v1 implementation tested then trailed Relay. In the [December OVH tests](superpowers/spikes/2026-12-13-ovh-direct-relay.md), striped and paced WebRTC on `feat/direct-relay-parity` beat Relay at 12 ms and reached 91% of Relay throughput at 71 ms with a manually tuned pacing ceiling. Those runs used WebRTC for file data.
- The earlier open question (`docs/superpowers/specs/2026-08-14-direct-tcp-mode-design.md` §14.1: v1 + optimisation vs. keep investing in v2 direct) is resolved in favour of v1.

## Branches

| Branch | State |
| --- | --- |
| `v2` | Phase 2 (direct HTTPS) implemented and live-verified; phase 4a spec + plan docs |
| `phase-3` | Immich content serving over direct HTTPS, recipient UI, `control/` rename, v1 transport deletion — **do not merge to `main`**: it deletes the v1 transport |
| `phase-4a` | FRP relay MVP, partially implemented; tip is an unverified WIP commit |

## Worth salvaging (transport-agnostic)

- The relay work proved out end to end: byte-exact 206 responses, revocation drain, presence-gated fail-closed withdrawal, and ~111 ms self-recovery of a dropped tunnel (single-use credential reissue; frps plugin address fix).
- `docs/security-review-v2-direct-2026-09-02.md` (on `v2`): certificate-transparency census, PSL analysis, on-demand DNS design, UPnP verdict.
- Immich content-serving ideas from phase 3 (thumb/preview/original/archive, transcoded-video 206 seeking).

## If v2 is ever resumed

Start from the progress log kept with the `phase-4a` worktree (`.superpowers/sdd/2026-09-03-phase4a-relay-mvp/progress.md`, not tracked in git), then re-check the benchmark conclusions above before spending more.
