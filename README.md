# go-matching-engine

A deterministic spot-exchange matching engine in pure Go. Work in progress.

- Price-time priority, limit / market / cancel, partial fills
- Time in force: GTC, IOC, FOK, post-only (reject mode)
- 8-decimal fixed-point arithmetic (no floating point)
- WAL + snapshot recovery, one sequencer per market

```bash
go test -race ./...
```
