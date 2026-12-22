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
