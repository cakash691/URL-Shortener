# URL Shortener

![Go](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white)
![PostgreSQL](https://img.shields.io/badge/PostgreSQL-17-4169E1?logo=postgresql&logoColor=white)
![Redis](https://img.shields.io/badge/Redis-8-DC382D?logo=redis&logoColor=white)
![Docker](https://img.shields.io/badge/Docker-Compose-2496ED?logo=docker&logoColor=white)

A URL shortening service in Go, like a small Bitly. Send it a long URL and get back a short link such as `http://localhost:8080/2TX`; anyone who opens the link is redirected to the original. Keys are Base62 encodings of ids from a PostgreSQL sequence, Redis caches redirects and rate-limits link creation, and the service keeps working when Redis goes down.

```mermaid
flowchart LR
    client(["👤 Client<br/>browser or curl"]):::entry
    app["⚙️ Go HTTP server<br/>logging · panic recovery<br/>🚦 rate limiter on creation<br/>handlers → service"]:::logic
    redis[("⚡ Redis · optional<br/>cache + rate-limit buckets")]:::redis
    pg[("🐘 PostgreSQL<br/>source of truth")]:::pg
    client -- "POST /api/v1/urls<br/>GET /{key}" --> app
    app -. "cache, token buckets" .-> redis
    app -- "SQL" --> pg
    linkStyle default stroke-width:2px
    linkStyle 1 stroke:#EA580C,stroke-width:2px
    linkStyle 2 stroke:#2563EB,stroke-width:2px
    classDef entry fill:#F1F5F9,stroke:#475569,stroke-width:2px,color:#0F172A
    classDef logic fill:#EDE9FE,stroke:#7C3AED,stroke-width:2px,color:#3B0764
    classDef pg fill:#DBEAFE,stroke:#2563EB,stroke-width:2px,color:#1E3A8A
    classDef redis fill:#FFEDD5,stroke:#EA580C,stroke-width:2px,color:#7C2D12
```

**Contents:** [Quick start](#quick-start) · [API](#api) · [How it works](#how-it-works) · [Try it](#try-it) · [Project layout](#project-layout) · [Development](#development) · [Troubleshooting](#troubleshooting)

## Quick start

You need Go 1.26 or newer (`brew install go`) and Docker (Docker Desktop or OrbStack).

```sh
make run
```

This starts PostgreSQL and Redis in Docker, creates the schema, and serves on http://localhost:8080. In a second terminal:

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
| `GET` | `/healthz` | Whether PostgreSQL and Redis are reachable | `200` ok or degraded, `503` |
| `GET` | `/` | Lists these endpoints | `200` |

Response headers:

- `X-Cache` on lookups: `HIT` (answered by Redis), `MISS` (read from PostgreSQL, then cached) or `BYPASS` (Redis off or down, read from PostgreSQL only).
- `X-RateLimit-Limit` and `X-RateLimit-Remaining` on `POST`, plus `Retry-After` (seconds) on a `429`.

Errors share one JSON shape, with a stable `code` for programs and a `message` for people:

```json
{"error": {"code": "invalid_url", "message": "long_url must start with http:// or https://"}}
```

Codes: `invalid_json`, `invalid_url`, `body_too_large`, `rate_limited`, `not_found`, `internal`.

## How it works

The diagrams use one colour scheme: 🟦 PostgreSQL · 🟧 Redis · 🟪 Go logic · 🟨 decision · 🟩 success · 🟥 error · ⬜ request or mixed result. Expand **Step by step** under a diagram for the details, with links to the code.

### Shortening a link

```mermaid
flowchart TD
    req(["📨 POST /api/v1/urls"]):::entry
    bucket{"🚦 Token left in<br/>the client's bucket?"}:::decision
    valid{"🔍 Valid JSON<br/>and URL?"}:::decision
    exists{"🐘 Already<br/>shortened?"}:::decision
    id["🔢 id = nextval()"]:::pg
    key["🔤 key = Base62(id)"]:::logic
    insert["🐘 INSERT<br/>ON CONFLICT<br/>DO NOTHING"]:::pg
    clear["⚡ Delete any cached<br/>'not found' for the key"]:::redis
    reread["🔁 Re-read the<br/>winning row"]:::pg
    tooMany["⛔ 429 Too Many Requests<br/>with Retry-After"]:::error
    bad["⛔ 400 Bad Request<br/>or 413 Too Large"]:::error
    created["🎉 201 Created<br/>new short link"]:::ok
    existing["✅ 200 OK<br/>existing short link"]:::ok

    req --> bucket
    bucket -- no --> tooMany
    bucket -- yes --> valid
    valid -- no --> bad
    valid -- yes --> exists
    exists -- yes --> existing
    exists -- no --> id --> key --> insert
    insert -- inserted --> clear --> created
    insert -- "lost a race" --> reread --> existing
    linkStyle default stroke-width:2px
    linkStyle 1,3 stroke:#E11D48,stroke-width:2px
    linkStyle 5,10,12 stroke:#16A34A,stroke-width:2px
    classDef entry fill:#F1F5F9,stroke:#475569,stroke-width:2px,color:#0F172A
    classDef logic fill:#EDE9FE,stroke:#7C3AED,stroke-width:2px,color:#3B0764
    classDef pg fill:#DBEAFE,stroke:#2563EB,stroke-width:2px,color:#1E3A8A
    classDef redis fill:#FFEDD5,stroke:#EA580C,stroke-width:2px,color:#7C2D12
    classDef decision fill:#FEF9C3,stroke:#CA8A04,stroke-width:2px,color:#713F12
    classDef ok fill:#DCFCE7,stroke:#16A34A,stroke-width:2px,color:#14532D
    classDef error fill:#FFE4E6,stroke:#E11D48,stroke-width:2px,color:#881337
```

<details>
<summary><b>Step by step</b></summary>

1. **Rate limit.** [`ratelimit/middleware.go`](internal/ratelimit/middleware.go) takes a token from the client's bucket in Redis, using the atomic [`token_bucket.lua`](internal/ratelimit/token_bucket.lua) script. No token left: `429` with `Retry-After`.
2. **Decode and validate.** [`urls/handler.go`](internal/urls/handler.go) reads at most 8 KiB of JSON and rejects unknown fields. [`urls/validate.go`](internal/urls/validate.go) accepts only `http` and `https` URLs with a host, up to 2,048 characters, with no embedded credentials and no links back to this service.
3. **Already shortened?** [`urls/repository.go`](internal/urls/repository.go) looks the URL up through the unique index on `md5(long_url)`. If it's there, the response is `200` with the existing link.
4. **New id, new key.** `nextval` on the table's sequence returns a new id, and [`base62/base62.go`](internal/base62/base62.go) encodes it into the key.
5. **Insert** with `INSERT … ON CONFLICT DO NOTHING RETURNING`. If another request inserted the same URL first, no row comes back, so [`urls/service.go`](internal/urls/service.go) re-reads the winning row and returns it with `200`.
6. **Clear the cache entry** for the new key, in case "not found" was cached for it, then respond `201 Created`.

</details>

- **Keys** are Base62 (`0-9a-zA-Z`) encodings of ids from a PostgreSQL sequence: id 1 → `1`, 62 → `10`, 11157 → `2TX`. A sequence never returns the same value twice, so keys can't collide and there's no collision check.
- **One short link per long URL**, enforced by a unique index on `md5(long_url)` ([schema](migrations/0001_create_urls.sql)). When several requests shorten the same new URL at once, exactly one insert wins and the others return the winner's key. A test fires 25 such requests simultaneously and checks that one row results.
- **Validation** rejects embedded credentials, because `https://google.com@evil.example` actually goes to evil.example, and rejects links back to this service, which would chain short links.

### Following a link

```mermaid
flowchart TD
    req(["🔗 GET /{key}"]):::entry
    fmt{"🔍 Valid Base62 key?<br/>1–11 characters"}:::decision
    ask{"⚡ Ask Redis"}:::redis
    load["🧵 singleflight<br/>one query per key"]:::logic
    pg[("🐘 PostgreSQL<br/>lookup")]:::pg
    fill["⚡ Cache the answer<br/>link: 24 h ± 10%<br/>'not found': 60 s"]:::redis
    pgOnly[("🐘 PostgreSQL lookup<br/>via singleflight,<br/>no cache write")]:::pg
    reject["🚫 404<br/>no lookups at all"]:::error
    hit["↪️ 302 Found<br/>X-Cache: HIT"]:::ok
    hit404["🚫 404 Not Found<br/>X-Cache: HIT"]:::error
    miss["↪️ 302 or 🚫 404<br/>X-Cache: MISS"]:::neutral
    bypass["↪️ 302 or 🚫 404<br/>X-Cache: BYPASS"]:::neutral

    req --> fmt
    fmt -- no --> reject
    fmt -- yes --> ask
    ask -- "cached link" --> hit
    ask -- "cached 'not found'" --> hit404
    ask -- "nothing cached" --> load --> pg --> fill --> miss
    ask -. "Redis down" .-> pgOnly --> bypass
    linkStyle default stroke-width:2px
    linkStyle 1,4 stroke:#E11D48,stroke-width:2px
    linkStyle 3 stroke:#16A34A,stroke-width:2px
    linkStyle 9 stroke:#EA580C,stroke-width:2px
    classDef entry fill:#F1F5F9,stroke:#475569,stroke-width:2px,color:#0F172A
    classDef logic fill:#EDE9FE,stroke:#7C3AED,stroke-width:2px,color:#3B0764
    classDef pg fill:#DBEAFE,stroke:#2563EB,stroke-width:2px,color:#1E3A8A
    classDef redis fill:#FFEDD5,stroke:#EA580C,stroke-width:2px,color:#7C2D12
    classDef decision fill:#FEF9C3,stroke:#CA8A04,stroke-width:2px,color:#713F12
    classDef ok fill:#DCFCE7,stroke:#16A34A,stroke-width:2px,color:#14532D
    classDef error fill:#FFE4E6,stroke:#E11D48,stroke-width:2px,color:#881337
    classDef neutral fill:#F1F5F9,stroke:#64748B,stroke-width:2px,color:#0F172A
```

<details>
<summary><b>Step by step</b></summary>

1. **Check the key's format** with [`base62.IsValid`](internal/base62/base62.go): 1 to 11 Base62 characters, or `404` without touching Redis or PostgreSQL. Requests like `/favicon.ico` or `/wp-login.php` stop here.
2. **Ask Redis** for `url:v1:<key>` ([`urls/cache.go`](internal/urls/cache.go)). A cached link is a `HIT`, and so is a cached `null`, which means the key doesn't exist.
3. **On a miss,** [`urls/service.go`](internal/urls/service.go) reads PostgreSQL through `singleflight`, so simultaneous misses for one key share a single query, then caches the answer.
4. **If Redis fails,** the service reads PostgreSQL without writing back, and answers with `X-Cache: BYPASS`.
5. **Redirect** with `302 Found`, `Location: <long URL>` and `Cache-Control: private, max-age=0`. A `301` would be cached by browsers indefinitely, so later clicks would never reach the server.

</details>

Redirects far outnumber new links, and a few popular links get most of the clicks, so redirects are served from Redis using cache-aside: check the cache, and on a miss read PostgreSQL and write the answer back. Links never change once created, so a cached link can't go stale. Three classic caching problems are handled:

- **Cache penetration** (lookups for keys that don't exist always reach the database): "not found" is cached too, for a minute.
- **Cache stampede** (a popular entry expires and every request for it hits the database at once): concurrent lookups of one key share a single query. A test sends 50 simultaneous lookups and checks that PostgreSQL sees exactly one.
- **Cache avalanche** (many entries expire at the same moment): each entry's lifetime is randomised by ±10% around `CACHE_TTL`.

### Rate limiting

Creating links is limited per client with a **token bucket**: each client's bucket holds up to `RATE_LIMIT_BURST` tokens (10), each `POST` takes one, and tokens refill at `RATE_LIMIT_PER_MINUTE` (60, so one a second). Redirects aren't limited.

- **Atomic:** the bucket is a Redis hash updated by a [Lua script](internal/ratelimit/token_bucket.lua). Redis runs scripts one at a time, so concurrent requests can't both take the last token. A test fires 100 requests at once at a bucket of 10 and checks that exactly 10 get through.
- **One clock:** the script uses Redis's own time, so every server agrees on how many tokens have refilled.
- **Self-cleaning:** an idle bucket expires once it would be full again, so idle clients take no memory.
- **Who counts as a client:** the connection's IP address, or for IPv6 its `/64` network, since one IPv6 user usually controls a whole `/64`. Headers like `X-Forwarded-For` are ignored, because any client can forge them.

### When things fail

Redis makes the service faster and protects it, but PostgreSQL alone can answer every request. So the [Redis client](internal/db/redis.go) gives up quickly instead of waiting: 250 ms to connect, 100 ms per command, no retries. A [circuit breaker](internal/breaker/breaker.go), installed as a go-redis hook, stops calling Redis entirely while it's failing:

```mermaid
flowchart LR
    closed(["✅ Closed<br/>calls go to Redis"]):::ok
    open(["⛔ Open<br/>Redis skipped,<br/>Postgres answers"]):::error
    half(["🔁 Half-open<br/>calls try Redis again"]):::decision
    closed -- "3 failures in a row" --> open
    open -- "after 5 s" --> half
    half -- "first success" --> closed
    half -- "first failure" --> open
    linkStyle default stroke-width:2px
    linkStyle 0,3 stroke:#E11D48,stroke-width:2px
    linkStyle 1 stroke:#CA8A04,stroke-width:2px
    linkStyle 2 stroke:#16A34A,stroke-width:2px
    classDef decision fill:#FEF9C3,stroke:#CA8A04,stroke-width:2px,color:#713F12
    classDef ok fill:#DCFCE7,stroke:#16A34A,stroke-width:2px,color:#14532D
    classDef error fill:#FFE4E6,stroke:#E11D48,stroke-width:2px,color:#881337
```

- **Redis down:** redirects come from PostgreSQL (`X-Cache: BYPASS`) and link creation isn't rate-limited, because an outage of the limiter shouldn't become an outage of the service. `/healthz` reports `degraded` with status 200.
- **PostgreSQL down:** cached links keep redirecting, because a cache hit never touches PostgreSQL. Uncached lookups and link creation return `500`, and `/healthz` returns `503`, until PostgreSQL is back; the connection pool reconnects on its own.

Measured on one local machine:

| Situation | Redirects | Creating links |
|---|---|---|
| Everything up | about 1 ms, `HIT` after the first click | rate-limited |
| Redis stopped | about 1 ms, `BYPASS` | allowed, without limits |
| Redis frozen | the first few requests wait out the 100 ms timeout, then about 1 ms | allowed, without limits |
| Redis back | detected within 5 s, `MISS` then `HIT` | rate-limited again |
| PostgreSQL stopped | cached links still redirect; others `500` | `500` |

## Try it

With `make run` going and at least one link created, in another terminal:

```sh
# Caching: drop link 1 from the cache, then look it up twice
docker compose exec redis redis-cli DEL url:v1:1
curl -sI localhost:8080/1 | grep X-Cache    # X-Cache: MISS (read from PostgreSQL)
curl -sI localhost:8080/1 | grep X-Cache    # X-Cache: HIT (answered by Redis)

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

# A frozen Redis (accepts connections, never answers) is the harder case:
# the first few lookups wait out the 100 ms timeout, then the breaker opens
docker compose pause redis
for i in 1 2 3 4 5; do curl -s -o /dev/null -w "%{time_total}s " localhost:8080/1; done; echo
# about 0.1 s for the first few, then about 0.001 s
docker compose unpause redis
```

Use `make redis-cli` to look inside Redis: `KEYS *` lists cached links (`url:v1:<key>`) and rate-limit buckets (`ratelimit:shorten:<client>`), and `MONITOR` shows every command as it runs.

## Project layout

```
cmd/server/          entry point: config, wiring, health check, graceful shutdown
internal/
  base62/            id ↔ key encoding, with tests and benchmarks
  breaker/           the circuit breaker
  config/            environment variables with local defaults
  db/                PostgreSQL pool and migrations; Redis client with timeouts and the breaker
  httpx/             JSON helpers, logging and panic-recovery middleware
  ratelimit/         token bucket (Lua script in Redis) and its HTTP middleware
  urls/              handler → service → cache and repository, with unit and integration tests
migrations/          SQL schema files, embedded into the binary
docker-compose.yml   PostgreSQL and Redis for local development
Makefile             run `make` to list commands
```

## Development

| Command | What it does |
|---|---|
| `make run` | Start PostgreSQL and Redis if needed, then run the server |
| `make up` / `make down` | Start or stop PostgreSQL and Redis; `down` keeps PostgreSQL's data |
| `make build` | Compile the server to `bin/server` |
| `make test` | All tests, including integration tests against PostgreSQL and Redis |
| `make test-unit` | Only the tests that need neither PostgreSQL nor Redis |
| `make cover` | All tests, with coverage per function |
| `make check` | gofmt and go vet; run before committing (`make fmt` fixes formatting) |
| `make psql` | SQL shell on the database |
| `make redis-cli` | Redis shell |
| `make db-reset` | Delete all data and start fresh |

Integration tests use a separate `shortener_test` database, created automatically, and Redis database 15. They skip themselves when PostgreSQL or Redis isn't running. To run everything with Go's race detector: `go test -race ./...`.

Settings come from environment variables. The defaults match `docker-compose.yml` and work as is, and [`.env.example`](.env.example) lists them in full. To change one, copy `.env.example` to `.env` and edit it. An invalid value stops the server at startup, with every problem listed at once.

| Variable | Default | What it sets |
|---|---|---|
| `PORT` | `8080` | Port the server listens on |
| `BASE_URL` | `http://localhost:8080` | Scheme and host of short links |
| `DATABASE_URL` | `shortener` database on `localhost:5432` | PostgreSQL connection string |
| `REDIS_URL` | `redis://localhost:6379/0` | Redis connection string |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`; `debug` also shows cache and Redis errors |
| `CACHE_ENABLED` | `true` | `false` sends every lookup to PostgreSQL |
| `CACHE_TTL` | `24h` | How long a link stays cached, ±10% |
| `RATE_LIMIT_ENABLED` | `true` | `false` turns rate limiting off |
| `RATE_LIMIT_BURST` | `10` | Links a client can create at once |
| `RATE_LIMIT_PER_MINUTE` | `60` | Steady rate after the burst |

## Troubleshooting

- **`port is already allocated` from `make run`:** something else is using port 5432 or 6379, often a PostgreSQL or Redis installed with Homebrew. `brew services list` shows them; stop one with `brew services stop <name>`, or change the port in `docker-compose.yml` and in `DATABASE_URL` or `REDIS_URL`.
- **`Cannot connect to the Docker daemon`:** start Docker Desktop or OrbStack, then retry.
- **`go.mod requires go >= 1.26`:** your Go is older. Run `brew upgrade go`, or let Go download the right version itself (the default when `GOTOOLCHAIN` isn't set).
