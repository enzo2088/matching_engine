package engine

import (
	"errors"
	"testing"

	"github.com/enzo2088/matching_engine/internal/fixed"
)

func TestNewOrderValidation(t *testing.T) {
	p, q := fixed.MustParse("100.5"), fixed.MustParse("2")
	tests := []struct {
		name   string
		market string
		side   Side
		typ    OrderType
		price  fixed.Decimal
		qty    fixed.Decimal
		want   error
	}{
		{"valid limit", "BTC-USDT", Buy, Limit, p, q, nil},
		{"valid market", "BTC-USDT", Sell, Market, fixed.Zero, q, nil},
		{"empty market", "", Buy, Limit, p, q, ErrEmptyMarket},
		{"bad side", "BTC-USDT", Side(9), Limit, p, q, ErrInvalidSide},
		{"zero side", "BTC-USDT", Side(0), Limit, p, q, ErrInvalidSide},
		{"bad type", "BTC-USDT", Buy, OrderType(9), p, q, ErrInvalidType},
		{"zero qty", "BTC-USDT", Buy, Limit, p, fixed.Zero, ErrInvalidQuantity},
		{"negative qty", "BTC-USDT", Buy, Limit, p, fixed.MustParse("-1"), ErrInvalidQuantity},
		{"zero limit price", "BTC-USDT", Buy, Limit, fixed.Zero, q, ErrInvalidPrice},
		{"negative limit price", "BTC-USDT", Buy, Limit, fixed.MustParse("-1"), q, ErrInvalidPrice},
		{"market with price", "BTC-USDT", Buy, Market, p, q, ErrMarketPrice},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o, err := NewOrder(1, tt.market, tt.side, tt.typ, tt.price, tt.qty)
			if !errors.Is(err, tt.want) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}
			if tt.want != nil {
				return
			}
			if o.Remaining != tt.qty || !o.Filled().IsZero() || o.IsFilled() {
				t.Errorf("new order: Remaining=%s Filled=%s", o.Remaining, o.Filled())
			}
		})
	}
}

func TestNewOrderTIF(t *testing.T) {
	p, q := fixed.MustParse("100"), fixed.MustParse("1")
	tests := []struct {
		name  string
		typ   OrderType
		tif   TimeInForce
		price fixed.Decimal
		want  error
	}{
		{"limit GTC", Limit, GTC, p, nil},
		{"limit IOC", Limit, IOC, p, nil},
		{"limit FOK", Limit, FOK, p, nil},
		{"limit post-only", Limit, PostOnly, p, nil},
		{"market IOC", Market, IOC, fixed.Zero, nil},
		{"market FOK", Market, FOK, fixed.Zero, nil},
		{"market GTC", Market, GTC, fixed.Zero, ErrMarketTIF},
		{"market post-only", Market, PostOnly, fixed.Zero, ErrMarketTIF},
		{"zero TIF", Limit, TimeInForce(0), p, ErrInvalidTIF},
		{"unknown TIF", Limit, TimeInForce(9), p, ErrInvalidTIF},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o, err := NewOrderTIF(1, "BTC-USDT", Buy, tt.typ, tt.tif, tt.price, q)
			if !errors.Is(err, tt.want) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}
			if err == nil && o.TIF != tt.tif {
				t.Errorf("TIF = %s, want %s", o.TIF, tt.tif)
			}
		})
	}
}

func TestNewOrderDefaultTIF(t *testing.T) {
	l, err := NewOrder(1, "BTC-USDT", Buy, Limit, fixed.MustParse("1"), fixed.MustParse("1"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewOrder(2, "BTC-USDT", Buy, Market, fixed.Zero, fixed.MustParse("1"))
	if err != nil {
		t.Fatal(err)
	}
	if l.TIF != GTC || m.TIF != IOC {
		t.Errorf("default TIF: limit %s, market %s; want GTC, IOC", l.TIF, m.TIF)
	}
	if PostOnly.String() != "POST_ONLY" || TimeInForce(0).String() != "TimeInForce(0)" {
		t.Error("TimeInForce.String wrong")
	}
}

func TestOrderFillAccounting(t *testing.T) {
	o, err := NewOrder(1, "BTC-USDT", Buy, Limit, fixed.MustParse("100"), fixed.MustParse("2"))
	if err != nil {
		t.Fatal(err)
	}
	o.Remaining = fixed.MustParse("0.5")
	if got := o.Filled().String(); got != "1.5" {
		t.Errorf("Filled = %s, want 1.5", got)
	}
	o.Remaining = fixed.Zero
	if !o.IsFilled() {
		t.Error("IsFilled = false, want true")
	}
}

func TestTradeNotional(t *testing.T) {
	tr := Trade{Price: fixed.MustParse("65000.12"), Quantity: fixed.MustParse("0.003")}
	n, err := tr.Notional()
	if err != nil || n.String() != "195.00036" {
		t.Errorf("Notional = %s, %v; want 195.00036", n, err)
	}
}

func TestSideOpposite(t *testing.T) {
	if Buy.Opposite() != Sell || Sell.Opposite() != Buy {
		t.Error("Opposite wrong")
	}
	if Buy.String() != "BUY" || Market.String() != "MARKET" {
		t.Error("String wrong")
	}
}
