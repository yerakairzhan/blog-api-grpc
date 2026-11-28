# Database tuning for the blog API

> **In one sentence:** this API's data model (posts, comments, likes) on a real PostgreSQL. I walked
> the usual ladder — **indexes → partitioning → connection pool → read replica** — measured
> before and after (p95/p99) at every step, and explained where each difference comes from.

| | Step | Before | After | Why |
|---|---|---|---|---|
| A | **Indexes** (all reads) | 9 queries/s, p99 **6 033 ms** | 27 564 queries/s, p99 **2.0 ms** | 143 K pages per query → 19 pages |
| B | **Partitioning** (comments ×16) | p99 4.6 ms | p99 5.5 ms | reads do **not** get faster; the gain is maintenance: VACUUM 2.7 s → 0.1 s per partition |
| C | **Pooling** (PgBouncer) | 529 queries/s, p99 67 ms; 500 clients — **refused** | 2 187 queries/s, p99 25 ms; 500 clients — **works** | a PostgreSQL connection is a separate process |
| D | **Read replica** | 19 216 queries/s, p99 11.9 ms | 31 634 queries/s, p99 7.4 ms | reads get 2 more cores |
| E | **The price of indexes** (writes) | 14 264 inserts/s | 9 587 inserts/s | every index slows every write |

Raw results: [`results/summary.md`](results/summary.md), plans:
[`results/explain/`](results/explain), conditions: [`results/environment.txt`](results/environment.txt).

---

## 1. The rig

```mermaid
flowchart LR
    B["bench<br/>pgbench · 4 cores"] -->|queries| P[("primary<br/>PostgreSQL 16 · 2 cores")]
    B -->|through the pool| PB["PgBouncer<br/>transaction mode · 20 connections"] --> P
    P -->|WAL stream, async| R[("replica<br/>hot standby · 2 cores")]
    B -->|reads only| R
```

| | |
|---|---|
| Machine | Apple M5, 10 cores, Docker Desktop 28.5.2 (VM: 10 CPUs, 8 GB) |
| Database | PostgreSQL 16.15, `shared_buffers = 1GB`, `max_connections = 100` |
| Data | 100 K users · 200 K posts (~1 KB) · **3 M comments** (~290 B); 150 K of them on one "viral" post (the hot key) |
| Load | `pgbench`, 30 s per run, one log line per transaction → p50/p95/p99 computed by [`report.py`](report.py) |
| Read mix | post 40 % · comment page 40 % · author feed 10 % · tag feed 10 % |

Three versions of the schema live side by side in one database, with **the same rows**:

| Schema | What it is | File |
|---|---|---|
| `v0` | "before": tables and primary keys, nothing else | [`sql/00_v0_naive.sql`](sql/00_v0_naive.sql) |
| `v1` | `v0` + indexes for the queries | [`sql/02_v1_indexes.sql`](sql/02_v1_indexes.sql) |
| `v2` | `v1` + comments split into 16 partitions | [`sql/03_v2_partitioned.sql`](sql/03_v2_partitioned.sql) |

So each step changes **one** thing.

---

## 2. Schema and indexes for the workload

Indexes are derived from the queries, not from the tables. The rule: **the equality column first,
then the sort column**.

| API call | SQL | Index | Kind |
|---|---|---|---|
| `GetPost` | `WHERE id = ?` | primary key | — |
| `ListComments` | `WHERE post_id = ? AND id > cursor ORDER BY id LIMIT 20` | `comments (post_id, id)` | composite |
| `ListPosts` by author | `WHERE author_id = ? AND status = 'PUBLISHED' ORDER BY id DESC LIMIT 20` | `posts (author_id, id DESC) WHERE status = 'PUBLISHED'` | composite + partial |
| `ListPosts` by tag | `WHERE tag = ? ORDER BY post_id DESC LIMIT 20` | `post_tags (tag, post_id)` — the primary key | composite |
| `CreateComment` (retry) | idempotency key must be unique | `comments (author_id, idempotency_key)` | unique |
| `Login` | `WHERE username = ?` | `users (username)` | unique |

- **Partial index** for the author feed: drafts and deleted posts are never listed, so they are
  not indexed.
