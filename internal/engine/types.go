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

// TimeInForce says what happens to the part of an order that does not fill
// immediately.
type TimeInForce uint8

const (
	// GTC (good till cancel) rests the unfilled remainder on the book.
	GTC TimeInForce = iota + 1
	// IOC (immediate or cancel) fills what it can and discards the rest.
	IOC
	// FOK (fill or kill) fills the whole quantity immediately or is rejected
	// with no trades.
	FOK
	// PostOnly rests the whole order as a maker, or is rejected if it would
	// trade on arrival. It never takes liquidity.
	PostOnly
)

func (t TimeInForce) String() string {
	switch t {
	case GTC:
		return "GTC"
	case IOC:
		return "IOC"
	case FOK:
		return "FOK"
	case PostOnly:
		return "POST_ONLY"
	}
	return fmt.Sprintf("TimeInForce(%d)", uint8(t))
}

// DefaultTIF is the time in force NewOrder uses: GTC for limit orders, IOC for
// market orders.
func DefaultTIF(typ OrderType) TimeInForce {
	if typ == Market {
		return IOC
	}
	return GTC
}

type OrderID uint64

// Order is a request to trade. Price is ignored for market orders.
type Order struct {
	ID        OrderID
	Market    string
	Side      Side
	Type      OrderType
	TIF       TimeInForce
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
	ErrInvalidTIF      = errors.New("engine: invalid time in force")
	ErrMarketTIF       = errors.New("engine: market order must be IOC or FOK")
)

// NewOrder validates the inputs and returns an order with Remaining = Quantity
// and the default time in force for its type (see DefaultTIF).
// Seq is left at zero; the sequencer sets it.
func NewOrder(id OrderID, market string, side Side, typ OrderType, price, qty fixed.Decimal) (*Order, error) {
	return NewOrderTIF(id, market, side, typ, DefaultTIF(typ), price, qty)
}

// NewOrderTIF is NewOrder with an explicit time in force. Limit orders accept
// any TimeInForce; market orders accept only IOC and FOK.
func NewOrderTIF(id OrderID, market string, side Side, typ OrderType, tif TimeInForce, price, qty fixed.Decimal) (*Order, error) {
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
	if err := validateTIF(typ, tif); err != nil {
		return nil, err
	}
	return &Order{
		ID:        id,
		Market:    market,
		Side:      side,
		Type:      typ,
		TIF:       tif,
		Price:     price,
		Quantity:  qty,
		Remaining: qty,
	}, nil
}

func validateTIF(typ OrderType, tif TimeInForce) error {
	if tif < GTC || tif > PostOnly {
		return ErrInvalidTIF
	}
	if typ == Market && tif != IOC && tif != FOK {
		return ErrMarketTIF
	}
	return nil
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
