package engine_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/enzo2088/matching_engine/internal/engine"
	"github.com/enzo2088/matching_engine/internal/fixed"
	"github.com/enzo2088/matching_engine/internal/orderbook"
)

// step is one command in a scenario: either a submit or a cancel.
type step struct {
	submit *spec
	cancel engine.OrderID
}

func submitStep(s spec) step            { return step{submit: &s} }
func cancelStep(id engine.OrderID) step { return step{cancel: id} }

// run applies steps in order with seq 1, 2, ... and fails on any error.
// It returns every trade produced.
func run(t *testing.T, m *engine.Matcher, steps []step) []engine.Trade {
	t.Helper()
	var all []engine.Trade
	for i, st := range steps {
		seq := uint64(i + 1)
		if st.submit != nil {
			o := st.submit.build(t)
			trades, err := m.Submit(o, seq)
			if err != nil {
				t.Fatalf("step %d: Submit(%d): %v", seq, o.ID, err)
			}
			checkConservation(t, o, trades)
			all = append(all, trades...)
			continue
		}
		if _, err := m.Cancel(st.cancel); err != nil {
			t.Fatalf("step %d: Cancel(%d): %v", seq, st.cancel, err)
		}
	}
	return all
}

func TestCancel(t *testing.T) {
	tests := []struct {
		name  string
		steps []step
		// cancel is the order to cancel after steps; wantRemaining is the
		// quantity Cancel must report as cancelled.
		cancel        engine.OrderID
		wantRemaining string
		wantFilled    string
		book          map[engine.OrderID]string
	}{
		{
			name:          "untouched resting order",
			steps:         []step{submitStep(lim(1, buy, "100", "2"))},
			cancel:        1,
			wantRemaining: "2",
			wantFilled:    "0",
			book:          map[engine.OrderID]string{},
		},
		{
			name: "partially filled maker",
			steps: []step{
				submitStep(lim(1, sell, "100", "5")),
				submitStep(lim(2, buy, "100", "2")),
			},
			cancel:        1,
			wantRemaining: "3",
			wantFilled:    "2",
			book:          map[engine.OrderID]string{},
		},
		{
			name: "partially filled taker that rested",
			steps: []step{
				submitStep(lim(1, sell, "100", "1")),
				submitStep(lim(2, buy, "101", "4")),
			},
			cancel:        2,
			wantRemaining: "3",
			wantFilled:    "1",
			book:          map[engine.OrderID]string{},
		},
		{
			name: "one of several at the same level",
			steps: []step{
				submitStep(lim(1, buy, "100", "1")),
				submitStep(lim(2, buy, "100", "1")),
				submitStep(lim(3, buy, "99", "1")),
			},
			cancel:        2,
			wantRemaining: "1",
			wantFilled:    "0",
			book:          map[engine.OrderID]string{1: "1", 3: "1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := orderbook.New()
			m := engine.NewMatcher(b)
			run(t, m, tt.steps)

			o, err := m.Cancel(tt.cancel)
			if err != nil {
				t.Fatalf("Cancel(%d): %v", tt.cancel, err)
			}
			if o.ID != tt.cancel {
				t.Errorf("Cancel returned order %d, want %d", o.ID, tt.cancel)
			}
			if !o.Remaining.Equal(fixed.MustParse(tt.wantRemaining)) {
				t.Errorf("cancelled remaining = %s, want %s", o.Remaining, tt.wantRemaining)
			}
			if !o.Filled().Equal(fixed.MustParse(tt.wantFilled)) {
				t.Errorf("filled = %s, want %s", o.Filled(), tt.wantFilled)
			}
			checkBook(t, b, tt.book)
		})
	}
}

