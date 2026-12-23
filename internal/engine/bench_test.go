package engine_test

import (
	"fmt"
	"sync"
	"testing"

	"github.com/enzo2088/matching_engine/internal/engine"
	"github.com/enzo2088/matching_engine/internal/orderbook"
	"github.com/enzo2088/matching_engine/internal/workload"
)

// benchStreamLen is the number of timed operations in one pass. Each pass
// starts from a fresh book with the warmup orders applied, so the measured
// cost per operation does not depend on b.N.
const benchStreamLen = 200_000

// BenchmarkMatch measures the pure in-memory matching path: building the
// order (engine.NewOrderTIF) and Matcher.Submit, or Matcher.Cancel. There is
// no WAL, no sequencer, and no goroutine handoff.
//
//	go test -bench=BenchmarkMatch -benchmem -count=10 -run=^$ ./internal/engine
func BenchmarkMatch(b *testing.B) {
	for _, bc := range []struct {
		name string
		p    workload.Params
	}{
		{"passive", workload.Passive()},
		{"mixed", workload.Mixed()},
		{"aggressive", workload.Aggressive()},
	} {
		b.Run(bc.name, func(b *testing.B) { benchMatch(b, bc.p) })
	}
}

func benchMatch(b *testing.B, p workload.Params) {
	ops := workload.Generate(1, benchStreamLen, p)

	var (
		book   *orderbook.Book
		m      *engine.Matcher
		i      = len(ops) // forces a fresh pass on the first iteration
		trades int
		// endResting is the book size at the end of the last full pass.
		endResting = -1
	)
	apply := func(i int) {
		op := ops[i]
		seq := uint64(i + 1)
		if op.IsCancel() {
			if _, err := m.Cancel(op.Cancel); err != nil && err != engine.ErrOrderNotResting {
				b.Fatal(err)
			}
			return
		}
		o, err := engine.NewOrderTIF(engine.OrderID(seq), "BTC-USD", op.Side, op.Type, op.TIF, op.Price, op.Quantity)
		if err != nil {
			b.Fatal(err)
		}
		tr, err := m.Submit(o, seq)
		if err != nil {
			b.Fatal(err)
		}
		trades += len(tr)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		if i == len(ops) {
			b.StopTimer()
			if book != nil {
				endResting = book.Len()
			}
			book = orderbook.New()
			m = engine.NewMatcher(book)
			for w := 0; w < p.Warmup; w++ {
				apply(w)
			}
			i = p.Warmup
			b.StartTimer()
		}
		apply(i)
		i++
	}
	b.StopTimer()
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "ops/s")
	b.ReportMetric(float64(trades)/float64(b.N), "trades/op")
	if endResting >= 0 {
		b.ReportMetric(float64(endResting), "resting@end")
	}
}

// BenchmarkMatchParallelMarkets runs `markets` independent matchers, one
// goroutine each, on the mixed distribution, with no WAL. It shows how far
// in-memory matching scales when markets share nothing. b.N is the total
// operation count across all markets; each pass replays the stream from a
// fresh book, and setup is not excluded from the timer.
func BenchmarkMatchParallelMarkets(b *testing.B) {
	p := workload.Mixed()
	ops := workload.Generate(1, benchStreamLen, p)
	for _, markets := range []int{1, 2, 4, 8} {
		b.Run(fmt.Sprintf("markets=%d", markets), func(b *testing.B) {
			b.ResetTimer()
			var wg sync.WaitGroup
			for g := 0; g < markets; g++ {
				n := b.N/markets + boolInt(g < b.N%markets)
				wg.Add(1)
				go func(n int) {
					defer wg.Done()
					var m *engine.Matcher
					i := len(ops)
					for ; n > 0; n-- {
						if i == len(ops) {
							m = engine.NewMatcher(orderbook.New())
							i = 0
						}
						op := ops[i]
						seq := uint64(i + 1)
						i++
						if op.IsCancel() {
							m.Cancel(op.Cancel)
							continue
						}
						o, err := engine.NewOrderTIF(engine.OrderID(seq), "M", op.Side, op.Type, op.TIF, op.Price, op.Quantity)
						if err != nil {
							b.Error(err)
							return
						}
						if _, err := m.Submit(o, seq); err != nil {
							b.Error(err)
							return
						}
					}
				}(n)
			}
			wg.Wait()
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "ops/s")
		})
	}
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
