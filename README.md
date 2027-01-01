English | [فارسی](README.fa.md)

# sub-ha — High-Availability Subscription, Bot & API Reverse Proxy

`sub-ha` is a lightweight, single-binary Go Layer-7 failover reverse proxy designed for Iran intermediary servers forwarding traffic to a foreign server (V2Ray subscriptions, Telegram/bot webhooks, and server-to-server API/script calls) with automatic multi-tier failover.

## Key Capabilities

- **Tier 1 — Tunnel-Agnostic Primary Direct Tunnels:** Keeps any direct port-forwarding tunnel (`gotunnel`, `backhaul`, `wstunnel`, `rathole`, `frp`, etc.) as Priority 1 for minimum latency, with pinned upstream TLS SNI and an optional `<1ms` `gotunnel` Unix socket fast-check.
- **Tier 2 — Direct HTTPS/CDN Fallback Upstreams (No Xray):** Automatically fails over to backup CDN domains (e.g., ArvanCloud, Cloudflare) before touching Xray. Sets outbound TLS SNI and `Host` to each CDN's own domain, forwards the incoming host via `X-Forwarded-Host`, preserves path/query/method/body/auth headers, and ranks healthy CDNs by live EWMA TTFB.
- **Tier 3 — Zero-Downtime Xray Failover Pool:** Loads `vless://`, `vmess://`, `trojan://`, and `ss://` share links from `/etc/sub-ha/configs.txt` into a single Xray-core process. Editing `configs.txt` triggers an automatic blue/green port-block swap (`20001+` ↔ `21001+`) with graceful draining.
- **Per-Request Cascading Retry & Streaming Safety:** Uses tight `dial_timeout` (`2s`) and `response_header_timeout` (`3s`) to cascade across healthy paths within the same HTTP request, while **never cutting off active response bodies** once headers succeed (safe for long-running script API calls and file downloads).
- **Safe `POST` Retries & Full Header Fidelity:** Preserves `Authorization`, `Cookie`, custom `X-*` headers, and subscription headers (`subscription-userinfo`, `profile-title`). Retries `POST` webhooks/APIs only on pre-write failures by default (`allow_post_body_retry: false`).
- **Tier 4 — Subscription-Only Emergency Cache:** In-memory, client-User-Agent-aware stale-if-error fallback restricted strictly to subscription `GET` responses (detected by `path_prefixes` or subscription response headers). General API/script routes are never cached.

## Architecture

```text
Client (V2Ray App / Bot Webhook / Iran Server Scripts & APIs)
        │ HTTPS :443
        ▼
[ Edge TLS: Nginx (Recommended) OR Standalone Go TLS ]
        │ HTTP 127.0.0.1:9000
        ▼
[ sub-ha ]
   ├── Tier 1: Primary Direct Tunnels (127.0.0.1:10443, ...)
   │     └── Optional gotunnel Unix socket fast-check (/run/gotunnel/edge.sock)
   ├── Tier 2: Direct HTTPS/CDN Fallback Upstreams (ArvanCloud, Cloudflare, ...)
   │     └── Rewrites SNI & Host per CDN, sends X-Forwarded-Host, ranked by EWMA TTFB
   ├── Tier 3: Single-Process Xray Pool (blue/green SOCKS5 20001+ ↔ 21001+)
   │     └── Ranked by live end-to-end HTTP TTFB (EWMA) + exponential cooldown
   └── Tier 4: In-Memory Emergency Cache (Subscriptions GETs ONLY)
```

## Quick Start — Online Installation

One-line install:

```bash
curl -fsSL https://raw.githubusercontent.com/sahmadiut/sub-ha/main/install.sh | sudo bash
```

If GitHub is throttled from your Iran server, pass a local proxy or mirror:

```bash
curl -fsSL --proxy socks5://127.0.0.1:10808 https://raw.githubusercontent.com/sahmadiut/sub-ha/main/install.sh | sudo bash -s -- --proxy socks5://127.0.0.1:10808

# Or via a GitHub mirror:
curl -fsSL https://ghproxy.example.com/https://raw.githubusercontent.com/sahmadiut/sub-ha/main/install.sh | sudo bash -s -- --mirror https://ghproxy.example.com/
```

## Offline / Air-Gapped Installation (Zero Internet on Iran Server)

