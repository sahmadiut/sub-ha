# High-Availability Subscription, Bot & API Reverse Proxy — Implementation Plan

## 1. Problem Statement & Goal

A foreign server hosts a V2Ray subscription endpoint, bot backend, and private APIs on HTTPS port `443`. An Iran intermediary server forwards user traffic—and also acts as a reliable gateway for scripts running on multiple Iran servers calling the foreign bot/API—without using a CDN. Under Iran's network conditions, a single direct port-forwarding tunnel (such as `gotunnel`, `backhaul`, or `wstunnel`) frequently disconnects or degrades, breaking subscription updates, bot webhooks, and automated server-to-server script calls.

**Goal:** Build a lightweight, self-contained **L7 High-Availability Reverse Proxy** (single Go binary, `sub-ha`) on the Iran server that:

* Keeps any direct port-forwarding tunnel as **Priority 1 (Primary)** for minimum latency, without being locked to a specific tunnel tool.

* Automatically fails over to a dynamically managed pool of **Xray-core** V2Ray proxies loaded from a plain `configs.txt` file as **Priority 2 (Failover Pool)** with zero-downtime hot-reloads.

* Retries failed requests transparently **within the same client HTTP request** using tight connection/header timeouts for fast failover, while avoiding premature body-read cutoffs once headers succeed (supporting long-running script API calls and file downloads).

* Preserves all custom, authentication, and subscription headers end-to-end, while strictly restricting **Tier 3** emergency stale-if-error caching to subscription responses only.

* Ships with automated **GitHub Actions** builds (including an **all-in-one offline bundle**), a dual-mode **Online/Offline installer script**, and complete **English (`README.md`) & Persian (`README.fa.md`)** documentation.

## 2. High-Level Architecture

Public port `443` on the Iran server is decoupled from raw L4 tunnel forwarding and handled at Layer 7 so failed connections can be intercepted and retried across alternative paths.

```
Client (V2Ray App / Bot Webhook / Iran Server Scripts & API Callers)
        │ HTTPS :443
        ▼
[ Edge TLS Layer: Nginx (Recommended) OR Built-in Go TLS ]
        │ HTTP 127.0.0.1:9000
        ▼
[ sub-ha — Smart Failover Reverse Proxy (Go Single Binary) ]
   ├── Tier 1 — Primary Direct Tunnels (Tunnel-Agnostic Prioritized List)
   │     ├── Tunnel A (e.g., gotunnel / backhaul / wstunnel on 127.0.0.1:10443)
   │     │     ├── Pinned TLS SNI (ServerName = upstream.host)
   │     │     └── Optional driver: gotunnel Unix socket fast-check (/run/gotunnel/edge.sock)
   │     └── Tunnel B (optional secondary direct tunnel on 127.0.0.1:10444)
   │
   ├── Tier 2 — Xray-core Proxy Pool (Auto-managed from configs.txt)
   │     ├── Single Xray-core process exposing local SOCKS5 ports (blue/green: 20001+ ↔ 21001+)
   │     ├── Context-aware SOCKS5 dialer (honors dial_timeout on hung handshakes)
   │     ├── Fastest Healthy Outbound (#1 by EWMA TTFB)
   │     └── Automatic Per-Request Cascading Retry (#2, #3, ...)
   │
   └── Tier 3 — Emergency Stale-If-Error Cache (Optional, In-Memory, Subscriptions ONLY)
         ├── Triggered ONLY by configured path_prefixes OR subscription response headers
         ├── Keyed by path + query + normalized User-Agent (V2RayNG / Clash / Sing-box safe)
         └── Serves last known-good 200 OK payload ONLY during a 100% upstream blackout

```

## 3. Core System Components

### 3.1 Tunnel-Agnostic Primary Layer (`primary_tunnels`)

* Move your active port-forwarder (`gotunnel`, `backhaul`, `wstunnel`, `rathole`, `frp`, etc.) off `0.0.0.0:443` so it listens locally (e.g., `127.0.0.1:10443 -> foreign:443`).

* Configure one or more primary tunnels in `config.yaml` in priority order.

* **Pinned Upstream TLS SNI:** When dialing a local tunnel address (`127.0.0.1:10443`) that forwards raw TCP to `foreign:443`, `sub-ha` explicitly pins `tls.Config.ServerName` to `upstream.host` (never `127.0.0.1`), ensuring TLS handshake and certificate verification succeed transparently.

