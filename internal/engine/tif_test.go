package engine_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/enzo2088/matching_engine/internal/engine"
	"github.com/enzo2088/matching_engine/internal/fixed"
	"github.com/enzo2088/matching_engine/internal/orderbook"
)

func (s spec) with(tif engine.TimeInForce) spec { s.tif = tif; return s }

func TestTimeInForce(t *testing.T) {
	// The same book for every case:
	//   asks: 100 x2 (id 1), 101 x3 (id 2)
	//   bids:  99 x1 (id 3)
	book := []spec{lim(1, sell, "100", "2"), lim(2, sell, "101", "3"), lim(3, buy, "99", "1")}
	initial := map[engine.OrderID]string{1: "2", 2: "3", 3: "1"}

	tests := []struct {
		name    string
		taker   spec
		wantErr error
		want    []wantTrade
		// wantRemaining is the taker's Remaining after Submit: for IOC, the
		// discarded quantity; for a resting order, what rests.
		wantRemaining string
		book          map[engine.OrderID]string
	}{
		// GTC: the remainder rests.
		{
			name:          "GTC remainder rests",
			taker:         lim(10, buy, "100", "5").with(engine.GTC),
			want:          []wantTrade{{1, "100", "2"}},
			wantRemaining: "3",
			book:          map[engine.OrderID]string{2: "3", 3: "1", 10: "3"},
		},

		// IOC: fill what is available, discard the rest.
		{
			name:          "IOC partial fill discards remainder",
			taker:         lim(10, buy, "100", "5").with(engine.IOC),
			want:          []wantTrade{{1, "100", "2"}},
			wantRemaining: "3",
			book:          map[engine.OrderID]string{2: "3", 3: "1"},
		},
		{
			name:          "IOC full fill across levels",
			taker:         lim(10, buy, "101", "4").with(engine.IOC),
			want:          []wantTrade{{1, "100", "2"}, {2, "101", "2"}},
			wantRemaining: "0",
			book:          map[engine.OrderID]string{2: "1", 3: "1"},
		},
		{
			name:          "IOC that does not cross is discarded whole",
			taker:         lim(10, buy, "99.5", "1").with(engine.IOC),
			want:          nil,
			wantRemaining: "1",
			book:          initial,
		},

		// FOK: everything or nothing.
		{
			name:          "FOK fills exactly the available quantity",
			taker:         lim(10, buy, "101", "5").with(engine.FOK),
			want:          []wantTrade{{1, "100", "2"}, {2, "101", "3"}},
			wantRemaining: "0",
			book:          map[engine.OrderID]string{3: "1"},
		},
		{
			name:          "FOK fills within one level",
			taker:         lim(10, buy, "100", "2").with(engine.FOK),
			want:          []wantTrade{{1, "100", "2"}},
			wantRemaining: "0",
			book:          map[engine.OrderID]string{2: "3", 3: "1"},
		},
		{
			name:          "FOK rejected: enough liquidity exists but not within the limit",
			taker:         lim(10, buy, "100", "5").with(engine.FOK),
			wantErr:       engine.ErrFOKNotFillable,
			wantRemaining: "5",
			book:          initial,
		},
		{
			name:          "FOK rejected: short by one unit",
			taker:         lim(10, buy, "101", "5.00000001").with(engine.FOK),
			wantErr:       engine.ErrFOKNotFillable,
			wantRemaining: "5.00000001",
			book:          initial,
		},
		{
			name:          "FOK rejected: limit does not cross",
			taker:         lim(10, sell, "100", "1").with(engine.FOK),
			wantErr:       engine.ErrFOKNotFillable,
			wantRemaining: "1",
			book:          initial,
		},
		{
			name:          "market FOK fills at any price",
			taker:         mkt(10, buy, "5").with(engine.FOK),
			want:          []wantTrade{{1, "100", "2"}, {2, "101", "3"}},
			wantRemaining: "0",
			book:          map[engine.OrderID]string{3: "1"},
		},
		{
			name:          "market FOK rejected when the book is too thin",
			taker:         mkt(10, sell, "2").with(engine.FOK),
			wantErr:       engine.ErrFOKNotFillable,
			wantRemaining: "2",
			book:          initial,
		},

		// PostOnly: rest whole as maker, or reject.
		{
			name:          "post-only buy below best ask rests",
			taker:         lim(10, buy, "99.99", "1").with(engine.PostOnly),
			wantRemaining: "1",
			book:          map[engine.OrderID]string{1: "2", 2: "3", 3: "1", 10: "1"},
		},
		{
			name:          "post-only buy at best ask is rejected",
			taker:         lim(10, buy, "100", "1").with(engine.PostOnly),
			wantErr:       engine.ErrPostOnlyWouldTrade,
			wantRemaining: "1",
			book:          initial,
		},
		{
			name:          "post-only buy through the ask is rejected",
			taker:         lim(10, buy, "150", "1").with(engine.PostOnly),
			wantErr:       engine.ErrPostOnlyWouldTrade,
			wantRemaining: "1",
			book:          initial,
		},
		{
			name:          "post-only sell at best bid is rejected",
			taker:         lim(10, sell, "99", "1").with(engine.PostOnly),
			wantErr:       engine.ErrPostOnlyWouldTrade,
			wantRemaining: "1",
			book:          initial,
		},
		{
			name:          "post-only sell above best bid rests",
			taker:         lim(10, sell, "99.5", "1").with(engine.PostOnly),
			wantRemaining: "1",
			book:          map[engine.OrderID]string{1: "2", 2: "3", 3: "1", 10: "1"},
		},
	}

	const seq = 7
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := orderbook.New()
			for _, s := range book {
				if err := b.Add(s.build(t)); err != nil {
					t.Fatal(err)
				}
			}
			before := snapshot(b)
			taker := tt.taker.build(t)

			trades, err := engine.NewMatcher(b).Submit(taker, seq)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			checkTrades(t, trades, tt.want)
			if !taker.Remaining.Equal(fixed.MustParse(tt.wantRemaining)) {
				t.Errorf("taker remaining = %s, want %s", taker.Remaining, tt.wantRemaining)
			}
			if tt.wantErr != nil {
				if taker.Seq != 0 {
					t.Errorf("rejected taker got seq %d", taker.Seq)
				}
				if after := snapshot(b); !reflect.DeepEqual(before, after) {
					t.Errorf("rejected order changed the book")
				}
			}
			checkConservation(t, taker, trades)
			checkBook(t, b, tt.book)
		})
	}
}

