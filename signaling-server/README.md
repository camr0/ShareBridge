# ShareBridge Signaling Server

WebSocket-based signaling server for WebRTC peer connection establishment.

## Secure Relay

Relay routes end-to-end encrypted traffic through the signaling server.

Users behind symmetric NAT (typically corporate/ISP firewalls) will automatically use relay mode. Connection status in the browser shows "Connected (Relay)" when relay is used.

### Configuration

| Environment Variable | Description | Default |
|---------------------|-------------|---------|
| `PORT` | Server port | `8080` |
| `DATA_DIR` | PocketBase data directory | `./pb_data` |
| `STUN_URL` | STUN server URL | `stun:stun.cloudflare.com:3478` |
| `RELAY_JWT_SECRET` | JWT secret for relay authentication | (required) |
| `RELAY_PENDING_WAIT_WINDOW` | How long relay waits for peer | `30s` |
| `SMTP_HOST` | SMTP server hostname | (optional) |
| `SMTP_PORT` | SMTP server port | `587` |
| `SMTP_USER` | SMTP username | (optional) |
| `SMTP_PASSWORD` | SMTP password | (optional) |
| `AUTH_PASSWORD_ENABLED` | Enable email/password sign-in (`false` or `0` disables) | `true` |
| `GOOGLE_CLIENT_ID` | Google OAuth client ID | (optional) |
| `GOOGLE_CLIENT_SECRET` | Google OAuth client secret | (optional) |
| `GITHUB_CLIENT_ID` | GitHub OAuth client ID | (optional) |
| `GITHUB_CLIENT_SECRET` | GitHub OAuth client secret | (optional) |
| `ALLOW_QUERY_API_KEY` | Allow legacy `?api_key=` query-string auth (`v0.11.0` and older agents; `v0.12.0+` use Bearer headers) | `false` |

Auth methods are environment-driven at startup: the users collection's password
toggle and Google/GitHub OAuth providers are applied from the variables above when
the server serves. In each provider's console, register the OAuth callback URL
`https://<host>/oauth2/callback`.

Accounts need a verified email to sign in, manage API keys, or connect an agent.
Google and GitHub accounts are verified at sign-in. Password accounts need working
SMTP. Without it, mark each user as verified in the PocketBase dashboard at `/_/`.

**Important:** Generate a secure `RELAY_JWT_SECRET` for production:

```bash
openssl rand -base64 32
```

### Running with Docker Compose

The container stores PocketBase data in `/data/pb_data`. Use a dedicated volume
for `/data`. On startup the entrypoint takes ownership of files and directories
there, then runs the server as UID and GID 10001. If you set a container user,
make the volume writable by that user before starting the server.

Before replacing an older container built with `deploy.sh`, check for data in
`/app/pb_data`. If present, stop the server and back up that directory. Copy it
into the mounted volume as `pb_data` before starting the new image. The checked-in
Compose file already uses `/data/pb_data`.

```bash
# Create .env file
cp .env.example .env
# Edit .env with your values, especially RELAY_JWT_SECRET

# Start services
docker-compose up -d
```

## Immich Backend

Immich support is configured on the agent, not on the signaling server. The
signaling server stores Immich keys as normal sessions and serves gallery links at
`/i/<immich-share-key>`.

Use **Settings > Integrations** in the agent or set the environment variables below.
The agent derives the allowed host and port from the server URL unless you set
`IMMICH_ALLOWED_HOST`. An explicit value must match the server URL. If you supply
the API key through the environment, set the URL or allowed host there too
before editing the URL in Settings.

```bash
IMMICH_URL=https://immich.lan:2283
IMMICH_ALLOWED_HOST=immich.lan:2283
IMMICH_API_KEY=sb_immich_read_key_example
IMMICH_POLL_INTERVAL=5
```

Immich shares use the agent’s default connection mode when first discovered.
Protected Immich shares validate passwords
through the agent against Immich before any transfer channel is opened; recipient
passwords are not persisted.

### Architecture

The secure relay mode uses the signaling server as a relay when direct WebRTC connection fails:

1. Browser and agent attempt direct WebRTC connection via STUN
2. If direct connection fails (symmetric NAT), both sides open a relay tunnel
3. Traffic flows: Browser <-> Signaling Server <-> Agent
4. All relay traffic is encrypted end-to-end with `Noise_NK_25519_AESGCM_SHA256`: the browser pins the agent's X25519 key, which currently reaches it through the relay policy token from this server (see #29), so the server cannot read the plaintext but could still impersonate the agent
5. The agent's IP address remains hidden from recipients
