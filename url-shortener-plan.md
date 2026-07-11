# Distributed URL Shortener + Rate Limiter — Project Plan

## Overview
A production-style URL shortening service built in Go, designed to demonstrate backend engineering depth: concurrency, caching, distributed ID generation, rate limiting, and observability. Not a toy CRUD app — built to show how you'd design this at scale.

---

## 1. Core Features

### 1.1 URL Shortening
- `POST /api/v1/shorten` — accepts a long URL, returns a short code
- Custom alias support (optional user-provided slug)
- URL validation (format, blacklist checks, max length)
- Expiry support (TTL per link, default + custom)
- Duplicate detection (same long URL → return existing short code, optional)

### 1.2 Redirection
- `GET /:code` — redirects to original URL (HTTP 301/302)
- Cache-first lookup (Redis) before hitting Postgres
- Handle expired/deleted links gracefully (410 Gone vs 404)

### 1.3 Distributed ID Generation
- Custom base62 encoder for short codes
- Choice of strategy (pick one, document trade-offs):
  - Snowflake-style ID generator (timestamp + node ID + sequence) for multi-instance safety
  - Pre-generated key pool (batch-reserved ranges per node, stored in DB)
- No collisions across horizontally scaled instances

### 1.4 Rate Limiting (the "systems" centerpiece)
- Token-bucket algorithm implemented from scratch (no library)
- Per-IP and per-API-key limits
- Configurable limits per endpoint (`/shorten` stricter than `/:code`)
- Distributed rate limiting via Redis (so it works across multiple instances, not just in-memory per pod)
- Returns proper `429 Too Many Requests` with `Retry-After` header

