# ADR 0004: Group commit with apply-after-durable, and fail-stop on write errors

**Status:** Accepted

## Context

An acknowledged order must never be lost. That means writing the command durably before applying it and replying. A durable write needs `fsync`, which costs about 3.8 ms on the development machine (macOS `F_FULLFSYNC`). With one fsync per order, a market is limited to about 270 orders per second. The matching itself takes about 94 ns.

## Decision

Each market's sequencer runs one goroutine that processes requests in batches:

1. Take one request, then every request already queued, up to `MaxBatch` (256).
2. Validate each request, assign seqs, and append all of them to the WAL buffer.
3. Make **one** write and **one** fsync for the whole batch.
4. Only after that succeeds, apply each command to the matcher and reply.

If the write, the fsync, or an unexpected matcher error fails, the sequencer **fail-stops**:

- nothing in that batch is applied;
- every request in the batch gets `ErrStopped`;
- so does every later request, until a restart runs recovery.

## Alternatives considered

- **Apply first, log asynchronously.** Latency is lower, but a crash loses acknowledged orders. Rejected for a system that holds money.
- **One fsync per command.** Simple and durable, but about 270 orders/s. Measured in [benchmarks](../benchmarks.md).
- **Time-based batching (wait up to N µs to fill a batch).** Batches are larger under light load, but every order pays a fixed delay. The current design batches only what is already queued, so a lone order is never delayed. This can be added later if measurements justify it.
- **Retry the write and continue after an error.** After a failed write, a partial frame may be on disk, and it is unknown which commands are durable. Continuing could acknowledge commands that recovery would not reproduce.

## Consequences

- Durable throughput grows with concurrency. With 256 clients, about 177 commands share each fsync, giving 50.6k ops/s: 186× the one-fsync-per-order rate. Each acknowledged order is still durable.
- A single client still waits a full fsync per order. Group commit helps throughput, not the latency of one request.
- A disk error takes the market offline until restart. This is deliberate: a wrong but available market is worse than an unavailable one.
- `SyncNever` keeps the same order (write, then apply) but skips the fsync. It survives a process crash, not a power loss. It is meant for benchmarks and tests.
