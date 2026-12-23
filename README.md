# go-matching-engine

A deterministic spot-exchange matching engine in pure Go. Work in progress.

- Price-time priority, limit / market / cancel, partial fills
- Time in force: GTC, IOC, FOK, post-only (reject mode)
- 8-decimal fixed-point arithmetic (no floating point)
- WAL + snapshot recovery, one sequencer per market
  - Group commit: one write and one fsync per batch, applied only after it is durable
  - CRC-framed log; torn tails are truncated, mid-log corruption is reported, never skipped
  - Recovered state is checked byte for byte against the state before shutdown
  - Rules and failure handling: [docs/wal.md](docs/wal.md)

```bash
go test -race ./...
```

## Benchmarks

Apple M4 MacBook Air (fanless), Go 1.27.5, mixed workload. Sustained-load medians; full method and caveats in [docs/benchmarks.md](docs/benchmarks.md).

| Layer | Throughput |
|---|---|
| Pure in-memory matching, 1 market | 10.6M ops/s (94 ns/op) |
| Sequencer + WAL, no fsync, 256 clients | 1.02M ops/s |
| Sequencer + WAL, fsync per order (1 client) | 272 ops/s |
| Sequencer + WAL, fsync with group commit (256 clients, ~177 cmds/fsync) | 50.6k ops/s |
| Through a network API | not measured yet |

Durability, not matching, is the bottleneck: one `F_FULLFSYNC` on macOS takes ~3.8 ms. Group commit spreads it across a batch and raises durable throughput 186×.