### 1.5 Analytics
- Click tracking per short code (timestamp, referrer, rough geo/IP hash, user-agent)
- Async ingestion via worker pool (don't block the redirect on analytics writes)
- `GET /api/v1/stats/:code` — click count, timeline, top referrers

### 1.6 Caching Layer
- Redis cache-aside pattern for hot links
- Cache invalidation on link update/delete
- TTL-based eviction + LRU consideration discussion in README

### 1.7 Auth & API Keys (lightweight)
- API key issuance for programmatic users (higher rate limits)
- Simple middleware-based auth, not full OAuth — keep scoped

### 1.8 Admin/Ops Endpoints
- `DELETE /api/v1/links/:code`
- `GET /api/v1/health` — liveness/readiness probes
- `GET /api/v1/metrics` — Prometheus-format metrics (request count, latency, cache hit ratio)

### 1.9 Observability
- Structured logging (`slog` or `zerolog`)
- Prometheus metrics + optional Grafana dashboard screenshot for README
- Request tracing via middleware (request ID propagation)

### 1.10 Testing & Reliability
- Unit tests for rate limiter, ID generator, cache layer
- Integration tests with `httptest` and a real/test Redis+Postgres (via Docker Compose or testcontainers)
- Load test results included in README (using `k6` or `hey`)
- Graceful shutdown (drain in-flight requests, close DB/Redis connections)

---

## 2. Architecture

```
                        ┌──────────────────────┐
                        │        Client         │
                        └───────────┬───────────┘
                                    │ HTTP
                                    ▼
                        ┌──────────────────────┐
                        │   Load Balancer /     │
                        │   Reverse Proxy       │
                        └───────────┬───────────┘
                                    │
             ┌──────────────────────┼──────────────────────┐
             ▼                      ▼                      ▼
     ┌───────────────┐      ┌───────────────┐      ┌───────────────┐
     │ Go Service #1 │      │ Go Service #2 │      │ Go Service #N │
     │ (stateless)   │      │ (stateless)   │      │ (stateless)   │
     └───────┬───────┘      └───────┬───────┘      └───────┬───────┘
             │                      │                      │
   ┌─────────┼──────────────────────┼──────────────────────┼─────────┐
   │         ▼                      ▼                      ▼         │
   │              Middleware chain (per instance)                    │
   │   Request ID → Rate Limiter (Redis-backed) → Auth → Handler      │
   └───────────────────────────────────────────────────────────────┘
             │                                          │
             ▼                                          ▼
     ┌───────────────┐                         ┌────────────────────┐
     │     Redis      │◄───── cache-aside ─────│      Postgres       │
     │ - hot URL cache│                         │ - links table       │
     │ - rate limiter │                         │ - clicks table      │
     │   token buckets│                         │ - api_keys table     │
     │ - ID range lock│                         └────────────────────┘
     └───────────────┘
             │
             ▼
   ┌────────────────────┐
   │  Async Worker Pool  │
   │ (click analytics    │
   │  ingestion, batched  │
   │  writes to Postgres) │
   └────────────────────┘

   ┌────────────────────────────────────────┐
   │        Observability Sidecar             │
   │  Prometheus metrics endpoint + logs       │
   └────────────────────────────────────────┘
```

**Key architectural decisions to document in README (interviewers love this):**
- Why Redis for rate limiting instead of in-memory (multi-instance correctness)
- Why cache-aside instead of write-through for URL cache
- Trade-off: Snowflake ID vs pre-allocated key ranges (pick one, justify it)
- Why async worker pool for analytics instead of synchronous writes

---

## 3. Tech Stack

| Layer | Choice |
|---|---|
| Language | Go 1.22+ |
| HTTP Router | `chi` or `net/http` + `ServeMux` (stdlib-first shows depth) |
| Database | PostgreSQL |
| Cache/Rate Limiter store | Redis |
| Migrations | `golang-migrate` |
| Config | `viper` or plain env + `envconfig` |
| Logging | `log/slog` (stdlib, Go 1.21+) |
| Metrics | `prometheus/client_golang` |
| Testing | stdlib `testing` + `testcontainers-go` |
| Containerization | Docker + Docker Compose |
| Load testing | `k6` or `hey` |
| CI | GitHub Actions |

---

## 4. Data Model (initial draft)

**links**
```
id            BIGSERIAL PK
short_code    VARCHAR(10) UNIQUE NOT NULL
long_url      TEXT NOT NULL
custom_alias  BOOLEAN DEFAULT FALSE
created_at    TIMESTAMPTZ
expires_at    TIMESTAMPTZ NULL
api_key_id    BIGINT NULL REFERENCES api_keys(id)
```

**clicks**
```
id            BIGSERIAL PK
short_code    VARCHAR(10) NOT NULL
clicked_at    TIMESTAMPTZ
referrer      TEXT
user_agent    TEXT
ip_hash       VARCHAR(64)
```

**api_keys**
```
id            BIGSERIAL PK
key_hash      VARCHAR(64) UNIQUE
rate_limit    INT DEFAULT 100
created_at    TIMESTAMPTZ
```

---

## 5. Execution Plan (7 Days)

### Day 1 — Foundation
- Project scaffold: `cmd/`, `internal/`, `pkg/` layout
- Postgres schema + migrations
- Basic `POST /shorten` and `GET /:code` (no cache, no rate limit yet — get it working end-to-end)
- Docker Compose for Postgres + Redis + app

### Day 2 — ID Generation & Correctness
- Implement base62 encoder
- Implement Snowflake-style or key-range ID generator
- Unit tests: no collisions across concurrent goroutines (simulate multi-instance)
- Custom alias support + validation

### Day 3 — Caching Layer
- Redis cache-aside for redirects
- Cache invalidation on delete/update
- Benchmark cache hit vs DB-only latency (include numbers in README)

### Day 4 — Rate Limiter (core showcase feature)
- Token-bucket implementation from scratch
- Redis-backed distributed counter (Lua script or `INCR` + `EXPIRE` pattern)
- Middleware wiring, per-IP and per-API-key limits
- Tests: burst behavior, refill behavior, concurrent access

### Day 5 — Analytics & Worker Pool
- Async click ingestion via buffered channel + worker pool
- Graceful shutdown draining the channel
- `GET /stats/:code` endpoint
- Load test the redirect path with `k6` to confirm async doesn't block

### Day 6 — Observability & Auth
- Structured logging with request IDs
- Prometheus `/metrics` endpoint (request count, latency histogram, cache hit ratio)
- API key issuance + auth middleware
- Health/readiness endpoints

### Day 7 — Polish, Docs, Deploy
- Integration tests (testcontainers, full request lifecycle)
- README: architecture diagram, setup instructions, design decisions, benchmark results
- GitHub Actions CI (lint, test, build)
- Deploy to Fly.io/Railway/Render for a live demo link
- Record a short GIF/demo for the README

---

## 6. Unit Testing Plan

Testing is a first-class deliverable here, not an afterthought — a well-tested Go project signals seniority more than almost anything else on a CV.

### 6.1 Testing Philosophy
- Table-driven tests (idiomatic Go) for all pure logic
- Interfaces for external dependencies (`Storer`, `Cacher`, `RateLimiter`) so unit tests run with fakes/mocks, no real Postgres/Redis needed
- Integration tests (separate build tag or `_test` suffix convention) reserved for real Postgres/Redis via `testcontainers-go` or Docker Compose — kept separate from fast unit tests
- Target: unit test suite runs in under a few seconds, so it can run on every save

### 6.2 What to Unit Test, by Component

**Base62 Encoder / ID Generator**
- Encodes known integers to expected short codes and back (round-trip test)
- No collisions across N concurrent goroutines generating IDs simultaneously (`go test -race`)
- Correct behavior at boundary values (0, max int64, sequence rollover for Snowflake-style IDs)

**URL Validation**
- Table-driven test with valid/invalid URL cases (missing scheme, malformed host, disallowed protocols like `javascript:`, oversized URLs)
- Custom alias validation (reserved words, invalid characters, length limits)

**Rate Limiter (token bucket)**
- Allows requests within burst capacity, rejects once exhausted
- Refills tokens correctly over simulated time (use an injectable clock interface, not `time.Sleep`, so tests run instantly)
- Concurrent access safety — race detector clean under parallel requests from multiple goroutines
- Per-key isolation (client A's rate limit doesn't affect client B)

**Cache Layer (cache-aside logic)**
- Cache hit path returns without hitting the "DB" fake
- Cache miss path falls through to DB fake, then populates cache
- Invalidation clears the correct key on update/delete
- Use a fake/in-memory implementation of the `Cacher` interface — no real Redis in unit tests

**HTTP Handlers**
- Use `httptest.NewRecorder()` + `httptest.NewRequest()` per handler
- Table-driven: valid shorten request, missing URL, invalid URL, duplicate alias, expired link redirect (410), unknown code (404)
- Assert status codes, response bodies, and relevant headers (`Location`, `Retry-After`)
- Handlers depend on interfaces, so tests inject fakes for storage/cache/rate limiter

**Worker Pool (analytics ingestion)**
- Submitted jobs are all processed (no dropped events under normal load)
- Graceful shutdown drains the queue before exiting (no goroutine leaks — check with `goleak`)
- Backpressure behavior when the channel buffer is full (documented policy: block vs drop vs error)

**Middleware**
- Auth middleware rejects missing/invalid API keys, passes valid ones through
- Request ID middleware injects and propagates an ID through context
- Rate limit middleware returns `429` with correct headers when limit exceeded

### 6.3 Tooling & Conventions
- Assertions: stdlib `testing` is enough; `testify/assert` and `testify/require` are fine additions for readability
- Mocks: hand-written fakes preferred over generated mocks for small interfaces (more idiomatic, easier to read in a portfolio project); `gomock`/`mockgen` acceptable if interfaces grow
- Goroutine leak detection: `go.uber.org/goleak` in `TestMain` for concurrency-heavy packages (rate limiter, worker pool)
- Race detection: all tests run with `go test -race ./...` in CI, not just locally
- Coverage: `go test -cover ./...`, target 80%+ on core packages (`internal/ratelimit`, `internal/idgen`, `internal/cache`); don't chase 100% on glue code
- Golden files not needed here (no complex serialized output), but consider for the `/stats` JSON response shape if it grows

### 6.4 Example Structure
```
internal/
  idgen/
    idgen.go
    idgen_test.go        # unit tests, table-driven, -race clean
  ratelimit/
    limiter.go
    limiter_test.go      # unit tests with fake clock
  cache/
    cache.go
    cache_test.go        # unit tests with in-memory fake
  handler/
    shorten.go
    shorten_test.go      # httptest-based, fakes injected
    redirect.go
    redirect_test.go
  worker/
    pool.go
    pool_test.go         # goleak + backpressure tests
test/
  integration/
    shorten_flow_test.go # real Postgres/Redis via testcontainers, build tag: integration
```

### 6.5 CI Wiring
- `go vet ./...` and `golangci-lint run` on every push
- `go test -race -cover ./...` for unit tests (fast, runs on every PR)
- Separate CI job for `go test -tags=integration ./test/...` (slower, spins up containers)
- Fail the build on race conditions or coverage drop below threshold (optional, via `go tool cover` + a small script)

---

## 7. What Makes This CV-Worthy
- Not just CRUD — demonstrates distributed systems reasoning (ID generation, distributed rate limiting)
- Concurrency shown through real patterns (worker pools, graceful shutdown, channel-based pipelines), not just `go func()`
- Observability included (most portfolio projects skip this — it signals production thinking)
- Benchmarks and load test numbers in the README turn "I built X" into "I built X and here's how it performs"
- Clean package structure signals you know idiomatic Go project layout, not just syntax

---

## 8. Stretch Goals (only if time remains)
- QR code generation for short links
- Multi-region deployment discussion (even just architecturally, in README)
- gRPC internal API alongside REST
- Circuit breaker on the DB call path
