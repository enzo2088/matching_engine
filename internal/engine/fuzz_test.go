package engine_test

import (
	"errors"
	"math/rand"
	"reflect"
	"testing"

	"github.com/enzo2088/matching_engine/internal/engine"
	"github.com/enzo2088/matching_engine/internal/fixed"
	"github.com/enzo2088/matching_engine/internal/orderbook"
)

// opSize is the number of fuzz bytes one operation consumes.
const opSize = 4

// maxFuzzOps caps the operations one fuzz input runs.
const maxFuzzOps = 512

// ledger tracks where every unit of submitted quantity went. Each trade
// consumes its quantity from two orders, so after every step:
//
//	submitted == resting + cancelled + discarded + 2*traded
type ledger struct {
	submitted, cancelled, discarded, traded fixed.Decimal
}

func (l *ledger) add(field *fixed.Decimal, d fixed.Decimal, t *testing.T) {
	t.Helper()
	sum, err := field.Add(d)
	if err != nil {
		t.Fatalf("ledger overflow: %v", err)
	}
	*field = sum
}

// runOps decodes data into submit and cancel commands, applies them to a fresh
// matcher, and checks the matching invariants after every command. Each op is
// 4 bytes: kind, side, price, quantity. Inputs are kept small so a fuzz run
// explores many crossing and cancelling sequences rather than huge numbers.
func runOps(t *testing.T, data []byte) {
	b := orderbook.New()
	m := engine.NewMatcher(b)
	var l ledger
	var nextID engine.OrderID
	var lastTradeID engine.TradeID

	for i := 0; i+opSize <= len(data); i += opSize {
		kind, sideB, priceB, qtyB := data[i], data[i+1], data[i+2], data[i+3]
		seq := uint64(i/opSize + 1)

		if kind%4 == 0 && nextID > 0 {
			// Cancel: target any ID issued so far, resting or not.
			id := engine.OrderID((uint64(priceB)<<8|uint64(qtyB))%uint64(nextID) + 1)
			_, wasResting := b.Get(id)
			o, err := m.Cancel(id)
			switch {
			case wasResting && err != nil:
				t.Fatalf("seq %d: Cancel(%d) of resting order: %v", seq, id, err)
			case !wasResting && !errors.Is(err, engine.ErrOrderNotResting):
				t.Fatalf("seq %d: Cancel(%d) of non-resting order: err = %v", seq, id, err)
			case err == nil:
				if _, still := b.Get(id); still {
					t.Fatalf("seq %d: order %d still resting after cancel", seq, id)
				}
				l.add(&l.cancelled, o.Remaining, t)
			}
		} else {
			nextID++
			side := buy
			if sideB%2 == 1 {
				side = sell
			}
			// sideB's upper bits pick the time in force.
			typ, price := engine.Limit, fixed.FromRaw(int64(90+priceB%20)*1e8)
			tif := []engine.TimeInForce{engine.GTC, engine.IOC, engine.FOK, engine.PostOnly}[sideB>>1%4]
			if kind%4 == 1 {
				typ, price = engine.Market, fixed.Zero
				tif = []engine.TimeInForce{engine.IOC, engine.FOK}[sideB>>1%2]
			}
			qty := fixed.FromRaw(int64(qtyB%16+1) * 25_000_000) // 0.25 .. 4.00
			o, err := engine.NewOrderTIF(nextID, market, side, typ, tif, price, qty)
			if err != nil {
				t.Fatalf("seq %d: NewOrderTIF: %v", seq, err)
			}
			before := snapshot(b)
			trades, err := m.Submit(o, seq)
			switch {
			case err == nil:
			case tif == engine.FOK && errors.Is(err, engine.ErrFOKNotFillable),
				tif == engine.PostOnly && errors.Is(err, engine.ErrPostOnlyWouldTrade):
				// A rejection must leave no trace: no trades, no book change.
				if len(trades) != 0 || !o.Remaining.Equal(qty) {
					t.Fatalf("seq %d: rejected %s order %d traded", seq, tif, o.ID)
				}
				if !reflect.DeepEqual(before, snapshot(b)) {
					t.Fatalf("seq %d: rejected %s order %d changed the book", seq, tif, o.ID)
				}
				continue // the book is unchanged, so the checks below already hold
			default:
				t.Fatalf("seq %d: Submit(%d, %s): %v", seq, o.ID, tif, err)
			}
			l.add(&l.submitted, qty, t)
			checkConservation(t, o, trades)
			for _, tr := range trades {
				if tr.ID != lastTradeID+1 {
					t.Fatalf("seq %d: trade ID %d after %d", seq, tr.ID, lastTradeID)
				}
				lastTradeID = tr.ID
				if !tr.Quantity.IsPositive() {
					t.Fatalf("seq %d: trade with quantity %s", seq, tr.Quantity)
				}
				if typ == engine.Limit {
					if (side == buy && price.LessThan(tr.Price)) || (side == sell && tr.Price.LessThan(price)) {
						t.Fatalf("seq %d: %s limit %s traded at %s", seq, side, price, tr.Price)
					}
				}
				l.add(&l.traded, tr.Quantity, t)
			}
			_, resting := b.Get(o.ID)
			switch tif {
			case engine.GTC:
				if resting != o.Remaining.IsPositive() {
					t.Fatalf("seq %d: GTC order %d remaining %s, resting %v", seq, o.ID, o.Remaining, resting)
				}
			case engine.IOC:
				if resting {
					t.Fatalf("seq %d: IOC order %d rests on the book", seq, o.ID)
				}
				l.add(&l.discarded, o.Remaining, t)
			case engine.FOK:
				if resting || !o.Remaining.IsZero() {
					t.Fatalf("seq %d: accepted FOK order %d left remaining %s", seq, o.ID, o.Remaining)
				}
			case engine.PostOnly:
				if len(trades) != 0 || !resting || !o.Remaining.Equal(qty) {
					t.Fatalf("seq %d: post-only order %d took liquidity or did not rest whole", seq, o.ID)
				}
			}
		}

		if err := b.Validate(); err != nil {
			t.Fatalf("seq %d: %v", seq, err)
		}
		bid, hasBid := b.BestPrice(buy)
		ask, hasAsk := b.BestPrice(sell)
		if hasBid && hasAsk && !bid.LessThan(ask) {
			t.Fatalf("seq %d: crossed book, bid %s >= ask %s", seq, bid, ask)
		}
		checkLedger(t, b, &l, seq)
	}
}

