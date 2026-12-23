// Package api serves the engine over HTTP/JSON.
//
// Endpoints:
//
//	POST   /v1/markets/{market}/orders       place an order
//	DELETE /v1/markets/{market}/orders/{id}  cancel a resting order
//	GET    /v1/markets/{market}/book         aggregated depth (?depth=N, default 20)
//	GET    /healthz                          liveness
//
// Prices and quantities are JSON strings such as "100.25", never JSON
// numbers: a JSON number is usually decoded as a float64, and money must not
// pass through floating point. They are parsed with fixed.Parse, which
// rejects more than 8 fractional digits instead of rounding.
//
// A FOK or post-only order that the engine rejects is still a sequenced,
// logged command, so it returns 200 with status "rejected" and its seq. HTTP
// errors are kept for requests that never reached the log (400), unknown
// markets or orders (404), and a market that has stopped (503).
package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/enzo2088/matching_engine/internal/engine"
	"github.com/enzo2088/matching_engine/internal/fixed"
	"github.com/enzo2088/matching_engine/internal/sequencer"
)

// maxBodyBytes bounds a request body. An order is well under 200 bytes.
const maxBodyBytes = 4 << 10

// Markets is what the server needs from the running markets.
type Markets interface {
	Get(market string) (*sequencer.Sequencer, bool)
}

// NewHandler returns the HTTP handler for the API.
func NewHandler(m Markets) http.Handler {
	s := &server{markets: m}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/markets/{market}/orders", s.submit)
	mux.HandleFunc("DELETE /v1/markets/{market}/orders/{id}", s.cancel)
	mux.HandleFunc("GET /v1/markets/{market}/book", s.book)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	return mux
}

type server struct {
	markets Markets
}

// OrderRequest is the body of POST /orders.
type OrderRequest struct {
	Side     string `json:"side"`            // "buy" or "sell"
	Type     string `json:"type"`            // "limit" or "market"
	TIF      string `json:"tif,omitempty"`   // "GTC", "IOC", "FOK", "POST_ONLY"; default by type
	Price    string `json:"price,omitempty"` // limit orders only
	Quantity string `json:"quantity"`
}

// Order statuses in OrderResponse.
const (
	StatusFilled   = "filled"   // fully filled
	StatusResting  = "resting"  // remainder rests on the book
	StatusExpired  = "expired"  // IOC or market remainder discarded
	StatusRejected = "rejected" // FOK not fillable, or post-only would trade
)

// OrderResponse is the result of POST /orders.
type OrderResponse struct {
	Seq       uint64          `json:"seq"`
	OrderID   uint64          `json:"order_id"`
	Status    string          `json:"status"`
	Reason    string          `json:"reason,omitempty"` // set when rejected
	Filled    string          `json:"filled"`
	Remaining string          `json:"remaining"`
	Trades    []TradeResponse `json:"trades"`
}

// TradeResponse is one fill.
type TradeResponse struct {
	TradeID      uint64 `json:"trade_id"`
	MakerOrderID uint64 `json:"maker_order_id"`
	Price        string `json:"price"`
	Quantity     string `json:"quantity"`
}

// CancelResponse is the result of DELETE /orders/{id}.
type CancelResponse struct {
	Seq       uint64 `json:"seq"`
	OrderID   uint64 `json:"order_id"`
	Cancelled string `json:"cancelled"` // quantity removed from the book
}

// BookResponse is aggregated depth, best price first on each side.
type BookResponse struct {
	Market string  `json:"market"`
	Seq    uint64  `json:"seq"` // the state reflects every command up to this seq
	Bids   []Level `json:"bids"`
	Asks   []Level `json:"asks"`
}

// Level is the total resting quantity at one price.
type Level struct {
	Price    string `json:"price"`
	Quantity string `json:"quantity"`
	Orders   int    `json:"orders"`
}

// ErrorResponse is the body of every non-2xx reply.
type ErrorResponse struct {
	Error string `json:"error"`
	Seq   uint64 `json:"seq,omitempty"` // set when the failed command was sequenced
}

func (s *server) market(w http.ResponseWriter, r *http.Request) (*sequencer.Sequencer, bool) {
	name := r.PathValue("market")
	seq, ok := s.markets.Get(name)
	if !ok {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "unknown market " + strconv.Quote(name)})
	}
	return seq, ok
}

func (s *server) submit(w http.ResponseWriter, r *http.Request) {
	seq, ok := s.market(w, r)
	if !ok {
		return
	}
	var req OrderRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid JSON body: " + err.Error()})
		return
	}
	or, err := parseOrder(req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
		return
	}

	res, err := seq.Submit(or)
	switch {
	case err == nil:
	case errors.Is(err, engine.ErrFOKNotFillable), errors.Is(err, engine.ErrPostOnlyWouldTrade):
		writeJSON(w, http.StatusOK, orderResponse(res, StatusRejected, reason(err)))
		return
	default:
		writeEngineError(w, err, res.Seq)
		return
	}

	status := StatusFilled
	if res.Order.Remaining.IsPositive() {
		status = StatusExpired
		if res.Order.TIF == engine.GTC || res.Order.TIF == engine.PostOnly {
			status = StatusResting
		}
	}
	writeJSON(w, http.StatusOK, orderResponse(res, status, ""))
}