- **`likes`** already has the primary key `(post_id, user_id)`, which is also what stops a double
  like.

---

## 3. Query plans: EXPLAIN ANALYZE

The number to read in a plan is `Buffers`: how many 8 KB pages were touched. Unlike milliseconds,
it does not depend on how warm the cache is.

| Query | `v0`: plan | pages | time | `v1`: plan | pages | time |
|---|---|--:|--:|---|--:|--:|
| Comment page | Parallel Seq Scan | 153 634 | 988 ms | Index Scan `(post_id, id)` | **19** | 0.09 ms |
| Author feed | Parallel Seq Scan | 33 408 | 81 ms | Index Scan (partial) | **9** | 0.06 ms |
| Tag feed | Index Scan on the PK + filter | 661 | 1.8 ms | Index Only Scan `post_tags` + 20 PK lookups | **84** | 0.30 ms |

**Before** (`v0`, comment page) — the database reads the whole table to find 13 rows:

```
Parallel Seq Scan on comments
  Filter: (post_id = 4242)
  Rows Removed by Filter: 1071311         ← per each of 3 worker processes
  Buffers: shared hit=10873 read=142761
```

**After** (`v1`):

```
Index Scan using comments_post_id_id_idx on comments
  Index Cond: (post_id = 4242)
  Buffers: shared hit=19
```

### Three findings from the plans

**① A GIN index on tags does not work for the feed.** My first plan was `GIN (tags)`. The plan
showed that the planner **ignores** it: for `ORDER BY id DESC LIMIT 20` it is cheaper to walk the
primary key backwards and discard what does not match (`Rows Removed by Filter: 3784`). GIN can
find rows but cannot return them sorted. An index that is never used only slows writes down, so
such indexes get removed. The fix is a `post_tags (tag, post_id)` table: equality on the tag, sort
by `post_id`. The check is reproducible: `explain.sh` builds the GIN index inside a transaction,
records the plan and rolls back ([`tag_feed_gin_v1.txt`](results/explain/tag_feed_gin_v1.txt)).

**② OFFSET on a deep page.** The viral post, 150 K comments, the same index both times:

| Method | SQL | pages | time |
|---|---|--:|--:|
| OFFSET | `... ORDER BY id LIMIT 20 OFFSET 100000` | 63 141 | 1 393 ms |
| Cursor (keyset) | `... AND id > 2000000 ORDER BY id LIMIT 20` | **18** | 0.14 ms |

OFFSET really reads 100 020 rows and throws 100 000 away. A cursor lands directly on the right
place in the index. That is why the API paginates with cursors only.

**③ The price of partitioning for a query without the partition key** — see section 5.

---

## 4. Step A — indexes: before and after

16 clients, each sends its next query as soon as the previous one returns; the read mix from
section 1.

| | queries/s | p50 | p95 | p99 |
|---|--:|--:|--:|--:|
| **`v0` all reads** | **9** | 556 ms | 5 731 ms | **6 033 ms** |
| `v0` comment page | | 3 174 ms | 5 843 ms | 6 115 ms |
| `v0` author feed | | 685 ms | 1 197 ms | 1 200 ms |
| `v0` post (by PK) | | 4.7 ms | 21.6 ms | 26.8 ms |
| **`v1` all reads** | **27 564** | 0.47 ms | 1.35 ms | **2.00 ms** |
| `v1` comment page | | 0.49 ms | 1.38 ms | 2.07 ms |
| `v1` author feed | | 0.45 ms | 1.32 ms | 1.90 ms |
| `v1` post (by PK) | | 0.43 ms | 1.28 ms | 1.85 ms |

**Where the gain comes from.**
- Comment page: 153 K pages → 19. That is the ~3 000× difference.
- The post lookup by primary key **did not change**, yet it also got 10× faster (p99 26.8 →
  1.85 ms): in `v0` both cores are busy with full scans, and the fast query waits in line behind
  the slow ones. One bad query ruins the tail for all the others.
- In `v0` only 293 queries finished in 30 s, so its percentiles are coarse. A difference of three
  orders of magnitude does not depend on that.

---

## 5. Step B — partitioning

Comments are split into **16 hash partitions by `post_id`**, the planned shard key. A comment-page
query always carries `post_id`, so the planner goes to one partition only (pruning):

