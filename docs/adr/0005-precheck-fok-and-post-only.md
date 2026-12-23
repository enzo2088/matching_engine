# ADR 0005: Decide FOK and post-only before matching; never match and roll back

**Status:** Accepted

## Context

Two time-in-force options can reject an order based on the book:

- **FOK** (fill or kill) must fill its whole quantity immediately or not trade at all.
- **Post-only** must rest as a maker, so it is rejected if it would trade on arrival.

The obvious way to implement FOK is to match, check whether the order filled completely, and undo the trades if not. Undo is hard to get right: it has to restore every maker's remaining quantity, re-insert fully filled makers at their original queue positions, recreate deleted price levels, and reset the trade-ID counter. Every state change must also go through the WAL, and a rollback would be a mutation that has no logged command of its own.

## Decision

Decide both options with read-only checks before any state changes:

- **FOK:** walk resting orders on the opposite side in matching priority (`Book.Orders`), and stop as soon as the answer is known. The order is fillable if the quantity within its limit covers the order's quantity. The walk subtracts each maker's quantity from what is still needed, instead of summing liquidity, so a deep book cannot overflow the total.
- **Post-only:** reject if the opposite best price crosses the order's price. Equal prices cross, as in matching.

A rejection returns `ErrFOKNotFillable` or `ErrPostOnlyWouldTrade`, with no trades and an unchanged book. If the check passes, matching runs normally and fills the order completely: in FOK's case it is guaranteed to.

## Alternatives considered

- **Match, then roll back.** Rejected for the reasons above.
- **Match against a copy of the book.** Correct, but copying the affected levels costs memory and time on every FOK order.
- **Post-only "slide" (reprice one tick away instead of rejecting).** Some exchanges offer it. It needs a per-market tick size, which the engine does not have yet. Deferred.

## Consequences

- The FOK check costs O(orders it visits). It is read-only and stops at the first order outside the limit, or as soon as enough quantity is found.
- The check and matching read the same book in the same goroutine with nothing in between, so their answers cannot disagree.
- The fuzz test asserts that every rejection produces no trades and leaves the book unchanged: same orders, same queue order, same remaining quantities.
