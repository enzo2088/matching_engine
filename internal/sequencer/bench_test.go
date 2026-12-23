package sequencer

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/enzo2088/matching_engine/internal/workload"
)

func do(s *Sequencer, op workload.Op) error {
	var err error
	if op.IsCancel() {
		_, err = s.Cancel(op.Cancel)
	} else {
		_, err = s.Submit(OrderRequest{Side: op.Side, Type: op.Type, TIF: op.TIF, Price: op.Price, Quantity: op.Quantity})
	}
	if err != nil && !isRejection(err) {
		return err
	}
	return nil
}

// runClients sends b.N operations from ops through the sequencers. Each
// sequencer gets `clients` goroutines; operation k goes to sequencer
// k % len(seqs). It returns once every reply has arrived.
func runClients(b *testing.B, seqs []*Sequencer, streams [][]workload.Op, clients int) {
	var next atomic.Int64
	var wg sync.WaitGroup
	for i, s := range seqs {
		ops := streams[i]
		for c := 0; c < clients; c++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					k := next.Add(1) - 1
					if k >= int64(b.N) {
						return
					}
					// Each market sees every len(seqs)-th operation index. Its
					// stream is sized for b.N, so it never wraps.
					if err := do(s, ops[k/int64(len(seqs))]); err != nil {
						b.Error(err)
						return
					}
				}
			}()
		}
	}
	wg.Wait()
}

// openWarm opens a market, applies the warmup orders, and returns the n timed
// operations that follow. Generating exactly what the run needs keeps the
// mix fixed: a stream that wrapped around would replay cancels of orders
// that are already gone.
func openWarm(b *testing.B, market string, sync SyncPolicy, seed int64, n int) (*Sequencer, []workload.Op) {
	p := workload.Mixed()
	ops := workload.Generate(seed, n, p)
	s, err := Open(Config{Market: market, Dir: b.TempDir(), Sync: sync})
	if err != nil {
		b.Fatal(err)
	}
	for _, op := range ops[:p.Warmup] {
		if err := do(s, op); err != nil {
			b.Fatal(err)
		}
	}
	return s, ops[p.Warmup:]
}

// BenchmarkSequencer measures one market through the sequencer: channel
// handoff, validation, WAL append and flush (with or without fsync), matching,
// and the reply, with `clients` goroutines submitting concurrently. It uses
// the workload.Mixed distribution.
//
// cmds/flush is the average number of commands sharing one WAL write (and,
// under fsync, one fsync): the group-commit batch size.
//
//	go test -bench=BenchmarkSequencer -benchmem -count=5 -run=^$ ./internal/sequencer
func BenchmarkSequencer(b *testing.B) {
	for _, sync := range []struct {
		name   string
		policy SyncPolicy
	}{{"nosync", SyncNever}, {"fsync", SyncEveryBatch}} {
		for _, clients := range []int{1, 8, 64, 256} {
			b.Run(fmt.Sprintf("%s/clients=%d", sync.name, clients), func(b *testing.B) {
				s, ops := openWarm(b, "BTC-USD", sync.policy, 1, b.N)
				startFlushes, startCmds := s.flushes, s.flushedCmds
				b.ReportAllocs()
				b.ResetTimer()
				runClients(b, []*Sequencer{s}, [][]workload.Op{ops}, clients)
				b.StopTimer()
				if err := s.Close(); err != nil {
					b.Fatal(err)
				}
				b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "ops/s")
				if f := s.flushes - startFlushes; f > 0 {
					b.ReportMetric(float64(s.flushedCmds-startCmds)/float64(f), "cmds/flush")
				}
			})
		}
	}
}

// BenchmarkMarkets measures aggregate throughput when several markets run in
// parallel, each with its own sequencer, WAL, and 8 client goroutines, without
// fsync. Markets share nothing, so throughput should grow with the market
// count until the CPU or the disk saturates.
//
//	go test -bench=BenchmarkMarkets -benchmem -count=5 -run=^$ ./internal/sequencer
func BenchmarkMarkets(b *testing.B) {
	for _, n := range []int{1, 2, 4, 8} {
		b.Run(fmt.Sprintf("markets=%d", n), func(b *testing.B) {
			seqs := make([]*Sequencer, n)
			streams := make([][]workload.Op, n)
			for i := range seqs {
				seqs[i], streams[i] = openWarm(b, fmt.Sprintf("M%d-USD", i), SyncNever, int64(i+1), b.N/n+1)
			}
			b.ReportAllocs()
			b.ResetTimer()
			runClients(b, seqs, streams, 8)
			b.StopTimer()
			for _, s := range seqs {
				if err := s.Close(); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "ops/s")
		})
	}
}