```
Index Scan using comments_p0_pkey on comments_p0      ← one partition out of 16
  Index Cond: (post_id = 4242)
  Buffers: shared hit=19
```

**Read speed** (`v1` vs `v2`, the same fixed rate of 3 000 queries/s, 2 alternating rounds):

| | p50 | p95 | p99 |
|---|--:|--:|--:|
| `v1` comment page | 1.54 ms | 3.40 ms | 4.80 ms |
| `v2` comment page | 1.80 ms | 4.00 ms | 6.37 ms |

**Partitioning did not speed reads up; it slowed them slightly** (+0.3 ms of planning across 16
partitions). That is expected: the index already finds a row in 4 tree levels, and cutting the
table into pieces does not shorten that. The gain is elsewhere:

| What | `v1`, one table | `v2`, one partition | Why it matters |
|---|--:|--:|---|
| `(post_id, id)` index | 90 MB | 7.8 MB | a small index fits in memory whole |
| Table | 1 116 MB | 67 MB | |
| `VACUUM` after deleting 5 % of rows | 2.71 s | 0.10 s | maintenance runs one partition at a time and leaves the rest alone |
| `VACUUM` of all 16 partitions | — | 1.48 s | faster in total as well |
| Path to shards | — | ready | a whole partition can be moved to another server |

**What it cost:**

| Cost | Number | Reason |
|---|---|---|
| Finding a comment **by `id` alone** (`DeleteComment`) | 7 pages → 52 pages; 0.08 → 0.38 ms | a unique key must contain the partition key, so the primary key became `(post_id, id)`. Without `post_id` the database checks all 16 partitions. It needed a separate index on `id` |
| Idempotency-key uniqueness | `(post_id, author_id, idempotency_key)` | same reason; a retry always targets the same post, so the protection holds |

**Conclusion.** At 3 M rows partitioning is **not needed yet** — which confirms the usual order:
indexes, then replicas, then partitions. It starts paying off when the index no longer fits in
memory (by the data-growth estimate, around 2 TB). But the key is better chosen now: changing it
later means rewriting the whole table.

---

## 6. Step C — connection pooling (PgBouncer)

A PostgreSQL connection is a **separate operating-system process**. Creating one per request is
expensive, and thousands cannot be kept open: the limit is `max_connections = 100`. PgBouncer in
`transaction` mode keeps 20 ready connections and lends one to a client for the length of one
transaction.

| Experiment | Direct | Through PgBouncer |
|---|---|---|
| **A new connection per query**, 32 clients | 529 queries/s · connect 7.5 ms · p99 67 ms | **2 187 queries/s** · connect 1.8 ms · p99 25 ms |
| **500 clients at once** | **refused:** `FATAL: sorry, too many clients already` | **15 613 queries/s**, p95 40 ms, p99 48 ms |

**Where the gain comes from.** In the first experiment PostgreSQL creates and initialises a
process for every query; PgBouncer only accepts a TCP connection and hands over one that is
already open. In the second, 500 clients share 20 real connections: queries take fractions of a
millisecond, so 20 are enough.

**Pool size by Little's law:** busy = rate × time = 15 600/s × ~1 ms ≈ **16 connections**. A pool
of 20 is right; 200 would add nothing but extra processes on two cores.

**What it cost:** in `transaction` mode session state cannot be relied on — `SET`, session
advisory locks, `LISTEN`, temporary tables. Clients wait for a free connection in PgBouncer's
queue, hence the 48 ms p99 with 500 clients.

> On this rig authentication inside the Docker network is `trust`. With SCRAM passwords the
> connect time was dominated by hashing **on the client side** (the same 26 ms in both variants),
> and the experiment was not measuring the database.

---

## 7. Step D — a read replica

The replica receives the WAL stream from the primary and answers `SELECT` (hot standby). It does
**not** speed writes up: every replica applies everything the primary writes.

**Read capacity**, 64 clients:

| Where reads go | queries/s | p95 | p99 |
|---|--:|--:|--:|
| all 64 on the primary | 19 216 | 7.22 ms | 11.87 ms |
| 32 on the primary + 32 on the replica | **31 634** | 4.58 ms | 7.43 ms |

