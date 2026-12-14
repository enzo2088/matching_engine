package orderbook

import (
	"errors"
	"math/rand"
	"reflect"
	"testing"

	"github.com/enzo2088/matching_engine/internal/engine"
	"github.com/enzo2088/matching_engine/internal/fixed"
)

func limit(t *testing.T, id engine.OrderID, side engine.Side, price, qty string) *engine.Order {
	t.Helper()
	o, err := engine.NewOrder(id, "BTC-USD", side, engine.Limit, fixed.MustParse(price), fixed.MustParse(qty))
	if err != nil {
		t.Fatalf("NewOrder(%d): %v", id, err)
	}
	return o
}

func mustAdd(t *testing.T, b *Book, o *engine.Order) {
	t.Helper()
	if err := b.Add(o); err != nil {
		t.Fatalf("Add(%d): %v", o.ID, err)
	}
	if err := b.Validate(); err != nil {
		t.Fatalf("after Add(%d): %v", o.ID, err)
	}
}

func ids(xs ...engine.OrderID) []engine.OrderID { return xs }

func TestPriceOrdering(t *testing.T) {
	b := New()
	mustAdd(t, b, limit(t, 1, engine.Buy, "100", "1"))
	mustAdd(t, b, limit(t, 2, engine.Buy, "102", "1"))
	mustAdd(t, b, limit(t, 3, engine.Buy, "101", "1"))
	mustAdd(t, b, limit(t, 4, engine.Sell, "105", "1"))
	mustAdd(t, b, limit(t, 5, engine.Sell, "103", "1"))
	mustAdd(t, b, limit(t, 6, engine.Sell, "104", "1"))

	wantBids := []fixed.Decimal{fixed.MustParse("102"), fixed.MustParse("101"), fixed.MustParse("100")}
	wantAsks := []fixed.Decimal{fixed.MustParse("103"), fixed.MustParse("104"), fixed.MustParse("105")}
	if got := b.Prices(engine.Buy); !reflect.DeepEqual(got, wantBids) {
		t.Errorf("bid prices = %v, want %v", got, wantBids)
	}
	if got := b.Prices(engine.Sell); !reflect.DeepEqual(got, wantAsks) {
		t.Errorf("ask prices = %v, want %v", got, wantAsks)
	}
	if p, ok := b.BestPrice(engine.Buy); !ok || p.String() != "102" {
		t.Errorf("best bid = %v,%v; want 102", p, ok)
	}
	if p, ok := b.BestPrice(engine.Sell); !ok || p.String() != "103" {
		t.Errorf("best ask = %v,%v; want 103", p, ok)
	}
}

func TestOrdersInPriority(t *testing.T) {
	b := New()
	mustAdd(t, b, limit(t, 1, engine.Sell, "102", "1"))
	mustAdd(t, b, limit(t, 2, engine.Sell, "101", "1"))
	mustAdd(t, b, limit(t, 3, engine.Sell, "102", "1"))
	mustAdd(t, b, limit(t, 4, engine.Sell, "101", "1"))
	mustAdd(t, b, limit(t, 5, engine.Buy, "100", "1"))

	var got []engine.OrderID
	for o := range b.Orders(engine.Sell) {
		got = append(got, o.ID)
	}
	if want := ids(2, 4, 1, 3); !reflect.DeepEqual(got, want) {
		t.Errorf("ask order = %v, want %v", got, want)
	}

	// Stopping early must not visit further orders.
	got = nil
	for o := range b.Orders(engine.Sell) {
		got = append(got, o.ID)
		if len(got) == 2 {
			break
		}
	}
	if want := ids(2, 4); !reflect.DeepEqual(got, want) {
		t.Errorf("early stop = %v, want %v", got, want)
	}

	for o := range New().Orders(engine.Buy) {
		t.Errorf("empty book yielded order %d", o.ID)
	}
}

func TestFIFOWithinLevel(t *testing.T) {
	b := New()
	for id := engine.OrderID(1); id <= 3; id++ {
		mustAdd(t, b, limit(t, id, engine.Sell, "50", "1"))
	}
	if got := b.OrderIDsAt(engine.Sell, fixed.MustParse("50")); !reflect.DeepEqual(got, ids(1, 2, 3)) {
		t.Fatalf("queue = %v, want [1 2 3]", got)
	}
	if best := b.Best(engine.Sell); best == nil || best.ID != 1 {
		t.Fatalf("Best = %v, want order 1 (oldest)", best)
	}
}

