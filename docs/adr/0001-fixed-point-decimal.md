# ADR 0001: Fixed-point int64 decimal for prices and quantities

**Status:** Accepted

## Context

Prices, quantities, and notional values must be exact. Floating point cannot represent most decimal fractions: `0.1 + 0.2 != 0.3` in `float64`. Rounding errors also accumulate across fills, so two nodes, or a live run and a replay, could disagree. The matching core will later run inside a blockchain state machine. There, every node must compute bit-identical results, and any non-determinism changes the AppHash.

## Decision

Use one type, `fixed.Decimal`, for price, quantity, and notional. Its rules:

- **Representation:** an `int64` holding the value × 10^8, so 8 fractional digits. The range is about ±9.2 × 10^10.
- **Overflow:** `Add`, `Sub`, `Mul`, and `Neg` return `ErrOverflow`; they never wrap.
- **Rounding:** `Mul` truncates toward zero. This is the only rounding rule.
- **Parsing:** `Parse` rejects input with more than 8 fractional digits instead of rounding it.
- **API:** values cross the HTTP API as JSON strings, never JSON numbers, so they never pass through `float64` in a client library.

## Alternatives considered

- **`float64`:** inexact and not reproducible across platforms. Rejected.
- **`math/big.Rat` or `big.Int`:** exact and unbounded, but every value is a heap allocation, and arithmetic is about 10–100× slower. Matching performs several of these operations per fill.
- **A third-party decimal library** (for example `shopspring/decimal`): arbitrary precision built on `big.Int`. It has the same allocation cost and adds a dependency to a core that should be portable.
- **Separate price and quantity scales per market** (for example price in 0.01 ticks and quantity in lots): this is what many exchanges do internally. It is more flexible, but the type would have to carry its scale. Deferred until markets need different precisions.

## Consequences

- Arithmetic is plain integer arithmetic plus overflow checks: allocation-free and deterministic.
- The range of about 9.2 × 10^10 is enough for one market's prices and quantities. Notional values for very large trades could overflow; they return an error instead of a wrong number.
- 8 decimal places cannot represent tokens with 18 decimals, such as most ERC-20 tokens, at full precision. A chain integration needs a scaled unit or a wider type.
