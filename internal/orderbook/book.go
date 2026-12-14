// Package orderbook holds the resting limit orders of one market.
//
// Structure:
//   - Each side is a slice of price levels kept in priority order, so index 0 is
//     the best price. Bids are sorted descending and asks ascending. Lookup by
//     price is a binary search.
//   - Each price level is an intrusive doubly linked FIFO of orders, so the
//     earliest-inserted order is at the front. Insertion order is the sequencer's
//     order, which gives time priority.
//   - An index maps OrderID to its queue entry, so cancel and reduce do not scan.
//
// The book takes no locks and does no I/O, time lookups, or randomness. It is
// single-threaded by design; the sequencer is the only writer.
//
// Sorted slices give O(log n) lookup and O(n) insert/delete of a price level.
// That is adequate for an MVP and is simple to verify. A B-tree can replace it
// later without changing the public API.
package orderbook

import (
	"errors"
	"fmt"
	"iter"
	"slices"
	"sort"

	"github.com/enzo2088/matching_engine/internal/engine"
	"github.com/enzo2088/matching_engine/internal/fixed"
)

var (
	ErrNotRestable    = errors.New("orderbook: only limit orders with positive price and remaining quantity can rest")
	ErrDuplicateOrder = errors.New("orderbook: duplicate order id")
	ErrOrderNotFound  = errors.New("orderbook: order not found")
	ErrOverfill       = errors.New("orderbook: reduce quantity exceeds remaining quantity")
)

// entry is one resting order's place in its price level's FIFO queue.
type entry struct {
	order      *engine.Order
	level      *level
	prev, next *entry
}

// level is all resting orders at one price, oldest first.
type level struct {
	price      fixed.Decimal
	head, tail *entry
	size       int
}

// Book is the order book for a single market.
type Book struct {
	bids  []*level // descending by price; bids[0] is the best bid
	asks  []*level // ascending by price; asks[0] is the best ask
	index map[engine.OrderID]*entry
}

// New returns an empty book.
func New() *Book {
	return &Book{index: make(map[engine.OrderID]*entry)}
}

// Len returns the number of resting orders on both sides.
func (b *Book) Len() int { return len(b.index) }

// Get returns the resting order with the given ID.
func (b *Book) Get(id engine.OrderID) (*engine.Order, bool) {
	e, ok := b.index[id]
	if !ok {
		return nil, false
	}
	return e.order, true
}

// Best returns the order at the front of the best price level on side, which is
// the next order a taker on the opposite side would match against. It returns
// nil if that side is empty.
func (b *Book) Best(side engine.Side) *engine.Order {
	lv := *b.levels(side)
	if len(lv) == 0 {
		return nil
	}
	return lv[0].head.order
}

// Orders yields the resting orders on side in matching priority: best price
// level first, and oldest first within a level. The book must not be modified
// while iterating.
func (b *Book) Orders(side engine.Side) iter.Seq[*engine.Order] {
	return func(yield func(*engine.Order) bool) {
		for _, l := range *b.levels(side) {
			for e := l.head; e != nil; e = e.next {
				if !yield(e.order) {
					return
				}
			}
		}
	}
}

// BestPrice returns the best price on side, or false if that side is empty.
func (b *Book) BestPrice(side engine.Side) (fixed.Decimal, bool) {
	lv := *b.levels(side)
	if len(lv) == 0 {
		return fixed.Zero, false
	}
	return lv[0].price, true
}

// Prices returns every price level on side, in priority order.
func (b *Book) Prices(side engine.Side) []fixed.Decimal {
	lv := *b.levels(side)
	out := make([]fixed.Decimal, len(lv))
	for i, l := range lv {
		out[i] = l.price
	}
	return out
}

// OrderIDsAt returns the IDs of the orders at price on side, in FIFO order.
// It returns nil if there is no such level.
func (b *Book) OrderIDsAt(side engine.Side, price fixed.Decimal) []engine.OrderID {
	lv := *b.levels(side)
	i, found := find(lv, side, price)
	if !found {
		return nil
	}
	var ids []engine.OrderID
	for e := lv[i].head; e != nil; e = e.next {
		ids = append(ids, e.order.ID)
	}
	return ids
}

// Add rests a limit order at the back of its price level's queue.
// The order's Seq is not used for ordering here. Insertion order is the
// sequencer's order.
func (b *Book) Add(o *engine.Order) error {
	if o == nil || o.Type != engine.Limit ||
		(o.Side != engine.Buy && o.Side != engine.Sell) ||
		!o.Price.IsPositive() || !o.Remaining.IsPositive() {
		return ErrNotRestable
	}
	if _, dup := b.index[o.ID]; dup {
		return fmt.Errorf("%w: %d", ErrDuplicateOrder, o.ID)
	}

	lv := b.levels(o.Side)
	i, found := find(*lv, o.Side, o.Price)
	if !found {
		*lv = slices.Insert(*lv, i, &level{price: o.Price})
	}
	l := (*lv)[i]

	e := &entry{order: o, level: l, prev: l.tail}
	if l.tail != nil {
		l.tail.next = e
	} else {
		l.head = e
	}
	l.tail = e
	l.size++
	b.index[o.ID] = e
	return nil
}

