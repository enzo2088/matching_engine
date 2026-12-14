package engine_test

import (
	"errors"
	"math/rand"
	"reflect"
	"strconv"
	"testing"

	"github.com/enzo2088/matching_engine/internal/engine"
	"github.com/enzo2088/matching_engine/internal/fixed"
	"github.com/enzo2088/matching_engine/internal/orderbook"
)

const market = "BTC-USD"

// spec describes an order in a test table. price is ignored for market orders.
type spec struct {
	id    engine.OrderID
	side  engine.Side
	typ   engine.OrderType
	price string
	qty   string
	tif   engine.TimeInForce // zero means the default for typ
}

func (s spec) build(t *testing.T) *engine.Order {
	t.Helper()
	price := fixed.Zero
	if s.typ == engine.Limit {
		price = fixed.MustParse(s.price)
	}
	tif := s.tif
	if tif == 0 {
		tif = engine.DefaultTIF(s.typ)
	}
	o, err := engine.NewOrderTIF(s.id, market, s.side, s.typ, tif, price, fixed.MustParse(s.qty))
	if err != nil {
		t.Fatalf("NewOrder(%d): %v", s.id, err)
	}
	return o
}

func lim(id engine.OrderID, side engine.Side, price, qty string) spec {
	return spec{id: id, side: side, typ: engine.Limit, price: price, qty: qty}
}

func mkt(id engine.OrderID, side engine.Side, qty string) spec {
	return spec{id: id, side: side, typ: engine.Market, qty: qty}
}

type wantTrade struct {
	maker engine.OrderID
	price string
	qty   string
}

const (
	buy  = engine.Buy
	sell = engine.Sell
)

