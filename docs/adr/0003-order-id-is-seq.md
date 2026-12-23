# ADR 0003: The sequencer assigns order IDs, and an order's ID is its seq

**Status:** Accepted

## Context

The matcher rejects an incoming order whose ID is already resting (`ErrDuplicateOrderID`). Without that check, an order could trade against itself, and then `Book.Add` would fail after trades had already executed. The matcher keeps no history of finished orders, however, so it cannot detect reuse of the ID of a filled or cancelled order. Some layer has to guarantee uniqueness over the market's whole history.

## Decision

Clients do not choose order IDs. The sequencer gives every logged command the next sequence number, and a submit's order ID equals that number. IDs are therefore unique within a market, strictly increasing, and never reused.

## Alternatives considered

- **Client-chosen IDs with a "seen" set.** The set grows without bound, or it needs an expiry window, and expiry reopens the reuse problem. The set must also be rebuilt during recovery.
- **A separate ID counter.** It works, but it is a second counter to persist and keep consistent with seq, with no benefit.
- **Exchange-wide IDs (unique across markets).** This needs coordination between markets, which would break their independence. IDs are scoped to a market instead, and the pair (market, id) is globally unique.

## Consequences

- No duplicate-ID state to store or rebuild. Recovery restores the counter for free, because it is the last seq.
- Gaps in the ID sequence are normal: cancels also consume seqs.
- Clients that need their own reference must use a separate client order ID. One can be added later as an opaque field, unique per client, that is never used for matching.
- IDs reveal order flow: an observer can count a market's commands. This is acceptable here. Some exchanges avoid it with opaque IDs.
