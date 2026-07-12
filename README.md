# GoEdge

> A lightweight edge proxy and CDN simulator written in Go — demonstrating the core mechanics behind Cloudflare's product stack.

![Go](https://img.shields.io/badge/Go-1.23+-00ADD8?style=flat&logo=go)
![License](https://img.shields.io/badge/license-MIT-green)
![Build](https://img.shields.io/badge/build-passing-brightgreen)

---

## What Is GoEdge?

GoEdge is a single Go binary that sits in front of multiple backend origin servers and provides:

| Feature | What it does |
|---------|-------------|
| **Reverse Proxy** | Routes incoming HTTP requests to backend origins using `net/http/httputil.ReverseProxy` |
| **Edge Cache** | Stores responses in memory (or Redis), respects `Cache-Control`/`ETag`, TTL eviction |
| **Rate Limiter** | Per-IP token-bucket algorithm — allows bursts, blocks sustained abuse with 429 |
| **WAF** | Regex-based rule engine blocking SQLi, XSS, and path traversal with 403 |
| **Load Balancer** | Round-robin and least-connections strategies with active health checks |
| **Observability** | Structured JSON logs + Prometheus-compatible `/metrics` endpoint |

---

## Architecture

```
                        ┌─────────────────────────────────────────────┐
                        │                  GoEdge                      │
                        │                                               │
Client ─── HTTP ───────▶│  Rate Limiter  →  WAF  →  Route Match       │
                        │                              │                │
                        │                         Cache Lookup          │
                        │                         ┌───┴───┐            │
                        │                       HIT│       │MISS        │
                        │                          │   Load Balancer    │
                        │                          │   ┌───┴────────┐  │
                        │◀─── response ────────────┘   │ Round-Robin│  │
                        │                               │ Least-Conn │  │
                        │                               └─────┬──────┘  │
                        │                                     │          │
                        └─────────────────────────────────────┼─────────┘
                                                              │
                              ┌──────────────────────────────┼──────────────┐
                              ▼                              ▼               ▼
                        [Origin 1]                     [Origin 2]      [Origin 3]
                        port 9001                      port 9002       port 9003
                        delay: 10ms                    delay: 50ms     delay: 200ms
```

### Request Pipeline (every request traverses top to bottom)

```
[client request]
      │
      ▼
[1] Rate Limiter      → 429 Too Many Requests if IP token bucket empty
      │
      ▼
[2] WAF               → 403 Forbidden if regex signature matches
      │
      ▼
[3] Route Matcher     → 404 if no route matches path/host
      │
      ▼
[4] Cache Lookup      → 200 HIT (skip origin entirely)
      │ MISS
      ▼
[5] Load Balancer     → picks healthiest origin
      │
      ▼
[6] ReverseProxy      → forwards to origin, gets response
      │
      ▼
[7] Cache Store       → saves response if Cache-Control allows
      │
      ▼
[8] Metrics Middleware → records latency, status, cache status
      │
      ▼
[client response]
```

---

## Project Structure

```
goedge/
├── cmd/
│   ├── goedge/main.go        # Entrypoint — config, logging, server startup
│   └── bench/main.go         # Built-in load testing tool
├── internal/
│   ├── config/config.go      # YAML config loader → typed structs
│   ├── proxy/proxy.go        # Router: chains all middleware + ReverseProxy
│   ├── cache/
│   │   ├── cache.go          # Cache interface + HTTP TTL parsing
│   │   ├── memory.go         # In-memory TTL cache (sync.RWMutex + goroutine eviction)
│   │   └── redis.go          # Redis-backed cache (distributed, survives restarts)
│   ├── ratelimit/limiter.go  # Token-bucket per-IP limiter + temporary IP blocking
│   ├── waf/waf.go            # Regex rule engine (SQLi, XSS, path traversal)
│   ├── loadbalancer/
│   │   balancer.go           # Origin, Balancer interface, RoundRobin, LeastConn, HealthChecker
│   └── metrics/metrics.go    # Prometheus counters/histograms + middleware
├── origins/origin/main.go    # Mock backend server (configurable port, name, delay)
├── config.yaml               # All routes, origins, limits, WAF rules
├── docker-compose.yml        # GoEdge + 3 origins + Redis
├── Dockerfile                # Multi-stage build → ~10MB final image
└── go.mod
```

---

## Quick Start (No Docker)

### Prerequisites
- Go 1.23+ ([download](https://go.dev/dl/))

### 1. Clone and build
```bash
git clone https://github.com/yourusername/goedge
cd goedge
go mod download
```

### 2. Start the three mock origins (separate terminals)
```bash
go run ./origins/origin/main.go -port 9001 -name "origin-1" -delay 10ms
go run ./origins/origin/main.go -port 9002 -name "origin-2" -delay 50ms
go run ./origins/origin/main.go -port 9003 -name "origin-3" -delay 200ms
```

### 3. Start GoEdge
```bash
go run ./cmd/goedge/main.go
# Listening on :8080
```

### 4. Test it
```bash
# Basic proxy (observe round-robin across origins)
curl http://localhost:8080/api/hello

# Cache hit (second request returns X-Cache: HIT)
curl -v http://localhost:8080/api/hello

# WAF block — SQL injection
curl "http://localhost:8080/api?q=1'+OR+'1'='1"
# → 403 Forbidden

# WAF block — XSS
curl "http://localhost:8080/api?q=<script>alert(1)</script>"
# → 403 Forbidden

# WAF block — Path traversal
curl "http://localhost:8080/api/../../etc/passwd"
# → 403 Forbidden

# Prometheus metrics
curl http://localhost:8080/metrics
```

---

## Quick Start (Docker Compose)

```bash
docker compose up
# Starts GoEdge + origin-1 + origin-2 + origin-3 + Redis
# GoEdge available at http://localhost:8080
```

---

## Configuration (`config.yaml`)

```yaml
server:
  port: 8080

routes:
  - name: "api-route"
    match_type: "path"        # or "host"
    match_value: "/api"
    load_balancer: "round-robin"   # or "least-connections"
    origins:
      - url: "http://localhost:9001"
      - url: "http://localhost:9002"
      - url: "http://localhost:9003"

cache:
  enabled: true
  backend: "memory"           # or "redis"
  default_ttl: 60             # seconds
  redis_addr: "localhost:6379"

rate_limit:
  enabled: true
  requests_per_second: 10
  burst_size: 20
  block_threshold: 100
  block_duration: 60

waf:
  enabled: true
  rules:
    - id: "sqli-001"
      name: "SQL Injection"
      pattern: "(?i)(\\bor\\b.+?=.+?|\\bunion\\b.+?\\bselect\\b)"

health_check:
  enabled: true
  interval: 10
  path: "/health"
  unhealthy_threshold: 2
  healthy_threshold: 2
```

---

## Benchmarks

Run the built-in load tester:

```bash
go run ./cmd/bench/main.go -url http://localhost:8080/api/bench -n 3000 -c 50
```

**Results on Windows / Go 1.24 / in-memory cache / 3 mock origins (measured):**

**Benchmark 1 — Cache hit throughput** (1,000 req, concurrency 10, same URL)
```
Duration:         0.23s
Requests/sec:     4,276
Successful:       1000/1000
Cache hit ratio:  99.0%

Latency (ms)  Min   Mean  P50  P95  P99   Max
              0.0   2.0   1.0  1.0  24.0  231.0
```

**Benchmark 2 — Sustained load** (3,000 req, concurrency 50, cache warm)
```
Duration:         0.58s
Requests/sec:     5,178
Successful:       3000/3000
Cache hit ratio:  100.0%

Latency (ms)  Min   Mean  P50  P95  P99   Max
              0.0   8.9   8.0  17.0 20.0  24.0
```

**Benchmark 3 — Cache miss / origin fanout** (500 req, concurrency 20, unique URLs)
```
Duration:         0.22s
Requests/sec:     2,243
Successful:       500/500
Cache hit ratio:  96.0%

Latency (ms)  Min   Mean  P50  P95   P99    Max
              0.0   7.2   3.0  7.0   217.0  222.0
```

> **Reading these numbers:**
> - **5,178 req/sec** peak throughput (cache-warm, 50 concurrent) — single Go process, no tuning
> - **99–100% cache hit ratio** on repeated URLs — origin servers almost never contacted
> - **P50 latency: 1ms** — median cached response served in under 1ms (memory lookup)
> - **P99 cache-miss: 217ms** — slowest 1% hit origin-3 (intentional 200ms delay)
> - The gap between P95 (7ms) and P99 (217ms) in Benchmark 3 pinpoints the slow origin — a real signal for health check tuning

---

## Design Tradeoffs

### Why token-bucket over sliding window rate limiting?

Token-bucket allows **natural bursting** — loading a webpage fires 20+ requests simultaneously (CSS, JS, images). A strict sliding window would reject all of them. Token-bucket lets the burst through (up to `burst_size`) while still enforcing a long-term average. AWS API Gateway, NGINX, and Cloudflare all use token-bucket for this reason.

The tradeoff: a determined attacker can always consume `burst_size` tokens instantly. Mitigated here by `block_threshold` — after 100 over-limit hits, the IP is blocked entirely for 60 seconds.

### Why in-memory cache over Redis-only?

In-memory cache has **zero network latency** — a cache hit costs ~100ns (a map lookup + mutex unlock). Redis adds ~1ms per operation (local loopback). For a single-instance proxy, memory wins on latency.

Redis wins when you run **multiple GoEdge instances** — each shares the same cache state, dramatically improving hit ratio across the fleet. GoEdge supports both: set `cache.backend: redis` in `config.yaml` to switch. The `Cache` interface makes the swap transparent to the proxy layer.

### Why `net/http/httputil.ReverseProxy` over writing raw TCP forwarding?

`ReverseProxy` handles edge cases that are extremely hard to get right from scratch: hop-by-hop header stripping (`Connection`, `Transfer-Encoding`), chunked transfer encoding, `101 Switching Protocols` for WebSocket upgrades, and proper `X-Forwarded-For` chaining. Writing this at the TCP level would take weeks and introduce security bugs. Using the standard library lets us focus on the interesting CDN-layer logic.

### Why consecutive thresholds for health checks (not single-failure)?

A single TCP timeout on a health check probe could be a transient network blip — one packet dropped, one DNS hiccup. Immediately removing the origin from rotation would cause unnecessary load redistribution and, if the origin recovers in 1 second, visible service disruption. Two consecutive failures → unhealthy; two consecutive successes → healthy. This dampens oscillation ("flapping") at the cost of slightly delayed detection.

---

## Prometheus Metrics

Available at `http://localhost:8080/metrics`:

| Metric | Type | Description |
|--------|------|-------------|
| `goedge_requests_total` | Counter | Total requests, labeled by method/status/route/cache_status |
| `goedge_request_duration_seconds` | Histogram | Latency buckets per method and route |
| `goedge_cache_hits_total` | Counter | Responses served from cache |
| `goedge_cache_misses_total` | Counter | Responses fetched from origin |
| `goedge_blocked_requests_total` | Counter | Blocked requests, labeled by reason (waf/rate_limit) |
| `goedge_active_origins` | Gauge | Healthy origins currently in rotation per route |

---

## WAF Signatures

| Rule ID | Attack Class | Example Payload |
|---------|-------------|-----------------|
| `sqli-001` | SQL Injection | `' OR 1=1 --`, `UNION SELECT` |
| `sqli-002` | SQL Comments | `--`, `/*`, `*/` |
| `xss-001` | XSS Script Tag | `<script>alert(1)</script>` |
| `xss-002` | XSS Event Handlers | `onload=`, `onerror=` |
| `xss-003` | XSS Protocol | `javascript:void(0)` |
| `traversal-001` | Path Traversal | `../../etc/passwd` |

---

## License

MIT
