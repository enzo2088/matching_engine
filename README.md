# go-matching-engine

A deterministic spot-exchange matching engine in pure Go. Work in progress.

- Price-time priority, limit / market / cancel, partial fills
- 8-decimal fixed-point arithmetic (no floating point)
- WAL + snapshot recovery, one sequencer per market

```bash
go test -race ./...
```