// Cancel removes a resting order and returns it.
func (b *Book) Cancel(id engine.OrderID) (*engine.Order, error) {
	e, ok := b.index[id]
	if !ok {
		return nil, fmt.Errorf("%w: %d", ErrOrderNotFound, id)
	}
	b.unlink(e)
	return e.order, nil
}

// Reduce decreases a resting order's remaining quantity by qty, as a fill does.
// The order is removed when its remaining quantity reaches zero.
func (b *Book) Reduce(id engine.OrderID, qty fixed.Decimal) error {
	e, ok := b.index[id]
	if !ok {
		return fmt.Errorf("%w: %d", ErrOrderNotFound, id)
	}
	if !qty.IsPositive() {
		return engine.ErrInvalidQuantity
	}
	if qty.Cmp(e.order.Remaining) > 0 {
		return fmt.Errorf("%w: order %d", ErrOverfill, id)
	}
	// Cannot overflow: 0 < qty <= Remaining, so the result lies in [0, Remaining).
	r, err := e.order.Remaining.Sub(qty)
	if err != nil {
		return err
	}
	e.order.Remaining = r
	if r.IsZero() {
		b.unlink(e)
	}
	return nil
}

// Validate checks the book's internal invariants: levels are sorted and unique,
// each queue is consistent with its level, every resting order has positive
// remaining quantity, and the index matches the queues exactly.
//
// It does not check for a crossed book. The book holds no matching logic, so a
// crossed book is valid here and the engine must resolve it.
func (b *Book) Validate() error {
	seen := 0
	for _, side := range []engine.Side{engine.Buy, engine.Sell} {
		lv := *b.levels(side)
		for i, l := range lv {
			if i > 0 {
				prev := lv[i-1].price
				if side == engine.Buy && !l.price.LessThan(prev) {
					return fmt.Errorf("orderbook: bids not strictly descending at index %d", i)
				}
				if side == engine.Sell && !prev.LessThan(l.price) {
					return fmt.Errorf("orderbook: asks not strictly ascending at index %d", i)
				}
			}
			if l.head == nil || l.tail == nil {
				return fmt.Errorf("orderbook: empty level at price %s", l.price)
			}
			n := 0
			var prev *entry
			for e := l.head; e != nil; e = e.next {
				n++
				if e.prev != prev {
					return fmt.Errorf("orderbook: broken prev link for order %d", e.order.ID)
				}
				if e.level != l || e.order.Side != side || !e.order.Price.Equal(l.price) {
					return fmt.Errorf("orderbook: order %d is in the wrong level", e.order.ID)
				}
				if !e.order.Remaining.IsPositive() {
					return fmt.Errorf("orderbook: order %d rests with non-positive remaining", e.order.ID)
				}
				if b.index[e.order.ID] != e {
					return fmt.Errorf("orderbook: index does not point to order %d", e.order.ID)
				}
				prev = e
			}
			if prev != l.tail {
				return fmt.Errorf("orderbook: tail mismatch at price %s", l.price)
			}
			if n != l.size {
				return fmt.Errorf("orderbook: level %s size %d, walked %d", l.price, l.size, n)
			}
			seen += n
		}
	}
	if seen != len(b.index) {
		return fmt.Errorf("orderbook: index has %d orders, queues have %d", len(b.index), seen)
	}
	return nil
}

// unlink removes e from its queue, drops the level if it becomes empty, and
// removes e from the index.
func (b *Book) unlink(e *entry) {
	l := e.level
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		l.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		l.tail = e.prev
	}
	e.prev, e.next = nil, nil
	l.size--
	delete(b.index, e.order.ID)

	if l.size == 0 {
		lv := b.levels(e.order.Side)
		i, found := find(*lv, e.order.Side, l.price)
		if found {
			*lv = slices.Delete(*lv, i, i+1)
		}
	}
}

func (b *Book) levels(side engine.Side) *[]*level {
	if side == engine.Buy {
		return &b.bids
	}
	return &b.asks
}

// find returns the position of price in lv, or the position where it would be
// inserted to keep priority order. found reports whether the level exists.
func find(lv []*level, side engine.Side, price fixed.Decimal) (int, bool) {
	i := sort.Search(len(lv), func(i int) bool {
		if side == engine.Buy {
			// bids descending: first level whose price is <= price
			return !price.LessThan(lv[i].price)
		}
		// asks ascending: first level whose price is >= price
		return !lv[i].price.LessThan(price)
	})
	return i, i < len(lv) && lv[i].price.Equal(price)
}