func TestSubmit(t *testing.T) {
	tests := []struct {
		name    string
		resting []spec
		taker   spec
		want    []wantTrade
		// book is every order resting after Submit, with its remaining quantity.
		book map[engine.OrderID]string
	}{
		{
			name:    "price priority: best ask first",
			resting: []spec{lim(1, sell, "105", "1"), lim(2, sell, "103", "1")},
			taker:   lim(10, buy, "105", "1.5"),
			want:    []wantTrade{{2, "103", "1"}, {1, "105", "0.5"}},
			book:    map[engine.OrderID]string{1: "0.5"},
		},
		{
			name:    "price priority: best bid first",
			resting: []spec{lim(1, buy, "97", "1"), lim(2, buy, "99", "1")},
			taker:   lim(10, sell, "97", "2"),
			want:    []wantTrade{{2, "99", "1"}, {1, "97", "1"}},
			book:    map[engine.OrderID]string{},
		},
		{
			name:    "time priority within a level",
			resting: []spec{lim(1, sell, "103", "1"), lim(2, sell, "103", "1")},
			taker:   lim(10, buy, "103", "1"),
			want:    []wantTrade{{1, "103", "1"}},
			book:    map[engine.OrderID]string{2: "1"},
		},
		{
			name:    "trade executes at maker price",
			resting: []spec{lim(1, sell, "100", "1")},
			taker:   lim(10, buy, "110", "1"),
			want:    []wantTrade{{1, "100", "1"}},
			book:    map[engine.OrderID]string{},
		},
		{
			name:    "limit crosses at equal price",
			resting: []spec{lim(1, sell, "105", "1")},
			taker:   lim(10, buy, "105", "1"),
			want:    []wantTrade{{1, "105", "1"}},
			book:    map[engine.OrderID]string{},
		},
		{
			name:    "limit that does not cross rests",
			resting: []spec{lim(1, sell, "105", "1")},
			taker:   lim(10, buy, "104", "1"),
			want:    nil,
			book:    map[engine.OrderID]string{1: "1", 10: "1"},
		},
		{
			name:    "limit on empty book rests",
			resting: nil,
			taker:   lim(10, sell, "100", "2"),
			want:    nil,
			book:    map[engine.OrderID]string{10: "2"},
		},
		{
			name:    "maker partial fill keeps its place",
			resting: []spec{lim(1, sell, "100", "3"), lim(2, sell, "100", "1")},
			taker:   lim(10, buy, "100", "1"),
			want:    []wantTrade{{1, "100", "1"}},
			book:    map[engine.OrderID]string{1: "2", 2: "1"},
		},
		{
			name:    "taker sweeps levels then remainder rests",
			resting: []spec{lim(1, sell, "100", "1"), lim(2, sell, "101", "1"), lim(3, sell, "102", "1")},
			taker:   lim(10, buy, "101", "3"),
			want:    []wantTrade{{1, "100", "1"}, {2, "101", "1"}},
			book:    map[engine.OrderID]string{3: "1", 10: "1"},
		},
		{
			name:    "sell taker stops at its limit and rests",
			resting: []spec{lim(1, buy, "99", "1"), lim(2, buy, "101", "1")},
			taker:   lim(10, sell, "100", "2"),
			want:    []wantTrade{{2, "101", "1"}},
			book:    map[engine.OrderID]string{1: "1", 10: "1"},
		},
		{
			name:    "market order with no liquidity",
			resting: nil,
			taker:   mkt(10, buy, "2"),
			want:    nil,
			book:    map[engine.OrderID]string{},
		},
		{
			name:    "market order ignores same-side liquidity",
			resting: []spec{lim(1, buy, "100", "1")},
			taker:   mkt(10, buy, "1"),
			want:    nil,
			book:    map[engine.OrderID]string{1: "1"},
		},
		{
			name:    "market remainder is discarded",
			resting: []spec{lim(1, sell, "100", "1")},
			taker:   mkt(10, buy, "3"),
			want:    []wantTrade{{1, "100", "1"}},
			book:    map[engine.OrderID]string{},
		},
		{
			name:    "market buy crosses any price",
			resting: []spec{lim(1, sell, "105", "1"), lim(2, sell, "200", "1")},
			taker:   mkt(10, buy, "2"),
			want:    []wantTrade{{1, "105", "1"}, {2, "200", "1"}},
			book:    map[engine.OrderID]string{},
		},
		{
			name:    "market sell hits bids",
			resting: []spec{lim(1, buy, "50", "1"), lim(2, buy, "60", "2")},
			taker:   mkt(10, sell, "2.5"),
			want:    []wantTrade{{2, "60", "2"}, {1, "50", "0.5"}},
			book:    map[engine.OrderID]string{1: "0.5"},
		},
	}

	const seq = 100
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := orderbook.New()
			for _, s := range tt.resting {
				if err := b.Add(s.build(t)); err != nil {
					t.Fatalf("Add(%d): %v", s.id, err)
				}
			}
			m := engine.NewMatcher(b)
			taker := tt.taker.build(t)

			trades, err := m.Submit(taker, seq)
			if err != nil {
				t.Fatalf("Submit: %v", err)
			}

			if len(trades) != len(tt.want) {
				t.Fatalf("got %d trades, want %d: %+v", len(trades), len(tt.want), trades)
			}
			for i, w := range tt.want {
				got := trades[i]
				if got.ID != engine.TradeID(i+1) || got.Market != market || got.Seq != seq ||
					got.TakerOrderID != taker.ID || got.TakerSide != taker.Side ||
					got.MakerOrderID != w.maker ||
					!got.Price.Equal(fixed.MustParse(w.price)) ||
					!got.Quantity.Equal(fixed.MustParse(w.qty)) {
					t.Errorf("trade %d = %+v, want maker %d price %s qty %s", i, got, w.maker, w.price, w.qty)
				}
			}
			if taker.Seq != seq {
				t.Errorf("taker.Seq = %d, want %d", taker.Seq, seq)
			}
			checkConservation(t, taker, trades)
			checkBook(t, b, tt.book)
		})
	}
}