**Where the gain comes from.** Reads were limited by the primary's 2 cores. The replica is 2 more
cores with its own copy of the data. Throughput grew 1.65× (not 2×: the load generator and WAL
replay take some of the cores).

**Replication lag** at 300 writes/s: median **0.6–1.9 ms**, maximum 110 ms. So the replica can
serve whatever tolerates lag: feeds and comment pages. Right after their own write an author reads
from the primary (read-your-writes).

### What the replica did to writes — and why this result cannot be trusted

300 writes/s on the primary + 32 reading clients:

| Reads go to | write p50 | write p95 | write p99 |
|---|--:|--:|--:|
| the primary | 3.65 ms | 7.39 ms | 11.96 ms |
| the replica | **2.07 ms** | 189.62 ms | 826.54 ms |
| the replica, control: `synchronous_commit = off` | 1.43 ms | 7.44 ms | 61.76 ms |

The write median improved (the primary was freed from reads), but the tail got **worse**. For an
asynchronous replica that makes no sense, so I looked for the cause with separate experiments:

| Experiment | Average write latency |
|---|--:|
| writes only | 2.5 ms |
| writes + CPU load on the replica's cores (no SQL) | 3.8 ms |
| writes + SQL reads on the replica | 27.6 ms |
| the same, without waiting for `fsync` (`synchronous_commit = off`) | **0.8 ms** |

The spikes vanish as soon as `COMMIT` stops waiting for the log to reach the disk. So what becomes
slow is the **WAL `fsync`**: on a laptop the primary and the replica share one virtual Docker
disk. In production they sit on different machines with different disks. This is a **limitation
of the rig**, not a property of replicas; "a replica makes writes worse" cannot be concluded from
these numbers. `synchronous_commit` stays `on` in the project: the requirement is to never lose an
acknowledged write.

---

## 8. Step E — the price of indexes

`INSERT` of a comment, 8 clients:

| Schema | Indexes on the table | inserts/s | p95 | p99 |
|---|---|--:|--:|--:|
| `v0` | 1 (primary key) | 14 264 | 0.86 ms | 1.63 ms |
| `v1` | 3 | 9 587 | 1.97 ms | 3.32 ms |
| `v2` (partitioned) | 3 | 5 584 | 3.43 ms | 5.47 ms |

Every insert updates every index, so writes became a third slower. For a blog this is the right
trade: there are 40× more reads than writes, and only ~500 writes/s are needed — more than 10×
headroom. The difference between `v1` and `v2` changed from run to run (in one run out of four
`v2` was the faster one), so I do not interpret it.

---

## 9. Summary: what goes into the project

```
indexes     9 → 27 564 queries/s          almost all of the gain
replica     19 216 → 31 634 queries/s     another ×1.65 for reads
pooling     500 clients instead of a refusal
partitions  not speed, but maintenance and a path to shards
```

| Decision | Take it? | When |
|---|---|---|
| Indexes for the queries + cursors instead of OFFSET | **yes, now** | this is 99.9 % of the gain |
| `post_tags` instead of GIN | **yes** | a correction of the first plan |
| PgBouncer | **yes, now** | as soon as there are more pods than `max_connections / pool size` |
| A replica for feeds and comments | **yes** | when reads hit the primary's CPU |
| Partitioned comments | **the schema now, the benefit later** | when the index no longer fits in memory |

## 10. Limitations

- **One machine.** The primary, the replica and the client share the laptop's disk and memory;
  that makes the write result in section 7 unusable and absolute milliseconds lower than over a
  network.
- **3 M rows, not billions.** The data is almost entirely in memory, so partitioning shows no
  read gain.
- **`v0` is measured coarsely:** 293 queries in 30 seconds.
- **One run per step** (except partitioning). Steps A and C were run twice in the final
  configuration: the direction matched, the numbers differed by about 10 %.
- **One database instead of two.** By design posts and comments live in separate databases; here
  they sit side by side, with no foreign keys between them.

## 11. Run it

Needs Docker Desktop and `python3`. About 15 minutes; keep the laptop awake:

```bash
./run-all.sh
```

Query plans only (data already loaded):

```bash
./explain.sh
```

Stop and delete the data:

```bash
docker compose down -v
```
