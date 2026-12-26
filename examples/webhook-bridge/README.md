# Holt Webhook → Chat Bridge

Lightweight, single-file Go HTTP server (standard library only) that receives
Holt `--webhook-url` events and posts formatted messages to a channel on any Discord-compatible chat
API (for example `https://chat.example.com`, channel `123456789012345678`).

## Files

| File | Description |
| --- | --- |
| [`webhook_bridge.go`](webhook_bridge.go) | Standalone HTTP bridge server (Go stdlib only) |
| [`webhook_bridge_test.go`](webhook_bridge_test.go) | Unit and integration tests using `httptest` |
| [`holt-webhook-bridge.service`](holt-webhook-bridge.service) | `systemd --user` service unit |

## Message Format

Incoming JSON events:

```json
{
  "event": "create",
  "memory_id": "abc123def456",
  "title": "Deploy checklist",
  "bucket": "team",
  "timestamp": "2026-12-23T09:16:18Z"
}
```

Supported `event` values and emoji indicators:

- `create` → `📝 **Created memory**`
- `update` → `✏️ **Updated memory**`
- `delete` → `🗑️ **Deleted memory**`

Example message posted to the channel:

```text
📝 **Created memory** · `team`
Title: Deploy checklist
ID: `abc123def456` · 2026-12-23T09:16:18Z
```

Messages are posted to:

```text
POST https://chat.example.com/api/v1/channels/123456789012345678/messages
Authorization: Bearer <CHAT_BOT_TOKEN>
Content-Type: application/json
```

Long messages are truncated cleanly to 2000 runes (Discord-compatible limit).

## Configuration

CLI flags override environment variables:

| Flag | Environment variable | Default |
| --- | --- | --- |
| `--host` | `BRIDGE_HOST` | `127.0.0.1` |
| `--port` | `BRIDGE_PORT` | `8793` |
| `--chat-url` | `CHAT_URL` | *(required)* |
| `--channel-id` | `CHAT_CHANNEL_ID` | *(required)* |
| `--timeout` | `CHAT_TIMEOUT` | `10` (seconds) |
| *(none)* | `CHAT_BOT_TOKEN` | *(required, or use file below)* |
| *(none)* | `CHAT_BOT_TOKEN_FILE` | *(optional path to token file)* |

## Endpoints

| Method | Path | Behavior |
| --- | --- | --- |
| `POST` | `/webhook` or `/` | Validate event JSON, format message, forward to chat |
| `GET` | `/healthz` | Return `{"channel_id":"...","status":"ok"}` |

Returns `400` for malformed JSON or unsupported events, `405` for wrong HTTP
methods, `413` for payloads larger than 1 MiB, and `502` if the chat API rejects or
fails the upstream request (the bot token is never included in responses or logs).

## Setup (systemd user service)

### 1. Build and install the binary

From the repository root:

```bash
mkdir -p ~/.local/bin
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
  -o ~/.local/bin/holt-webhook-bridge ./examples/webhook-bridge
```

Or build from the standalone single file anywhere:

```bash
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
  -o ~/.local/bin/holt-webhook-bridge webhook_bridge.go
```

### 2. Store the bot token

Ensure the bot has permission to post messages to the target channel, then create the environment file with strict
permissions:

```bash
mkdir -p ~/.config/holt-webhook-bridge
umask 077
cat > ~/.config/holt-webhook-bridge/env <<'EOF'
CHAT_BOT_TOKEN=replace-with-your-bot-token
EOF
chmod 600 ~/.config/holt-webhook-bridge/env
```

### 3. Install and start the systemd user unit

```bash
mkdir -p ~/.config/systemd/user
cp examples/webhook-bridge/holt-webhook-bridge.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now holt-webhook-bridge
```

To keep the user service running across logouts/reboots:

```bash
loginctl enable-linger "$USER"
```

### 4. Point Holt at the bridge

Start Holt with `--webhook-url`:

```bash
holt serve --webhook-url http://127.0.0.1:8793/webhook
```

## Verify and Troubleshoot

Check service health and logs:

```bash
systemctl --user status holt-webhook-bridge
journalctl --user -u holt-webhook-bridge -f
curl -s http://127.0.0.1:8793/healthz
```

Send a test webhook event:

```bash
curl -i -X POST http://127.0.0.1:8793/webhook \
  -H 'Content-Type: application/json' \
  -d '{
    "event": "create",
    "memory_id": "test-001",
    "title": "Bridge smoke test",
    "bucket": "team",
    "timestamp": "2026-12-23T09:16:18Z"
  }'
```

## Tests

```bash
gofmt -l examples/webhook-bridge
go vet ./examples/webhook-bridge
CGO_ENABLED=0 go test -v ./examples/webhook-bridge
```
