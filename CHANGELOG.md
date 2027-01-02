# Changelog

All notable changes to ShareBridge are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.14.1] - 2027-01-01

### Fixed

- Downloading a file or album right after watching a video no longer drops a direct connection. Update the agent to get this fix.
- Closing a video stops its transfer, so it no longer uses your upload or relay quota in the background. Needs both the new agent and the new server.
- Seeking in a shared video works in Safari. It used to stall on most seeks.
- Videos with their index at the end of the file, which is how many phones record them, now play.
- Desktop Safari saves downloads under their real names, not as `.html` files.

## [0.14.0] - 2027-01-01

### Upgrade notes

- **Verified accounts:** accounts need a verified email to sign in with a password, manage API keys or connect an agent. Before upgrading the server, set up SMTP or mark existing users as verified in the PocketBase dashboard, or their agents will stop connecting.
- **Immich over HTTPS:** the agent accepts plain HTTP for Immich only on `localhost` or a loopback address. Move any LAN `http://` address to HTTPS before upgrading.
- **Agent admin page:** a non-loopback `UI_ADDR` needs both a password and `UI_ALLOW_INSECURE_HTTP=true`. A TLS proxy in front of the loopback listener is the better option.
- **API keys in URLs:** `?api_key=` is off by default. Agents on v0.12.0 and later already use headers. Set `ALLOW_QUERY_API_KEY=true` for older agents.
- **Server container:** the signaling server now runs as UID and GID 10001 and takes ownership of `/data` at startup. If you deployed with an older `deploy.sh`, check for data in `/app/pb_data` and copy it into the volume first. See the [server README](signaling-server/README.md).
- **Saved secrets:** the agent no longer writes API keys or UI passwords from the environment to its config file. Remove and rotate any secret an older release saved in `~/.sharebridge/config.json`.

### Added

- Share links show live connection progress when opened, including the switch to relay, and a clear message when a share has expired or is unavailable.
- New ShareBridge icon, favicon and link previews. Previews never reveal file or album names.
- `UI_PASSWORD_FILE` for the agent admin password, and `UI_TRUST_LOOPBACK_PROXY` for separate login limits behind a trusted proxy.
- `make test-release`, which checks a release across desktop and mobile browsers over Direct and Relay.

### Changed

- The `--password` agent flag is deprecated because it exposes the password in process arguments.
- CI jobs run with read-only permissions. Only the publish job can write packages.

### Fixed

- Mobile Safari can connect directly to an agent on the same network instead of falling back to relay.
- The agent dashboard no longer flashes "Connecting..." when you switch between Dashboard, History and Settings while connected.
- Seeking in a video closes the previous Immich request, and a stalled seek times out instead of blocking the connection.

### Security

- Users can no longer change their own relay quota, read API key hashes or delete API keys outside the normal flow.
- Relay quota is shared across an account's active sessions, and agent relay tokens work only once.
- Failed password attempts count against the share even after reconnecting, and connections that never authenticate are limited and closed.
- API key checks and verification emails are rate limited.
- The signaling server rejects browser connections from other sites, blank relay secrets and relay tokens without an expiry. Stalled connections time out.
- Browser and agent transfer buffers, handshakes and sessions have limits, and browser tabs can no longer read each other's media.
- Pages send security headers that block framing by other sites, and the download helper ignores messages from other sites.
- The agent checks Immich asset IDs and range responses before using them.
- The bootstrap script keeps generated keys out of terminal output and setup notes.

## [0.13.1] - 2027-01-01

### Fixed

- Baked `chmod 0711 /root` into `agent/Dockerfile` at image build time so containers running with `read_only: true` do not fail trying to `chmod /root` on startup.
- Gated runtime ownership migration and `su-exec` privilege dropping in `agent/docker-entrypoint.sh` and `HEALTHCHECK` on `CAP_SETUID`/`CAP_SETGID` availability so containers using `cap_drop: ALL` without `user: "10001:10001"` start cleanly with a warning instead of crash-looping.

## [0.13.0] - 2026-12-31

### Upgrade notes

