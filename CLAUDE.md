# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project

`go-matching-engine` is a simplified spot-exchange matching engine in pure Go. It uses only the standard library plus small, justified dependencies, and no blockchain frameworks. It is a portfolio project: correctness, determinism, and honest benchmarks matter more than features. The full scope and acceptance criteria are in a local study plan outside this repo (`../blockchain-practice-projects.md`, section 2), which may not be present.

The deterministic matching core will later be reused by `cosmos-exchange-chain`. Keep that core free of goroutines, I/O, wall-clock time, and randomness, so it can be lifted out unchanged.

The user communicates in Chinese. Code, comments, commit messages, README, and docs are in English.

## Commands

Use the Go version declared in `go.mod`.

```bash
go build ./...
go vet ./...
golangci-lint run ./...                          # if installed

go test ./...                                    # all tests
go test -race ./...                              # required before merge; must report no races
go test ./internal/orderbook -run TestPartialFill -v   # single test (regex on name)
go test ./internal/orderbook -run 'TestMatch/price_priority' -v  # single subtest

go test -bench=. -benchmem -run=^$ ./...         # benchmarks only
go test -bench=BenchmarkMatch -benchmem -count=10 -run=^$ ./internal/engine | tee bench.txt
go test -bench=BenchmarkMatch -cpuprofile cpu.out -memprofile mem.out -run=^$ ./internal/engine
go tool pprof -http=:8080 cpu.out

go test -run=^$ -fuzz=FuzzMul -fuzztime=30s ./internal/fixed   # one fuzz target at a time
```

The Go toolchain is installed at `~/.local/go`. If `go` is not on PATH in a non-interactive shell, prefix commands with `export PATH="$HOME/.local/go/bin:$PATH"`. The module path is `github.com/enzo2088/matching_engine`.

Compare benchmark runs with `benchstat` (`golang.org/x/perf/cmd/benchstat`).

## Architecture (target design; update as the code lands)

```
cmd/engine/        HTTP server entrypoint: flags, recovery log, graceful shutdown (snapshot on exit)
internal/api/      HTTP/JSON handlers; decimals travel as JSON strings, never numbers
internal/fixed/    fixed-point price & quantity types
internal/orderbook/  per-market book: price levels + FIFO queues + order index
internal/engine/   matching logic (limit, market, cancel, partial fill) — pure & deterministic
internal/sequencer/  single writer per market; markets run in parallel
internal/wal/      append-only event log, snapshot, recovery/replay
internal/workload/ seeded order-stream generator shared by benchmarks
docs/              wal.md (WAL rules), benchmarks.md (results and method), adr/ (design decisions)
```

How the parts fit together:

- **Data flow:** inbound command → the market's sequencer (a single goroutine) → WAL append → engine applies it to the order book → trade/events out.
- **Sequencer (`internal/sequencer`):** one goroutine per market owns the book, matcher, and WAL writer. It drains requests in batches (group commit): validate → assign seq → append all to the WAL → one flush (+fsync under `SyncEveryBatch`) → only then apply and reply. Requests invalid on their own get no seq and are not logged. On a WAL or matcher failure it fail-stops (`ErrStopped`) until restart. `Markets` runs one independent Sequencer per market under `root/<market>/`.
- **WAL (`internal/wal`):** logs input commands (submit/cancel with seq), not trades; replay re-derives trades. State-dependent rejections are logged too. Frames are `len(4) crc32c(4) payload`. Replay truncates only a torn tail (a bad last frame shorter than the largest frame, or trailing zeros); any other bad frame is `ErrCorrupt` and the file is left untouched.
- **Snapshots:** written via temp file + fsync + rename + dir fsync. Orders are stored in matching priority so re-adding them rebuilds the same FIFO queues. The WAL is not trimmed after a snapshot yet; replay skips commands with seq ≤ snapshot seq.
- **Dependency direction:** `orderbook` imports `engine` for `Order`, so `engine` must not import `orderbook`. `engine.Matcher` depends on the small `engine.Book` interface (`Get`, `Best`, `Orders`, `Add`, `Reduce`, `Cancel`), which `*orderbook.Book` satisfies. Tests that need a real book live in the external package `engine_test`.
- **Isolation:** the engine and order book are single-threaded by design. They take no locks. Concurrency exists only at the sequencer layer, with one writer per market.
- **Order book structure:** an ordered price index (B-Tree or similar) for bids and asks, where each price level holds a FIFO queue. A `map[OrderID]` gives O(1) lookup for cancels.
- **Recovery:** load the latest snapshot, then replay WAL events after it. The resulting state must be byte-for-byte identical to the state before the crash (tests compare `wal.EncodeSnapshot` bytes). Seq must continue without gaps, or `Open` fails. Live processing and replay share one code path (`Sequencer.apply`).

## Invariants (do not break)

- **No `float64`/`float32` for prices, quantities, or notional.** Use `fixed.Decimal`, the single type for price, quantity, and notional:
  - It stores 8 fractional digits as an int64, so the range is about ±9.2×10^10.
  - `Add`, `Sub`, `Mul`, and `Neg` return `ErrOverflow` rather than wrapping. Never ignore their error, except where the invariant makes overflow impossible; in that case leave a comment saying why.
  - `Mul` truncates toward zero. It is the only rounding rule; do not add another without updating the package doc.
  - `Parse` rejects input with more than 8 fractional digits (`ErrPrecision`) and does not round it.
- **Determinism:**
  - The same ordered input must produce the same trades and final state.
  - The engine must never iterate a Go map in a way that affects output. Sort first, or use the ordered index.
  - No `time.Now()` or `rand` inside the engine. Timestamps and sequence numbers come in from the sequencer.
- **Price-time priority:**
  - Better price matches first.
  - At the same price, the earlier sequence number matches first.
  - Trades execute at the resting (maker) order's price.
- **Time in force:** GTC rests the remainder; IOC discards it; FOK fills in full or is rejected (`ErrFOKNotFillable`); PostOnly rests whole or is rejected if it would trade on arrival (`ErrPostOnlyWouldTrade`). FOK and PostOnly are decided before matching, so a rejection produces no trades and leaves the book unchanged. Never implement them as "match, then roll back".
- **Market orders:** only IOC (the default) or FOK. The unfilled remainder never rests on the book. Liquidity running out is a normal outcome, not an error. There is no price protection yet, so a large market order can sweep deep into a thin book.
- **Order IDs:** `Submit` rejects an ID that is already resting (`ErrDuplicateOrderID`) before any matching, so an order can never trade against itself. The engine keeps no history of finished orders, so the sequencer assigns IDs: an order's ID is its submit command's seq, unique and increasing per market.
- **Cancel:** `Matcher.Cancel` returns `ErrOrderNotResting` for anything not on the book (unknown, filled, already cancelled, market) and changes nothing. A partially filled order can be cancelled; its trades stand.
- **Every state change goes through the WAL.** Do not add any path that mutates the book without a corresponding logged event.

## Testing expectations

- Use table-driven tests for the matching rules. Cover price priority, time priority, cancel, partial fill, cancelling a nonexistent or already-filled order, no liquidity, and self-crossing.
- Add a replay test: run N random orders from a fixed seed, record the WAL, replay it, and assert the state is equal.
- Fuzz the order book against invariants: no crossed book after matching, quantities conserved, and the index consistent with the queues.
- Benchmark results must state the machine, Go version, order distribution, and what is measured. Report pure in-memory, with-WAL, and through-API throughput separately. 100k orders/sec in memory is a goal, not a claim.