1. Download `sub-ha-offline-linux-amd64.tar.gz` (or `arm64`) from GitHub Releases on your own machine.
2. Upload it to your Iran server:
   ```bash
   scp sub-ha-offline-linux-amd64.tar.gz root@IRAN_SERVER_IP:/root/
   ```
3. Run the installer completely offline (zero external network calls):
   ```bash
   sudo bash install.sh --offline /root/sub-ha-offline-linux-amd64.tar.gz
   # Or extract first:
   tar -xzf sub-ha-offline-linux-amd64.tar.gz && cd sub-ha-offline && sudo bash install.sh --offline
   ```

## Configuration

### 1. Edit `/etc/sub-ha/config.yaml`

Set `upstream.host` to your foreign origin, configure `primary_tunnels` (Tier 1), and optionally list your backup CDN domains under `fallback_upstreams` (Tier 2):

```yaml
upstream:
  scheme: "https"
  host: "sub.example.com"
  port: 443
  health_path: "/healthz"
  expected_status_codes: [200, 204, 301, 302, 401, 403, 404]

primary_tunnels:
  - name: "gotunnel-main"
    addr: "127.0.0.1:10443"
    driver: "gotunnel"            # Use "generic" for backhaul, wstunnel, rathole, frp
    admin_socket: "/run/gotunnel/edge.sock"
    priority: 1

fallback_upstreams:
  - name: "arvan-cdn"
    url: "https://arvan.example.com"
    forward_original_host: true   # Sets SNI & Host to arvan.example.com; sends original Host in X-Forwarded-Host
  - name: "cloudflare-cdn"
    url: "https://cloud.example2.com"
    forward_original_host: true
```

### 2. Add Backup Proxies to `/etc/sub-ha/configs.txt` (Tier 3)

Paste one V2Ray share URI per line (`vless://`, `vmess://`, `trojan://`, `ss://`). Blank lines and `#` comments are ignored. Saving the file automatically triggers a zero-downtime blue/green Xray reload.

### 3. Validate & Start

```bash
sub-ha validate -config /etc/sub-ha/config.yaml
sudo systemctl enable --now sub-ha
```

## Swapping Primary Tunnels

Move your port-forwarder off `0.0.0.0:443` to a local loopback port (e.g., `127.0.0.1:10443 -> foreign:443`):

- **`gotunnel`:** Set `driver: "gotunnel"` and `admin_socket: "/run/gotunnel/edge.sock"`. If the socket is unavailable, `sub-ha` falls back automatically to active HTTP probing.
- **`backhaul` / `wstunnel` / `rathole` / `frp`:** Set `driver: "generic"` and `addr: "127.0.0.1:10443"`.
- **Multiple tunnels:** Add multiple entries under `primary_tunnels` with `priority: 1`, `priority: 2`, etc.

## Edge TLS Setup

### Option A: Behind Nginx + Certbot (Recommended)

Copy `/etc/sub-ha/nginx.example.conf` to `/etc/nginx/sites-available/sub-ha.conf`, replace `sub.example.com` with your domain, obtain certificates via Certbot, and reload Nginx. Keep `proxy_buffering off;` so streaming API calls and downloads flow immediately.

### Option B: Standalone Go TLS (No Nginx)

Set `listen.addr: "0.0.0.0:443"`, `listen.tls.enabled: true`, and point `cert_file` / `key_file` to your PEM files in `/etc/sub-ha/config.yaml`.

## Monitoring, Upgrades & Troubleshooting

- **Live status table (Tier 1 tunnels, Tier 2 CDNs, Tier 3 Xray pool, Tier 4 cache):**
  ```bash
  sub-ha status
  # Raw JSON:
  sub-ha status -json
  ```
- **Manual Xray pool reload:**
  ```bash
  curl -X POST http://127.0.0.1:9090/reload
  ```
- **Service logs:**
  ```bash
  journalctl -u sub-ha -f
  ```
- **Safe upgrades:** Re-run `install.sh` (online or `--offline`). Existing `/etc/sub-ha/config.yaml` and `/etc/sub-ha/configs.txt` are never overwritten.
- **Uninstall:**
  ```bash
  sudo bash install.sh --uninstall          # keeps /etc/sub-ha
  sudo bash install.sh --uninstall --purge  # removes configs too
  ```
