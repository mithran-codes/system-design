# Bitly (URL shortener): Docker Compose practical

A small, runnable version of Hello Interview's
[Bitly](https://www.hellointerview.com/learn/system-design/problem-breakdowns/bitly)
breakdown. The services are written in Go. Each technology runs in its own container, and one `docker-compose.yml` wires them together.

> **The idea in one line:** writes get a unique number from a Redis counter (reserved in blocks
> of 1,000), which is turned into a 7-character base62 code. Reads are a Redis lookup returning
> a **302**, falling back to Postgres. Reads and writes are separate services, so each scales on its own.

## Interview design (Excalidraw)

The design this practical implements: requirements, API, high-level design and deep dives.
Source: [`systems/bitly.excalidraw`](../../systems/bitly.excalidraw). Open the SVG on its own to zoom in.

[![bitly system design](../../systems/bitly.svg)](../../systems/bitly.svg)

## Architecture

```mermaid
%%{init: {"flowchart": {"nodeSpacing": 50, "rankSpacing": 80, "wrappingWidth": 260}}}%%
flowchart LR
  C(["Client"]) -- "HTTP :8000" --> G["gateway (nginx)<br/>routes by path"]

  G -- "POST /urls" --> WS["write ×2 (Go)<br/>validate → code → insert"]
  G -- "GET /{code}" --> RS["read ×2 (Go)<br/>302 · 404 · 410"]

  WS -- "INCRBY + SET" --> RD[("Redis<br/>counter + cache")]
  RS -- "① GET · ③ SET on miss" --> RD

  WS -- "INSERT row" --> PG[("Postgres<br/>urls (PK short_code)")]
  RS -- "② SELECT on miss" --> PG

  WH["write-hash (Go)<br/>profile hash · :8001"] -. "hash strategy" .-> PG

  classDef svc fill:#1f3a5f,stroke:#6ea8fe,color:#fff
  classDef data fill:#3b2f1a,stroke:#f0ad4e,color:#fff
  classDef opt fill:#2b2b2b,stroke:#888,color:#ccc,stroke-dasharray:4 3
  class G,WS,RS svc
  class RD,PG data
  class WH opt
```

`×2` means two replicas of the service (`deploy.replicas: 2`). nginx round-robins between them.

| Container | Image | Role |
|---|---|---|
| `gateway` | `nginx:1.27-alpine` | API gateway: sends `POST /urls` and `/stats` to `write`, everything else to `read`. Round-robins across replicas |
| `write` ×2 | `bitly-go` (`write`) | Validates input, allocates a code, inserts it, and pre-warms the cache |
| `read` ×2 | `bitly-go` (`read`) | Cache-aside lookup, then returns 302, 404 or 410 |
| `redis` | `redis:7` | Global counter and LRU cache in one instance (the minimal design) |
| `postgres` | `postgres:16` | Source of truth. The PK on `short_code` guarantees uniqueness |
| `write-hash` | `bitly-go` (`write`) | Optional (`--profile hash`). Same service with `CODE_STRATEGY=hash` |
| `verify` | `bitly-go` (`verify`) | Optional (`--profile tools`). End-to-end checks |

All Go binaries are built into one image (`Dockerfile`), and each service runs one of them.

## Run it

```bash
docker compose up -d --build                 # core system on :8000
docker compose --profile hash up -d          # also start write-hash on :8001
docker compose run --rm verify               # end-to-end checks (hash checks run if write-hash is up)

# create
curl -s -XPOST localhost:8000/urls \
  -d '{"long_url":"https://www.hellointerview.com/learn/system-design/problem-breakdowns/bitly"}'
# {"short_url":"http://localhost:8000/1HhdTY9","short_code":"1HhdTY9"}

curl -s -XPOST localhost:8000/urls \
  -d '{"long_url":"https://example.com","custom_alias":"my-link","expiration_date":"2027-01-01T00:00:00Z"}'

# redirect
curl -si localhost:8000/1HhdTY9 | grep -iE '^HTTP|location|x-cache|x-served-by'

curl -s localhost:8000/stats                 # counter-strategy stats
curl -s localhost:8001/stats                 # hash-strategy stats
docker compose up -d --scale read=4          # scale reads alone; nginx picks up new replicas within 10s
docker compose down -v                       # stop and delete the data
```

Ports can be changed with `GATEWAY_PORT` (default 8000) and `HASH_PORT` (default 8001).
The gateway's default port, 8000, is the same one `top-k` uses, so don't run both stacks at once without changing it.

## How the article maps to the code

| Article idea | Here | Code |
|---|---|---|
| `POST /urls` → short URL; `GET /{code}` → redirect | Same API. Returns 201, or 200 when a hash dedupes | `cmd/write`, `cmd/read` |
| **302**, not 301, so the server keeps control (expiry, updates, click counting) | `http.StatusFound` plus `Cache-Control: private, max-age=0` | `cmd/read/main.go` |
| Expired link → **410 Gone** | Expiry is checked on every read, whether from the cache or the database | `cmd/read/main.go` |
| Unique codes: global counter + base62 ("great") | Redis `INCRBY`, then scramble, then base62, padded to 7 characters | `internal/shortcode` |
| Counter **batching** | Each replica reserves 1,000 values with one `INCRBY` | `shortcode.Counter` |
| Sequential codes can be guessed, so use XOR with a secret | Multiply by an odd constant mod 2^41, then XOR with `CODE_SECRET`. It's a bijection, so it can't create collisions | `shortcode.Obfuscate` |
| Hash + truncate ("good"), with collisions handled by checking and retrying | `CODE_STRATEGY=hash`: SHA-256 with a salt, retry with salt+1 | `insertHashed` in `cmd/write` |
| Custom aliases kept in a separate namespace | Aliases may not be 7 characters long, so they can never match a generated code. A taken alias returns 409 | `validate` in `cmd/write` |
| Uniqueness safety net: unique index on the short code | `short_code text COLLATE "C" PRIMARY KEY` | `db/init.sql` |
| In-memory cache, cache-aside, LRU | `url:{code}`, TTL = min(1h, time until expiry), `volatile-lru` | `internal/store` |
| Scale reads and writes separately | Separate `read` and `write` services behind nginx, scaled independently | `docker-compose.yml`, `gateway/nginx.conf` |

**Out of scope, the minimal build:** CDN and edge redirects, a cleanup job for expired rows (the partial
index on `expires_at` is there for one), per-region counter ranges, a separate Redis for the counter,
Redis Sentinel or Cluster, and Postgres replicas.

## Short-code strategies, side by side

Measured by `verify` on one laptop (200 counter creates, 2,000 hash creates):

| | Counter (`write`, default) | Hash (`write-hash`, `HASH_LEN=3`) |
|---|---|---|
| Code | `FromCounter(n)` → always 7 characters, e.g. `bFKubur` | `HashCode(url\|expiry, salt, 3)`, e.g. `ZtG` |
| Uniqueness | Guaranteed. Each counter value is used once, and the scramble is a bijection | Not guaranteed. Truncated hashes collide, so the service checks and retries |
| Collisions observed | **0** | **7 in 2,000** (birthday bound n²/2N = 2000²/(2·62³) ≈ 8.4) |
| Extra work per write | One `INCRBY` per 1,000 codes | One extra `SELECT` and retry per collision |
| Same URL twice | Two different codes | **The same code**: the first salt finds its own row (`deduped`, 200) |
| Shared dependency | The Redis counter. If it's lost, Postgres PK conflicts are caught and the next value is tried | None beyond Postgres |
| As the table fills | No change | Collisions keep rising. At 7 characters (3.5T codes) they stay rare, but they never stop |

Three characters is deliberately tiny, so the retry path actually runs. Production would use 7 or 8.

## Write path in detail

```mermaid
sequenceDiagram
  participant C as Client
  participant W as write (replica)
  participant R as Redis
  participant P as Postgres
  C->>W: POST /urls {long_url, custom_alias?, expiration_date?}
  W->>W: validate: http(s) URL ≤ 2048 chars, alias [A-Za-z0-9_-]{3,32} and not 7 chars, expiry in the future
  alt custom alias
    W->>P: INSERT alias … ON CONFLICT DO NOTHING
    P-->>W: 0 rows → 409 Conflict
  else counter strategy
    opt local block used up
      W->>R: INCRBY url:counter 1000
      R-->>W: hi  → this replica owns [hi-1000, hi)
    end
    W->>W: code = pad7(base62((n·mult mod 2^41) XOR secret))
    W->>P: INSERT … ON CONFLICT DO NOTHING
  end
  W->>R: SET url:{code} "exp|long_url" EX min(1h, until expiry)
  W-->>C: 201 {short_url, short_code}
```

## Redis keys

| Key | Type | TTL | Written by | Notes |
|---|---|---|---|---|
| `url:counter` | int | none | `write` (`INCRBY 1000`) | Persisted by AOF. It has no TTL, so `volatile-lru` never evicts it |
| `url:{code}` | string `"<expires_unix or 0>\|<long_url>"` | min(1h, until expiry) | `write` (pre-warm), `read` (on a miss) | Expiry is stored first because URLs can contain `\|` |
| `url:{code}` | string `"N"` | 60s | `read` | Negative cache, so lookups of unknown codes don't reach Postgres. Overwritten when an alias is created |
| `stats:{counter\|hash}:{generated,collisions,retries,deduped}` | int | none | `write` | Served at `GET /stats` |

Why `volatile-lru` instead of `allkeys-lru`: with one Redis for both jobs, `allkeys-lru` could evict
`url:counter` under memory pressure. The next `INCRBY` would then restart at 0 and hand out codes that are already used.
The Postgres PK would catch them, but every write would conflict until the counter caught up. In the
full design the counter gets its own Redis, which removes the problem.

## Database schema

```sql
CREATE TABLE urls (
    short_code  text COLLATE "C" PRIMARY KEY,  -- B-tree: O(log n) lookups + uniqueness; case-sensitive
    long_url    text        NOT NULL,
    is_custom   boolean     NOT NULL DEFAULT false,
    created_at  timestamptz NOT NULL DEFAULT now(),
    expires_at  timestamptz                     -- NULL = never
);
CREATE INDEX urls_expires_at_idx ON urls (expires_at) WHERE expires_at IS NOT NULL;
```

## What `verify` checks

1. Create, then 302 to the right URL. The first read is a cache **HIT** because the write pre-warmed the cache.
2. Validation: an ftp URL, a 7-character alias, and an expiry in the past all return 400.
3. Alias: 404 before it exists (and the 404 is cached), 201 on create, then it resolves at once, and a duplicate returns 409.
4. Expiry: 302 before, **410** after (the cache TTL was capped at the expiry).
5. An unknown code returns 404 MISS, then 404 HIT (the negative cache).
6. 200 parallel creates through the gateway all get unique codes, and every one resolves to its own URL.
7. Redirect latency, cache HIT vs MISS (measured: p50 **0.9 ms** vs **1.8 ms** through nginx).
8. Hash strategy: the same URL twice gives the same code. 2,000 parallel creates are all unique and all resolve. Collisions > 0, and every one was retried.

Also checked by hand: after `docker compose restart write`, `url:counter` jumps from 2000 to 4000,
because each replica reserves a fresh block. The unused values from the old blocks become gaps. The table still had
2,209 rows and 2,209 distinct codes, so no code was reused.

Unit tests (`go test ./...`) cover base62 against the article's `1B → 15ftgG` example, the scramble being a
bijection over 100k counters, and counter batching across two concurrent "replicas" (10 `INCRBY` calls for 1,000 codes).
