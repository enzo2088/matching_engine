// Package workload generates reproducible order streams for benchmarks.
//
// A stream is a fixed sequence of submit and cancel operations produced from
// a seed. The same seed and Params always give the same stream, so
// benchmark runs are comparable and anyone can regenerate the input.
//
// IDs follow the sequencer's rule: every operation, submit or cancel, takes
// the next sequence number, and a submit's order ID is its sequence number.
// Operation i (0-based) therefore has seq i+1, and a cancel names the seq of
// an earlier submit.
package workload

import (
	"math/rand"

	"github.com/enzo2088/matching_engine/internal/engine"
	"github.com/enzo2088/matching_engine/internal/fixed"
)

// Op is one operation. Cancel is the ID to cancel; it is zero for submits.
type Op struct {
	Cancel   engine.OrderID
	Side     engine.Side
	Type     engine.OrderType
	TIF      engine.TimeInForce
	Price    fixed.Decimal
	Quantity fixed.Decimal
}

// IsCancel reports whether op is a cancel.
func (op Op) IsCancel() bool { return op.Cancel != 0 }

// Params shapes a stream. Ratios are fractions of all operations; whatever
// remains after cancels, market orders, and aggressive limits is passive
// limit orders.
type Params struct {
	// Warmup passive limit orders placed first, to give the book depth. They
	// are part of the stream; benchmarks usually apply them untimed.
	Warmup int

	CancelRatio     float64 // cancels of recent orders
	MarketRatio     float64 // market orders (IOC)
	AggressiveRatio float64 // limit orders priced through the opposite best

	// Mid is the reference price; Tick is the price step. Passive orders sit
	// 1..MaxDepthTicks ticks from Mid on their own side, skewed toward Mid.
	// Aggressive orders cross Mid by 1..MaxDepthTicks/4 ticks.
	Mid           fixed.Decimal
	Tick          fixed.Decimal
	MaxDepthTicks int

	// Quantities are 1..MaxLots lots of Lot.
	Lot     fixed.Decimal
	MaxLots int

	// CancelWindow is how many of the most recent submits a cancel picks
	// from. Real cancel traffic targets recent orders.
	CancelWindow int
}

// Mixed is the default distribution: a liquid book with steady cancel
// traffic and a minority of orders that take liquidity.
func Mixed() Params {
	return Params{
		Warmup:          2_000,
		CancelRatio:     0.30,
		MarketRatio:     0.05,
		AggressiveRatio: 0.15,
		Mid:             fixed.MustParse("100"),
		Tick:            fixed.MustParse("0.01"),
		MaxDepthTicks:   100,
		Lot:             fixed.MustParse("0.01"),
		MaxLots:         100,
		CancelWindow:    1_000,
	}
}

// Passive has no crossing orders: only resting adds and cancels. It measures
// book maintenance without matching.
func Passive() Params {
	p := Mixed()
	p.CancelRatio, p.MarketRatio, p.AggressiveRatio = 0.45, 0, 0
	return p
}

// Aggressive takes liquidity often, so most submits produce trades.
func Aggressive() Params {
	p := Mixed()
	p.CancelRatio, p.MarketRatio, p.AggressiveRatio = 0.20, 0.10, 0.35
	return p
}

// Generate returns Warmup+n operations from seed.
func Generate(seed int64, n int, p Params) []Op {
	rng := rand.New(rand.NewSource(seed))
	total := p.Warmup + n
	ops := make([]Op, 0, total)
	submits := make([]engine.OrderID, 0, total)

	for i := 0; i < total; i++ {
		seq := engine.OrderID(i + 1)
		r := rng.Float64()
		warm := i < p.Warmup

		switch {
		case !warm && r < p.CancelRatio && len(submits) > 0:
			window := min(p.CancelWindow, len(submits))
			ops = append(ops, Op{Cancel: submits[len(submits)-1-rng.Intn(window)]})
			continue
		case !warm && r < p.CancelRatio+p.MarketRatio:
			ops = append(ops, Op{Side: side(rng), Type: engine.Market, TIF: engine.IOC, Quantity: qty(rng, p)})
		case !warm && r < p.CancelRatio+p.MarketRatio+p.AggressiveRatio:
			s := side(rng)
			// Through the mid toward the other side, so it crosses whenever
			// the other side has depth near the mid.
			ticks := -(1 + rng.Intn(max(1, p.MaxDepthTicks/4)))
			ops = append(ops, Op{Side: s, Type: engine.Limit, TIF: engine.GTC, Price: price(p, s, ticks), Quantity: qty(rng, p)})
		default:
			s := side(rng)
			// Skewed toward the mid: the smaller of two uniform draws.
			ticks := 1 + min(rng.Intn(p.MaxDepthTicks), rng.Intn(p.MaxDepthTicks))
			ops = append(ops, Op{Side: s, Type: engine.Limit, TIF: engine.GTC, Price: price(p, s, ticks), Quantity: qty(rng, p)})
		}
		submits = append(submits, seq)
	}
	return ops
}

func side(rng *rand.Rand) engine.Side {
	if rng.Intn(2) == 0 {
		return engine.Buy
	}
	return engine.Sell
}

// price returns Mid moved ticks away from the mid on side's own side: below
// for bids, above for asks. Negative ticks move toward the other side.
func price(p Params, s engine.Side, ticks int) fixed.Decimal {
	off := fixed.FromRaw(p.Tick.Raw() * int64(ticks))
	if s == engine.Buy {
		off = fixed.FromRaw(-off.Raw())
	}
	// Cannot overflow for the configured ranges: |off| ≤ MaxDepthTicks·Tick.
	v, _ := p.Mid.Add(off)
	return v
}

func qty(rng *rand.Rand, p Params) fixed.Decimal {
	return fixed.FromRaw(p.Lot.Raw() * int64(1+rng.Intn(p.MaxLots)))
}
