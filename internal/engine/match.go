package engine

import (
	"errors"
	"iter"

	"github.com/enzo2088/matching_engine/internal/fixed"
)

var (
	ErrNilOrder = errors.New("engine: nil order")
	// ErrDuplicateOrderID means the incoming order reuses the ID of an order
	// that is resting on the book.
	ErrDuplicateOrderID = errors.New("engine: order id is already resting on the book")
	// ErrOrderNotResting means a cancel named an order that is not on the book:
	// it never existed, was already filled or cancelled, or was a market order.
	ErrOrderNotResting = errors.New("engine: order is not resting on the book")
	// ErrFOKNotFillable rejects a fill-or-kill order whose full quantity is not
	// available within its limit.
	ErrFOKNotFillable = errors.New("engine: fill-or-kill order cannot be filled in full")
	// ErrPostOnlyWouldTrade rejects a post-only order that would trade on
	// arrival: a buy priced at or above the best ask, or a sell at or below the
	// best bid.
	ErrPostOnlyWouldTrade = errors.New("engine: post-only order would take liquidity")
)

// Book is the part of an order book that matching needs. The orderbook package
// implements it. Matching depends on this interface rather than the concrete
// type because orderbook imports this package for Order.
type Book interface {
	// Get returns the resting order with the given ID.
	Get(id OrderID) (*Order, bool)
	// Best returns the front order of the best price level on side, or nil if
	// that side is empty.
	Best(side Side) *Order
	// Orders yields the resting orders on side in matching priority.
	Orders(side Side) iter.Seq[*Order]
	// Add rests a limit order at the back of its price level's queue.
	Add(o *Order) error
	// Reduce decreases a resting order's remaining quantity by qty and removes
	// the order when it reaches zero.
	Reduce(id OrderID, qty fixed.Decimal) error
	// Cancel removes a resting order and returns it.
	Cancel(id OrderID) (*Order, error)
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

// RestoreMatcher returns a matcher over book whose next trade ID is
// lastTradeID+1. Recovery uses it to continue from a snapshot.
func RestoreMatcher(book Book, lastTradeID TradeID) *Matcher {
	return &Matcher{book: book, lastTradeID: lastTradeID}
}

// LastTradeID returns the ID of the most recent trade, or 0 if there has been
// none. Snapshots record it so trade IDs continue without gaps or reuse.
func (m *Matcher) LastTradeID() TradeID { return m.lastTradeID }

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
//   - What happens to the unfilled remainder depends on TIF: GTC rests it on the
//     book; IOC discards it. Market orders are always IOC or FOK, so their
//     remainder never rests. Running out of liquidity is a normal outcome, not
//     an error.
//   - FOK: if the full quantity is not available within the limit, the order is
//     rejected with ErrFOKNotFillable and nothing trades.
//   - PostOnly: if the order would trade on arrival, it is rejected with
//     ErrPostOnlyWouldTrade; otherwise it rests whole.
//
// FOK and PostOnly rejections are decided before matching, so they produce no
// trades and leave the book unchanged, like validation errors. They depend only
// on the current book, so they are deterministic.
//
// The taker is mutated in place: Seq is set and Remaining decreases with each
// fill. For an IOC order, Remaining after Submit is the discarded quantity.
//
// An order whose ID is already resting is rejected before any matching, with
// ErrDuplicateOrderID; otherwise it could trade against itself and then fail
// to rest. The matcher only sees resting orders, so it cannot detect reuse of
// an ID that was filled or cancelled earlier: unique IDs are the sequencer's
// job.
//
// An error after validation means the book broke its contract; in that case
// the trades executed so far are returned with the error.
func (m *Matcher) Submit(taker *Order, seq uint64) ([]Trade, error) {
	if err := validateTaker(taker); err != nil {
		return nil, err
	}
	if _, resting := m.book.Get(taker.ID); resting {
		return nil, ErrDuplicateOrderID
	}
	switch taker.TIF {
	case FOK:
		if !m.fillable(taker) {
			return nil, ErrFOKNotFillable
		}
	case PostOnly:
		if maker := m.book.Best(taker.Side.Opposite()); maker != nil && crosses(taker, maker) {
			return nil, ErrPostOnlyWouldTrade
		}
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

	if taker.Remaining.IsPositive() && (taker.TIF == GTC || taker.TIF == PostOnly) {
		if err := m.book.Add(taker); err != nil {
			return trades, err
		}
	}
	return trades, nil
}

// fillable reports whether the opposite side holds at least taker.Remaining
// within taker's limit. It walks orders in matching priority and stops as soon
// as the answer is known, so it visits no more orders than matching would.
func (m *Matcher) fillable(taker *Order) bool {
	need := taker.Remaining
	for maker := range m.book.Orders(taker.Side.Opposite()) {
		if !crosses(taker, maker) {
			return false
		}
		if maker.Remaining.Cmp(need) >= 0 {
			return true
		}
		// Cannot overflow: 0 < maker.Remaining < need. Comparing against what
		// is still needed, instead of summing liquidity, avoids an overflowing
		// running total on a deep book.
		need, _ = need.Sub(maker.Remaining)
	}
	return false
}

// Cancel removes a resting order from the book and returns it, with Remaining
// set to the quantity that was cancelled. A partially filled order can be
// cancelled; its earlier trades stand.
//
// Cancelling an order that is not resting returns ErrOrderNotResting and
// changes nothing. That covers unknown IDs, orders already filled or
// cancelled, and market orders, which never rest. The matcher keeps no history
// of finished orders, so it cannot tell these cases apart; an order-state store
// above it can.
func (m *Matcher) Cancel(id OrderID) (*Order, error) {
	if _, resting := m.book.Get(id); !resting {
		return nil, ErrOrderNotResting
	}
	return m.book.Cancel(id)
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
	return validateTIF(o.Type, o.TIF)
}
