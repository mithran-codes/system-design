# System Design

Designs, runnable implementations and study notes for large-scale distributed systems.

The work comes in three layers. Interview-style **designs** cover each problem from requirements to deep dives. **Practicals** build a few of those designs as real, runnable systems. **Notes** cover the fundamentals underneath them: storage engines, transactions, auth and blob storage.

![Go](https://img.shields.io/badge/Go-00ADD8?logo=go&logoColor=white)
![Docker Compose](https://img.shields.io/badge/Docker_Compose-2496ED?logo=docker&logoColor=white)
![Kafka](https://img.shields.io/badge/Kafka%20%2F%20Redpanda-231F20?logo=apachekafka&logoColor=white)
![Flink](https://img.shields.io/badge/Apache_Flink-E6526F?logo=apacheflink&logoColor=white)
![Redis](https://img.shields.io/badge/Redis-DC382D?logo=redis&logoColor=white)
![Postgres](https://img.shields.io/badge/PostgreSQL-4169E1?logo=postgresql&logoColor=white)
![nginx](https://img.shields.io/badge/nginx-009639?logo=nginx&logoColor=white)
![Python](https://img.shields.io/badge/Python-3776AB?logo=python&logoColor=white)

---

## Practicals: designs I built and ran

Each one starts with a single `docker compose up`. Each has its own README with architecture diagrams, schemas and an end-to-end verification step.

### [Bitly: URL shortener](practicals/bitly/)
**Go · Redis · Postgres · nginx**

- Writes take IDs from a **Redis counter, reserved in blocks of 1,000**, and encode them as 7-character **base62** codes. A hash-based strategy runs side by side for comparison.
- Reads use **cache-aside** (Redis, then Postgres) and return **302 / 404 / 410**.
- Read and write services are split, **2 replicas each behind nginx**, so they scale independently.
- Unit tests for code generation, plus a `verify` container that runs end-to-end checks against the live stack.

### [Top-K videos: real-time view rankings](practicals/top-k/)
**Go · Kafka (Redpanda) · Flink SQL · Postgres · Redis · nginx**

- A producer sends **Zipf-distributed traffic at 2,000 views/s** to Kafka (4 partitions, keyed by video ID).
- **Flink SQL** runs a 1-minute tumbling count with a 30s watermark and upserts one row per video per minute.
- A **Postgres trigger** rolls the minute rows into hour, day, month and all-time tables.
- A worker **precomputes the top 1,000** per window into Redis every 30s. The API (2 replicas) reads **only** from Redis.
- `verify` proves the counts are **exact**, including after killing the Flink task manager mid-stream (checkpoint recovery, no double counting).

### [Flink load lab](practicals/flink-lab/)
**Kafka · Flink (SQL + Java) · Python · Flask**

- A click simulator replays timestamped YouTube-style events into Kafka on a **simulated clock**. Flink aggregates clicks per video per minute.
- Output goes to a **FakeDB that simulates write latency** and exposes metrics, so backpressure and tuning can be observed.
- A **web control panel** starts and stops the run and shows a live traffic chart, alongside the Flink and Kafka dashboards.
- Python and Node test suites cover the simulator, the clock and the metrics.

---

## System designs

Each design follows the same structure: **functional requirements → non-functional requirements → core entities → API → high-level design → deep dives**. Each diagram links to a rendered image, with the [Excalidraw](https://excalidraw.com) source next to it.

| System | What makes it hard | Diagram |
|---|---|---|
| **Bitly** | Unique short codes at 1B URLs, redirects under 100ms, 99.99% availability | [diagram](systems/bitly.svg) · [source](systems/bitly.excalidraw) |
| **Dropbox** | Files up to 50GB: chunked, parallel, resumable uploads via presigned URLs; fingerprints and ETags; sync | [diagram](systems/dropbox.svg) · [source](systems/dropbox.excalidraw) |
| **Facebook Live Comments** | Millions of viewers per video, broadcast under 200ms: SSE plus Redis Pub/Sub partitioned by video | [diagram](systems/fb-live-comments.png) · [source](systems/fb-live-comments.excalidraw) |
| **Ticketmaster** | No double booking (C over A) while search stays fast (A over C) for 10M users per event: Redis ticket locks, CDN | [diagram](systems/ticketmaster.svg) · [source](systems/ticketmaster.excalidraw) |
| **Tinder** | Consistent swipes and matches, feed under 300ms, 20M users at about 100 swipes a day each | [diagram](systems/tinder.svg) · [source](systems/tinder.excalidraw) |
| **YouTube** | Resumable uploads of 10GB+ videos, transcoding to segments, adaptive streaming on poor connections | [diagram](systems/youtube.svg) · [source](systems/youtube.excalidraw) |
| **Top-K videos** | 70B views a day, exact (not approximate) counts across time windows, results in 10–100ms | [diagram](systems/top-k.svg) · [source](systems/top-k.excalidraw) |
| **Deliveroo tribe leaderboard** | Event-driven points, low-latency tiered leaderboards | [diagram](systems/leaderboard-deliveroo.svg) · [source](systems/leaderboard-deliveroo.excalidraw) |

---

## Fundamentals notes

**Storage engines and indexes**
- [Indexes: overview](basics/jordan_has_no_life/notes/indexes.md)
- [Hash indexes](basics/jordan_has_no_life/notes/hash-indexes.md)
- [B-tree indexes](basics/jordan_has_no_life/notes/b-tree-indexes.md)
- [LSM trees and SSTables](basics/jordan_has_no_life/notes/lsm-tree-indexes.md)

**Transactions and isolation**
- [ACID properties](basics/jordan_has_no_life/notes/acid-properties.md)
- [Read committed isolation](basics/jordan_has_no_life/notes/read-committed-isolation.md)
- [Snapshot isolation](basics/jordan_has_no_life/notes/snapshot-isolation.md)

**Building blocks**
- [Authentication](basics/HelloInterview/authentication.md): sessions, JWTs, OAuth 2.0, OIDC, API keys
- [Handling large blobs](basics/HelloInterview/handling-large-blobs.md): presigned URLs, multipart uploads, CDNs
- [Key technologies](basics/HelloInterview/key-technologies.excalidraw): Redis deployment modes, persistence and eviction; search concepts

Handwritten notes from the *Systems Design 2.0* series are in [`basics/jordan_has_no_life/jordan_notes`](basics/jordan_has_no_life/jordan_notes/).

---

## Repository layout

```
.
├── practicals/   # Runnable implementations (Docker Compose)
│   ├── bitly/
│   ├── top-k/
│   └── flink-lab/
├── systems/      # End-to-end system design diagrams (Excalidraw)
└── basics/       # Fundamentals notes
    ├── HelloInterview/
    └── jordan_has_no_life/
```

## Resources

- [Hello Interview: System Design](https://www.hellointerview.com/learn/system-design)
- [Jordan Has No Life: Systems Design 2.0](https://www.youtube.com/watch?v=bwt09KXDH94&list=PLjTveVh7FakLdTmm42TMxbN8PvVn5g4KJ)
- *Designing Data-Intensive Applications*, Martin Kleppmann
- [The System Design Primer](https://github.com/donnemartin/system-design-primer)