func TestCancelNotResting(t *testing.T) {
	tests := []struct {
		name   string
		steps  []step
		cancel engine.OrderID
	}{
		{"unknown id", nil, 99},
		{"unknown id on non-empty book", []step{submitStep(lim(1, buy, "100", "1"))}, 99},
		{
			name:   "already cancelled",
			steps:  []step{submitStep(lim(1, buy, "100", "1")), cancelStep(1)},
			cancel: 1,
		},
		{
			name:   "fully filled maker",
			steps:  []step{submitStep(lim(1, sell, "100", "1")), submitStep(lim(2, buy, "100", "1"))},
			cancel: 1,
		},
		{
			name:   "fully filled taker",
			steps:  []step{submitStep(lim(1, sell, "100", "1")), submitStep(lim(2, buy, "100", "1"))},
			cancel: 2,
		},
		{
			name:   "market order with discarded remainder",
			steps:  []step{submitStep(lim(1, sell, "100", "1")), submitStep(mkt(2, buy, "5"))},
			cancel: 2,
		},
		{
			name:   "market order on empty book",
			steps:  []step{submitStep(mkt(1, buy, "1"))},
			cancel: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := orderbook.New()
			m := engine.NewMatcher(b)
			run(t, m, tt.steps)
			before := snapshot(b)

			o, err := m.Cancel(tt.cancel)
			if !errors.Is(err, engine.ErrOrderNotResting) {
				t.Fatalf("Cancel(%d) error = %v, want %v", tt.cancel, err, engine.ErrOrderNotResting)
			}
			if o != nil {
				t.Errorf("Cancel returned order %+v on error", o)
			}
			if err := b.Validate(); err != nil {
				t.Fatal(err)
			}
			if after := snapshot(b); !reflect.DeepEqual(before, after) {
				t.Errorf("failed cancel changed the book:\nbefore %v\nafter  %v", before, after)
			}
		})
	}
}

// TestCancelChangesWhoMatchesNext checks that cancel interacts correctly with
// price-time priority: the next taker matches the order that is now first.
func TestCancelChangesWhoMatchesNext(t *testing.T) {
	tests := []struct {
		name  string
		steps []step
		want  []wantTrade // trades of the final step
		book  map[engine.OrderID]string
	}{
		{
			name: "cancel head of level: next in FIFO matches",
			steps: []step{
				submitStep(lim(1, sell, "100", "1")),
				submitStep(lim(2, sell, "100", "1")),
				cancelStep(1),
				submitStep(lim(10, buy, "100", "1")),
			},
			want: []wantTrade{{2, "100", "1"}},
			book: map[engine.OrderID]string{},
		},
		{
			name: "cancel only order at best price: next level matches",
			steps: []step{
				submitStep(lim(1, sell, "100", "1")),
				submitStep(lim(2, sell, "101", "1")),
				cancelStep(1),
				submitStep(mkt(10, buy, "1")),
			},
			want: []wantTrade{{2, "101", "1"}},
			book: map[engine.OrderID]string{},
		},
		{
			name: "cancel best price: limit no longer crosses and rests",
			steps: []step{
				submitStep(lim(1, sell, "100", "1")),
				submitStep(lim(2, sell, "102", "1")),
				cancelStep(1),
				submitStep(lim(10, buy, "101", "1")),
			},
			want: nil,
			book: map[engine.OrderID]string{2: "1", 10: "1"},
		},
		{
			name: "cancel last order: market finds no liquidity",
			steps: []step{
				submitStep(lim(1, buy, "100", "1")),
				cancelStep(1),
				submitStep(mkt(10, sell, "1")),
			},
			want: nil,
			book: map[engine.OrderID]string{},
		},
		{
			name: "cancelled id can be reused once it is off the book",
			steps: []step{
				submitStep(lim(1, buy, "100", "1")),
				cancelStep(1),
				submitStep(lim(1, buy, "100", "2")),
			},
			want: nil,
			book: map[engine.OrderID]string{1: "2"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := orderbook.New()
			m := engine.NewMatcher(b)
			last := len(tt.steps) - 1
			run(t, m, tt.steps[:last])
			trades := run(t, m, tt.steps[last:])
			checkTrades(t, trades, tt.want)
			checkBook(t, b, tt.book)
		})
	}
}

