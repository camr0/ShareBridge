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
| `SIGNUPS_ENABLED` | Open or close new accounts. Empty keeps the setting stored in the database, and `true` keeps a custom create rule | (empty) |
| `HOSTING_INVITE_ONLY` | Require an invite code before an account can create API keys | `false` |
| `ALLOW_QUERY_API_KEY` | Allow legacy `?api_key=` query-string auth (`v0.11.0` and older agents; `v0.12.0+` use Bearer headers) | `false` |

Auth methods are environment-driven at startup: the users collection's password
toggle and Google/GitHub OAuth providers are applied from the variables above when
the server serves. In each provider's console, register the OAuth callback URL
`https://<host>/oauth2/callback`.

Accounts need a verified email to sign in, manage API keys, or connect an agent.
Google and GitHub accounts are verified at sign-in. Password accounts need working
SMTP. Without it, mark each user as verified in the PocketBase dashboard at `/_/`.

### Private beta invites

Set `SIGNUPS_ENABLED=true` and `HOSTING_INVITE_ONLY=true` to let anyone create an
account while only invited accounts can host. Recipients can then sign in to open
shares without an invite. Accounts that existed before the upgrade keep hosting access.

Create invites in the PocketBase dashboard at `/_/` under **invites**. Leave `code`
empty to generate one and set `max_uses`. `expires_at` is optional. Send the
recipient `https://<host>/register?invite=<code>`, or have them enter the code on
their account page. Deleting an invite stops further use but does not remove access
from accounts that already redeemed it. Each user record shows its `invite`.

**Important:** Generate a secure `RELAY_JWT_SECRET` for production:

```bash
openssl rand -base64 32
```

### Running with Docker Compose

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
IMMICH_URL=http://immich.lan:2283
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