- **Immich poll interval:** new deployments now default `IMMICH_POLL_INTERVAL` to `5` seconds (down from `30`). Existing deployments with `immich_poll_interval: 30` persisted in `config.json` or `IMMICH_POLL_INTERVAL=30` in the environment keep their configured value until updated.
- **Agent container user:** the agent container now runs as non-root user `sharebridge` (`10001:10001`) with automatic ownership migration for existing `/root/.sharebridge` (or `$SHAREBRIDGE_DATA_DIR`) volumes on startup.

### Added

- Unauthenticated `GET /health` endpoint on the agent admin UI (loopback `Host`-validated) and a non-root, read-only Docker `HEALTHCHECK`.
- Account-wide active API key cap of 5 per account (`409 Conflict` at cap) on `POST /api/keys`, with migration `8_lock_api_keys_writes.go` locking direct PocketBase collection create/update writes.
- Retry guidance on missing Immich `/i/{key}` 404 pages ("wait 5 seconds and try again") while preserving the existing message for known-expired links.
- TLA+ formal verification specifications and runner (`formal/`) covering relay fallback, signaling lifecycle, download quotas, multilane DRR scheduling, and relay noise.

### Changed

- Switched Google and GitHub OAuth sign-in, sign-up, and account linking to same-tab redirects, fixing iPhone Safari popup/`window.opener` failures.
- Defaulted the agent Immich poll interval to `5` seconds across config loading, daemon fallback, Docker Compose, and docs.
- Pinned the agent runtime base image to `alpine:3.25` and dropped root privileges via `su-exec`.
- Updated agent Go dependencies (`coder/websocket` `v1.8.14` → `v1.8.17`, `chromedp` `v0.16.0` → `v0.25.0`) and migrated benchmark/e2e call sites to `chromedp`'s generic API.

### Fixed

- Hardened OAuth callback and account linking: added `Referrer-Policy: no-referrer`, redacted `code`/`state` query params from activity logs, rejected expired/mismatched linking headers before mutation, and prevented in-flight link callbacks from overwriting a concurrent logout or account switch in `localStorage`.
- Closed API key cap bypasses on concurrent key rotations (serialized inside transaction) and prevented auth middleware `last_used_at` updates from reactivating concurrently revoked keys.

### Removed

- Dead code and obsolete leftovers across the agent, signaling server, web client, and tests (unused `cloudwebdav` client, incompatible SCTP fork experiments, unused TURN package/config, unreachable helpers, and superseded micro-benchmarks).

## [0.12.0] - 2026-12-24

### Upgrade notes

- **Admin UI bind and proxy settings:** the agent admin UI now defaults to `127.0.0.1` instead of `0.0.0.0` and refuses to bind to a non-loopback address unless `UI_PASSWORD` is set. Reverse-proxy setups targeting loopback (such as Tailscale Serve) must list their public hostname in `UI_ALLOWED_HOSTS`.
- **Signaling API key auth:** agents now send the signaling API key in an `Authorization: Bearer` header instead of a WebSocket query parameter. Update the signaling server and agents together (legacy query keys remain redacted in logs).
- **Removed features:** Direct WebTransport fast path and deprecated OpenCloud/Nextcloud agent settings and `/api/v1` endpoints are removed. Existing `config.json` files containing deprecated keys still load cleanly.

### Added

- `UI_ALLOWED_HOSTS` agent setting/environment variable to explicitly allow trusted reverse-proxy `Host` headers on loopback-bound admin UI listeners while blocking DNS rebinding.
- Atomic URL and API key pairing in the agent Settings UI when changing a configured signaling or Immich origin.
- In-process signaling WebSocket reconnection with capped backoff and `SIGTERM` graceful daemon shutdown.
- Per-client HTTP Basic Auth rate limiting on the agent admin UI (loopback-proxy aware for `X-Forwarded-For`).

### Changed

- Agent admin UI defaults to `127.0.0.1`, requires `UI_PASSWORD` for non-loopback binds, locks secret/paired inputs while saves are in flight, and avoids rendering saved credentials into HTML.
- Signaling API key authentication uses the `Authorization: Bearer` header with query-string redaction and auth-redirect blocking.
- Upgraded `lightgallery` from `2.9.0` to `3.0.0` (including vendored assets and inline SVG download icon in the custom lightbox button).
- Updated agent Docker build image to `golang:1.27-alpine` and updated signaling-server Go dependencies.

### Removed

