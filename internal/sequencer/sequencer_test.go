package sequencer

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/enzo2088/matching_engine/internal/engine"
	"github.com/enzo2088/matching_engine/internal/fixed"
	"github.com/enzo2088/matching_engine/internal/wal"
)

const market = "BTC-USD"

func open(t *testing.T, dir string) *Sequencer {
	t.Helper()
	s, err := Open(Config{Market: market, Dir: dir, Sync: SyncNever})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s
}

func limit(side engine.Side, price, qty string) OrderRequest {
	return OrderRequest{Side: side, Type: engine.Limit, Price: fixed.MustParse(price), Quantity: fixed.MustParse(qty)}
}

// stateBytes returns the encoded state: the same bytes a snapshot would hold.
func stateBytes(t *testing.T, s *Sequencer) []byte {
	t.Helper()
	st, err := s.State()
	if err != nil {
		t.Fatal(err)
	}
	b, err := wal.EncodeSnapshot(st)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSubmitAndCancel(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()

	r1, err := s.Submit(limit(engine.Sell, "100", "2"))
	if err != nil || r1.Seq != 1 || r1.Order.ID != 1 || len(r1.Trades) != 0 {
		t.Fatalf("first submit = %+v, %v", r1, err)
	}

	// Invalid on its own: rejected without a sequence number.
	if _, err := s.Submit(limit(engine.Buy, "0", "1")); !errors.Is(err, engine.ErrInvalidPrice) {
		t.Fatalf("zero price: err = %v", err)
	}

	r2, err := s.Submit(limit(engine.Buy, "100", "0.5"))
	if err != nil || r2.Seq != 2 || r2.Order.ID != 2 {
		t.Fatalf("second submit = %+v, %v", r2, err)
	}
	if len(r2.Trades) != 1 || r2.Trades[0].MakerOrderID != 1 || r2.Trades[0].Seq != 2 ||
		!r2.Trades[0].Quantity.Equal(fixed.MustParse("0.5")) || !r2.Order.IsFilled() {
		t.Fatalf("second submit trades = %+v, order %+v", r2.Trades, r2.Order)
	}

	c, err := s.Cancel(1)
	if err != nil || c.Seq != 3 || c.Order.ID != 1 || !c.Order.Remaining.Equal(fixed.MustParse("1.5")) {
		t.Fatalf("cancel = %+v, %v", c, err)
	}

	// Engine rejections are logged and consume a sequence number.
	c, err = s.Cancel(1)
	if !errors.Is(err, engine.ErrOrderNotResting) || c.Seq != 4 {
		t.Fatalf("second cancel = %+v, %v", c, err)
	}
	fok := OrderRequest{Side: engine.Buy, Type: engine.Market, TIF: engine.FOK, Quantity: fixed.MustParse("1")}
	r, err := s.Submit(fok)
	if !errors.Is(err, engine.ErrFOKNotFillable) || r.Seq != 5 || r.Order.ID != 5 {
		t.Fatalf("FOK = %+v, %v", r, err)
	}
}

func TestDefaultTIF(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()
	r, err := s.Submit(OrderRequest{Side: engine.Buy, Type: engine.Market, Quantity: fixed.MustParse("1")})
	if err != nil || r.Order.TIF != engine.IOC {
		t.Fatalf("market default TIF = %s, %v", r.Order.TIF, err)
	}
}

// op is one step of a generated workload.
type op struct {
	submit *OrderRequest
	cancel engine.OrderID
}

// randomOps generates a reproducible workload: mostly crossing limit orders,
// some market orders, every TIF, and cancels of any earlier ID.
func randomOps(seed int64, n int) []op {
	rng := rand.New(rand.NewSource(seed))
	tifs := []engine.TimeInForce{engine.GTC, engine.GTC, engine.IOC, engine.FOK, engine.PostOnly}
	ops := make([]op, 0, n)
	for i := 0; i < n; i++ {
		if i > 0 && rng.Intn(4) == 0 {
			ops = append(ops, op{cancel: engine.OrderID(1 + rng.Intn(i))})
			continue
		}
		side := engine.Buy
		if rng.Intn(2) == 0 {
			side = engine.Sell
		}
		r := OrderRequest{Side: side, Quantity: fixed.FromRaw(int64(1+rng.Intn(400)) * 1_000_000)}
		if rng.Intn(6) == 0 {
			r.Type, r.TIF = engine.Market, []engine.TimeInForce{engine.IOC, engine.FOK}[rng.Intn(2)]
		} else {
			r.Type, r.TIF = engine.Limit, tifs[rng.Intn(len(tifs))]
			r.Price = fixed.FromRaw(int64(9000+rng.Intn(200)) * 1_000_000)
		}
		ops = append(ops, op{submit: &r})
	}
	return ops
}

// apply runs ops and fails on anything but an engine rejection.
func apply(t *testing.T, s *Sequencer, ops []op) {
	t.Helper()
	for i, o := range ops {
		var err error
		if o.submit != nil {
			_, err = s.Submit(*o.submit)
		} else {
			_, err = s.Cancel(o.cancel)
		}
		if err != nil && !isRejection(err) {
			t.Fatalf("op %d: %v", i, err)
		}
	}
}

// TestRecoveryReproducesState runs a workload, closes, reopens, and requires
// the recovered state to equal the state before close byte for byte.
func TestRecoveryReproducesState(t *testing.T) {
	dir := t.TempDir()
	ops := randomOps(1, 3000)

	s := open(t, dir)
	apply(t, s, ops)
	want := stateBytes(t, s)
	st, _ := s.State()
	if st.LastTradeID == 0 || len(st.Orders) == 0 {
		t.Fatalf("workload too tame: %d trades, %d resting", st.LastTradeID, len(st.Orders))
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s = open(t, dir)
	defer s.Close()
	if got := stateBytes(t, s); !bytes.Equal(got, want) {
		t.Fatal("recovered state differs from state before close")
	}
	if rec := s.Recovery(); rec.Replayed != len(ops) || rec.SnapshotSeq != 0 || rec.TruncatedBytes != 0 {
		t.Fatalf("recovery = %+v", rec)
	}
	// Sequence numbers and trade IDs continue, not restart.
	r, err := s.Submit(limit(engine.Buy, "1", "1"))
	if err != nil || r.Seq != uint64(len(ops)+1) {
		t.Fatalf("submit after recovery = %+v, %v", r, err)
	}
}

func TestRecoveryFromSnapshotAndWAL(t *testing.T) {
	dir := t.TempDir()
	ops := randomOps(2, 2000)

	s := open(t, dir)
	apply(t, s, ops[:1200])
	if err := s.Snapshot(); err != nil {
		t.Fatal(err)
	}
	apply(t, s, ops[1200:])
	want := stateBytes(t, s)
	s.Close()

	s = open(t, dir)
	defer s.Close()
	if got := stateBytes(t, s); !bytes.Equal(got, want) {
		t.Fatal("recovered state differs from state before close")
	}
	rec := s.Recovery()
	if rec.SnapshotSeq != 1200 || rec.Skipped != 1200 || rec.Replayed != 800 {
		t.Fatalf("recovery = %+v", rec)
	}
}

// TestRecoveryAfterTornWrite simulates a crash in the middle of writing the
// last command: recovery must give the state from before that command.
func TestRecoveryAfterTornWrite(t *testing.T) {
	dir := t.TempDir()
	ops := randomOps(3, 500)

	s := open(t, dir)
	apply(t, s, ops[:len(ops)-1])
	want := stateBytes(t, s)
	apply(t, s, ops[len(ops)-1:])
	s.Close()

	path := filepath.Join(dir, walFile)
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, st.Size()-3); err != nil {
		t.Fatal(err)
	}

	s = open(t, dir)
	defer s.Close()
	if got := stateBytes(t, s); !bytes.Equal(got, want) {
		t.Fatal("state after torn write differs from state before the lost command")
	}
	if rec := s.Recovery(); rec.TruncatedBytes == 0 || rec.Replayed != len(ops)-1 {
		t.Fatalf("recovery = %+v", rec)
	}
}

func TestRecoveryRejectsSeqGap(t *testing.T) {
	dir := t.TempDir()
	w, err := wal.OpenWriter(filepath.Join(dir, walFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, seq := range []uint64{1, 3} {
		w.Append(wal.Command{Kind: wal.KindCancel, Seq: seq, OrderID: 1})
	}
	w.Flush(true)
	w.Close()

	if _, err := Open(Config{Market: market, Dir: dir}); err == nil {
		t.Fatal("Open accepted a WAL with a sequence gap")
	}
}

func TestRecoveryRejectsSnapshotOfOtherMarket(t *testing.T) {
	dir := t.TempDir()
	if err := wal.WriteSnapshot(filepath.Join(dir, snapshotFile), wal.Snapshot{Market: "ETH-USD"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(Config{Market: market, Dir: dir}); err == nil {
		t.Fatal("Open accepted another market's snapshot")
	}
}

func TestOpenRejectsBadMarketName(t *testing.T) {
	for _, name := range []string{"", ".", "..", "a/b", `a\b`} {
		if _, err := Open(Config{Market: name, Dir: t.TempDir()}); err == nil {
			t.Errorf("Open accepted market %q", name)
		}
	}
}

func TestClosedSequencer(t *testing.T) {
	s := open(t, t.TempDir())
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal("second Close:", err)
	}
	if _, err := s.Submit(limit(engine.Buy, "1", "1")); !errors.Is(err, ErrClosed) {
		t.Fatalf("Submit after Close: %v", err)
	}
}

// TestConcurrentClients sends one market's requests from many goroutines. The
// sequencer must give them distinct, gapless sequence numbers and recover the
// result exactly.
func TestConcurrentClients(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	const clients, perClient = 8, 300

	var mu sync.Mutex
	seen := make(map[uint64]bool)
	var wg sync.WaitGroup
	for c := 0; c < clients; c++ {
		wg.Add(1)
		go func(c int) {
			defer wg.Done()
			for _, o := range randomOps(int64(100+c), perClient) {
				var seq uint64
				var err error
				if o.submit != nil {
					var r SubmitResult
					r, err = s.Submit(*o.submit)
					seq = r.Seq
				} else {
					var r CancelResult
					r, err = s.Cancel(o.cancel)
					seq = r.Seq
				}
				if err != nil && !isRejection(err) {
					t.Errorf("client %d: %v", c, err)
					return
				}
				mu.Lock()
				if seen[seq] {
					t.Errorf("seq %d handed out twice", seq)
				}
				seen[seq] = true
				mu.Unlock()
			}
		}(c)
	}
	wg.Wait()
	for seq := uint64(1); seq <= clients*perClient; seq++ {
		if !seen[seq] {
			t.Fatalf("seq %d missing", seq)
		}
	}
	want := stateBytes(t, s)
	s.Close()

	s = open(t, dir)
	defer s.Close()
	if !bytes.Equal(stateBytes(t, s), want) {
		t.Fatal("recovered state differs after concurrent workload")
	}
}

// TestMarketsRunIndependently drives several markets in parallel and checks
// each one recovers its own state.
func TestMarketsRunIndependently(t *testing.T) {
	root := t.TempDir()
	names := []string{"BTC-USD", "ETH-USD", "SOL-USD", "INJ-USD"}
	ms, err := OpenMarkets(root, names, Config{Sync: SyncNever})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i, name := range names {
		s, _ := ms.Get(name)
		wg.Add(1)
		go func(seed int64) {
			defer wg.Done()
			apply(t, s, randomOps(seed, 1000))
		}(int64(i))
	}
	wg.Wait()

	want := make(map[string][]byte)
	for _, name := range names {
		s, _ := ms.Get(name)
		want[name] = stateBytes(t, s)
	}
	if err := ms.Close(); err != nil {
		t.Fatal(err)
	}

	ms, err = OpenMarkets(root, names, Config{Sync: SyncNever})
	if err != nil {
		t.Fatal(err)
	}
	defer ms.Close()
	for _, name := range names {
		s, _ := ms.Get(name)
		if !bytes.Equal(stateBytes(t, s), want[name]) {
			t.Errorf("market %s recovered a different state", name)
		}
	}
	if _, ok := ms.Get("DOGE-USD"); ok {
		t.Error("Get returned an unopened market")
	}
}

func TestOpenMarketsRejectsDuplicate(t *testing.T) {
	if _, err := OpenMarkets(t.TempDir(), []string{"A", "A"}, Config{}); err == nil {
		t.Fatal("duplicate market accepted")
	}
}

// TestSameInputSameOutput feeds the same workload to two fresh sequencers and
// requires identical results, including every trade.
func TestSameInputSameOutput(t *testing.T) {
	run := func() (string, []byte) {
		s := open(t, t.TempDir())
		defer s.Close()
		var log bytes.Buffer
		for _, o := range randomOps(7, 1500) {
			if o.submit != nil {
				r, err := s.Submit(*o.submit)
				fmt.Fprintf(&log, "%d %v %v\n", r.Seq, r.Trades, err)
			} else {
				r, err := s.Cancel(o.cancel)
				fmt.Fprintf(&log, "%d %v %v\n", r.Seq, r.Order.Remaining, err)
			}
		}
		return log.String(), stateBytes(t, s)
	}
	out1, st1 := run()
	out2, st2 := run()
	if out1 != out2 || !bytes.Equal(st1, st2) {
		t.Fatal("identical input produced different output")
	}
}

// TestFailStopOnWALError makes the WAL unwritable. The command that hits the
// error must not take effect, every later request must fail, and recovery must
// give the last acknowledged state.
func TestFailStopOnWALError(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	apply(t, s, randomOps(4, 200))
	want := stateBytes(t, s)

	s.log.Close() // later writes fail, as on a full or failed disk

	if _, err := s.Submit(limit(engine.Buy, "1", "1")); !errors.Is(err, ErrStopped) {
		t.Fatalf("submit on broken WAL: %v", err)
	}
	if _, err := s.Cancel(1); !errors.Is(err, ErrStopped) {
		t.Fatalf("cancel after fail-stop: %v", err)
	}
	if _, err := s.State(); !errors.Is(err, ErrStopped) {
		t.Fatalf("state after fail-stop: %v", err)
	}
	s.Close() // reports the already-closed file; nothing to check

	s = open(t, dir)
	defer s.Close()
	if !bytes.Equal(stateBytes(t, s), want) {
		t.Fatal("recovered state differs from last acknowledged state")
	}
}
