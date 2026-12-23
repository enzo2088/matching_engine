package api

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/enzo2088/matching_engine/internal/engine"
	"github.com/enzo2088/matching_engine/internal/sequencer"
	"github.com/enzo2088/matching_engine/internal/workload"
)

// request is one prepared HTTP call. Bodies are built before the timer
// starts, so the client's JSON encoding is not measured; the server's
// decoding and encoding are.
type request struct {
	method, path, body string
}

func prepare(ops []workload.Op) []request {
	out := make([]request, len(ops))
	for i, op := range ops {
		if op.IsCancel() {
			out[i] = request{"DELETE", fmt.Sprintf("/v1/markets/BTC-USD/orders/%d", op.Cancel), ""}
			continue
		}
		side, typ := "buy", "limit"
		if op.Side == engine.Sell {
			side = "sell"
		}
		price := ""
		if op.Type == engine.Market {
			typ = "market"
		} else {
			price = `,"price":"` + op.Price.String() + `"`
		}
		out[i] = request{"POST", "/v1/markets/BTC-USD/orders",
			fmt.Sprintf(`{"side":"%s","type":"%s","tif":"%s"%s,"quantity":"%s"}`, side, typ, op.TIF, price, op.Quantity)}
	}
	return out
}

// BenchmarkAPI measures the full path: HTTP/1.1 over loopback TCP with
// keep-alive, JSON decoding, the sequencer and WAL, matching, and JSON
// encoding of the reply. `clients` goroutines each hold one connection.
// Client and server run in the same process and share the CPU, so this is a
// lower bound for a server on its own machine.
//
//	go test -bench=BenchmarkAPI -benchmem -count=3 -run=^$ ./internal/api
func BenchmarkAPI(b *testing.B) {
	for _, sync := range []struct {
		name   string
		policy sequencer.SyncPolicy
	}{{"nosync", sequencer.SyncNever}, {"fsync", sequencer.SyncEveryBatch}} {
		for _, clients := range []int{1, 16, 64, 256} {
			b.Run(fmt.Sprintf("%s/clients=%d", sync.name, clients), func(b *testing.B) {
				benchAPI(b, sync.policy, clients)
			})
		}
	}
}

func benchAPI(b *testing.B, policy sequencer.SyncPolicy, clients int) {
	ms, err := sequencer.OpenMarkets(b.TempDir(), []string{"BTC-USD"}, sequencer.Config{Sync: policy})
	if err != nil {
		b.Fatal(err)
	}
	defer ms.Close()
	srv := httptest.NewServer(NewHandler(ms))
	defer srv.Close()
	client := &http.Client{Transport: &http.Transport{
		MaxIdleConns:        clients,
		MaxIdleConnsPerHost: clients,
	}}
	defer client.CloseIdleConnections()

	p := workload.Mixed()
	reqs := prepare(workload.Generate(1, b.N, p))
	for _, r := range reqs[:p.Warmup] {
		if err := send(client, srv.URL, r); err != nil {
			b.Fatal(err)
		}
	}
	timed := reqs[p.Warmup:]

	var next atomic.Int64
	var wg sync.WaitGroup
	b.ReportAllocs()
	b.ResetTimer()
	for c := 0; c < clients; c++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				k := next.Add(1) - 1
				if k >= int64(len(timed)) {
					return
				}
				if err := send(client, srv.URL, timed[k]); err != nil {
					b.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	b.StopTimer()
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "ops/s")
}

// send performs one call. 200 is success; 404 is a cancel of an order that
// is no longer resting, a normal outcome in this workload.
func send(c *http.Client, base string, r request) error {
	req, err := http.NewRequest(r.method, base+r.path, strings.NewReader(r.body))
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	// Drain the body so the connection is reused.
	_, err = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK && !(resp.StatusCode == http.StatusNotFound && r.method == "DELETE") {
		return fmt.Errorf("%s %s: HTTP %d", r.method, r.path, resp.StatusCode)
	}
	return nil
}
