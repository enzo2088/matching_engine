# Benchmarks

Measured throughput of the matching engine at three layers: pure in-memory matching, the WAL on its own, and the full sequencer path (channel handoff → WAL → matching → reply). There is no network API yet, so there are **no through-API numbers**.

All numbers come from one laptop and are not a capacity claim. Section 7 explains why they will differ on a server.

## 1. Environment

| | |
|---|---|
| Machine | MacBook Air, Apple M4 (`Mac16,12`), **fanless** |
| CPU | 10 cores: 4 performance + 6 efficiency, `GOMAXPROCS=10` |
| Memory | 16 GB |
| Disk | Internal SSD, APFS |
| OS | macOS (Darwin 24.5.0) |
| Go | 1.27.5, darwin/arm64 |
| Background load | Editor and browser open; together about one third of one core |

**Thermal throttling.** The machine has no fan. Under several minutes of sustained full load it lowers its clock speed, and multi-core results dropped by up to half. The main tables report the **sustained** runs (`-count=3` to `-count=10`, run back to back, about 10 minutes). Section 4 also shows short runs taken with the chip cool. Treat the sustained figures as the conservative ones.

## 2. Workloads

Streams come from [`internal/workload`](../internal/workload). Seed 1 is fixed, so every run sees the same input.

| | passive | mixed (default) | aggressive |
|---|---|---|---|
| Cancels (of the last 1,000 submits) | 45% | 30% | 20% |
| Market orders (IOC) | 0% | 5% | 10% |
| Aggressive limits (cross the mid by 1–25 ticks) | 0% | 15% | 35% |
| Passive limits (1–100 ticks from the mid, skewed toward it) | 55% | 50% | 35% |

All three share these settings:

- Mid price 100.00, tick 0.01.
- Quantity is 1–100 lots of 0.01.
- 2,000 passive warmup orders are placed untimed first.

The in-memory benchmarks replay a pass of 200,000 timed operations. Each pass starts from a freshly warmed book, so the cost per operation does not depend on `b.N`.

## 3. Pure in-memory matching

`BenchmarkMatch`: build the order (`engine.NewOrderTIF`), then `Matcher.Submit` or `Matcher.Cancel`. It runs on a single goroutine, with no WAL and no channels. These are the medians of 10 runs.

| Workload | ns/op | ops/s | trades/op | B/op | allocs/op | Resting orders at end of pass |
|---|---|---|---|---|---|---|
| passive | 71.8 ± 2% | **13.9M** | 0 | 63 | 1 | 50.1k |
| mixed | 94.4 ± 1% | **10.6M** | 0.33 | 118 | 1 | 47.4k |
| aggressive | 113.2 ± 0% | **8.8M** | 0.61 | 160 | 2 | 29.0k |

The project's stretch target is 100k orders/s in memory. Single-threaded matching exceeds it by about 100×.

## 4. In-memory matching, markets in parallel

`BenchmarkMatchParallelMarkets` runs independent matchers on the mixed workload, one goroutine per market, with no WAL.

| Markets | Sustained (median of 5) | Cool chip (median of 3) |
|---|---|---|
| 1 | 8.9M ops/s | 10.8M ops/s |
| 2 | 10.8M | 18.3M |
| 4 | 11.8M | 25.1M |
| 8 | 12.6M | 24.9M |

When the chip is cool, throughput scales with the number of markets up to the 4 performance cores (2.3× at 4 markets). Beyond 4 it is flat: the efficiency cores are slower, and all goroutines share one heap and one garbage collector. Under sustained load, throttling caps the scaling at about 1.4×. Markets share no state, so the limit is the hardware, not contention in the engine.

## 5. WAL alone

`BenchmarkAppendFlush` encodes `batch` commands, then calls one `Flush`: one `write` call, plus `fsync` when sync is on. The figures are per command, medians of 3 runs.

| Batch | No fsync | With fsync |
|---|---|---|
| 1 | 1.13M cmds/s (≈ 0.9 µs per write) | **249 cmds/s** (≈ 3.8 ms per fsync) |
| 16 | 9.4M | 3.9k |
| 256 | 36.0M | 63.1k |

Two fixed costs dominate:

- **`write` costs about 0.9 µs.**
- **`fsync` costs about 3.8 ms.** On macOS, Go's `File.Sync` uses `F_FULLFSYNC`, which also flushes the drive's write cache. This is the only way on macOS to survive a power loss, and it is much slower than `fsync` on a typical Linux server.

`BenchmarkParallelFiles` writes to separate files from separate goroutines, with no fsync:

| Files | 1 | 2 | 4 | 8 |
|---|---|---|---|---|
| writes/s (total) | 1.13M | 1.22M | 0.84M | 0.64M |

On this macOS and APFS setup, small writes to separate files do not scale; above 2 files the total falls. This limits multi-market throughput through the sequencer (section 6).

## 6. Full sequencer path

`BenchmarkSequencer` measures one market. `clients` goroutines submit the mixed workload concurrently. Each operation goes through the channel handoff, validation, WAL append and flush, matching, and the reply. `cmds/flush` is the group-commit batch size: the number of commands that share one `write`, and one `fsync` when sync is on. These are medians of 3 sustained runs. The no-fsync rows and the fsync rows come from separate runs.

