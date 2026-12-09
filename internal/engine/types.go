// Package engine holds the order and trade model and, from Day 3, the matching logic.
//
// Everything in this package must be deterministic: no wall-clock time, no randomness,
// no goroutines, and no map iteration that affects output. Ordering comes from Seq,
// which the sequencer assigns.
package engine

import (
	"errors"
	"fmt"

	"github.com/enzo2088/matching_engine/internal/fixed"
)

type Side uint8

const (
	Buy Side = iota + 1
	Sell
)

func (s Side) String() string {
	switch s {
	case Buy:
		return "BUY"
	case Sell:
		return "SELL"
	}
	return fmt.Sprintf("Side(%d)", uint8(s))
}

// Opposite returns the side an order matches against.
func (s Side) Opposite() Side {
	if s == Buy {
		return Sell
	}
	return Buy
}

type OrderType uint8

const (
	Limit OrderType = iota + 1
	Market
)

func (t OrderType) String() string {
	switch t {
	case Limit:
		return "LIMIT"
	case Market:
		return "MARKET"
	}
	return fmt.Sprintf("OrderType(%d)", uint8(t))
}

type OrderID uint64

// Order is a request to trade. Price is ignored for market orders.
type Order struct {
	ID        OrderID
	Market    string
	Side      Side
	Type      OrderType
	Price     fixed.Decimal
	Quantity  fixed.Decimal // original size; never changes
	Remaining fixed.Decimal // unfilled size; decreases on each fill
	Seq       uint64        // assigned by the sequencer; defines time priority
}

var (
	ErrInvalidSide     = errors.New("engine: invalid side")
	ErrInvalidType     = errors.New("engine: invalid order type")
	ErrInvalidQuantity = errors.New("engine: quantity must be positive")
	ErrInvalidPrice    = errors.New("engine: limit price must be positive")
	ErrMarketPrice     = errors.New("engine: market order must not set a price")
	ErrEmptyMarket     = errors.New("engine: market is empty")
)

// NewOrder validates the inputs and returns an order with Remaining = Quantity.
// Seq is left at zero; the sequencer sets it.
func NewOrder(id OrderID, market string, side Side, typ OrderType, price, qty fixed.Decimal) (*Order, error) {
	if market == "" {
		return nil, ErrEmptyMarket
	}
	if side != Buy && side != Sell {
		return nil, ErrInvalidSide
	}
	if !qty.IsPositive() {
		return nil, ErrInvalidQuantity
	}
	switch typ {
	case Limit:
		if !price.IsPositive() {
			return nil, ErrInvalidPrice
		}
	case Market:
		if !price.IsZero() {
			return nil, ErrMarketPrice
		}
	default:
		return nil, ErrInvalidType
	}
	return &Order{
		ID:        id,
		Market:    market,
		Side:      side,
		Type:      typ,
		Price:     price,
		Quantity:  qty,
		Remaining: qty,
	}, nil
}

// Filled returns Quantity - Remaining.
func (o *Order) Filled() fixed.Decimal {
	f, _ := o.Quantity.Sub(o.Remaining) // cannot overflow: 0 <= Remaining <= Quantity
	return f
}

func (o *Order) IsFilled() bool { return o.Remaining.IsZero() }

type TradeID uint64

// Trade is one fill between a resting maker order and an incoming taker order.
// It always executes at the maker's price.
type Trade struct {
	ID           TradeID
	Market       string
	MakerOrderID OrderID
	TakerOrderID OrderID
	TakerSide    Side
	Price        fixed.Decimal
	Quantity     fixed.Decimal
	Seq          uint64 // sequence number of the taker command that produced this trade
}

// Notional returns Price * Quantity, truncated toward zero.
func (t Trade) Notional() (fixed.Decimal, error) {
	return t.Price.Mul(t.Quantity)
}