// TestPostOnlyOnEmptySide checks that post-only orders rest when there is
// nothing to cross, even at an aggressive price.
func TestPostOnlyOnEmptySide(t *testing.T) {
	b := orderbook.New()
	m := engine.NewMatcher(b)
	if _, err := m.Submit(lim(1, buy, "1000000", "1").with(engine.PostOnly).build(t), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Submit(lim(2, sell, "0.00000001", "1").with(engine.PostOnly).build(t), 2); !errors.Is(err, engine.ErrPostOnlyWouldTrade) {
		t.Fatalf("sell through the resting bid: err = %v, want %v", err, engine.ErrPostOnlyWouldTrade)
	}
	checkBook(t, b, map[engine.OrderID]string{1: "1"})
}

// TestFOKDeepBookDoesNotOverflow checks that the FOK pre-check does not sum
// resting liquidity into an overflowing total.
func TestFOKDeepBookDoesNotOverflow(t *testing.T) {
	b := orderbook.New()
	m := engine.NewMatcher(b)
	// Two asks whose sum exceeds the largest Decimal.
	run(t, m, []step{
		submitStep(lim(1, sell, "1", maxDecimal)),
		submitStep(lim(2, sell, "1", maxDecimal)),
	})
	trades := run(t, m, []step{submitStep(lim(10, buy, "1", maxDecimal).with(engine.FOK))})
	checkTrades(t, trades, []wantTrade{{1, "1", maxDecimal}})
	checkBook(t, b, map[engine.OrderID]string{2: maxDecimal})
}

func TestSubmitRejectsInvalidTIF(t *testing.T) {
	tests := []struct {
		name string
		typ  engine.OrderType
		tif  engine.TimeInForce
		want error
	}{
		{"zero", engine.Limit, 0, engine.ErrInvalidTIF},
		{"unknown", engine.Limit, 99, engine.ErrInvalidTIF},
		{"market GTC", engine.Market, engine.GTC, engine.ErrMarketTIF},
		{"market post-only", engine.Market, engine.PostOnly, engine.ErrMarketTIF},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := lim(10, buy, "100", "1")
			if tt.typ == engine.Market {
				s = mkt(10, buy, "1")
			}
			o := s.build(t)
			o.TIF = tt.tif // bypass NewOrderTIF to reach Submit's own check
			b := orderbook.New()
			if err := b.Add(lim(1, sell, "100", "1").build(t)); err != nil {
				t.Fatal(err)
			}
			trades, err := engine.NewMatcher(b).Submit(o, 1)
			if !errors.Is(err, tt.want) || len(trades) != 0 {
				t.Fatalf("Submit = %d trades, %v; want 0, %v", len(trades), err, tt.want)
			}
			checkBook(t, b, map[engine.OrderID]string{1: "1"})
		})
	}
}
