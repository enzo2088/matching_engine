# go-matching-engine

[![CI](https://github.com/enzo2088/matching_engine/actions/workflows/ci.yml/badge.svg)](https://github.com/enzo2088/matching_engine/actions/workflows/ci.yml)

A spot-exchange matching engine in pure Go, built for correctness first. It matches with price-time priority, uses fixed-point decimals, writes every command to a write-ahead log before applying it, and recovers to a byte-for-byte identical state after a crash. It uses only the standard library.

## Why

A matching engine has to be fast, but above all it has to be **right and recoverable**:

- An acknowledged order must never disappear.
- The same input must always produce the same trades.
- After a crash, the book must come back exactly as it was.

This project focuses on those guarantees and measures what they cost. The matching core is deterministic, with no clocks, randomness, or map-order effects, so it can later run inside a blockchain state machine, where every node must compute the same result.

## Features

- **Matching:** limit and market orders, price-time priority, partial fills, cancels. Trades execute at the maker's price.
- **Time in force:** GTC, IOC, FOK, and post-only. FOK and post-only are decided before matching, never by match-then-rollback.
- **Money without floats:** an 8-decimal fixed-point `int64` type with overflow checks and one rounding rule. The API sends values as JSON strings.
- **Durability:**
  - A write-ahead log with CRC-framed records.
  - Group commit: one write and one fsync per batch, applied only after it is durable.
  - Fail-stop on disk errors.
- **Recovery:**
  - Load a snapshot, then replay the WAL after it.
  - A torn tail from a crash mid-write is truncated.
  - Corruption in the middle of the log is reported, never skipped.
- **Concurrency:** one single-writer sequencer per market. Markets run in parallel and share nothing.
- **HTTP/JSON API:** place, cancel, and depth endpoints, plus graceful shutdown that snapshots every market.

## Architecture

```mermaid
flowchart LR
    C[Clients] -->|HTTP/JSON| A[internal/api]
    A -->|BTC-USD| SQ
    A -->|ETH-USD| S2["Sequencer ETH-USD<br/>(same structure)"]

    subgraph SQ["Sequencer BTC-USD (one goroutine)"]
        direction TB
        Q[request queue] --> B[batch: validate, assign seq]
        B --> W[WAL append + one write/fsync]
        W --> M[Matcher: apply in seq order]
        M --> R[reply]
    end

    W --- D[(wal.log)]
    SQ -. Snapshot .-> SN[(snapshot.bin)]
    M --- OB["Order book:<br/>price levels + FIFO queues + ID index"]
```

How a request flows:

1. The API parses the request and routes it to the market's **sequencer**. The sequencer is the only goroutine that touches that market's state.
2. The sequencer takes a batch of queued requests and gives each one the next sequence number. A submit's order ID is its sequence number.
3. It appends the whole batch to the **WAL** and flushes it once, with an fsync under the default policy.
4. Only then does the **matcher** apply each command, and each client gets its reply.
5. On restart, the market loads its **snapshot** and replays the WAL commands after it. It runs through the same code path, so it rebuilds the same book, trades, and IDs.

| Package | Role |
|---|---|
| [`internal/fixed`](internal/fixed) | Fixed-point decimal type |
| [`internal/engine`](internal/engine) | Order and trade model, matching rules (pure and deterministic) |
| [`internal/orderbook`](internal/orderbook) | One market's book: sorted price levels, FIFO queues, ID index |
| [`internal/wal`](internal/wal) | Command log, torn-tail handling, snapshots |
| [`internal/sequencer`](internal/sequencer) | Single writer per market, group commit, recovery |
| [`internal/api`](internal/api) | HTTP/JSON handlers |
| [`internal/workload`](internal/workload) | Seeded order streams for benchmarks |
| [`cmd/engine`](cmd/engine) | Server binary |

## Design decisions

Each decision is recorded with its alternatives and consequences:

- [ADR 0001](docs/adr/0001-fixed-point-decimal.md): fixed-point `int64` decimals, not floats or `big.Int`.
- [ADR 0002](docs/adr/0002-log-commands-not-trades.md): the WAL logs input commands, not trades; replay re-derives the trades.
- [ADR 0003](docs/adr/0003-order-id-is-seq.md): the sequencer assigns order IDs, and an order's ID is its seq.
- [ADR 0004](docs/adr/0004-group-commit-and-fail-stop.md): group commit, apply only after the write is durable, fail-stop on write errors.
- [ADR 0005](docs/adr/0005-precheck-fok-and-post-only.md): FOK and post-only are decided before matching.

The WAL's rules for every case (what is logged, the on-disk format, torn tail versus corruption, recovery) are in [docs/wal.md](docs/wal.md).

## Quick start

You need Go 1.27 or later.

```bash
go run ./cmd/engine -addr :8080 -data ./data -markets BTC-USD,ETH-USD
```

Or with Docker. The image is built for both linux/amd64 and linux/arm64:

```bash
docker build -t go-matching-engine .
docker run --rm -p 8080:8080 -v engine-data:/data go-matching-engine -markets BTC-USD -sync fsync
```

### Flags

| Flag | Default | Meaning |
|---|---|---|
| `-addr` | `:8080` | HTTP listen address |
| `-data` | `./data` | Data directory; each market uses `data/<market>/` |
| `-markets` | `BTC-USD` | Comma-separated market names |
| `-sync` | `fsync` | `fsync`: survives power loss. `none`: survives a process crash only. |

On `SIGINT` or `SIGTERM`, the server stops accepting requests, finishes in-flight ones, snapshots every market, and exits. After `kill -9`, the next start replays the WAL instead.

## API

Prices and quantities are **strings**. A JSON number is rejected with 400.

```bash
# Rest a sell order
curl -s -X POST localhost:8080/v1/markets/BTC-USD/orders \
  -d '{"side":"sell","type":"limit","price":"100.25","quantity":"2"}'
# {"seq":1,"order_id":1,"status":"resting","filled":"0","remaining":"2","trades":[]}

# Cross it
curl -s -X POST localhost:8080/v1/markets/BTC-USD/orders \
  -d '{"side":"buy","type":"limit","price":"100.25","quantity":"0.5"}'
# {"seq":2,"order_id":2,"status":"filled","filled":"0.5","remaining":"0",
#  "trades":[{"trade_id":1,"maker_order_id":1,"price":"100.25","quantity":"0.5"}]}

# A FOK that cannot fill is rejected, but still sequenced and logged
curl -s -X POST localhost:8080/v1/markets/BTC-USD/orders \
  -d '{"side":"buy","type":"limit","tif":"FOK","price":"101","quantity":"9"}'
# {"seq":3,"order_id":3,"status":"rejected","reason":"fok_not_fillable","filled":"0","remaining":"9","trades":[]}

# Cancel, then look at the book
curl -s -X DELETE localhost:8080/v1/markets/BTC-USD/orders/1
curl -s 'localhost:8080/v1/markets/BTC-USD/book?depth=10'
```

| Endpoint | Success | Errors |
|---|---|---|
| `POST /v1/markets/{market}/orders` | 200 with `status`: `filled`, `resting`, `expired` (IOC remainder discarded), or `rejected` (FOK or post-only) | 400 invalid request (never logged), 404 unknown market, 503 market stopped |
| `DELETE /v1/markets/{market}/orders/{id}` | 200 with the cancelled quantity | 404 not resting (still logged, has a `seq`) |
| `GET /v1/markets/{market}/book?depth=N` | 200 with aggregated levels and the `seq` the book reflects | 400 bad depth, 404 unknown market |
| `GET /healthz` | 200 | — |

## Testing

```bash
go test -race ./...                                              # everything, with the race detector
go test -run='^$' -fuzz=FuzzMatcher -fuzztime=60s ./internal/engine
```

What the tests cover:

- **Matching rules:** table-driven tests for price and time priority, partial fills, cancels, every time-in-force outcome, and boundary values (one unit, the maximum `int64` quantity).
- **Invariants:** a coverage-guided fuzz test and long fixed-seed random runs check, after every command, that the book is valid and never crossed, and that quantity is conserved: submitted = resting + cancelled + discarded + 2 × traded.
- **WAL:** torn tails cut at every byte, trailing zeros, damaged checksums and lengths in the middle versus at the end, and snapshot damage at every byte.
- **Recovery:** state after restart is compared **byte for byte** with the state before it, in three cases: WAL only, snapshot plus WAL, and a torn last write. Also covered: seq gaps, concurrent clients, parallel markets, and fail-stop on a disk error.
- **Mutation checks:** during development, deliberately broken versions of key lines (skipping the FOK pre-check, ignoring a flush error, dropping the snapshot's trade ID) were confirmed to make tests fail.

CI ([.github/workflows/ci.yml](.github/workflows/ci.yml)) runs gofmt, `go vet`, `go test -race`, short fuzz runs, one pass of every benchmark, cross-builds for linux/amd64 and arm64, a multi-platform Docker build, and a container smoke test ([scripts/docker-smoke.sh](scripts/docker-smoke.sh)): start the image, place orders, then check the book survives a graceful restart and a kill.

## Benchmarks

Measured on an Apple M4 MacBook Air (fanless), Go 1.27.5, with the mixed workload. These are sustained-load medians. The method, caveats, and profiles are in [docs/benchmarks.md](docs/benchmarks.md).

| Layer | Throughput |
|---|---|
| In-memory matching, 1 market | 10.6M ops/s (94 ns/op) |
| Sequencer + WAL, no fsync, 256 clients | 1.02M ops/s |
| HTTP API, no fsync, 64 clients | 157k ops/s |
| Sequencer + WAL, fsync per order (1 client) | 272 ops/s |
| Sequencer + WAL, fsync with group commit (256 clients, ~177 commands per fsync) | 50.6k ops/s |
| HTTP API, fsync with group commit (256 clients) | 27.3k ops/s |

What these numbers show:

- **Durability is the bottleneck, not matching.** One macOS `F_FULLFSYNC` takes about 3.8 ms. Group commit spreads it across a batch and raises durable throughput 186×.
- **Behind HTTP, socket system calls dominate.** JSON and matching are each under 1% of CPU.

## Limitations

- **One process, in-memory book.** There is no replication or failover. A standby could follow the WAL, but none exists.
- **The WAL grows without bound.** It is not segmented, and it is not trimmed after a snapshot. A corrupt snapshot fails recovery instead of falling back to a full replay.
- **Missing exchange features:** no accounts, balances, or risk checks; no self-trade prevention by owner; no stop orders, iceberg orders, or market-order price protection; no tick or lot size per market; no market-data feed.
- **Fixed precision:** 8 decimal places in an `int64`, which is not enough for 18-decimal tokens at full precision.
- **Simple API:** HTTP/1.1 with JSON, and no authentication. A binary or streaming protocol would remove most of the per-request overhead.
- **Benchmarks come from one laptop.** Server hardware and Linux fsync behave differently.
