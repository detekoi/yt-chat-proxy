# YouTube Chat Proxy (`yt-chat-proxy`)

A lightweight, stateless Go-based WebSocket proxy server that bridges live YouTube chat messages (via the InnerTube API) to connected browser clients. It was specifically built as the bridging backend for the [`wildcat-home`](https://github.com/detekoi/wildcat-home) chat overlay (live at [wildcat.chat/chat-overlay](https://wildcat.chat/chat-overlay/)).

## Features
- **Idempotent WebSocket Hub**: Multiple browser/OBS instances can connect to the same stream Target simultaneously. The server handles multiplexing so that only *one* outgoing polling loop is active per YouTube channel, minimizing API footprint.
- **Pre-Stream Retry Logic**: The server features a 10-minute backoff retry mechanism upon connection. If a user loads the chat overlay *before* they actually click "Go Live" on YouTube, the proxy will silently keep checking every 15 seconds. Once the stream goes live, the UI updates to "Connected" automatically without requiring a manual browser refresh.
- **Server-Side Deduplication**: Keeps track of `seenIds` to prevent the InnerTube API's "replay buffer" from flooding clients with historical messages on reconnects or page refreshes.
- **Resilient Connection Lifecycle**: Features a 30-second teardown "grace period." If the chat overlay refreshes (e.g. via OBS reloading or switching scenes), the poller stream remains alive seamlessly instead of terminating and restarting from scratch.
- **Continuous Keepalives**: Built-in server-side 30s `PING/PONG` logic strictly maintains the connection state through restrictive reverse proxies or cloud gateways.

## How it Works
The frontend establishes a `/ws` WebSocket connection. To target a stream, it sends a JSON `JOIN` action containing either the public `@handle` string (e.g., `@parfaitfair`) for public live events, or a direct 11-character video ID / URL for unlisted live events. The server spins up a native InnerTube API poller mapping to YouTube's internal `resolve_url` and `next` endpoints, dynamically locating the live broadcast and streaming localized JSON chat payloads directly to the WebSockets.

## Local Development

Written in Go 1.22+. Ensure you have the Go toolchain installed.

1. **Clone & Install Dependencies**
   ```bash
   git clone <repo>
   cd yt-chat-proxy
   go mod download
   ```

2. **Run Locally**
   ```bash
   # Default listens on port 8092
   go run main.go
   ```

3. **Test the WebSocket via browser**
   ```
   ws://localhost:8092/ws?target=your_youtube_handle
   ```

## Production Deployment (VPS)

The proxy runs on a VPS at `ytchat.wildcat.chat` using Docker Compose with Caddy for automatic HTTPS. A VPS is used instead of Cloud Run because YouTube blocks InnerTube API requests from major cloud provider datacenter IPs.

1. **Automatic deploys**: Pushing to `main` triggers the GitHub Actions workflow, which SSHes into the VPS and redeploys.

2. **Manual deploy** (from the VPS):
   ```bash
   cd /opt/yt-chat-proxy
   git pull origin main
   docker compose -f docker-compose.prod.yml build --no-cache
   docker compose -f docker-compose.prod.yml up -d
   ```

3. **View logs**:
   ```bash
   docker compose -f docker-compose.prod.yml logs -f proxy
   ```

4. **Health check**:
   ```
   https://ytchat.wildcat.chat/health
   ```


## AltStream ingest

The proxy can also read chat from AltStream (altstream.online) and send each event to the Wildcat bots as a signed webhook. The bots run on Cloud Run and can scale to zero. A webhook starts them. The YouTube `/ws` path does not change.

The proxy keeps one AltStream chat connection (Server-Sent Events) for each channel that has a subscription. It also reads the AltStream channel list every 60 seconds to find out which channels are live.

AltStream allows 60 requests per minute from one IP address. The proxy sends at most about 50 requests per minute and opens at most 30 new chat connections per minute.

### Settings

If `ALTSTREAM_ADMIN_SECRET` or `ALTSTREAM_WEBHOOK_SECRET` is empty, AltStream ingest is off. When it is off, the `/altstream/...` routes return `503`.

| Variable | Use |
|---|---|
| `ALTSTREAM_API_BASE` | AltStream address. The default is `https://altstream.online`. |
| `ALTSTREAM_ADMIN_SECRET` | Secret for the subscription API. |
| `ALTSTREAM_WEBHOOK_SECRET` | Key for the webhook signature. |
| `ALTSTREAM_READ_TOKEN` | Optional. One bot token that the proxy uses for all chat connections. |
| `ALTSTREAM_CALLBACK_SAGE` | Webhook URL of the chatbot. |
| `ALTSTREAM_CALLBACK_TTS` | Webhook URL of the TTS bot. |
| `ALTSTREAM_STORE_PATH` | Subscription file. The default is `/data/altstream-subscriptions.json`. |

On the VPS, put these values in `/opt/yt-chat-proxy/.env`. Git ignores this file. Docker Compose reads it. The subscription file is on the `proxy_data` volume, so a restart does not delete it.

AltStream sends a keepalive line every 15 seconds. If a connection sends nothing for 45 seconds, the proxy opens a new one. A new connection must send its first line within 20 seconds.

The proxy uses a token in this order for a chat connection:

1. `ALTSTREAM_READ_TOKEN`. If this variable is empty, the proxy skips this step.
2. A bot token from a subscription for that channel. The proxy uses it after AltStream rejects the first token with `401` or `403`, or does not answer within 20 seconds.
3. No token. This works only for channels that are not 18+.

### Subscription API

Each request must have the header `X-Wildcat-Admin-Secret: <ALTSTREAM_ADMIN_SECRET>`. If the header is missing or wrong, the answer is `401`. The consumer is `sage` or `tts`. The proxy changes the channel name to lowercase.

| Request | Result |
|---|---|
| `PUT /altstream/subscriptions/{consumer}/{channel}` | Adds or updates a subscription. The body `{"botToken":"as_bot_..."}` is optional. Returns `201` for a new subscription and `200` for an existing one. For a consumer with no callback URL, returns `503`. |
| `DELETE /altstream/subscriptions/{consumer}/{channel}` | Removes a subscription. Returns `200` with `"deleted": true` or `false`. |
| `GET /altstream/subscriptions` | Lists the subscriptions with their connection state. |

The API never returns a token. The callback URL comes only from the settings, not from a request.

### Webhooks

The proxy sends a `POST` to the callback URL of each consumer that has a subscription for the channel. The body is:

```json
{
  "id": "as:<channel>:<type>:<eventId>",
  "platform": "altstream",
  "type": "<type>",
  "channel": { "login": "<channel>" },
  "event": { "...": "the AltStream event, not changed" },
  "sentAt": "<RFC 3339 time>"
}
```

The `type` is an AltStream event type or a live-state type from the proxy. The AltStream event types are `message`, `reply`, `tip`, `subscription`, `shop`, `redemption`, `raid_received`, `delete`, and `clear`. AltStream also sends types that its documentation does not list, for example `shoutout`. The proxy sends every type to the bots. An event with no type gets the type `unknown`. A bot must ignore a type that it does not know. The live-state types are:

- `stream.online`: the channel is live. The proxy also sends it once at start for each live channel.
- `stream.update`: the title or the game changed while the channel is live.
- `stream.offline`: the channel was not live in two polls in a row.

For these three types, `event` is `{"isLive": bool, "title": string, "game": string or null, "viewers": int}`.

Each request has these headers:

- `X-Wildcat-Event-Id`: the same value as `id`.
- `X-Wildcat-Timestamp`: the send time in RFC 3339.
- `X-Wildcat-Signature`: `sha256=` and the hex HMAC-SHA256 of `id + timestamp + body`, with `ALTSTREAM_WEBHOOK_SECRET` as the key.

The proxy sends the events for one consumer and one channel in order. If the answer is a network error, `429`, or `5xx`, it tries again up to 5 times. It does not try again after another `4xx` answer. Each try waits up to 10 seconds. A bot must accept the same `id` more than once and ignore the repeat.

`/health` has an `altstream` section. It shows each connection, its credential type (`shared`, `channel`, or `none`), and the last event time. It also shows the last error type and the queue sizes. It never shows a token.