// TestPartialFills covers partial fills on both sides over several submits.
func TestPartialFills(t *testing.T) {
	tests := []struct {
		name  string
		steps []step
		want  []wantTrade // every trade across all steps
		book  map[engine.OrderID]string
	}{
		{
			name: "maker consumed by several takers keeps its place",
			steps: []step{
				submitStep(lim(1, sell, "100", "3")),
				submitStep(lim(2, sell, "100", "3")),
				submitStep(lim(10, buy, "100", "1")),
				submitStep(lim(11, buy, "100", "1")),
				submitStep(lim(12, buy, "100", "2")),
			},
			want: []wantTrade{{1, "100", "1"}, {1, "100", "1"}, {1, "100", "1"}, {2, "100", "1"}},
			book: map[engine.OrderID]string{2: "2"},
		},
		{
			name: "taker partially fills several makers in one level",
			steps: []step{
				submitStep(lim(1, buy, "50", "1")),
				submitStep(lim(2, buy, "50", "1")),
				submitStep(lim(3, buy, "50", "1")),
				submitStep(lim(10, sell, "50", "2.5")),
			},
			want: []wantTrade{{1, "50", "1"}, {2, "50", "1"}, {3, "50", "0.5"}},
			book: map[engine.OrderID]string{3: "0.5"},
		},
		{
			name: "rested partial taker later becomes a maker",
			steps: []step{
				submitStep(lim(1, sell, "100", "1")),
				submitStep(lim(10, buy, "100", "3")), // fills 1, rests 2
				submitStep(mkt(20, sell, "1.5")),     // hits the rested remainder
			},
			want: []wantTrade{{1, "100", "1"}, {10, "100", "1.5"}},
			book: map[engine.OrderID]string{10: "0.5"},
		},
		{
			name: "smallest quantity step",
			steps: []step{
				submitStep(lim(1, sell, "100", "0.00000002")),
				submitStep(lim(10, buy, "100", "0.00000001")),
			},
			want: []wantTrade{{1, "100", "0.00000001"}},
			book: map[engine.OrderID]string{1: "0.00000001"},
		},
		{
			name: "smallest price step",
			steps: []step{
				submitStep(lim(1, sell, "0.00000001", "1")),
				submitStep(lim(10, buy, "0.00000001", "1")),
			},
			want: []wantTrade{{1, "0.00000001", "1"}},
			book: map[engine.OrderID]string{},
		},
		{
			name: "largest representable quantity",
			steps: []step{
				submitStep(lim(1, sell, "1", maxDecimal)),
				submitStep(lim(10, buy, "1", "1")),
				submitStep(lim(11, buy, "1", "92233720367.54775807")),
			},
			want: []wantTrade{{1, "1", "1"}, {1, "1", "92233720367.54775807"}},
			book: map[engine.OrderID]string{},
		},
		{
			name: "prices one tick apart do not cross",
			steps: []step{
				submitStep(lim(1, sell, "100.00000001", "1")),
				submitStep(lim(10, buy, "100", "1")),
			},
			want: nil,
			book: map[engine.OrderID]string{1: "1", 10: "1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := orderbook.New()
			trades := run(t, engine.NewMatcher(b), tt.steps)
			checkTrades(t, trades, tt.want)
			checkBook(t, b, tt.book)
		})
	}
}

// maxDecimal is the largest fixed.Decimal: math.MaxInt64 with 8 fractional digits.
const maxDecimal = "92233720368.54775807"

func checkTrades(t *testing.T, got []engine.Trade, want []wantTrade) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d trades, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		g := got[i]
		if g.MakerOrderID != w.maker || !g.Price.Equal(fixed.MustParse(w.price)) || !g.Quantity.Equal(fixed.MustParse(w.qty)) {
			t.Errorf("trade %d = maker %d price %s qty %s, want maker %d price %s qty %s",
				i, g.MakerOrderID, g.Price, g.Quantity, w.maker, w.price, w.qty)
		}
	}
}

// bookState is a comparable dump of a book: per side, each level's price and
// its FIFO of (id, remaining).
type bookState [2][]levelState

type levelState struct {
	Price  fixed.Decimal
	Orders []restingState
}

type restingState struct {
	ID        engine.OrderID
	Remaining fixed.Decimal
}

func snapshot(b *orderbook.Book) bookState {
	var s bookState
	for i, side := range []engine.Side{buy, sell} {
		for _, p := range b.Prices(side) {
			l := levelState{Price: p}
			for _, id := range b.OrderIDsAt(side, p) {
				o, _ := b.Get(id)
				l.Orders = append(l.Orders, restingState{id, o.Remaining})
			}
			s[i] = append(s[i], l)
		}
	}
	return s
}