- Direct WebTransport fast path and the `quic-go` dependency.
- The deprecated OpenCloud and Nextcloud agent settings (`allowed_host`, `nc_allowed_host`, `opencloud_enabled`, `nextcloud_enabled`, `agent_api_key`, `default_expiry`, `default_max_downloads`, and their corresponding `ALLOWED_SHAREBRIDGE_HOST`, `NC_ALLOWED_SHAREBRIDGE_HOST`, and `SHAREBRIDGE_AGENT_API_KEY` environment variables). Existing `config.json` files with those keys still load cleanly.
- The **Extension connection details** section and deprecated OpenCloud/Nextcloud cards from the agent Settings UI.
- The `/api/v1` extension REST endpoints (`GET/POST /api/v1/shares`, `DELETE /api/v1/shares/{code}`, `GET /api/v1/settings`, and `OPTIONS /api/v1/*`) and their CORS/API-key middleware.
- OpenCloud/Nextcloud session creation and restoration in the daemon; leftover entries in `sessions.json` are skipped on startup and their stale signaling registrations are unregistered. (`agent/internal/cloudwebdav/` is kept because `cloudwebdav.FileInfo` is still used by the transfer layer and tests.)

### Fixed

- Enforced share-wide atomic `max_downloads` quotas across concurrent browser connections, prevented disconnect-before-complete from double-freeing quota, restored Immich `MaxDownloads` across session re-registration, and explicitly documented/tested album ZIP commit-on-ACK semantics.
- Fixed relay registry `waitForPeer` timeout race, rejected empty/foreign JTIs on bind, and retained spent JTIs until JWT expiry.
- Fixed signaling client stale-reply matching on `sendAndWait` timeout/cancellation (closes socket for clean reconnect) and rejected mismatched `RegisterShare` codes.
- Serialized `relaychannel` delivery admission with close notification and marked channels closed before transport shutdown to prevent post-close delivery races while keeping re-entrant `Close()` deadlock-free.
- Sanitized upstream Immich/WebDAV, request, decode, dial, status, and transfer error messages.

## [0.11.0] - 2026-12-21

### Upgrade notes