func TestSubmitRejectsInvalidTaker(t *testing.T) {
	valid := func() *engine.Order {
		o, err := engine.NewOrder(10, market, buy, engine.Limit, fixed.MustParse("100"), fixed.MustParse("1"))
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	tests := []struct {
		name   string
		mutate func(o *engine.Order) *engine.Order
		want   error
	}{
		{"nil", func(*engine.Order) *engine.Order { return nil }, engine.ErrNilOrder},
		{"bad side", func(o *engine.Order) *engine.Order { o.Side = 0; return o }, engine.ErrInvalidSide},
		{"bad type", func(o *engine.Order) *engine.Order { o.Type = 0; return o }, engine.ErrInvalidType},
		{"limit without price", func(o *engine.Order) *engine.Order { o.Price = fixed.Zero; return o }, engine.ErrInvalidPrice},
		{"market with price", func(o *engine.Order) *engine.Order { o.Type = engine.Market; return o }, engine.ErrMarketPrice},
		{"nothing remaining", func(o *engine.Order) *engine.Order { o.Remaining = fixed.Zero; return o }, engine.ErrInvalidQuantity},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := orderbook.New()
			if err := b.Add(lim(1, sell, "100", "1").build(t)); err != nil {
				t.Fatal(err)
			}
			trades, err := engine.NewMatcher(b).Submit(tt.mutate(valid()), 1)
			if !errors.Is(err, tt.want) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}
			if len(trades) != 0 {
				t.Fatalf("got trades on rejected order: %+v", trades)
			}
			checkBook(t, b, map[engine.OrderID]string{1: "1"})
		})
	}
}

func TestSubmitDuplicateRestingID(t *testing.T) {
	tests := []struct {
		name  string
		taker spec
	}{
		// Would not cross, so it would try to rest under a taken ID.
		{"same side", lim(1, buy, "80", "1")},
		{"opposite side, no cross", lim(1, sell, "100", "1")},
		// Would cross its own resting order: a self-trade under one ID.
		{"opposite side, crosses itself", lim(1, sell, "90", "1")},
		{"market order crosses itself", mkt(1, sell, "1")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := orderbook.New()
			if err := b.Add(lim(1, buy, "90", "1").build(t)); err != nil {
				t.Fatal(err)
			}
			trades, err := engine.NewMatcher(b).Submit(tt.taker.build(t), 1)
			if !errors.Is(err, engine.ErrDuplicateOrderID) {
				t.Fatalf("error = %v, want %v", err, engine.ErrDuplicateOrderID)
			}
			if len(trades) != 0 {
				t.Fatalf("got trades on rejected order: %+v", trades)
			}
			checkBook(t, b, map[engine.OrderID]string{1: "1"})
		})
	}
}

func TestTradeIDsIncreaseAcrossSubmits(t *testing.T) {
	b := orderbook.New()
	m := engine.NewMatcher(b)
	submit := func(s spec, seq uint64) []engine.Trade {
		t.Helper()
		trades, err := m.Submit(s.build(t), seq)
		if err != nil {
			t.Fatalf("Submit(%d): %v", s.id, err)
		}
		return trades
	}
	submit(lim(1, sell, "100", "1"), 1)
	submit(lim(2, sell, "101", "1"), 2)
	first := submit(lim(3, buy, "100", "1"), 3)
	second := submit(lim(4, buy, "101", "1"), 4)
	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("got %d and %d trades, want 1 and 1", len(first), len(second))
	}
	if first[0].ID != 1 || second[0].ID != 2 {
		t.Fatalf("trade IDs = %d, %d, want 1, 2", first[0].ID, second[0].ID)
	}
	if first[0].Seq != 3 || second[0].Seq != 4 {
		t.Fatalf("trade seqs = %d, %d, want 3, 4", first[0].Seq, second[0].Seq)
	}
}

// randomOrders returns n orders generated from seed. Prices fall in a narrow
// range so that most orders cross. About one in five is a market order.
func randomOrders(t *testing.T, seed int64, n int) []*engine.Order {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))
	out := make([]*engine.Order, 0, n)
	for i := 1; i <= n; i++ {
		side := buy
		if rng.Intn(2) == 0 {
			side = sell
		}
		typ, price := engine.Limit, fixed.MustParse(strconv.Itoa(90+rng.Intn(20)))
		if rng.Intn(5) == 0 {
			typ, price = engine.Market, fixed.Zero
		}
		qty := fixed.MustParse(strconv.Itoa(1+rng.Intn(5)) + "." + strconv.Itoa(rng.Intn(10)))
		o, err := engine.NewOrder(engine.OrderID(i), market, side, typ, price, qty)
		if err != nil {
			t.Fatalf("NewOrder(%d): %v", i, err)
		}
		out = append(out, o)
	}
	return out
}

