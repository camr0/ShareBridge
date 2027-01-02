# <img src="signaling-server/web/favicon.svg" width="36" height="36" alt=""> ShareBridge

ShareBridge creates browser links for privately hosted OpenCloud files and Immich albums without exposing either backend directly to recipients. It is pre-1.0 software; `v0.8.0` is the first formal [Semantic Versioning](https://semver.org/) release.

## Capabilities

- OpenCloud file and directory shares
- Immich albums, protected shares, image previews, streamed video playback and seeking
- Direct WebRTC and end-to-end encrypted secure-relay transfers
- Independent control, interactive-media, thumbnail, and bulk scheduling
- Streaming downloads with byte-count and checksum validation
- Multi-part Immich Download All archives
- Progressive 120-item gallery loading for large albums
- Accounts, API keys, session expiry, download limits, and relay quotas

## Agent integrations

Use HTTPS for Immich. HTTP works only with `localhost` or a loopback IP address such as `127.0.0.1` or `[::1]`. If your agent uses a LAN address over HTTP, switch to HTTPS before upgrading.

In **Settings > Integrations**, save the Immich server URL and API key. Use **Test connection** to check that the agent can read shared links. Saving the last required field starts sharing automatically unless you previously turned the integration off.

Turning an integration off closes open connections and pauses its links. When you turn it back on, links that are still valid keep their codes, counts and connection modes. History stays available while sharing is paused.

The deprecated Nextcloud and OpenCloud extensions, agent settings, and `/api/v1` endpoints have been removed. Existing `config.json` files with old keys continue to load cleanly.

## Agent admin access

The agent listens on `127.0.0.1:7878` by default. For remote access, keep the loopback listener, put a TLS reverse proxy in front of it and add the proxy hostname to `UI_ALLOWED_HOSTS`. Set a UI password or restrict access at the proxy.

- Set `UI_PASSWORD_FILE` to a protected file readable by the agent. In Docker, mount it read-only and use its container path. The agent strips trailing line endings and rejects empty or unreadable files. Alternatively, set `UI_PASSWORD`. Setting both stops startup. The deprecated `--password` flag still works as a fallback but exposes the password in process arguments.
- By default, clients behind a proxy share one login attempt limit. Set `UI_TRUST_LOOPBACK_PROXY=true` for separate limits only if you trust all local clients and the proxy appends or replaces the last `X-Forwarded-For` address. Any process that can connect over loopback can supply that address.
- A non-loopback `UI_ADDR` now requires both a password and `UI_ALLOW_INSECURE_HTTP=true`. Use this only on an isolated network behind a TLS proxy. The agent still serves plaintext HTTP, so anyone who can observe that connection can read Basic credentials.

The agent keeps `SHAREBRIDGE_API_KEY`, `UI_PASSWORD` and password file contents out of new config writes. Existing file credentials remain in place. If an older release copied a secret into `~/.sharebridge/config.json`, remove the saved value and rotate the secret.

## Architecture

```text
Recipient browser ↔ signaling/secure-relay server ↔ private ShareBridge agent ↔ OpenCloud or Immich
```

ShareBridge has three running components:

- The browser opens a share link, renders files or galleries, previews media, and receives downloads.
- The signaling server coordinates sessions and accounts and provides an encrypted relay when a direct connection is unavailable.
- The private agent discovers shares and reads data from OpenCloud or Immich on the owner's network.

Direct mode sends data peer-to-peer over WebRTC. Relay mode sends payloads through the signaling server, but they are encrypted end to end between the browser and agent with `Noise_NK_25519_AESGCM_SHA256`, so the server cannot read them. The browser checks the agent's public key during the handshake. That key must come from a trusted place; today the signaling server delivers it, so a compromised server could impersonate the agent ([#29](https://github.com/camr0/ShareBridge/issues/29)).

## Supported browsers

Relay needs WebCrypto X25519. Direct mode does not. These are the first versions with X25519, from [MDN browser compatibility data](https://github.com/mdn/browser-compat-data); we have only run Chrome and Node ourselves.

| Browser | Minimum version | Released |
|---|---|---|
| Chrome, Android Chrome and Android WebView | 133 | Feb 2025 |
| Edge | 133 | Feb 2025 |
| Opera (Chromium 133) | 118 | Apr 2025 |
| Firefox and Firefox for Android | 130 | Sep 2024 |
| Safari on macOS | 17 | Sep 2023 |
| Safari and every other browser on iPhone or iPad | iOS or iPadOS 17 (all iOS browsers use WebKit) | Sep 2023 |
| Samsung Internet | 29 | Oct 2025 |

A browser without X25519 shows an error asking you to update it. On Android, Chrome and WebView update through Google Play, so the Android version does not matter. On iPhone and iPad, update iOS.

## Repository layout

- `agent/` — private-network agent and backend integrations
- `signaling-server/` — signaling, accounts, secure relay, and browser application
- `signaling-server/web/` — browser client
- `docs/` — architecture, design, operations, and release documentation

The signaling server has additional setup and configuration guidance in [signaling-server/README.md](signaling-server/README.md).

## Development

Run the Go and browser test suites from the repository root:

```bash
cd agent
go test ./...
go vet ./...

cd ../signaling-server
go test ./...

cd web
npm test
```

## Deployment and compatibility

Production deployment is currently operator-managed. See [docs/RELEASING.md](docs/RELEASING.md) for the complete verification, publication, deployment, smoke-test, and rollback checklist.

The ShareBridge product version is independent of its transport protocol, message envelope, configuration schema, and supported Immich API versions. Compatibility changes in those interfaces are documented separately and do not imply matching version numbers.

See the [changelog](CHANGELOG.md) for released behavior, the [roadmap](TODO.md) for unfinished work, and [design specifications](docs/superpowers/specs/) for architectural background. Design documents may include proposals that are not shipped.