- Update the signaling server/web client and agents together. The old P-256 Relay handshake cannot talk to `Noise_NK_25519_AESGCM_SHA256`.
- Agents generate a new X25519 Relay static key on first start (`relay_x25519_private_hex`); old P-256 keys are ignored.
- Relay mode requires WebCrypto X25519 in the browser (Chrome/Edge/Android WebView 133+, Opera 118+, Firefox 130+, Safari/iOS/iPadOS 17+, Samsung Internet 29+). Direct mode does not require X25519. See the [Supported browsers](README.md#supported-browsers) table for release dates.

### Changed

- Relay encryption now uses the standard `Noise_NK_25519_AESGCM_SHA256` suite, which fixes a nonce reuse in the old handshake. The agent makes a new Relay key on first start, and the agent and web client must be updated together. Browsers need WebCrypto X25519 to use Relay.

## [0.10.0] - 2026-12-21

### Upgrade notes

- Deploy the signaling server before updating agents. Until agents are updated, password-protected Immich albums set to Direct wait 10 seconds before falling back to Relay.
- Existing agent configs that omit `default_relay_only` keep Relay instead of switching to Direct. Fresh installs default to Direct.
- The `extensions/opencloud` and `extensions/nextcloud` source directories are removed from this repository; their deprecated agent settings and `/api/v1` endpoints remain for now.

### Added

- Set up and test Immich in the agent's Integrations card. Pause Immich, Nextcloud or OpenCloud without losing links or share counts.
- Recent downloads on the agent dashboard, with view counts and recent activity in each share's Details dialog.
- Local history of views and downloads, including the recipient's email when Verified accounts is on. Clear history removes the entries without resetting share counters. Settings control how many entries are kept and for how long.
- Verified accounts: an agent setting that requires recipients to sign in with a verified Google, GitHub, or ShareBridge account before any share opens.
- Share pages show which account you are signed in with, with links to account settings and sign out.
- The album "Download all" button fills as the download progresses and shows the amount received, the estimated total size and the speed.
- A Details dialog for each share on the agent dashboard, with its link, expiry, downloads and connection mode. Changing the mode applies to new connections and does not interrupt open ones.
- Immich shares show their album name on the dashboard.
- Separate Direct and Relay cards show the last minute of upload speeds, the 30-day average during active uploads and the amount sent over each route.

### Changed

- The agent settings page uses the same card layout throughout. Each setting saves on its own, and turning off an access rule asks for confirmation.
- The shared password in the agent settings is now called the global access password. Its minimum length is 8 characters instead of 12. Existing passwords keep working.
- The agent dashboard is now a status page. Manage shares in Immich.
- When Verified accounts is on, the signaling server tells the agent the recipient's verified email address. Recipients see a notice that the sender will see their email.
- New agents use Direct for new shares and fall back to Relay when a direct connection is not possible. Recipients of a direct share can see your IP address. Existing agents and shares keep their saved mode.

### Deprecated

- The OpenCloud and Nextcloud integration settings and `/api/v1` endpoints in the agent. They will be removed in a future release.

### Removed

- The `extensions/opencloud` and `extensions/nextcloud` directories.
- Creating and revoking shares from the agent dashboard.
- The default expiry and default download limit in the agent settings. Immich sets the expiry of its own shares. The remaining OpenCloud and Nextcloud agent settings keep using your saved values.
- The outdated `sharebridge share` CLI command is now a stub that exits with status 1 until local file sharing is implemented.

### Fixed

- Existing agent configs without `default_relay_only` (and installs with only `sessions.json`) keep Relay instead of silently switching to Direct.
- Password-protected Immich albums can connect directly. They always used Relay before.
- Adding or removing an Immich password on a shared album takes effect at the next sync instead of after a restart.
- A direct connection goes only to the recipient who passed the access checks. Before, someone who opened the same link moments later could receive it instead, including your IP address.
- Cancelling a browser download over Relay now tells the agent to stop sending the file or album.
- The Nextcloud extension works when only the Nextcloud host is set. If you entered your Nextcloud host as the OpenCloud host, move it to the Nextcloud field or its links stay offline.
- Agent settings that come from environment variables show as real values instead of looking like placeholder text.
- Gallery videos start playing when opened instead of waiting for a second click on play.
- The relay quota shows the correct reset day.
- Changing a link's expiry in Immich keeps its connection mode and download count.
- Expired and revoked shares are removed from the signaling server.

### Security

- The signaling server now uses PocketBase 0.40.6 and Go 1.27. This fixes a remote crash (CVE-2026-82410) and an account takeover through linked sign-in providers (CVE-2026-44166).
- The agent now builds with Go 1.26.12 and `golang.org/x/net` 0.64.0, which fix the Go standard-library and HTTP/2 advisories that `govulncheck` reported against Go 1.26.1. Its WebSocket dependency (`gobwas/ws`) is updated to 1.5.0, which fixes unbounded memory use on oversized frames (GO-2026-6940).
- Dependabot now opens weekly update PRs and security fixes for Go, npm, Docker and GitHub Actions, and a weekly `govulncheck` and `npm audit` workflow checks the lockfiles.

## [0.9.0] - 2026-12-15

### Upgrade notes

- Deploy the signaling server and its web client before updating agents. Recipients using an older web client cannot open a share that has the new shared password enabled.
- Back up the signaling server's data directory before upgrading. This release adds a `password_set` field to user accounts and has no automatic down migration.
- Google and GitHub sign-in are off until their client ID and secret are set. Register `https://<host>/oauth2/callback` as the callback URL with each provider. See the [signaling server README](signaling-server/README.md) for the variables.
- The agent container now sets `GOGC=400` and `GOMEMLIMIT=256MiB` by default. Override them if your host needs different garbage-collection limits.

### Added

- Sign in or register with Google or GitHub. Self-hosters choose which methods to offer, and can turn off email and password sign-in.
- Account settings for connecting and disconnecting providers and for setting, changing or removing a password. An account always keeps at least one sign-in method.
- An optional shared password in the agent settings that recipients must enter for every share, including Immich quick shares. It is separate from the dashboard password and from any password set in Immich. See [Recipient access rules](docs/recipient-access.md).
- Browsers remember an accepted shared password as a derived key, so returning recipients are not asked again until it changes.
- Light, dark and system themes across the website, share pages and agent dashboard.
- A privacy policy page.

### Changed

- Direct downloads can spread one file across several WebRTC connections, with paced sending and retries for stalled chunks. Browsers that can reach the agent over WebTransport use that path instead, and other sessions stay on WebRTC.
- `SB_PACER_HIGH_RTT_MBPS` optionally caps the direct sending rate on long-distance connections with a known uplink speed.
- The homepage, share pages, account pages and agent dashboard have a new design.
- The share code field is locked when the link already contains a code.
- The Docker Compose signaling server restarts automatically after a host reboot.

### Fixed

- Immich video controls stay on screen in iOS Safari, and bounded range requests return the correct length for Safari playback.
- The image viewer no longer closes on a stray tap, shows its close button on phones, and stops the page behind it from scrolling.
- Immich album links follow the expiry date set in Immich, so an expired link no longer asks recipients for a password.
- Agents stop sending a direct download when the browser cancels it or stops acknowledging data, and newer browsers still work with agents that predate multi-connection downloads.
- The agent dashboard's navigation and access switch line up correctly on phones.

### Security

- Scope agent-to-browser signaling and relay policy to the owning API key, share, and current agent connection; reject cross-account messages and mismatched browser/share authentication results while preserving agent reconnects.
- Rate-limit share password attempts across all connections to an agent.
- Ask search engines not to index any page except the homepage.

## [0.8.1] - 2026-10-14

### Fixed

- Direct downloads no longer copy the entire in-flight buffer for every received chunk, which was retaining and re-allocating memory proportional to the whole transfer. Byte-count and SHA-1 verification still gate the `intact` result.
- SHA-1 verification runs in a module worker with a ready handshake and a main-thread fallback, so it no longer competes with the transfer on the UI thread while still reporting a failure instead of hanging when the worker errors.
- Streaming saves now write fresh chunk copies and retain a bounded verification tail, so a writer that holds onto a buffer for later use can no longer corrupt a download in progress.
- Safari StreamSaver waits for the service worker's close acknowledgement before `writer.close()` resolves, instead of reporting a finished download while the response was still flushing.

## [0.8.0] - 2026-08-13

### Added

- Browser share links with accounts, API keys, session expiry, download limits, and secure-relay quotas.
- OpenCloud file and directory browsing with streamed downloads.
- Immich share discovery, password-protected albums, image previews, streamed video playback and seeking, and multi-part Download All archives.
- Direct WebRTC transfers and a secure-relay fallback with end-to-end Noise encryption.
- Independent control, interactive-media, thumbnail, and bulk lanes with operation correlation, scheduling, and backpressure.
- Agent container publication to GHCR for self-hosted deployments.

### Changed

- Large Immich galleries now load progressively in 120-item windows instead of transferring and rendering every thumbnail up front.
- Immich album discovery supports both the v2 and v3 API shapes through server-version detection and capability fallback.

### Fixed

- Accepted numeric and string Immich asset durations across supported server versions.
- Improved media seeking, range requests, transfer completion accounting, disconnect cleanup, and lifecycle race handling.
- Added byte-count and checksum validation so incomplete or corrupted streamed downloads fail visibly.

### Security

- Relay payloads are end-to-end encrypted between the browser and agent; the signaling server does not receive plaintext file or media contents.
- Protected Immich passwords are validated by the agent and are not persisted by ShareBridge.

[Unreleased]: https://github.com/camr0/ShareBridge/compare/v0.14.0...HEAD
[0.14.0]: https://github.com/camr0/ShareBridge/compare/v0.13.1...v0.14.0
[0.13.1]: https://github.com/camr0/ShareBridge/compare/v0.13.0...v0.13.1
[0.13.0]: https://github.com/camr0/ShareBridge/compare/v0.12.0...v0.13.0
[0.12.0]: https://github.com/camr0/ShareBridge/compare/v0.11.0...v0.12.0
[0.11.0]: https://github.com/camr0/ShareBridge/compare/v0.10.0...v0.11.0
[0.10.0]: https://github.com/camr0/ShareBridge/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/camr0/ShareBridge/compare/v0.8.1...v0.9.0
[0.8.1]: https://github.com/camr0/ShareBridge/compare/v0.8.0...v0.8.1
[0.8.0]: https://github.com/camr0/ShareBridge/releases/tag/v0.8.0