func TestRandomSubmitKeepsInvariants(t *testing.T) {
	b := orderbook.New()
	m := engine.NewMatcher(b)
	var lastTradeID engine.TradeID
	for i, o := range randomOrders(t, 1, 5000) {
		seq := uint64(i + 1)
		trades, err := m.Submit(o, seq)
		if err != nil {
			t.Fatalf("Submit(%d): %v", o.ID, err)
		}
		checkConservation(t, o, trades)
		for _, tr := range trades {
			if tr.ID != lastTradeID+1 {
				t.Fatalf("trade ID %d after %d", tr.ID, lastTradeID)
			}
			lastTradeID = tr.ID
		}
		if err := b.Validate(); err != nil {
			t.Fatalf("after order %d: %v", o.ID, err)
		}
		bid, hasBid := b.BestPrice(buy)
		ask, hasAsk := b.BestPrice(sell)
		if hasBid && hasAsk && !bid.LessThan(ask) {
			t.Fatalf("after order %d: crossed book, bid %s >= ask %s", o.ID, bid, ask)
		}
		_, resting := b.Get(o.ID)
		wantResting := o.Type == engine.Limit && o.Remaining.IsPositive()
		if resting != wantResting {
			t.Fatalf("order %d (%s, remaining %s): resting = %v, want %v", o.ID, o.Type, o.Remaining, resting, wantResting)
		}
	}
	if lastTradeID == 0 {
		t.Fatal("random input produced no trades; the test is not exercising matching")
	}
}

// TestDeterministicReplay runs the same ordered input through two fresh
// matchers and requires identical trades and an identical final book.
func TestDeterministicReplay(t *testing.T) {
	run := func() ([]engine.Trade, [2][]fixed.Decimal, [][]engine.OrderID) {
		b := orderbook.New()
		m := engine.NewMatcher(b)
		var all []engine.Trade
		for i, o := range randomOrders(t, 42, 3000) {
			trades, err := m.Submit(o, uint64(i+1))
			if err != nil {
				t.Fatalf("Submit(%d): %v", o.ID, err)
			}
			all = append(all, trades...)
		}
		prices := [2][]fixed.Decimal{b.Prices(buy), b.Prices(sell)}
		var queues [][]engine.OrderID
		for i, side := range []engine.Side{buy, sell} {
			for _, p := range prices[i] {
				queues = append(queues, b.OrderIDsAt(side, p))
			}
		}
		return all, prices, queues
	}

	trades1, prices1, queues1 := run()
	trades2, prices2, queues2 := run()
	if !reflect.DeepEqual(trades1, trades2) {
		t.Fatal("trades differ between identical runs")
	}
	if !reflect.DeepEqual(prices1, prices2) || !reflect.DeepEqual(queues1, queues2) {
		t.Fatal("final book differs between identical runs")
	}
}

// checkConservation requires the taker's filled quantity to equal the sum of
// its trades.
func checkConservation(t *testing.T, taker *engine.Order, trades []engine.Trade) {
	t.Helper()
	sum := fixed.Zero
	for _, tr := range trades {
		var err error
		if sum, err = sum.Add(tr.Quantity); err != nil {
			t.Fatalf("summing trades: %v", err)
		}
	}
	if !sum.Equal(taker.Filled()) {
		t.Fatalf("order %d: trades sum to %s, filled is %s", taker.ID, sum, taker.Filled())
	}
}

// checkBook requires the book to be valid and to hold exactly the given orders
// with the given remaining quantities.
func checkBook(t *testing.T, b *orderbook.Book, want map[engine.OrderID]string) {
	t.Helper()
	if err := b.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if b.Len() != len(want) {
		t.Errorf("book has %d orders, want %d", b.Len(), len(want))
	}
	for id, qty := range want {
		o, ok := b.Get(id)
		if !ok {
			t.Errorf("order %d not on book", id)
			continue
		}
		if !o.Remaining.Equal(fixed.MustParse(qty)) {
			t.Errorf("order %d remaining = %s, want %s", id, o.Remaining, qty)
		}
	}
}
