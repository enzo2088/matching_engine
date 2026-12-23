package wal

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/enzo2088/matching_engine/internal/engine"
	"github.com/enzo2088/matching_engine/internal/fixed"
)

var benchCmd = Command{Kind: KindSubmit, Seq: 1, OrderID: 1, Side: engine.Buy, Type: engine.Limit,
	TIF: engine.GTC, Price: fixed.MustParse("100"), Quantity: fixed.MustParse("1")}

// BenchmarkAppendFlush measures the WAL alone: encode `batch` commands, then
// one Flush (one write call, plus fsync if sync). ns/op is per command, so it
// shows how batching spreads the fixed cost of the system calls.
//
//	go test -bench=BenchmarkAppendFlush -run=^$ ./internal/wal
func BenchmarkAppendFlush(b *testing.B) {
	for _, sync := range []bool{false, true} {
		for _, batch := range []int{1, 16, 256} {
			b.Run(fmt.Sprintf("sync=%v/batch=%d", sync, batch), func(b *testing.B) {
				w, err := OpenWriter(filepath.Join(b.TempDir(), "wal.log"))
				if err != nil {
					b.Fatal(err)
				}
				defer w.Close()
				b.SetBytes(headerSize + submitSize)
				b.ResetTimer()
				for n := 0; n < b.N; n++ {
					if err := w.Append(benchCmd); err != nil {
						b.Fatal(err)
					}
					if (n+1)%batch == 0 || n == b.N-1 {
						if err := w.Flush(sync); err != nil {
							b.Fatal(err)
						}
					}
				}
				b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "cmds/s")
			})
		}
	}
}

// BenchmarkParallelFiles writes one command per Flush (no fsync) to `files`
// separate logs from separate goroutines, as independent markets do. If the
// files did not contend, total throughput would grow with the file count.
func BenchmarkParallelFiles(b *testing.B) {
	for _, files := range []int{1, 2, 4, 8} {
		b.Run(fmt.Sprintf("files=%d", files), func(b *testing.B) {
			ws := make([]*Writer, files)
			for i := range ws {
				w, err := OpenWriter(filepath.Join(b.TempDir(), fmt.Sprintf("wal%d.log", i)))
				if err != nil {
					b.Fatal(err)
				}
				defer w.Close()
				ws[i] = w
			}
			b.ResetTimer()
			var wg sync.WaitGroup
			for i, w := range ws {
				wg.Add(1)
				go func(n int) {
					defer wg.Done()
					for ; n > 0; n-- {
						w.Append(benchCmd)
						if err := w.Flush(false); err != nil {
							b.Error(err)
							return
						}
					}
				}(b.N/files + boolInt(i < b.N%files))
			}
			wg.Wait()
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "writes/s")
		})
	}
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
