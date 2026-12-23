# ADR 0002: The WAL logs input commands, not resulting trades

**Status:** Accepted

## Context

The order book lives in memory and must survive a crash. Something durable has to record enough to rebuild it. There are two choices:

- the **inputs**: submit and cancel commands;
- the **outputs**: trades, order state changes, and book deltas.

## Decision

Log only commands. Each record holds the command and the sequence number the sequencer assigned it. Matching is deterministic, so replaying the commands in seq order re-derives the same trades, trade IDs, and final book.

Rules that follow from this decision:

- **State-dependent rejections are logged.** These are a FOK that cannot fill, a post-only order that would trade, and a cancel of an order that is not resting. Whether they are rejected depends on the book, so replay must see them in order to reach the same state.
- **Requests that are invalid on their own are not logged and get no seq.** Examples are a zero price or a market order with a price. They would be rejected against any book.
- **Live processing and replay call the same function** (`Sequencer.apply`), so the two code paths cannot drift apart.

## Alternatives considered

- **Log trades and book deltas (outputs).** Recovery would not depend on the matching code being deterministic, and older logs would stay valid after a matching-rule change. But records are larger: one aggressive order can produce many trades. Also, the log alone could not show why a trade happened.
- **Log both.** This gives an audit trail of outputs, but writes twice as much and creates two sources of truth that can disagree.

## Consequences

- Records are small and fixed-size: 36 bytes for a submit, 17 for a cancel.
- **Determinism becomes a hard requirement.** No wall-clock time, randomness, or map iteration order may influence matching. Tests check that recovery is byte-for-byte identical.
- **Changing matching rules is a versioning problem.** Replaying an old log with new rules gives a different history. A rule change needs either a snapshot taken right before the upgrade, or rules versioned by seq.
- Downstream systems (market data, settlement) need outputs. These can be produced from the live path or by replaying the log. They do not need their own durability on the critical path.
- This is the same model a blockchain uses: an ordered log of transactions, executed deterministically by every node.
