# Top-K Videos — Docker Compose practical

A small, runnable version of Hello Interview's
[YouTube Top K](https://www.hellointerview.com/learn/system-design/problem-breakdowns/top-k)
breakdown, built on the article's **Postgres path**. Services are written in Go; the stream job is Flink SQL.

> **The idea in one line:** Flink turns one write per view into one row per video per minute.
> A Postgres trigger rolls those rows into per-window tables. A worker copies the top 1,000 per
> window into Redis every 30s, and the API reads **only** Redis.

## Interview design (Excalidraw)

The design this practical implements: requirements, API, high-level design and deep dives.
Source: [`systems/top-k.excalidraw`](../../systems/top-k.excalidraw). Open the SVG on its own to zoom in.

[![top-k system design](../../systems/top-k.svg)](../../systems/top-k.svg)

## Architecture

```mermaid
flowchart TB
  subgraph W["Write path: a view becomes a count"]
    direction LR
    P["Producer (Go)<br/>Zipf · 2,000 views/s"] -- "JSON event<br/>key = videoId" --> K[("Kafka<br/>view-events<br/>4 partitions")]
    K -- consume --> F["Flink SQL<br/>1-min tumbling COUNT<br/>watermark ts − 30s"]
    F -- "upsert 1 row per<br/>video per minute" --> M[("Postgres<br/>video_views_minute")]
    M -- "trigger:<br/>add NEW − OLD" --> WT[("Postgres<br/>video_views_hour · day<br/>month · all")]
  end
  subgraph R["Read path: never touches Postgres"]
    direction LR
    PC["Precompute (Go)<br/>every 30s: top 1,000<br/>per window"] -- "MULTI SET … EX 7200" --> RD[("Redis<br/>top-k:{window}:{bucket}")]
    API["API ×2 (Go)<br/>GET /views/top-k"] -- "2 × GET" --> RD
    N[nginx] -- round-robin --> API
    C([Client]) -- HTTP --> N
  end
  W -- "precompute reads the window tables:<br/>SELECT … ORDER BY views DESC LIMIT 1000" --> R
```

| Article idea | Here | Code |
|---|---|---|
| `ViewEvent` topic partitioned by videoId | `view-events`, 4 partitions, Murmur2 on videoId | `cmd/producer` |
| Deep dive 2: batch writes with Flink, 30s lateness | 1-minute tumbling COUNT, JDBC upsert | `flink/sql/views-per-minute.sql` |
| Deep dive 3: per-window tables indexed on views, UNLOGGED | trigger fans minute rows into hour/day/month/all | `db/init.sql` |
| Deep dive 1: precompute on a cron, cache in Redis, serve stale | 30s loop, top 1,000, 2h TTL | `cmd/precompute` |
| Top-K service behind a load balancer | 2 Go replicas behind nginx, Redis-only reads | `cmd/api`, `lb/nginx.conf` |

Out of scope: sliding windows and Count-Min Sketch (deep dives 4 and 5).
A styled one-page version of this diagram is in [`docs/architecture.html`](docs/architecture.html) (open it locally).

## Kafka: topic and partitioning

| Setting | Value |
|---|---|
| Broker | Redpanda v23.2.1 (Kafka API), 1 node |
| Topic | `view-events`: 4 partitions, replication 1, created by `kafka-init` |
| Message key | `videoId`, e.g. `vid_00042` |
| Message value | `{"videoId":"vid_00042","ts":"2026-12-07T10:06:12.345"}` (UTC, no zone; Flink parses it as `TIMESTAMP(3)`) |
| Partitioner | `kafka.Murmur2Balancer`: `partition = murmur2(videoId) mod 4`, the same as the Java client default |
| Producer batching | up to 5,000 messages or 20 ms, `acks=1` |
| Consumer | Flink, group `topk-flink`. Offsets are committed on each checkpoint, and it starts from the group offsets, or the earliest offset if there are none |

```mermaid
flowchart LR
  P["Producer<br/>murmur2(videoId) mod 4"] --> P0["p0<br/>vid_00006, vid_00010 …"] & P1["p1<br/>vid_00004 …"] & P2["p2<br/>vid_00000 (hottest)"] & P3["p3<br/>vid_00001, vid_00002"]
  P0 & P1 & P2 & P3 --> S["Flink source subtask 0<br/>(parallelism 1 reads all 4)"]
```

**Why key by videoId?** Every view of a video lands on the same partition, so per-video
order is preserved and one consumer instance can own a video's state.

**The cost: hot partitions.** Popularity is Zipf-skewed, and one key can't be split across
partitions. Measured message counts on the first run:

| p0 | p1 | p2 | p3 |
|---:|---:|---:|---:|
| 782,660 | 798,903 | **1,910,604** | 1,264,833 |

p2 carries `vid_00000`, about 15% of all views (45,494 of ~300,000 in the 21:00 hour), so it holds 2.4× the data of p0. At YouTube scale
this is the hot-key problem. The usual fix is key salting (`videoId#n`), merging the counts later.

## Flink job: keying and operators

The whole job is [`flink/sql/views-per-minute.sql`](flink/sql/views-per-minute.sql). The `flink-sql`
container submits it once:

```sql
INSERT INTO video_views_minute
SELECT videoId, window_start, COUNT(*)
FROM TABLE(TUMBLE(TABLE view_events, DESCRIPTOR(ts), INTERVAL '1' MINUTE))
GROUP BY videoId, window_start, window_end;
```

Flink compiles it into this physical plan (taken from the running job, `:8081` → Jobs):

```mermaid
flowchart LR
  subgraph T1["Task 1 (operators chained)"]
    S["TableSourceScan view_events<br/>Kafka source + watermark ts − 30s<br/>idle timeout 10s"] --> LA["LocalWindowAggregate<br/>COUNT per videoId per slice"]
  end
  LA == "HASH(videoId)<br/>the keyBy shuffle" ==> GA
  subgraph T2["Task 2 (operators chained)"]
    GA["GlobalWindowAggregate<br/>TUMBLE 1 min<br/>fires when watermark passes window end"] --> CA["Calc<br/>project videoId, window_start, count"] --> CE["ConstraintEnforcer<br/>NOT NULL on key columns"] --> SK["Sink: JDBC upsert<br/>flush every 2s or 5,000 rows"]
  end
  SK --> DB[("video_views_minute")]
```

| Operator | What it does | Why it matters |
|---|---|---|
| TableSourceScan | Reads the 4 partitions, parses JSON, assigns event time from `ts`, emits watermarks = max `ts` − 30s | 30s of out-of-order tolerance, as in the article. An idle partition can't stall the watermark for more than 10s |
| LocalWindowAggregate | Pre-counts per videoId **before** the network shuffle, like a MapReduce combiner | 2,000 events/s become about one partial count per video per slice crossing the wire |
| HASH(videoId) | Routes every partial count for a video to the same downstream subtask | This is SQL's `keyBy`, implied by `GROUP BY videoId` |
| GlobalWindowAggregate | Merges the partials into one COUNT per (videoId, minute). It emits when the watermark passes the window end | Emits exactly once per window, so the result is append-only |
| Calc | Projects the columns for the sink | — |
| ConstraintEnforcer | Rejects NULL primary-key columns | Protects the upsert key |
| Sink (JDBC) | `INSERT … ON CONFLICT (video_id, minute) DO UPDATE` in batches | An idempotent write, so replays are safe |

- **Checkpoints:** every 10s (`execution.checkpointing.interval`). On failure the job restores
  window state and Kafka offsets from the last checkpoint and replays from there.
- **Latency:** a view at 10:06:12 is emitted at about 10:07:30 (the window end plus 30s), and lands about 2s later.
- **Parallelism:** the job currently runs at **1**, because the SQL client container doesn't inherit
  `parallelism.default: 2`. Add `SET 'parallelism.default' = '2';` to the SQL to split the
  4 partitions across 2 source subtasks and 2 aggregate subtasks.

## Database schema

All timestamps are UTC `timestamp` (without time zone). Defined in [`db/init.sql`](db/init.sql).

```mermaid
erDiagram
  video_views_minute {
    text video_id PK
    timestamp minute PK "start of the minute"
    bigint views "count from Flink"
  }
  video_views_hour {
    text video_id PK
    timestamp bucket PK "start of the hour"
    bigint views
  }
  video_views_day {
    text video_id PK
    timestamp bucket PK "start of the day"
    bigint views
  }
  video_views_month {
    text video_id PK
    timestamp bucket PK "start of the month"
    bigint views
  }
  video_views_all {
    text video_id PK
    bigint views
  }
  video_views_hour ||--|{ video_views_minute : "sum of 60"
  video_views_day ||--|{ video_views_minute : "sum of 1,440"
  video_views_month ||--|{ video_views_minute : "sum of ~43,200"
  video_views_all ||--|{ video_views_minute : "sum of all"
```

| Table | Written by | Logged? | Indexes | Read by |
|---|---|---|---|---|
| `video_views_minute` | Flink JDBC sink (upsert) | yes, the source of truth | PK `(video_id, minute)` | `verify`, `rebuild_window_tables()` |
| `video_views_hour` / `_day` / `_month` | trigger | **UNLOGGED** | PK `(video_id, bucket)`, `(bucket, views DESC)` | precompute |
| `video_views_all` | trigger | **UNLOGGED** | PK `(video_id)`, `(views DESC)` | precompute |

**The trigger** (`AFTER INSERT OR UPDATE ON video_views_minute FOR EACH ROW`):

```sql
d := NEW.views - CASE WHEN TG_OP = 'UPDATE' THEN OLD.views ELSE 0 END;
IF d = 0 THEN RETURN NULL; END IF;          -- replayed row: nothing to add
INSERT INTO video_views_hour VALUES (NEW.video_id, date_trunc('hour', NEW.minute), d)
  ON CONFLICT (video_id, bucket) DO UPDATE SET views = video_views_hour.views + EXCLUDED.views;
-- same for day, month and all
```

- **Why add the change, not the value?** When Flink replays after a crash it upserts minute rows it
  already wrote. A replayed row has `NEW = OLD`, so `d = 0` and nothing is double counted. This was
  tested by restarting the taskmanager mid-stream: 0 mismatched rows.
- **Why UNLOGGED?** The article's bulk-write tuning: these tables skip the WAL. After a Postgres crash
  they come back empty. `SELECT rebuild_window_tables();` recomputes them from the minute rows.
- **Why `(bucket, views DESC)`?** The top-K query `WHERE bucket = $1 ORDER BY views DESC LIMIT 1000`
  walks the index and stops after 1,000 rows, with no sort or full scan.

## Precompute worker

[`cmd/precompute/main.go`](cmd/precompute/main.go) is the article's "precompute on a cron".
Every 30s (`INTERVAL`) it runs this loop:

1. For each of `hour`, `day` and `month`, it works out two buckets with [`internal/topk`](internal/topk/topk.go):
   - `current` = `BucketStart(window, now)`, the bucket in progress
   - `previous` = `PreviousBucketStart(window, now)`, the last complete bucket (the article's tumbling semantics)
2. For each bucket it runs
   `SELECT video_id, views FROM video_views_<window> WHERE bucket = $1 ORDER BY views DESC, video_id LIMIT 1000`.
3. For all-time it runs the same query on `video_views_all`, with no bucket.
4. It writes each result to Redis in one `MULTI/EXEC` transaction (see below).

| At 10:06 on 7 Dec | `current` bucket | `previous` bucket |
|---|---|---|
| hour | 10:00 | 09:00 |
| day | 7 Dec | 6 Dec |
| month | 1 Dec | 1 Nov |
| all | `all` | `all` |

A full pass of 7 queries plus Redis writes takes **4–130 ms**. If Postgres is down, the pass fails, it logs
the error, and the old cache keeps serving until its TTL runs out.

## Redis keys

Two kinds of key, both plain strings with `EX 7200` (2h):

| Key pattern | Example | Value |
|---|---|---|
| **Data key** `top-k:{window}:{bucketStart}` | `top-k:hour:2026-12-07T21:00:00Z` | JSON entry, about 41 KB for 1,000 items |
| **Pointer** `top-k:{window}:{previous\|current}` | `top-k:hour:previous` | the name of a data key |
| All-time | `top-k:all:all`, plus pointers `top-k:all:previous` and `top-k:all:current` | the same JSON |

```mermaid
sequenceDiagram
  participant PC as Precompute
  participant R as Redis
  participant A as API
  Note over PC,R: every 30s, for each window and bucket
  PC->>R: MULTI
  PC->>R: SET top-k:hour:2026-12-07T21:00:00Z  JSON  EX 7200
  PC->>R: SET top-k:hour:previous  "top-k:hour:2026-12-07T21:00:00Z"  EX 7200
  PC->>R: EXEC (both writes land together)
  Note over A,R: GET /views/top-k?window=hour&k=10
  A->>R: GET top-k:hour:previous
  R-->>A: "top-k:hour:2026-12-07T21:00:00Z"
  A->>R: GET top-k:hour:2026-12-07T21:00:00Z
  R-->>A: JSON with 1,000 items
  Note over A: slice to k, set X-Bucket-Start
```

A data key's value:

```json
{
  "window": "hour",
  "bucketStart": "2026-12-07T21:00:00Z",
  "computedAt": "2026-12-07T22:58:01.882Z",
  "items": [
    {"videoId": "vid_00000", "views": 45494},
    {"videoId": "vid_00001", "views": 21300},
    "… up to 1,000 items, sorted by views desc"
  ]
}
```

The full key set at one moment (`redis-cli --scan --pattern 'top-k:*'`) has 15 keys:

```
top-k:hour:2026-12-07T21:00:00Z    top-k:hour:2026-12-07T22:00:00Z    top-k:hour:previous   top-k:hour:current
top-k:day:2026-12-06T00:00:00Z     top-k:day:2026-12-07T00:00:00Z     top-k:day:previous    top-k:day:current
top-k:month:2026-11-01T00:00:00Z   top-k:month:2026-12-01T00:00:00Z   top-k:month:previous  top-k:month:current
top-k:all:all                                                         top-k:all:previous    top-k:all:current
```

- **Why pointers?** At 11:00 "previous hour" must switch from 09:00 to 10:00. Precompute writes the new
  data key and moves the pointer in one transaction, so a reader never sees a half-switched state. The
  API never has to compute bucket times itself.
- **Why the bucket in the key** (the article's `top-k:{window}:{truncated_timestamp}`)? Old buckets
  stay readable until they expire, and the TTL cleans them up without a cron job.
- **Why a TTL as long as 2h?** If precompute stops, the API keeps serving stale but valid results.
- Inspect them yourself: `docker compose exec redis redis-cli GET top-k:hour:previous`.

## API

[`cmd/api/main.go`](cmd/api/main.go), Go standard library `net/http`, 2 replicas behind nginx on `:8000`.

`GET /views/top-k?window={hour|day|month|all}&k={1..1000}&bucket={previous|current}`
returns `[{"videoId":"vid_00000","views":45494}, …]`

| | |
|---|---|
| Defaults | `k=10`, `bucket=previous` |
| Read path | `GET` pointer → `GET` data key → slice to `k`. Two Redis round trips, **~6 ms** for k=1000 through nginx |
| Headers | `X-Bucket-Start`, `X-Computed-At` (cache freshness), `X-Served-By` (replica hostname) |
| 400 | bad `window`, `k` or `bucket` |
| 503 | nothing cached yet. It **never** falls back to scanning Postgres |
| `GET /health` | pings Redis |

## Follow one view

```mermaid
sequenceDiagram
  autonumber
  participant P as Producer
  participant K as Kafka p2
  participant F as Flink
  participant PG as Postgres
  participant PC as Precompute
  participant R as Redis
  participant A as API
  P->>K: 10:06:12 send key=vid_00000
  K->>F: consumed within ms
  Note over F: LocalWindowAggregate adds 1 to vid_00000 in the 10:06 window
  Note over F: 10:07:30 watermark passes 10:07:00 and the window fires
  F->>PG: by 10:07:32 upsert (vid_00000, 10:06, n)
  Note over PG: same transaction, trigger adds the change to hour 10:00, day, month and all
  PC->>PG: by 10:08:02 SELECT top 1000 per window
  PC->>R: MULTI SET data key and pointers EXEC
  A->>R: GET pointer then GET data key
  R-->>A: JSON, sliced to k (about 6 ms end to end)
```

## When something breaks

| Failure | What happens |
|---|---|
| Flink crashes | It restores from the last checkpoint and replays Kafka. Re-written rows add 0 (tested). |
| Precompute stops | The API serves the last cache until the 2h TTL runs out. |
| Cache is empty | The API returns 503 rather than run a slow scan on Postgres. |
| A view arrives > 30s late | Its window has already fired, so it's dropped. That's the price of 1-minute freshness. |
| Postgres crashes | UNLOGGED tables come back empty. `SELECT rebuild_window_tables();` rebuilds them. |

## Code layout

| Path | What's in it |
|---|---|
| `cmd/producer/main.go` | `backfill()` sends time-ordered history, only into an empty topic (`topicMessageCount()`). `live()` sends `RATE`/s in 100 ms ticks. Zipf via `rand.NewZipf` |
| `cmd/precompute/main.go` | `run()` handles the 7 queries per pass. `query()` uses a pgx pool. `store()` does the `MULTI/EXEC` writes |
| `cmd/api/main.go` | `topK()` validates input, makes 2 Redis GETs and sets the headers. `health()` |
| `cmd/verify/main.go` | `checkTables()`: window tables vs raw minute sums in one REPEATABLE READ snapshot. `checkAPI()`: API vs direct SQL |
| `internal/topk/topk.go` | Bucket math (`BucketStart`, `PreviousBucketStart`, `BucketEnd`), key names (`DataKey`, `PointerKey`), `Entry`/`Item` types, env helpers. Unit-tested |
| `flink/sql/views-per-minute.sql` | Source, sink and INSERT for the Flink job |
| `flink/Dockerfile` | Flink 1.18.1 with the Kafka and JDBC connectors and the Postgres driver |
| `db/init.sql` | Tables, indexes, trigger, `rebuild_window_tables()` |
| `lb/nginx.conf` | Round-robin over the `api` replicas |
| `Dockerfile` | One Go image with all four binaries |

Libraries: `segmentio/kafka-go`, `jackc/pgx/v5`, `redis/go-redis/v9`.

## Run it

```sh
docker compose up -d --build
```

The first build downloads the Flink connector jars and Go modules. After that:

- `flink-sql` submits the streaming job and exits. Check it with `docker compose logs flink-sql`.
- `producer` backfills 120 minutes of history (only into an empty topic), then sends about 2k views/sec live.
- After about 1–2 minutes the minute rows land in Postgres. Precompute fills Redis within 30s after that.

### Query

```sh
# Last complete hour (tumbling: at 10:06 that's 09:00-10:00)
curl -i 'localhost:8000/views/top-k?window=hour&k=10'

# In-progress buckets, handy while watching it run
curl 'localhost:8000/views/top-k?window=hour&k=10&bucket=current'
curl 'localhost:8000/views/top-k?window=day&k=10&bucket=current'
curl 'localhost:8000/views/top-k?window=month&k=10&bucket=current'
curl 'localhost:8000/views/top-k?window=all&k=10'
```

Response headers: `X-Bucket-Start` (which bucket you got), `X-Computed-At` (cache freshness) and
`X-Served-By` (which API replica answered; run it a few times to see the load balancing).

The previous `day` and `month` buckets will be empty unless the backfill crossed midnight or a
month boundary. Use `bucket=current` for those.

### Verify the counts are exact

```sh
docker compose run --rm verify          # or locally: go run ./cmd/verify
```

1. In one Postgres snapshot, every hour/day/month/all row must equal the sum of its raw minute rows.
2. The API's top-K must match a direct `GROUP BY` over the minute rows. This is strict for settled
   buckets. Moving buckets may lag the 30s cache and are reported as `lag`.

### Experiments

| Try | Expect |
|---|---|
| `docker compose restart taskmanager` | The Flink UI shows the job restarting from its checkpoint. `verify` still passes, with no double counting. |
| `docker compose stop precompute` | The API keeps serving the last cached results (stale) until the 2h TTL expires. |
| `docker compose stop producer` | `max(minute)` stops advancing; the API keeps serving. |
| `RATE=10000 docker compose up -d producer` | Higher load. Watch Flink backpressure on :8081. |
| `docker compose exec postgres psql -U topk -c "select count(*), max(minute) from video_views_minute"` | `max(minute)` trails the wall clock by about 1–2 minutes: the 1-minute window, plus the 30s watermark, plus the flush. |

## UIs

- Flink: http://localhost:8081
- Kafka (Redpanda Console): http://localhost:8080
- API through the load balancer: http://localhost:8000
- Postgres: `localhost:5432` (topk/topk). Redis: `localhost:6379`.

## Reset

```sh
docker compose down -v   # -v drops the Postgres volume; the Kafka topic lives in the container
```

The window tables are UNLOGGED, so Postgres empties them after a crash. Rebuild them from the
minute rows with `docker compose exec postgres psql -U topk -c "select rebuild_window_tables()"`.