func TestEmptySide(t *testing.T) {
	b := New()
	if b.Best(engine.Buy) != nil || b.Best(engine.Sell) != nil {
		t.Error("Best on empty book should be nil")
	}
	if _, ok := b.BestPrice(engine.Buy); ok {
		t.Error("BestPrice on empty side should report false")
	}
	if b.Len() != 0 {
		t.Errorf("Len = %d, want 0", b.Len())
	}
}

func TestCancel(t *testing.T) {
	tests := []struct {
		name      string
		orders    []engine.OrderID // all at price 10 on the buy side, FIFO
		cancel    engine.OrderID
		wantQueue []engine.OrderID
	}{
		{"head", []engine.OrderID{1, 2, 3}, 1, ids(2, 3)},
		{"middle", []engine.OrderID{1, 2, 3}, 2, ids(1, 3)},
		{"tail", []engine.OrderID{1, 2, 3}, 3, ids(1, 2)},
		{"only order removes level", []engine.OrderID{1}, 1, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := New()
			for _, id := range tc.orders {
				mustAdd(t, b, limit(t, id, engine.Buy, "10", "1"))
			}
			got, err := b.Cancel(tc.cancel)
			if err != nil {
				t.Fatalf("Cancel(%d): %v", tc.cancel, err)
			}
			if got.ID != tc.cancel {
				t.Errorf("Cancel returned order %d, want %d", got.ID, tc.cancel)
			}
			if err := b.Validate(); err != nil {
				t.Fatal(err)
			}
			if q := b.OrderIDsAt(engine.Buy, fixed.MustParse("10")); !reflect.DeepEqual(q, tc.wantQueue) {
				t.Errorf("queue = %v, want %v", q, tc.wantQueue)
			}
			if _, ok := b.Get(tc.cancel); ok {
				t.Errorf("order %d still indexed after cancel", tc.cancel)
			}
		})
	}
}

func TestCancelRemovesEmptyLevel(t *testing.T) {
	b := New()
	mustAdd(t, b, limit(t, 1, engine.Sell, "7", "1"))
	mustAdd(t, b, limit(t, 2, engine.Sell, "8", "1"))
	if _, err := b.Cancel(1); err != nil {
		t.Fatal(err)
	}
	if p := b.Prices(engine.Sell); !reflect.DeepEqual(p, []fixed.Decimal{fixed.MustParse("8")}) {
		t.Errorf("prices = %v, want [8]", p)
	}
}

func TestCancelErrors(t *testing.T) {
	b := New()
	if _, err := b.Cancel(99); !errors.Is(err, ErrOrderNotFound) {
		t.Errorf("cancel unknown: err = %v, want ErrOrderNotFound", err)
	}
	mustAdd(t, b, limit(t, 1, engine.Buy, "1", "1"))
	if _, err := b.Cancel(1); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Cancel(1); !errors.Is(err, ErrOrderNotFound) {
		t.Errorf("cancel twice: err = %v, want ErrOrderNotFound", err)
	}
}