| Sync | Clients | ops/s | cmds/flush | B/op | allocs/op |
|---|---|---|---|---|---|
| none | 1 | 344k | 1.0 | 612 | 5 |
| none | 8 | 694k | 3.4 | 740 | 5 |
| none | 64 | 937k | 12.6 | 791 | 4 |
| none | 256 | 1.02M | 17.6 | 789 | 4 |
| fsync | 1 | **272** | 1.0 | 601 | 5 |
| fsync | 8 | 1.1k | 4.0 | 732 | 5 |
| fsync | 64 | 12.0k | 42.2 | 772 | 4 |
| fsync | 256 | **50.6k** | 176.6 | 825 | 4 |

The fsync rows are bound by the disk, not the CPU, so throttling barely affects them. The no-fsync rows are CPU-bound and are sensitive to it.

`BenchmarkMarkets` runs N markets in parallel, each with its own sequencer, WAL, and 8 clients, with no fsync. These are medians of 3 sustained runs.

| Markets | 1 | 2 | 4 | 8 |
|---|---|---|---|---|
| ops/s (total) | 713k | 666k | 864k | 1.17M |

## 7. Findings

1. **Durability costs far more than matching.** Matching an order takes about 94 ns. One durable fsync on this machine takes about 3.8 ms, roughly 40,000 times longer. With an fsync per order, throughput is 272 orders/s.
2. **Group commit is the fix.** Under fsync, 256 concurrent clients share each fsync across about 177 commands. That raises throughput from 272 to 50.6k ops/s (**186×**), and each acknowledged order is still durable. The ceiling is `MaxBatch / fsync time` = 256 / 3.8 ms ≈ 67k ops/s, which matches the measured batch-256 WAL figure of 63k.
3. **Without fsync, overhead lies outside the matcher.** One client gets 344k ops/s, about 2.9 µs per operation: two goroutine wake-ups, a reply channel, and a `write` call per batch. Matching is about 3% of that. A CPU profile of `BenchmarkMarkets/markets=8` shows 79% of CPU time in the `write` system call.
4. **Multi-market throughput through the sequencer is limited by the OS write path, not by the engine.** In memory, markets scale up to the performance cores. Through the WAL, they hit the macOS limit on parallel writes to separate files (section 5). Linux may behave differently. This has not been measured.
5. **The allocation optimization tried did not help.** pprof showed three equal sources of allocation:
   - the `Order` built by `NewOrderTIF`;
   - the trades slice in `Submit`;
   - the queue entry in `Book.Add`.

   Giving the trades slice capacity 4 on its first append avoided regrowth from 1 to 2 to 4, but benchstat measured **+1.3% time and +11–17% B/op** (p = 0.000, n = 10). Most taking orders fill against a single maker, so the larger first allocation wasted memory. The change was reverted.

## 8. Where the time goes (in-memory, mixed)

CPU profile of `BenchmarkMatch/mixed`, limited to the matching path:

| Function | Share of matching time |
|---|---|
| `Matcher.Submit` (total) | 77% |
| ↳ `Book.Add`: level binary search, index map insert, queue entry allocation | 37% |
| ↳ `Book.Get` (duplicate-ID check) and `Book.Reduce` | 25% |
| ↳ trades slice growth | 12% |
| `NewOrderTIF` | 10% |
| `Matcher.Cancel` | 8% |

Over the whole process, most CPU time goes to the runtime:

- idle threads waiting in `kevent`;
- the scavenger in `madvise`, which returns the memory of discarded books;
- GC marking.

Each pass throws away a book of about 47,000 orders, so a long-running engine would spend less time on these.

## 9. Reproducing

```bash
# In-memory, 10 runs, compare with benchstat
go test -bench=BenchmarkMatch -benchmem -count=10 -run=^$ ./internal/engine | tee bench.txt
benchstat bench.txt

# WAL alone; sequencer path (slow: fsync cases take ~1 s each)
go test -bench=. -count=3 -run=^$ ./internal/wal
go test -bench=. -benchmem -count=3 -run=^$ ./internal/sequencer

# CPU and memory profile of the mixed workload
go test -bench=BenchmarkMatch/mixed -run=^$ -cpuprofile cpu.out -memprofile mem.out ./internal/engine
go tool pprof -http=:8080 cpu.out

# Concurrent benchmarks under the race detector
go test -race -run=^$ -bench=. -benchtime=200x ./...
```

Run benchmark groups one at a time. Running them concurrently makes them compete for CPU and disk.

## 10. Limitations of these numbers

- **One laptop, macOS.** Server figures will differ: Linux `fsync` without `F_FULLFSYNC`, NVMe with power-loss protection, more performance cores, no thermal throttling.
- **Sustained runs are throttled.** See section 1.
- **Concurrent client streams are approximate.** With several clients, operations are interleaved in arrival order, so a cancel may target a different order than in the single-client stream. The mix of operation types stays the same.
- **Streams are sized to the run.** Each sequencer run generates exactly `b.N` operations, so the stream never wraps. An earlier version reused a fixed 1,000,000-operation stream and wrapped by up to 39% in the fastest cases. Those runs were discarded.
- **No API layer.** Section 6 is the closest figure to end-to-end. Network and serialization costs are not included.
