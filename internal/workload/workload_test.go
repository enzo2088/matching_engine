package workload

import (
	"reflect"
	"testing"

	"github.com/enzo2088/matching_engine/internal/engine"
)

func TestGenerateIsReproducible(t *testing.T) {
	a := Generate(1, 10_000, Mixed())
	b := Generate(1, 10_000, Mixed())
	if !reflect.DeepEqual(a, b) {
		t.Fatal("same seed produced different streams")
	}
	if reflect.DeepEqual(a, Generate(2, 10_000, Mixed())) {
		t.Fatal("different seeds produced the same stream")
	}
}

func TestGenerateShape(t *testing.T) {
	for name, p := range map[string]Params{"mixed": Mixed(), "passive": Passive(), "aggressive": Aggressive()} {
		t.Run(name, func(t *testing.T) {
			const n = 50_000
			ops := Generate(7, n, p)
			if len(ops) != p.Warmup+n {
				t.Fatalf("len = %d, want %d", len(ops), p.Warmup+n)
			}
			var cancels, markets int
			for i, op := range ops {
				if i < p.Warmup && (op.IsCancel() || op.Type != engine.Limit) {
					t.Fatalf("warmup op %d is not a passive limit order: %+v", i, op)
				}
				if op.IsCancel() {
					cancels++
					if uint64(op.Cancel) > uint64(i) {
						t.Fatalf("op %d cancels a later or own id %d", i, op.Cancel)
					}
					if ops[op.Cancel-1].IsCancel() {
						t.Fatalf("op %d cancels the id of a cancel", i)
					}
					continue
				}
				if op.Type == engine.Market {
					markets++
				}
				if _, err := engine.NewOrderTIF(engine.OrderID(i+1), "M", op.Side, op.Type, op.TIF, op.Price, op.Quantity); err != nil {
					t.Fatalf("op %d is invalid: %v", i, err)
				}
			}
			within := func(got int, want float64) bool {
				f := float64(got) / n
				return f > want-0.02 && f < want+0.02
			}
			if !within(cancels, p.CancelRatio) || !within(markets, p.MarketRatio) {
				t.Fatalf("cancels %d, markets %d of %d; want ratios %.2f, %.2f", cancels, markets, n, p.CancelRatio, p.MarketRatio)
			}
		})
	}
}
