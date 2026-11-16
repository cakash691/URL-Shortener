# URL Shortener

A URL shortening service in Go, like a small Bitly. It turns long URLs into short links such as `http://localhost:8080/2TX`, using Base62 keys generated from a Postgres sequence, and redirects anyone who opens them.

**Status:** Milestone A (shorten and redirect) is done. Next up: Redis caching and rate limiting, then load tests and a design doc. See the [roadmap](#roadmap).

## Quick start

You need Go 1.25 or newer (`brew install go`) and Docker (Docker Desktop or OrbStack).

```sh
make run
```

This starts Postgres in Docker, creates the schema, and serves on http://localhost:8080. In a second terminal:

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
```

## API

| Method | Path | What it does | Responses |
|---|---|---|---|
| `POST` | `/api/v1/urls` | Shorten `{"long_url": "…"}` | `201` new link, `200` already shortened, `400`, `413` |
| `GET` | `/{key}` | Redirect to the long URL | `302`, `404` |
| `GET` | `/api/v1/urls/{key}` | The link's details as JSON | `200`, `404` |
| `GET` | `/healthz` | Whether the database is reachable | `200`, `503` |

API errors use one JSON shape, with a stable `code` for programs and a `message` for people:

```json
{"error": {"code": "invalid_url", "message": "long_url must start with http:// or https://"}}
```

Codes: `invalid_json`, `invalid_url`, `body_too_large`, `not_found`, `internal`.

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

### Redirecting

`GET /{key}` checks the key's format first, so requests like `/favicon.ico` or `/wp-login.php` never reach the database. It then looks the key up through the unique index on `short_key` and answers `302 Found`. Not `301`: browsers cache a 301 indefinitely, which would hide clicks from future analytics.

## Project layout

```
cmd/server/          entry point: config, wiring, graceful shutdown
internal/
  base62/            id ↔ key encoding, with tests and benchmarks
  config/            environment variables with local defaults
  db/                connection pool and migration runner
  httpx/             JSON helpers, logging and panic-recovery middleware
  urls/              handler → service → repository, unit and integration tests
migrations/          SQL schema files, embedded into the binary
docker-compose.yml   Postgres for local development
Makefile             run `make` to list commands
```

## Development

| Command | What it does |
|---|---|
| `make run` | Start Postgres if needed and run the server |
| `make test` | All tests, including integration tests against Postgres |
| `make test-unit` | Only the tests that need no database |
| `make check` | gofmt and go vet; run before committing |
| `make psql` | SQL shell on the database |
| `make db-reset` | Delete all data and start fresh |

Integration tests use a separate `shortener_test` database, created automatically, and skip themselves when Postgres isn't running.

Settings come from environment variables, and the defaults work as is. To change one, copy `.env.example` to `.env`.

| Variable | Default |
|---|---|
| `PORT` | `8080` |
| `BASE_URL` | `http://localhost:8080` |
| `DATABASE_URL` | `postgres://shortener:shortener@localhost:5432/shortener?sslmode=disable` |
| `LOG_LEVEL` | `info` |

## Roadmap

- [x] **A. It works:** shorten, redirect, deduplication, validation, tests
- [ ] **B. It holds up:** Redis cache on redirects, token-bucket rate limiting, fallback when Redis is down
- [ ] **C. Prove it:** k6 load tests, and a design doc with measured numbers and a scaling plan
- [ ] Later: custom aliases, link expiration, click analytics, web UI

## Troubleshooting

- **`port is already allocated` from `make up`:** something else is using port 5432, often another Postgres. Stop it, or change the port in `docker-compose.yml` and in `DATABASE_URL`.
- **`Cannot connect to the Docker daemon`:** start Docker Desktop or OrbStack, then retry.
