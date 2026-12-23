package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/enzo2088/matching_engine/internal/sequencer"
)

func newServer(t *testing.T) (*httptest.Server, *sequencer.Markets) {
	t.Helper()
	ms, err := sequencer.OpenMarkets(t.TempDir(), []string{"BTC-USD"}, sequencer.Config{Sync: sequencer.SyncNever})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewHandler(ms))
	t.Cleanup(func() {
		srv.Close()
		ms.Close()
	})
	return srv, ms
}

// call sends a request and decodes the JSON reply into out. It returns the
// HTTP status.
func call(t *testing.T, srv *httptest.Server, method, path, body string, out any) int {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("%s %s: Content-Type %q", method, path, ct)
	}
	raw, _ := io.ReadAll(resp.Body)
	if out != nil {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(out); err != nil {
			t.Fatalf("%s %s: decoding %s: %v", method, path, raw, err)
		}
	}
	return resp.StatusCode
}

func order(t *testing.T, srv *httptest.Server, body string) (int, OrderResponse) {
	t.Helper()
	var r OrderResponse
	code := call(t, srv, "POST", "/v1/markets/BTC-USD/orders", body, &r)
	return code, r
}

func TestOrderLifecycle(t *testing.T) {
	srv, _ := newServer(t)

	code, r := order(t, srv, `{"side":"sell","type":"limit","price":"100.5","quantity":"2"}`)
	if code != 200 || r.Status != StatusResting || r.Seq != 1 || r.OrderID != 1 || r.Remaining != "2" || len(r.Trades) != 0 {
		t.Fatalf("resting sell: %d %+v", code, r)
	}

	code, r = order(t, srv, `{"side":"buy","type":"limit","price":"101","quantity":"0.5"}`)
	want := OrderResponse{Seq: 2, OrderID: 2, Status: StatusFilled, Filled: "0.5", Remaining: "0",
		Trades: []TradeResponse{{TradeID: 1, MakerOrderID: 1, Price: "100.5", Quantity: "0.5"}}}
	if code != 200 || !reflect.DeepEqual(r, want) {
		t.Fatalf("crossing buy: %d %+v", code, r)
	}

	code, r = order(t, srv, `{"side":"buy","type":"market","quantity":"5"}`)
	if code != 200 || r.Status != StatusExpired || r.Filled != "1.5" || r.Remaining != "3.5" {
		t.Fatalf("market buy: %d %+v", code, r)
	}

	code, r = order(t, srv, `{"side":"buy","type":"limit","tif":"POST_ONLY","price":"99","quantity":"1"}`)
	if code != 200 || r.Status != StatusResting {
		t.Fatalf("post-only: %d %+v", code, r)
	}

	var c CancelResponse
	if code := call(t, srv, "DELETE", "/v1/markets/BTC-USD/orders/4", "", &c); code != 200 ||
		c != (CancelResponse{Seq: 5, OrderID: 4, Cancelled: "1"}) {
		t.Fatalf("cancel: %d %+v", code, c)
	}
	var e ErrorResponse
	if code := call(t, srv, "DELETE", "/v1/markets/BTC-USD/orders/4", "", &e); code != 404 || e.Seq != 6 {
		t.Fatalf("second cancel: %d %+v", code, e)
	}
}

func TestRejectionsAreSequenced(t *testing.T) {
	srv, _ := newServer(t)
	order(t, srv, `{"side":"sell","type":"limit","price":"100","quantity":"1"}`)

	code, r := order(t, srv, `{"side":"buy","type":"limit","tif":"FOK","price":"100","quantity":"2"}`)
	if code != 200 || r.Status != StatusRejected || r.Reason != "fok_not_fillable" || r.Seq != 2 || r.Filled != "0" {
		t.Fatalf("FOK: %d %+v", code, r)
	}
	code, r = order(t, srv, `{"side":"buy","type":"limit","tif":"post_only","price":"100","quantity":"1"}`)
	if code != 200 || r.Status != StatusRejected || r.Reason != "post_only_would_trade" || r.Seq != 3 {
		t.Fatalf("post-only: %d %+v", code, r)
	}
}