* **Generic Health Detection (default, works with any tunnel):**

  * Periodic active end-to-end HTTP probe through the local forwarded port.

  * Passive circuit breaker: immediately marks a tunnel degraded after consecutive dial/TLS/header timeouts so subsequent requests skip straight to healthy paths.

* **Optional `gotunnel` Telemetry Driver:**

  * If an entry specifies `driver: gotunnel` and `admin_socket: /run/gotunnel/edge.sock`, `sub-ha` queries `GET /status` over the local Unix socket.

  * If `state == "DOWN"` or `pool.healthy == 0`, `sub-ha` skips dialing in `<1ms`, avoiding `gotunnel`'s `grace_period` hold time (default 10s).

  * If the socket is unavailable or `driver: generic` is used, `sub-ha` falls back cleanly to standard probing.

### 3.2 Dynamic Xray Pool Manager (`configs.txt`) & Zero-Downtime Hot-Reload

* Plain text file at `/etc/sub-ha/configs.txt`, one V2Ray share URI per line (`#` comments and blank lines ignored).

* Supported protocols:

  * `vless://` (TCP, WS, gRPC, HTTPUpgrade, XHTTP/SplitHTTP, TLS, Reality)

  * `vmess://` (base64 JSON)

  * `trojan://` (TCP, WS, gRPC, TLS)

  * `ss://` (SIP002 & legacy base64)

* **Single-Process Xray Design:** Generates one unified `xray-config.json` with `N` local SOCKS5 inbounds mapped 1-to-1 via `routing.rules` to `N` outbounds. Runs only **one active `xray` process** (\~30–50 MB RAM even with 50+ configs).

* **Zero-Downtime Blue/Green Hot-Reload (`fsnotify`):**

  * Watches `configs.txt`; whenever configs are added, edited, or removed, generates a new config bound to the **alternate local port block** (`base_socks_port`, e.g., `20001+`, alternating with `secondary_socks_port`, e.g., `21001+`).

  * Starts the new Xray subprocess, verifies its SOCKS5 listeners are bound and ready, atomically swaps the active pool pointer in `sub-ha`, and gracefully drains/terminates the old Xray process after `drain_timeout` (e.g., `15s`). In-flight failover requests complete without drops.

* **Context-Aware SOCKS5 Dialing:** Uses a `ContextDialer` implementation for SOCKS5 so `dial_timeout` and client disconnects immediately cancel hung SOCKS5 handshakes under Iran network blackholes.

### 3.3 End-to-End Health Checker & Smart Ranking

* Background prober runs every `15s–30s` (configurable) with bounded concurrency.

* **Probe Transport Hygiene:** Uses a dedicated `http.Transport` with `DisableKeepAlives: true` (preventing stale pooled sockets from masking a newly dead tunnel) and supports configurable `expected_status_codes` (e.g., `200–404`) so any valid response from the foreign origin proves end-to-end reachability.

* Measures **real end-to-end HTTP TTFB** to the foreign server's health URL through each primary tunnel and each Xray SOCKS5 outbound (never relies on ICMP or raw TCP connect alone, which produce false positives under Iran filtering).

* **EWMA Latency Smoothing:** Ranks healthy outbounds using an Exponentially Weighted Moving Average of TTFB (`ewma_alpha`) to prevent jitter-induced flapping.

* **Exponential Cooldown / Circuit Breaker:** Dead or timing-out outbounds enter cooldown (e.g., `60s -> 120s -> 300s`) and are excluded from live user traffic until they pass a recovery probe.

### 3.4 Zero-Fail Cascading Reverse Proxy (Subscriptions, Bots & Multi-Server API Gateway)