func (s *server) cancel(w http.ResponseWriter, r *http.Request) {
	seq, ok := s.market(w, r)
	if !ok {
		return
	}
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil || id == 0 {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "order id must be a positive integer"})
		return
	}
	res, err := seq.Cancel(engine.OrderID(id))
	if err != nil {
		writeEngineError(w, err, res.Seq)
		return
	}
	writeJSON(w, http.StatusOK, CancelResponse{Seq: res.Seq, OrderID: uint64(res.Order.ID), Cancelled: res.Order.Remaining.String()})
}

func (s *server) book(w http.ResponseWriter, r *http.Request) {
	seq, ok := s.market(w, r)
	if !ok {
		return
	}
	depth := 20
	if v := r.URL.Query().Get("depth"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 1000 {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "depth must be an integer from 1 to 1000"})
			return
		}
		depth = n
	}
	st, err := seq.State()
	if err != nil {
		writeEngineError(w, err, 0)
		return
	}
	type level struct {
		price, qty fixed.Decimal
		orders     int
	}
	var bids, asks []level
	// Orders come in matching priority (bids, then asks; best price first),
	// so equal prices are adjacent and levels come out in order.
	for _, o := range st.Orders {
		side := &asks
		if o.Side == engine.Buy {
			side = &bids
		}
		lv := *side
		if n := len(lv); n > 0 && lv[n-1].price.Equal(o.Price) {
			q, err := lv[n-1].qty.Add(o.Remaining)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "level quantity overflows"})
				return
			}
			lv[n-1].qty = q
			lv[n-1].orders++
			continue
		}
		if len(lv) < depth {
			*side = append(lv, level{price: o.Price, qty: o.Remaining, orders: 1})
		}
	}
	out := func(lv []level) []Level {
		r := make([]Level, len(lv))
		for i, l := range lv {
			r[i] = Level{Price: l.price.String(), Quantity: l.qty.String(), Orders: l.orders}
		}
		return r
	}
	resp := BookResponse{Market: st.Market, Seq: st.Seq, Bids: out(bids), Asks: out(asks)}
	writeJSON(w, http.StatusOK, resp)
}

func parseOrder(req OrderRequest) (sequencer.OrderRequest, error) {
	var or sequencer.OrderRequest
	switch strings.ToLower(req.Side) {
	case "buy":
		or.Side = engine.Buy
	case "sell":
		or.Side = engine.Sell
	default:
		return or, errors.New(`side must be "buy" or "sell"`)
	}
	switch strings.ToLower(req.Type) {
	case "limit":
		or.Type = engine.Limit
	case "market":
		or.Type = engine.Market
	default:
		return or, errors.New(`type must be "limit" or "market"`)
	}
	switch strings.ToUpper(req.TIF) {
	case "":
		or.TIF = engine.DefaultTIF(or.Type)
	case "GTC":
		or.TIF = engine.GTC
	case "IOC":
		or.TIF = engine.IOC
	case "FOK":
		or.TIF = engine.FOK
	case "POST_ONLY":
		or.TIF = engine.PostOnly
	default:
		return or, errors.New(`tif must be "GTC", "IOC", "FOK", or "POST_ONLY"`)
	}
	var err error
	if or.Quantity, err = fixed.Parse(req.Quantity); err != nil {
		return or, errors.New("quantity: " + err.Error())
	}
	if req.Price != "" {
		if or.Price, err = fixed.Parse(req.Price); err != nil {
			return or, errors.New("price: " + err.Error())
		}
	}
	// Remaining rules (positive price, market without price, TIF allowed for
	// the type) are the engine's; the sequencer reports them before logging.
	return or, nil
}

func orderResponse(res sequencer.SubmitResult, status, reason string) OrderResponse {
	trades := make([]TradeResponse, len(res.Trades))
	for i, t := range res.Trades {
		trades[i] = TradeResponse{
			TradeID: uint64(t.ID), MakerOrderID: uint64(t.MakerOrderID),
			Price: t.Price.String(), Quantity: t.Quantity.String(),
		}
	}
	return OrderResponse{
		Seq: res.Seq, OrderID: uint64(res.Order.ID), Status: status, Reason: reason,
		Filled: res.Order.Filled().String(), Remaining: res.Order.Remaining.String(), Trades: trades,
	}
}

func reason(err error) string {
	switch {
	case errors.Is(err, engine.ErrFOKNotFillable):
		return "fok_not_fillable"
	case errors.Is(err, engine.ErrPostOnlyWouldTrade):
		return "post_only_would_trade"
	}
	return ""
}

// writeEngineError maps sequencer and engine errors to HTTP statuses.
func writeEngineError(w http.ResponseWriter, err error, seq uint64) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, engine.ErrOrderNotResting):
		status = http.StatusNotFound
	case errors.Is(err, sequencer.ErrStopped), errors.Is(err, sequencer.ErrClosed):
		status = http.StatusServiceUnavailable
	case errors.Is(err, engine.ErrInvalidSide), errors.Is(err, engine.ErrInvalidType),
		errors.Is(err, engine.ErrInvalidQuantity), errors.Is(err, engine.ErrInvalidPrice),
		errors.Is(err, engine.ErrMarketPrice), errors.Is(err, engine.ErrInvalidTIF),
		errors.Is(err, engine.ErrMarketTIF):
		status = http.StatusBadRequest
	}
	writeJSON(w, status, ErrorResponse{Error: err.Error(), Seq: seq})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// The status is already sent; an encoding error can only be a broken
	// connection, and there is nobody left to tell.
	_ = json.NewEncoder(w).Encode(v)
}