func TestBadRequests(t *testing.T) {
	srv, _ := newServer(t)
	tests := []struct {
		name, method, path, body string
		want                     int
	}{
		{"unknown market", "POST", "/v1/markets/DOGE-USD/orders", `{"side":"buy","type":"market","quantity":"1"}`, 404},
		{"not JSON", "POST", "/v1/markets/BTC-USD/orders", `side=buy`, 400},
		{"unknown field", "POST", "/v1/markets/BTC-USD/orders", `{"side":"buy","type":"market","quantity":"1","x":1}`, 400},
		{"price as number", "POST", "/v1/markets/BTC-USD/orders", `{"side":"buy","type":"limit","price":100,"quantity":"1"}`, 400},
		{"bad side", "POST", "/v1/markets/BTC-USD/orders", `{"side":"long","type":"market","quantity":"1"}`, 400},
		{"bad type", "POST", "/v1/markets/BTC-USD/orders", `{"side":"buy","type":"stop","quantity":"1"}`, 400},
		{"bad tif", "POST", "/v1/markets/BTC-USD/orders", `{"side":"buy","type":"limit","tif":"GTD","price":"1","quantity":"1"}`, 400},
		{"too many decimals", "POST", "/v1/markets/BTC-USD/orders", `{"side":"buy","type":"limit","price":"1.000000001","quantity":"1"}`, 400},
		{"zero quantity", "POST", "/v1/markets/BTC-USD/orders", `{"side":"buy","type":"market","quantity":"0"}`, 400},
		{"limit without price", "POST", "/v1/markets/BTC-USD/orders", `{"side":"buy","type":"limit","quantity":"1"}`, 400},
		{"market with price", "POST", "/v1/markets/BTC-USD/orders", `{"side":"buy","type":"market","price":"1","quantity":"1"}`, 400},
		{"market GTC", "POST", "/v1/markets/BTC-USD/orders", `{"side":"buy","type":"market","tif":"GTC","quantity":"1"}`, 400},
		{"body too large", "POST", "/v1/markets/BTC-USD/orders", `{"side":"` + strings.Repeat("b", 5000) + `"}`, 400},
		{"cancel bad id", "DELETE", "/v1/markets/BTC-USD/orders/abc", "", 400},
		{"cancel id zero", "DELETE", "/v1/markets/BTC-USD/orders/0", "", 400},
		{"book bad depth", "GET", "/v1/markets/BTC-USD/book?depth=0", "", 400},
		{"book unknown market", "GET", "/v1/markets/X/book", "", 404},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var e ErrorResponse
			if code := call(t, srv, tt.method, tt.path, tt.body, &e); code != tt.want || e.Error == "" {
				t.Fatalf("status %d, body %+v; want %d", code, e, tt.want)
			}
		})
	}
	// None of these reached the log, so the next command still gets seq 1.
	if _, r := order(t, srv, `{"side":"buy","type":"limit","price":"1","quantity":"1"}`); r.Seq != 1 {
		t.Fatalf("seq after rejected requests = %d, want 1", r.Seq)
	}
}

func TestBook(t *testing.T) {
	srv, _ := newServer(t)
	for _, b := range []string{
		`{"side":"buy","type":"limit","price":"99","quantity":"1"}`,
		`{"side":"buy","type":"limit","price":"99","quantity":"2.5"}`,
		`{"side":"buy","type":"limit","price":"98","quantity":"1"}`,
		`{"side":"buy","type":"limit","price":"97","quantity":"1"}`,
		`{"side":"sell","type":"limit","price":"101","quantity":"3"}`,
		`{"side":"sell","type":"limit","price":"100","quantity":"1"}`,
	} {
		if code, _ := order(t, srv, b); code != 200 {
			t.Fatalf("setup order failed: %d", code)
		}
	}

	var got BookResponse
	if code := call(t, srv, "GET", "/v1/markets/BTC-USD/book?depth=2", "", &got); code != 200 {
		t.Fatalf("status %d", code)
	}
	want := BookResponse{
		Market: "BTC-USD", Seq: 6,
		Bids: []Level{{"99", "3.5", 2}, {"98", "1", 1}},
		Asks: []Level{{"100", "1", 1}, {"101", "3", 1}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("book =\n%+v\nwant\n%+v", got, want)
	}

	var empty BookResponse
	srv2, _ := newServer(t)
	call(t, srv2, "GET", "/v1/markets/BTC-USD/book", "", &empty)
	if empty.Bids == nil || empty.Asks == nil || len(empty.Bids)+len(empty.Asks) != 0 {
		t.Fatalf("empty book = %+v; want empty arrays, not null", empty)
	}
}

func TestStoppedMarketIs503(t *testing.T) {
	srv, ms := newServer(t)
	s, _ := ms.Get("BTC-USD")
	s.Close()
	var e ErrorResponse
	if code := call(t, srv, "POST", "/v1/markets/BTC-USD/orders", `{"side":"buy","type":"market","quantity":"1"}`, &e); code != 503 {
		t.Fatalf("status %d, %+v", code, e)
	}
}

func TestHealthz(t *testing.T) {
	srv, _ := newServer(t)
	var h map[string]string
	if code := call(t, srv, "GET", "/healthz", "", &h); code != 200 || h["status"] != "ok" {
		t.Fatalf("%d %v", code, h)
	}
}