func checkLedger(t *testing.T, b *orderbook.Book, l *ledger, seq uint64) {
	t.Helper()
	resting := fixed.Zero
	for _, side := range []engine.Side{buy, sell} {
		for _, p := range b.Prices(side) {
			for _, id := range b.OrderIDsAt(side, p) {
				o, _ := b.Get(id)
				resting = mustAdd(t, resting, o.Remaining)
			}
		}
	}
	got := mustAdd(t, mustAdd(t, mustAdd(t, resting, l.cancelled), l.discarded), mustAdd(t, l.traded, l.traded))
	if !got.Equal(l.submitted) {
		t.Fatalf("seq %d: quantity not conserved: submitted %s, resting %s + cancelled %s + discarded %s + 2*traded %s = %s",
			seq, l.submitted, resting, l.cancelled, l.discarded, l.traded, got)
	}
}

func mustAdd(t *testing.T, a, b fixed.Decimal) fixed.Decimal {
	t.Helper()
	s, err := a.Add(b)
	if err != nil {
		t.Fatalf("overflow: %v", err)
	}
	return s
}

func FuzzMatcher(f *testing.F) {
	f.Add([]byte{})
	// limit sell 100, limit buy 100 (cross), cancel the first.
	f.Add([]byte{2, 1, 10, 3, 2, 0, 10, 3, 0, 0, 0, 0})
	// two bids, a market sell that sweeps, a cancel of a filled order.
	f.Add([]byte{2, 0, 5, 7, 2, 0, 6, 7, 1, 1, 0, 15, 0, 0, 0, 1})
	f.Fuzz(func(t *testing.T, data []byte) {
		// The invariant checks walk the whole book after every op, so cost is
		// quadratic in input length. Long sequences are covered by
		// TestRandomOpsKeepInvariants; keep fuzz inputs short and fast.
		if len(data) > maxFuzzOps*opSize {
			data = data[:maxFuzzOps*opSize]
		}
		runOps(t, data)
	})
}

// TestRandomOpsKeepInvariants runs the fuzz harness on long pseudo-random
// inputs from fixed seeds, so plain `go test` exercises cancels mixed with
// matching at a depth the seed corpus does not reach.
func TestRandomOpsKeepInvariants(t *testing.T) {
	for _, seed := range []int64{1, 2, 3} {
		data := make([]byte, 4000*opSize)
		rand.New(rand.NewSource(seed)).Read(data)
		runOps(t, data)
	}
}
