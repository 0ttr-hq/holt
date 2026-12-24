# Self-Hosting Holt

Holt is a single static Go binary with pure-Go SQLite storage. You can self-host it in single-tenant mode for personal/team use or in multi-tenant mode to serve isolated memory buckets for multiple users or organizations.

## 1. Build From Source

Requires Go 1.23+:

```bash
git clone https://github.com/0ttr-hq/holt.git
cd holt
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o holt ./cmd/holt
sudo install -m 0755 holt /usr/local/bin/holt
```

## 2. Single-Tenant Setup (systemd)

Create a dedicated user and data directory:

```bash
sudo useradd --system --home /var/lib/holt --shell /usr/sbin/nologin holt
sudo mkdir -p /var/lib/holt /etc/holt
sudo chown holt:holt /var/lib/holt

openssl rand -base64 32 | sudo tee /etc/holt/token >/dev/null
sudo chown root:holt /etc/holt/token
sudo chmod 0640 /etc/holt/token
```

Install `/etc/systemd/system/holt.service`:

```ini
[Unit]
Description=Holt Memory Service
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=holt
Group=holt
Environment=MEMORY_SERVICE_HOST=127.0.0.1
Environment=MEMORY_SERVICE_PORT=8790
Environment=MEMORY_SERVICE_DB=/var/lib/holt/memory.db
Environment=MEMORY_SERVICE_TOKEN_FILE=/etc/holt/token
ExecStart=/usr/local/bin/holt serve
Restart=on-failure
RestartSec=3
NoNewPrivileges=true
ProtectSystem=strict
ReadWritePaths=/var/lib/holt

[Install]
WantedBy=multi-user.target
```

Enable and start:

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now holt
curl -s http://127.0.0.1:8790/healthz
```

## 3. Multi-Tenant Setup

In multi-tenant mode, Holt keeps a registry database at `<tenants-dir>/registry.db` and gives every tenant an isolated SQLite file at `<tenants-dir>/dbs/<tenant-id>.db`.

```bash
export HOLT_ADMIN_TOKEN="$(openssl rand -base64 32)"
holt serve \
  --multi-tenant \
  --tenants-dir /var/lib/holt/tenants \
  --host 127.0.0.1 \
  --port 8790 \
  --default-rpm 60 \
  --default-burst 20 \
  --default-max-memories 1000
```

Provision tenants via CLI (or via `POST /admin/tenants`):

```bash
holt tenant create \
  --tenants-dir /var/lib/holt/tenants \
  --id acme \
  --name "Acme Corp" \
  --plan free \
  --max-memories 1000 \
  --rpm 60

holt tenant list --tenants-dir /var/lib/holt/tenants
holt tenant key-create --tenants-dir /var/lib/holt/tenants --tenant acme --name "ci-agent"
```

## 4. Docker

Build and run in single-tenant mode:

```bash
docker build -t holt:local .
docker run -d --name holt \
  -p 127.0.0.1:8790:8790 \
  -v holt-data:/data \
  -e MEMORY_SERVICE_TOKEN="$(openssl rand -base64 32)" \
  holt:local
```

Run in multi-tenant mode:

```bash
docker run -d --name holt-mt \
  -p 127.0.0.1:8790:8790 \
  -v holt-data:/data \
  -e HOLT_MULTI_TENANT=true \
  -e HOLT_ADMIN_TOKEN="$(openssl rand -base64 32)" \
  holt:local
```

## 5. Reverse Proxy With TLS

Keep Holt bound to `127.0.0.1:8790` and terminate TLS at a reverse proxy.

### Caddy

```caddyfile
holt.example.com {
    reverse_proxy 127.0.0.1:8790
}
```

### Nginx

```nginx
server {
    listen 443 ssl http2;
    server_name holt.example.com;

    ssl_certificate     /etc/letsencrypt/live/holt.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/holt.example.com/privkey.pem;

    client_max_body_size 2m;

    location / {
        proxy_pass http://127.0.0.1:8790;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
    }
}
```

### Cloudflare Tunnel

To expose Holt without opening inbound firewall ports, bind Holt to `127.0.0.1:8790` and route your hostname through `cloudflared`:

```yaml
ingress:
  - hostname: holt.example.com
    service: http://127.0.0.1:8790
  - service: http_status:404
```

Point a proxied CNAME record for `holt.example.com` at `<tunnel-id>.cfargotunnel.com`, then verify with `curl -s https://holt.example.com/healthz`.

## 6. Backups & Restore

Never copy a live SQLite WAL file directly with `cp` while writes are active. Use the built-in snapshot endpoint (`VACUUM INTO`):

```bash
curl -fsS -H "Authorization: Bearer $HOLT_TOKEN" \
  http://127.0.0.1:8790/sync/snapshot \
  -o "holt-backup-$(date -u +%Y%m%dT%H%M%SZ).db"
```

To restore, stop Holt, replace the target `.db` file (and remove any stale `-wal`/`-shm` sidecars), and start Holt again.

## 7. Nightly Distillation

Schedule `holt distill` via cron or a systemd timer to merge near-duplicates, condense verbose notes, decay stale access scores, and prune low-relevance entries:

```bash
# Single-tenant
holt distill --db /var/lib/holt/memory.db --ollama-url http://127.0.0.1:11434

# Multi-tenant (all active tenants)
holt distill --tenants-dir /var/lib/holt/tenants --all-tenants --ollama-url http://127.0.0.1:11434
```

Pass `--ollama-url ""` to run without Ollama (FTS5-only mode, skipping LLM consolidation and vector re-embedding).
