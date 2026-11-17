# URL Shortener

A URL shortening service in Go, like a small Bitly. It turns long URLs into short links such as `http://localhost:8080/2TX`, using Base62 keys generated from a Postgres sequence, and redirects anyone who opens them. Redis caches redirects and rate-limits link creation, and the service keeps working if Redis goes down.

**Status:** Milestones A (shorten and redirect) and B (caching, rate limiting, graceful degradation) are done. Next up: load tests and a design doc. See the [roadmap](#roadmap).

## Quick start

You need Go 1.26 or newer (`brew install go`) and Docker (Docker Desktop or OrbStack).

```sh
make run
```

This starts Postgres and Redis in Docker, creates the schema, and serves on http://localhost:8080. In a second terminal:

```sh
# Shorten a URL
curl -s -X POST localhost:8080/api/v1/urls \
  -H 'Content-Type: application/json' \
  -d '{"long_url": "https://go.dev/doc/effective_go"}'
# {"key":"1","short_url":"http://localhost:8080/1","long_url":"https://go.dev/doc/effective_go","created_at":"…"}

# Follow it, or open http://localhost:8080/1 in a browser
curl -i localhost:8080/1
# HTTP/1.1 302 Found
# Location: https://go.dev/doc/effective_go
# X-Cache: MISS
```

## API

| Method | Path | What it does | Responses |
|---|---|---|---|
| `POST` | `/api/v1/urls` | Shorten `{"long_url": "…"}` | `201` new link, `200` already shortened, `400`, `413`, `429` |
| `GET` | `/{key}` | Redirect to the long URL | `302`, `404` |
| `GET` | `/api/v1/urls/{key}` | The link's details as JSON | `200`, `404` |
| `GET` | `/healthz` | Whether Postgres and Redis are reachable | `200` ok or degraded, `503` |

Response headers:

- `X-Cache` on lookups: `HIT` (answered by Redis), `MISS` (read from Postgres, then cached) or `BYPASS` (Redis off or down, read from Postgres only).
- `X-RateLimit-Limit` and `X-RateLimit-Remaining` on `POST`, plus `Retry-After` (seconds) on a `429`.

API errors use one JSON shape, with a stable `code` for programs and a `message` for people:

```json
{"error": {"code": "invalid_url", "message": "long_url must start with http:// or https://"}}
```

Codes: `invalid_json`, `invalid_url`, `body_too_large`, `rate_limited`, `not_found`, `internal`.

## How it works

### Shortening

```mermaid
flowchart TD
    A[POST long_url] --> B{Valid URL?}
    B -- no --> X[400 invalid_url]
    B -- yes --> C{Already shortened?}
    C -- yes --> D[200 with the existing link]
    C -- no --> E[id = next value of the sequence]
    E --> F[key = Base62 of id]
    F --> G[INSERT … ON CONFLICT DO NOTHING]
    G -- inserted --> H[201 with the new link]
    G -- lost a race --> I[re-read the winning row] --> D
```

- **Keys** are Base62 (`0-9a-zA-Z`) encodings of ids from a Postgres sequence: id 1 → `1`, 62 → `10`, 11157 → `2TX`. A sequence never hands out the same value twice, so keys can't collide and there's no collision check.
- **One short link per long URL**, enforced by a unique index on `md5(long_url)`. When several requests shorten the same new URL at once, `ON CONFLICT` lets exactly one insert win and the others return the winner's key. A test fires 25 such requests simultaneously and checks that one row results.
- **Validation** accepts only `http(s)` URLs with a host, up to 2048 characters. It rejects embedded credentials (`https://google.com@evil.example` goes to evil.example) and links back to this service, which would chain short links.

### Redirecting, with a cache

```mermaid
flowchart TD
    A["GET /key"] --> B{Valid Base62 key?}
    B -- no --> N["404, no lookups"]
    B -- yes --> C{Ask Redis}
    C -- cached link --> H["302, X-Cache: HIT"]
    C -- "cached not found" --> NH["404, X-Cache: HIT"]
    C -- nothing cached --> D["read Postgres, cache the answer"]
    D --> M["302 or 404, X-Cache: MISS"]
    C -- Redis failed --> E["read Postgres only"]
    E --> P["302 or 404, X-Cache: BYPASS"]
```

Redirects outnumber new links by far, and a few popular links get most of the clicks, so they're served from Redis. The pattern is cache-aside: the service checks the cache, and on a miss reads Postgres and writes the answer back. Links never change once created, so a cached link can't go stale and needs no invalidation. Three classic caching failures are handled:

- **Cache penetration** (requests for keys that don't exist go straight past the cache to the database): "not found" is cached too, for a minute. Creating a link deletes any such entry for its key, so a key requested before it existed still works the moment it's created.
- **Cache stampede** (a popular entry expires and its traffic hits the database at once): concurrent lookups of the same key share one Postgres query, using Go's `singleflight`. A test sends 50 simultaneous lookups and checks Postgres sees exactly one query.
- **Cache avalanche** (many entries expire at the same moment): each entry's TTL is randomized by ±10% around `CACHE_TTL`, so entries cached together expire spread out.

Requests for keys that can't exist, like `/favicon.ico` or `/wp-login.php`, are rejected by format before touching Redis or Postgres. Redirects are `302 Found`, not `301`: browsers cache a 301 indefinitely, which would hide clicks from future analytics.

### Rate limiting

Creating links is limited per client with a **token bucket**: each client's bucket holds up to `RATE_LIMIT_BURST` tokens (10), each `POST` takes one, and tokens refill at `RATE_LIMIT_PER_MINUTE` (60, so one a second). A client can send a burst of 10, then about one a second. Redirects aren't limited.

- **Atomic:** the bucket lives in a Redis hash and is updated by a [Lua script](internal/ratelimit/token_bucket.lua). Redis runs scripts one at a time, so concurrent requests can't both take the last token, even from different servers. A test fires 100 requests at once at a bucket of 10 and checks that exactly 10 get through.
- **One clock:** the script uses Redis's own time, so servers with drifting clocks still agree on how many tokens have refilled.
- **Self-cleaning:** an idle bucket expires once it would be full again, so idle clients use no memory.
- **Who is a client:** the connection's IP address, or for IPv6 its `/64` network, since one IPv6 user usually controls a whole `/64`. Headers like `X-Forwarded-For` are ignored because any client can forge them; behind a load balancer you'd trust only the part your own proxy writes.

### When Redis fails

Redis is optional at runtime: it makes the service faster and protects it, but Postgres alone can answer everything. So the Redis client is tuned to give up quickly rather than wait for Redis:

- **Short timeouts, no retries:** 250 ms to connect and 100 ms per command. A failed cache read just falls back to Postgres.
- **A circuit breaker:** after 3 consecutive failures, the service stops calling Redis for 5 seconds, then tries again. It's a go-redis hook, so it covers the cache, the limiter and the health check alike, and it logs each outage and recovery once.
- **Fail open:** while Redis is down, redirects come from Postgres (`X-Cache: BYPASS`) and link creation isn't rate-limited, because an outage of the limiter shouldn't become an outage of the service. `/healthz` reports `degraded` with status 200, so a load balancer keeps sending traffic.

Measured locally:

| Redis | Redirects | Creating links |
|---|---|---|
| Up | about 1 ms, `HIT` after the first click | rate-limited |
| Stopped | about 1 ms, `BYPASS` | allowed without limits |
| Frozen | the first 2 requests wait out the 100 ms timeout, then about 1 ms | allowed without limits |
| Back again | recovered within 5 s, `MISS` then `HIT` | rate-limited again |

## Try it

With `make run` going, in another terminal:

```sh
# Caching: the first lookup reads Postgres, later ones come from Redis
curl -sI localhost:8080/1 | grep X-Cache    # X-Cache: MISS
curl -sI localhost:8080/1 | grep X-Cache    # X-Cache: HIT

# Rate limiting: 12 quick POSTs; 10 succeed (201, or 200 for a URL shortened
# before), then 429 until a token refills
for i in $(seq 1 12); do
  curl -s -o /dev/null -w "%{http_code} " -X POST localhost:8080/api/v1/urls \
    -d "{\"long_url\": \"https://example.com/$i\"}"
done; echo
# 201 201 201 201 201 201 201 201 201 201 429 429

# Redis outage: the service keeps working
docker compose stop redis
curl -sI localhost:8080/1 | grep -E 'HTTP|X-Cache'    # 302 Found, X-Cache: BYPASS
curl -s localhost:8080/healthz                         # "redis":"down","status":"degraded"
docker compose start redis                             # recovers within about 5 s

# A frozen Redis (accepts connections, never answers) is the harder case
docker compose pause redis
docker compose unpause redis
```

Use `make redis-cli` to look inside: `KEYS *` lists the cached links (`url:v1:<key>`) and rate-limit buckets (`ratelimit:shorten:<client>`), and `MONITOR` shows every command as it runs.

## Project layout

```
cmd/server/          entry point: config, wiring, health check, graceful shutdown
internal/
  base62/            id ↔ key encoding, with tests and benchmarks
  breaker/           a small circuit breaker
  config/            environment variables with local defaults
  db/                Postgres pool and migrations; Redis client with timeouts and the breaker
  httpx/             JSON helpers, logging and panic-recovery middleware
  ratelimit/         token bucket (Lua script in Redis), HTTP middleware
  urls/              handler → service → cache and repository, unit and integration tests
migrations/          SQL schema files, embedded into the binary
docker-compose.yml   Postgres and Redis for local development
Makefile             run `make` to list commands
```

## Development

| Command | What it does |
|---|---|
| `make run` | Start Postgres and Redis if needed, then run the server |
| `make test` | All tests, including integration tests against Postgres and Redis |
| `make test-unit` | Only the tests that need neither Postgres nor Redis |
| `make check` | gofmt and go vet; run before committing |
| `make psql` | SQL shell on the database |
| `make redis-cli` | Redis shell |
| `make db-reset` | Delete all data and start fresh |

Integration tests use a separate `shortener_test` database, created automatically, and Redis database 15. They skip themselves when Postgres or Redis isn't running.

Settings come from environment variables, and the defaults work as is. To change one, copy `.env.example` to `.env`.

| Variable | Default | |
|---|---|---|
| `PORT` | `8080` | |
| `BASE_URL` | `http://localhost:8080` | scheme and host of short links |
| `DATABASE_URL` | `postgres://shortener:shortener@localhost:5432/shortener?sslmode=disable` | |
| `LOG_LEVEL` | `info` | `debug` also shows cache and Redis errors |
| `REDIS_URL` | `redis://localhost:6379/0` | |
| `CACHE_ENABLED` | `true` | `false` sends every lookup to Postgres |
| `CACHE_TTL` | `24h` | how long a link stays cached, ±10% |
| `RATE_LIMIT_ENABLED` | `true` | |
| `RATE_LIMIT_BURST` | `10` | links a client can create at once |
| `RATE_LIMIT_PER_MINUTE` | `60` | steady rate after the burst |

## Roadmap

- [x] **A. It works:** shorten, redirect, deduplication, validation, tests
- [x] **B. It holds up:** Redis cache on redirects, token-bucket rate limiting, fallback when Redis is down
- [ ] **C. Prove it:** k6 load tests, and a design doc with measured numbers and a scaling plan
- [ ] Later: unguessable keys, custom aliases, link expiration, click analytics, web UI

## Troubleshooting

- **`port is already allocated` from `make up`:** something else is using port 5432 or 6379, often a Postgres or Redis installed with Homebrew. Stop it (`brew services stop postgresql` or `brew services stop redis`), or change the port in `docker-compose.yml` and in `DATABASE_URL` or `REDIS_URL`.
- **`Cannot connect to the Docker daemon`:** start Docker Desktop or OrbStack, then retry.
- **`go.mod requires go >= 1.26`:** your Go is older. `brew upgrade go`, or let Go download the right version itself (the default when `GOTOOLCHAIN` isn't set).