* **Per-Request Waterfall:**

  1. Attempt healthy **Tier 1** primary tunnel(s) in priority order with tight connection/header timeouts (`dial_timeout: 2s`, `response_header_timeout: 3s`).

  2. On connection refused, reset, EOF, TLS failure, timeout, or upstream `502/503/504`, transparently retry **within the same HTTP request** via the fastest healthy **Tier 2** Xray outbound.

  3. If that outbound fails, cascade through backup outbounds (#2, #3, up to `max_xray_retries`) within a bounded `failover_budget` (e.g., `10s`) for acquiring a healthy upstream response header.

* **No Aggressive Body-Read Cutoff After Headers Succeed:**

  * The tight `failover_budget` applies **only** to dialing, TLS/SOCKS5 handshakes, and receiving upstream response headers.

  * Once valid response headers are received from a healthy upstream, `sub-ha` streams the response body without an aggressive total-request cutoff (optionally guarded only by a generous `idle_body_timeout`, e.g., `60s` or `0` to disable), so long-running script API calls and large file downloads from Iran servers are never aborted mid-transfer.

* **Full HTTP, Auth & Subscription Header Fidelity:**

  * Preserves original `Host` (when `preserve_host: true`), pinned SNI, path, query string, client IP headers (`X-Forwarded-For`, `X-Real-IP`), **all custom and authentication headers** (`Authorization`, `X-API-Key`, custom `X-*` headers, `Cookie`, etc.), and response headers critical to V2Ray clients (`subscription-userinfo`, `profile-title`, `profile-update-interval`, `content-disposition`, `content-type`).

* **Safe `POST` Retries for Bot Webhooks & API Calls:**

  * Buffers small request bodies (up to `max_retry_body_bytes`, default `2 MB`).

  * By default (`allow_post_body_retry: false`), non-idempotent methods (`POST`, `PATCH`) are automatically retried **only on pre-write failures** (dial, SOCKS5 connect, or TLS handshake errors before the body is written to the upstream), preventing duplicate bot webhook execution or duplicate API side effects when a drop happens on the response path.

  * Operators can opt in to full-body `POST` retries (`allow_post_body_retry: true`) when upstream endpoints are strictly idempotent.

### 3.5 Tier 3 Emergency Stale-If-Error Cache (Subscriptions Only)

* **Strict Subscription-Only Scope:** General API and script routes are **never** cached. A `GET` response is eligible for Tier 3 caching **only** when:

  1. The request path matches a configured `path_prefixes` entry (e.g., `/sub/`), **OR**

  2. `detect_subscription_headers` is enabled and the `200 OK` upstream response includes one of the configured subscription headers (`subscription-userinfo`, `profile-title`).

* **Client-Format-Aware Keying (In-Memory Only):**

  * Cache entries are stored strictly **in memory** (never written to disk, protecting per-user subscription tokens and payloads).

  * Keys combine `path + normalized query + normalized User-Agent` (when `vary_user_agent: true`) so clients requesting different formats for the same subscription URL (e.g., V2RayNG, Clash, Sing-box, Shadowrocket) always receive their matching format during an emergency fallback.

* **Failover-Only Behavior:** Never intercepts healthy traffic; serves the cached payload **only** if every Tier 1 tunnel and every Tier 2 Xray outbound fail simultaneously. Strictly bypasses `POST/PUT/PATCH/DELETE` and non-subscription routes.

### 3.6 Edge TLS Layer (Nginx vs. Standalone Go)

* **Recommended Mode (Behind Nginx):** Nginx listens on `0.0.0.0:443` (managing Let's Encrypt/Certbot SSL, HTTP/2, rate limiting, and multi-domain routing) and proxies to `sub-ha` on `127.0.0.1:9000` with `proxy_buffering off` so streaming API responses and downloads pass through cleanly.

* **Standalone Mode (No Nginx):** `sub-ha` can optionally bind directly to `0.0.0.0:443` using configured `cert_file` / `key_file` when `listen.tls.enabled: true`.

### 3.7 Local Observability & CLI Status

* Local-only admin HTTP endpoint (default `127.0.0.1:9090/status` or Unix socket) returning JSON health telemetry:

  * Active Tier 1 tunnels (status, latency, optional `gotunnel` pool count)

  * Active Xray port block (`blue`/`green`) and ranked Tier 2 Xray outbounds (tag, protocol, EWMA latency, healthy/cooldown state, success/fail counts)

  * Total requests served per tier and Tier 3 emergency cache hits

* Built-in CLI commands: `sub-ha status` (clean terminal table), `sub-ha validate` (config validation), and `sub-ha version`.

## 4. Automated GitHub Builds & Online/Offline Installer

### 4.1 GitHub Actions CI/CD

* **`.github/workflows/ci.yml`:** Runs `go vet ./...`, `go test -race ./...`, and formatting checks on every push and pull request.

* **`.github/workflows/release.yml`:** Triggered on version tags (`v*.*.*`) or manual `workflow_dispatch`:

  * Cross-compiles static, zero-dependency Linux binaries (`CGO_ENABLED=0`) for `linux/amd64` and `linux/arm64`.

  * Generates `SHA256SUMS`.

  * Downloads the pinned official `xray` binary for each architecture and packages an **All-in-One Offline Bundle**:

    * `sub-ha-offline-linux-amd64.tar.gz`

    * `sub-ha-offline-linux-arm64.tar.gz`

  * Each offline bundle contains: `sub-ha`, `xray`, `install.sh`, `config.example.yaml`, `configs.example.txt`, `sub-ha.service`, `nginx.example.conf`, and `SHA256SUMS`.

* **`Makefile`:** Supports local builds (`make build`, `make test`, `make vet`, `make offline-bundle`).

### 4.2 Dual-Mode Installer Script (`install.sh`)

#### Online Mode (Default)

```
bash install.sh
# Optional proxy/mirror flags if GitHub is throttled from Iran:
bash install.sh --proxy socks5://127.0.0.1:10808
bash install.sh --mirror https://ghproxy.example.com/

```

* Auto-detects architecture (`amd64` / `arm64`), downloads `sub-ha` and `xray`, verifies SHA256 checksums, installs to `/usr/local/bin/`, creates `/etc/sub-ha/config.yaml` and `/etc/sub-ha/configs.txt` without overwriting existing user configs, and registers `sub-ha.service`.

#### Offline / Air-Gapped Mode (Zero Internet Required on Iran Server)

```
# 1. From your local machine:
scp sub-ha-offline-linux-amd64.tar.gz root@IRAN_SERVER_IP:/root/

# 2. On the Iran server:
bash install.sh --offline /root/sub-ha-offline-linux-amd64.tar.gz
# Or after extracting the tarball:
tar -xzf sub-ha-offline-linux-amd64.tar.gz && cd sub-ha-offline && bash install.sh --offline

```

* Performs **zero external network calls**, verifies bundled checksums, installs binaries and `systemd` service, preserves existing configs on upgrade, and supports `--uninstall`.

## 5. Bilingual Documentation (`README.md` & `README.fa.md`)

Two separate, complete documentation files with top-of-page language-switcher links (`English | فارسی`):

* **`README.md`** (English)

* **`README.fa.md`** (Persian / فارسی)

Both guides include:

1. Architecture diagram & failover flow (subscriptions, bots, and multi-server API/script gateway)

2. Quick Start (Online install + `--proxy` / `--mirror` usage)

3. Complete **Offline / Air-Gapped Installation** walkthrough (`scp` + `install.sh --offline`)

4. Configuring `config.yaml` and `configs.txt`

5. Swapping primary tunnels (`gotunnel`, `backhaul`, `wstunnel`, or multi-tunnel examples)

6. Edge TLS setup: **Nginx + Certbot** (recommended) and **Standalone Go TLS**

7. Monitoring (`sub-ha status`), safe upgrades, and troubleshooting

## 6. Proposed Repository Layout

```
sub-ha/
├── .github/
│   └── workflows/
│       ├── ci.yml
│       └── release.yml
├── cmd/
│   └── sub-ha/
│       └── main.go
├── internal/
│   ├── config/          # YAML config schema, defaults & validation
│   ├── parser/          # vless/vmess/trojan/ss URI parser -> Xray outbound JSON
│   ├── xray/            # xray-config.json generator, blue/green subprocess manager, fsnotify reload
│   ├── health/          # Dedicated-transport HTTP prober, EWMA ranker, cooldown, gotunnel socket driver
│   ├── proxy/           # Cascading reverse proxy, safe POST retries, streaming body, header preservation
│   ├── cache/           # In-memory subscription-only stale-if-error cache (UA-aware keying)
│   └── admin/           # Local /status API & CLI status formatter
├── configs/
│   ├── config.example.yaml
│   ├── configs.example.txt
│   └── nginx.example.conf
├── deploy/
│   └── sub-ha.service
├── scripts/
│   └── build-offline-bundle.sh
├── HA_Proxy_Plan.md
├── install.sh
├── Makefile
├── go.mod
├── README.md
└── README.fa.md

```

## 7. Sample `config.yaml`

```
listen:
  addr: "127.0.0.1:9000"          # Behind Nginx; or "0.0.0.0:443" if tls.enabled is true
  tls:
    enabled: false
    cert_file: "/etc/letsencrypt/live/sub.example.com/fullchain.pem"
    key_file: "/etc/letsencrypt/live/sub.example.com/privkey.pem"

upstream:
  scheme: "https"
  host: "sub.example.com"         # Upstream foreign domain (also pinned as TLS SNI for local tunnels)
  port: 443
  insecure_skip_verify: false     # Set true only if foreign server uses a self-signed cert
  preserve_host: true
  health_path: "/healthz"         # Lightweight path on foreign server
  expected_status_codes: [200, 204, 301, 302, 401, 403, 404]

primary_tunnels:
  - name: "gotunnel-main"
    addr: "127.0.0.1:10443"
    driver: "gotunnel"            # "generic" (default for backhaul/wstunnel/etc.) or "gotunnel"
    admin_socket: "/run/gotunnel/edge.sock"
    priority: 1

  # Example secondary direct tunnel (optional):
  # - name: "backhaul-backup"
  #   addr: "127.0.0.1:10444"
  #   driver: "generic"
  #   priority: 2

xray_pool:
  enabled: true
  xray_binary: "/usr/local/bin/xray"
  configs_file: "/etc/sub-ha/configs.txt"
  generated_config: "/run/sub-ha/xray-config.json"
  base_socks_port: 20001          # Blue port block (20001..20000+N)
  secondary_socks_port: 21001     # Green port block for zero-downtime hot-reload
  watch_reload: true
  drain_timeout: "15s"            # Graceful drain window for old Xray process during swap

health:
  interval: "20s"
  timeout: "4s"
  concurrency: 8
  cooldown_base: "60s"
  cooldown_max: "300s"
  ewma_alpha: 0.3

proxy:
  dial_timeout: "2s"              # Tight dial/SOCKS5/TLS timeout for fast failover
  response_header_timeout: "3s"   # Tight TTFB header timeout before cascading to next path
  failover_budget: "10s"          # Max total budget across retries to obtain response headers
  idle_body_timeout: "60s"        # Idle read timeout after headers succeed (0 = no cutoff for large downloads)
  max_xray_retries: 3
  max_retry_body_bytes: 2097152   # 2 MB buffer for safe pre-write POST retries
  allow_post_body_retry: false    # Keep false to prevent duplicate bot webhooks/API POSTs after write
  preserve_auth_headers: true     # Forward Authorization, Cookie, and custom X-* headers intact

emergency_cache:
  enabled: true
  path_prefixes: ["/sub/"]        # Subscription URL prefixes eligible for Tier 3 caching
  detect_subscription_headers: true
  subscription_headers: ["subscription-userinfo", "profile-title"]
  vary_user_agent: true           # Separate cache entries by normalized client User-Agent
  max_entries: 10000
  max_age: "24h"

admin:
  listen: "127.0.0.1:9090"
  unix_socket: ""                 # Optional Unix socket (e.g., "/run/sub-ha/admin.sock")

```

## 8. Step-by-Step Implementation Roadmap

1. **Step 1 — Repo Scaffold, CI/CD & Config Schema:** Initialize Go module, `config.yaml` schema/loader/validator + unit tests, `Makefile`, `scripts/build-offline-bundle.sh`, and `.github/workflows/{ci,release}.yml` (including offline bundle packaging).

2. **Step 2 — Share-Link Parser & Blue/Green Xray Supervisor:** Implement `configs.txt` parsers (`vless`, `vmess`, `trojan`, `ss`), `xray-config.json` generator, `fsnotify` watcher, and zero-downtime blue/green Xray subprocess lifecycle.

3. **Step 3 — Health Engine & Ranking:** Implement dedicated-transport (`DisableKeepAlives: true`) active HTTP prober with configurable status codes, optional `gotunnel` Unix socket driver, EWMA latency ranker, and exponential cooldown circuit breaker.

4. **Step 4 — Cascading Reverse Proxy & Subscription-Only Emergency Cache:** Implement multi-tier failover proxy with pinned SNI, context-aware SOCKS5 dialing, tight dial/header timeouts without body-read cutoffs, safe pre-write `POST` retries, full custom/auth header preservation, and in-memory UA-aware subscription-only cache.

5. **Step 5 — Observability, Dual-Mode Installer & Bilingual Docs:** Add `/status` API + `sub-ha status` CLI, `systemd` unit, Nginx template, `install.sh` (`--online` / `--offline` / `--uninstall`), and full `README.md` + `README.fa.md`.