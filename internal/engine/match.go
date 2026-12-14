package engine

import (
	"errors"

	"github.com/enzo2088/matching_engine/internal/fixed"
)

var ErrNilOrder = errors.New("engine: nil order")

// Book is the part of an order book that matching needs. The orderbook package
// implements it. Matching depends on this interface rather than the concrete
// type because orderbook imports this package for Order.
type Book interface {
	// Best returns the front order of the best price level on side, or nil if
	// that side is empty.
	Best(side Side) *Order
	// Add rests a limit order at the back of its price level's queue.
	Add(o *Order) error
	// Reduce decreases a resting order's remaining quantity by qty and removes
	// the order when it reaches zero.
	Reduce(id OrderID, qty fixed.Decimal) error
}

// Matcher applies incoming orders to one market's book.
//
// It is not safe for concurrent use: the market's sequencer is the only caller.
// It is deterministic: the same book and the same ordered input produce the same
// trades, trade IDs, and final book.
type Matcher struct {
	book        Book
	lastTradeID TradeID
}

// NewMatcher returns a matcher over book. Trade IDs start at 1.
func NewMatcher(book Book) *Matcher {
	return &Matcher{book: book}
}

// Submit matches an incoming (taker) order against the opposite side of the
// book and returns the resulting trades in execution order. seq is the
// sequencer's number for this command; it is stored on the order and on every
// trade it produces.
//
// Rules:
//   - Price priority: the best opposite price level is consumed first.
//   - Time priority: within a level, the oldest resting order is consumed first.
//   - Every trade executes at the resting (maker) order's price.
//   - A limit buy crosses while the maker's price is <= its limit; a limit sell
//     crosses while the maker's price is >= its limit.
//   - A market order crosses at any price.
//   - After matching, an unfilled limit remainder rests on the book. An unfilled
//     market remainder is discarded and never rests. Running out of liquidity is
//     a normal outcome, not an error.
//
// The taker is mutated in place: Seq is set and Remaining decreases with each
// fill. An error after validation means the book broke its contract; in that
// case the trades executed so far are returned with the error.
func (m *Matcher) Submit(taker *Order, seq uint64) ([]Trade, error) {
	if err := validateTaker(taker); err != nil {
		return nil, err
	}
	taker.Seq = seq

	var trades []Trade
	for taker.Remaining.IsPositive() {
		maker := m.book.Best(taker.Side.Opposite())
		if maker == nil || !crosses(taker, maker) {
			break
		}

		qty := fixed.Min(taker.Remaining, maker.Remaining)
		price := maker.Price
		makerID := maker.ID
		if err := m.book.Reduce(makerID, qty); err != nil {
			return trades, err
		}
		// Cannot overflow: 0 < qty <= taker.Remaining.
		rem, err := taker.Remaining.Sub(qty)
		if err != nil {
			return trades, err
		}
		taker.Remaining = rem

		m.lastTradeID++
		trades = append(trades, Trade{
			ID:           m.lastTradeID,
			Market:       taker.Market,
			MakerOrderID: makerID,
			TakerOrderID: taker.ID,
			TakerSide:    taker.Side,
			Price:        price,
			Quantity:     qty,
			Seq:          seq,
		})
	}

	if taker.Type == Limit && taker.Remaining.IsPositive() {
		if err := m.book.Add(taker); err != nil {
			return trades, err
		}
	}
	return trades, nil
}

// crosses reports whether taker can trade against maker at maker's price.
func crosses(taker, maker *Order) bool {
	if taker.Type == Market {
		return true
	}
	if taker.Side == Buy {
		return !taker.Price.LessThan(maker.Price) // maker price <= limit
	}
	return !maker.Price.LessThan(taker.Price) // maker price >= limit
}

func validateTaker(o *Order) error {
	switch {
	case o == nil:
		return ErrNilOrder
	case o.Side != Buy && o.Side != Sell:
		return ErrInvalidSide
	case o.Type != Limit && o.Type != Market:
		return ErrInvalidType
	case o.Type == Limit && !o.Price.IsPositive():
		return ErrInvalidPrice
	case o.Type == Market && !o.Price.IsZero():
		return ErrMarketPrice
	case !o.Remaining.IsPositive():
		return ErrInvalidQuantity
	}
	return nil
}