func TestReducePartialAndFull(t *testing.T) {
	b := New()
	mustAdd(t, b, limit(t, 1, engine.Sell, "20", "5"))
	mustAdd(t, b, limit(t, 2, engine.Sell, "20", "3"))

	if err := b.Reduce(1, fixed.MustParse("2")); err != nil {
		t.Fatalf("partial reduce: %v", err)
	}
	o, ok := b.Get(1)
	if !ok || o.Remaining.String() != "3" || o.Quantity.String() != "5" {
		t.Fatalf("after partial: remaining=%v quantity=%v ok=%v", o.Remaining, o.Quantity, ok)
	}
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}

	// Filling the head completely removes it; order 2 becomes the front of the queue.
	if err := b.Reduce(1, fixed.MustParse("3")); err != nil {
		t.Fatalf("full reduce: %v", err)
	}
	if _, ok := b.Get(1); ok {
		t.Error("fully filled order still indexed")
	}
	if best := b.Best(engine.Sell); best == nil || best.ID != 2 {
		t.Errorf("Best after fill = %v, want order 2", best)
	}
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestReduceErrors(t *testing.T) {
	b := New()
	mustAdd(t, b, limit(t, 1, engine.Buy, "1", "2"))

	if err := b.Reduce(9, fixed.MustParse("1")); !errors.Is(err, ErrOrderNotFound) {
		t.Errorf("unknown order: err = %v", err)
	}
	if err := b.Reduce(1, fixed.MustParse("3")); !errors.Is(err, ErrOverfill) {
		t.Errorf("overfill: err = %v, want ErrOverfill", err)
	}
	if err := b.Reduce(1, fixed.Zero); !errors.Is(err, engine.ErrInvalidQuantity) {
		t.Errorf("zero qty: err = %v, want ErrInvalidQuantity", err)
	}
	// A rejected reduce must not change the order.
	if o, _ := b.Get(1); o.Remaining.String() != "2" {
		t.Errorf("remaining changed by rejected reduce: %v", o.Remaining)
	}
}

func TestAddRejects(t *testing.T) {
	b := New()
	market, err := engine.NewOrder(1, "BTC-USD", engine.Buy, engine.Market, fixed.Zero, fixed.MustParse("1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Add(market); !errors.Is(err, ErrNotRestable) {
		t.Errorf("market order: err = %v, want ErrNotRestable", err)
	}
	if err := b.Add(nil); !errors.Is(err, ErrNotRestable) {
		t.Errorf("nil order: err = %v, want ErrNotRestable", err)
	}

	mustAdd(t, b, limit(t, 2, engine.Buy, "1", "1"))
	if err := b.Add(limit(t, 2, engine.Sell, "5", "1")); !errors.Is(err, ErrDuplicateOrder) {
		t.Errorf("duplicate id: err = %v, want ErrDuplicateOrder", err)
	}
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}
}

// TestRandomOperationsKeepInvariants applies a fixed-seed sequence of adds,
// cancels, and reduces, and checks the book's invariants after every step.
// Fixed seeds keep the run reproducible; the engine itself uses no randomness.
func TestRandomOperationsKeepInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	b := New()
	var nextID engine.OrderID = 1
	var live []engine.OrderID

	for step := 0; step < 5000; step++ {
		switch op := rng.Intn(10); {
		case op < 6 || len(live) == 0: // add
			side := engine.Buy
			if rng.Intn(2) == 0 {
				side = engine.Sell
			}
			price, _ := fixed.FromInt(int64(90 + rng.Intn(20)))
			qty, _ := fixed.FromInt(int64(1 + rng.Intn(9)))
			o, err := engine.NewOrder(nextID, "BTC-USD", side, engine.Limit, price, qty)
			if err != nil {
				t.Fatal(err)
			}
			if err := b.Add(o); err != nil {
				t.Fatalf("step %d add: %v", step, err)
			}
			live = append(live, nextID)
			nextID++
		case op < 8: // cancel
			i := rng.Intn(len(live))
			if _, err := b.Cancel(live[i]); err != nil {
				t.Fatalf("step %d cancel: %v", step, err)
			}
			live = append(live[:i], live[i+1:]...)
		default: // partial reduce, removing the order when it is fully filled
			i := rng.Intn(len(live))
			o, ok := b.Get(live[i])
			if !ok {
				t.Fatalf("step %d: live order %d missing", step, live[i])
			}
			qty := o.Remaining // full fill by default
			if o.Remaining.Cmp(fixed.One) > 0 && rng.Intn(2) == 0 {
				qty, _ = o.Remaining.Sub(fixed.One) // partial: leave exactly one unit
			}
			if err := b.Reduce(live[i], qty); err != nil {
				t.Fatalf("step %d reduce: %v", step, err)
			}
			if _, still := b.Get(live[i]); !still {
				live = append(live[:i], live[i+1:]...)
			}
		}
		if err := b.Validate(); err != nil {
			t.Fatalf("step %d: %v", step, err)
		}
		if b.Len() != len(live) {
			t.Fatalf("step %d: Len = %d, tracked live = %d", step, b.Len(), len(live))
		}
	}
}
