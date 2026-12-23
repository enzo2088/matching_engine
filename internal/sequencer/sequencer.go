// Package sequencer gives each market a single writer.
//
// A Sequencer owns one market's book, matcher, and write-ahead log, and runs
// them on one goroutine. Callers on any goroutine send it requests; it puts
// them in a total order, gives each a sequence number, and processes them in
// batches:
//
//  1. Validate each request. A request that is invalid on its own (zero
//     price, market order with a price, ...) is answered at once and gets no
//     sequence number.
//  2. Append the batch's commands to the WAL and flush once (group commit),
//     with an fsync if SyncEveryBatch is set.
//  3. Only then apply each command to the matcher and reply.
//
// A command therefore takes effect only after it is in the log, so a crash
// can lose unacknowledged requests but never acknowledged ones, and recovery
// can always rebuild the acknowledged state.
//
// Different markets have independent Sequencers and run in parallel. Nothing
// is shared between them.
//
// If the WAL write or the matcher fails, the Sequencer stops accepting work
// (fail-stop) and every later request returns the same error: memory and disk
// may disagree, and only a restart with recovery can reconcile them.
package sequencer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/enzo2088/matching_engine/internal/engine"
	"github.com/enzo2088/matching_engine/internal/fixed"
	"github.com/enzo2088/matching_engine/internal/orderbook"
	"github.com/enzo2088/matching_engine/internal/wal"
)

var (
	// ErrClosed means the Sequencer was closed before it processed the request.
	ErrClosed = errors.New("sequencer: closed")
	// ErrStopped wraps the error that put the Sequencer into fail-stop.
	ErrStopped = errors.New("sequencer: stopped after a fatal error")
)

// File names inside a market's directory.
const (
	walFile      = "wal.log"
	snapshotFile = "snapshot.bin"
)

// SyncPolicy controls fsync after each WAL flush.
type SyncPolicy uint8

const (
	// SyncEveryBatch fsyncs after every batch: acknowledged commands survive
	// a power loss. This is the default.
	SyncEveryBatch SyncPolicy = iota
	// SyncNever leaves durability to the OS: acknowledged commands survive a
	// process crash but may be lost on power loss. For benchmarks and tests.
	SyncNever
)

// Config configures one market's Sequencer.
type Config struct {
	Market string
	// Dir is the market's data directory. It holds the WAL and the snapshot
	// and is created if missing.
	Dir  string
	Sync SyncPolicy
	// MaxBatch caps how many queued requests one batch takes. Default 256.
	MaxBatch int
	// QueueSize is the request channel's buffer. Default 1024.
	QueueSize int
}

// OrderRequest is a new order. The Sequencer assigns its ID.
type OrderRequest struct {
	Side     engine.Side
	Type     engine.OrderType
	TIF      engine.TimeInForce // zero means engine.DefaultTIF(Type)
	Price    fixed.Decimal      // zero for market orders
	Quantity fixed.Decimal
}

// SubmitResult is the outcome of a logged order. Seq and Order.ID are set
// even when the engine rejected the order (FOK not fillable, post-only would
// trade), because that rejection was logged and is part of the history.
type SubmitResult struct {
	Seq    uint64
	Order  engine.Order // a copy of the order's state right after matching
	Trades []engine.Trade
}

// CancelResult is the outcome of a logged cancel.
type CancelResult struct {
	Seq   uint64
	Order engine.Order // the cancelled order, Remaining = cancelled quantity
}

// RecoveryInfo describes how Open rebuilt the state.
type RecoveryInfo struct {
	SnapshotSeq    uint64 // 0 if there was no snapshot
	Replayed       int    // WAL commands applied after the snapshot
	Skipped        int    // WAL commands already covered by the snapshot
	TruncatedBytes int64  // torn tail removed from the WAL
}

type requestKind uint8

const (
	reqSubmit requestKind = iota + 1
	reqCancel
	reqState
	reqSnapshot
)

type request struct {
	kind   requestKind
	order  OrderRequest
	cancel engine.OrderID
	reply  chan response
}

type response struct {
	submit SubmitResult
	cancel CancelResult
	state  wal.Snapshot
	err    error
}

// Sequencer is one market's single writer. Its methods are safe for
// concurrent use.
type Sequencer struct {
	cfg      Config
	recovery RecoveryInfo

	// Owned by the run goroutine after Open returns.
	book    *orderbook.Book
	matcher *engine.Matcher
	log     *wal.Writer
	seq     uint64 // last assigned sequence number
	fatal   error

	// Group-commit counters, owned by the run goroutine. Read them only
	// after Close, which orders them before the read.
	flushes     uint64
	flushedCmds uint64

	reqs      chan request
	quit      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error
}

// Open recovers the market from cfg.Dir and starts its goroutine.
//
// Recovery loads the snapshot, if any, then replays the WAL commands after
// it, truncating a torn tail. Sequence numbers must continue without gaps; a
// gap means lost commands and Open fails rather than guess.
func Open(cfg Config) (*Sequencer, error) {
	if cfg.Market == "" || strings.ContainsAny(cfg.Market, `/\`) || cfg.Market == "." || cfg.Market == ".." {
		return nil, fmt.Errorf("sequencer: invalid market name %q", cfg.Market)
	}
	if cfg.MaxBatch <= 0 {
		cfg.MaxBatch = 256
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 1024
	}
	if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
		return nil, err
	}

	s := &Sequencer{
		cfg:  cfg,
		book: orderbook.New(),
		reqs: make(chan request, cfg.QueueSize),
		quit: make(chan struct{}),
		done: make(chan struct{}),
	}
	if err := s.recover(); err != nil {
		return nil, fmt.Errorf("sequencer %s: recovery: %w", cfg.Market, err)
	}
	w, err := wal.OpenWriter(filepath.Join(cfg.Dir, walFile))
	if err != nil {
		return nil, err
	}
	s.log = w
	go s.run()
	return s, nil
}

func (s *Sequencer) recover() error {
	snap, ok, err := wal.ReadSnapshot(filepath.Join(s.cfg.Dir, snapshotFile))
	if err != nil {
		return err
	}
	s.matcher = engine.NewMatcher(s.book)
	if ok {
		if snap.Market != s.cfg.Market {
			return fmt.Errorf("snapshot is for market %q", snap.Market)
		}
		for i := range snap.Orders {
			o := snap.Orders[i]
			if err := s.book.Add(&o); err != nil {
				return fmt.Errorf("snapshot order %d: %w", o.ID, err)
			}
		}
		s.matcher = engine.RestoreMatcher(s.book, snap.LastTradeID)
		s.seq = snap.Seq
		s.recovery.SnapshotSeq = snap.Seq
	}

	info, err := wal.Replay(filepath.Join(s.cfg.Dir, walFile), func(c wal.Command) error {
		if c.Seq <= s.seq {
			s.recovery.Skipped++
			return nil
		}
		if c.Seq != s.seq+1 {
			return fmt.Errorf("WAL jumps from seq %d to %d", s.seq, c.Seq)
		}
		// Rejections replay as rejections; anything else means the log and
		// the engine disagree.
		if _, _, err := s.apply(c); err != nil && !isRejection(err) {
			return fmt.Errorf("replaying seq %d: %w", c.Seq, err)
		}
		s.seq = c.Seq
		s.recovery.Replayed++
		return nil
	})
	s.recovery.TruncatedBytes = info.TruncatedBytes
	return err
}

// Recovery reports what Open did to rebuild the state.
func (s *Sequencer) Recovery() RecoveryInfo { return s.recovery }

// Submit sequences, logs, and matches a new order. A non-nil error with a
// non-zero result Seq is an engine rejection (errors.Is ErrFOKNotFillable or
// ErrPostOnlyWouldTrade): the command was logged and the book is unchanged.
func (s *Sequencer) Submit(r OrderRequest) (SubmitResult, error) {
	resp := s.do(request{kind: reqSubmit, order: r})
	return resp.submit, resp.err
}

// Cancel sequences, logs, and applies a cancel. Cancelling an order that is
// not resting returns engine.ErrOrderNotResting with the result's Seq set.
func (s *Sequencer) Cancel(id engine.OrderID) (CancelResult, error) {
	resp := s.do(request{kind: reqCancel, cancel: id})
	return resp.cancel, resp.err
}

// State returns the market's current state, consistent with every request
// processed so far. Encoding it gives the same bytes as a snapshot file.
func (s *Sequencer) State() (wal.Snapshot, error) {
	resp := s.do(request{kind: reqState})
	return resp.state, resp.err
}

// Snapshot writes the current state to the market's snapshot file, so the
// next recovery replays only the commands after it. The WAL is not trimmed;
// replay skips the commands the snapshot covers.
func (s *Sequencer) Snapshot() error {
	return s.do(request{kind: reqSnapshot}).err
}

// Close stops the goroutine after the batch in progress and closes the WAL.
// Requests not yet processed return ErrClosed.
func (s *Sequencer) Close() error {
	s.closeOnce.Do(func() {
		close(s.quit)
		<-s.done
		s.closeErr = s.log.Close()
	})
	return s.closeErr
}

func (s *Sequencer) do(r request) response {
	r.reply = make(chan response, 1)
	select {
	case s.reqs <- r:
	case <-s.done:
		return response{err: ErrClosed}
	}
	select {
	case resp := <-r.reply:
		return resp
	case <-s.done:
		// The request may have been answered just before the goroutine exited.
		select {
		case resp := <-r.reply:
			return resp
		default:
			return response{err: ErrClosed}
		}
	}
}

func (s *Sequencer) run() {
	defer close(s.done)
	batch := make([]request, 0, s.cfg.MaxBatch)
	for {
		select {
		case <-s.quit:
			s.drainClosed()
			return
		case r := <-s.reqs:
			batch = append(batch[:0], r)
		fill:
			for len(batch) < s.cfg.MaxBatch {
				select {
				case r := <-s.reqs:
					batch = append(batch, r)
				default:
					break fill
				}
			}
			s.process(batch)
		}
	}
}

func (s *Sequencer) drainClosed() {
	for {
		select {
		case r := <-s.reqs:
			r.reply <- response{err: ErrClosed}
		default:
			return
		}
	}
}

// pending is a sequenced command waiting for its batch to be flushed.
type pending struct {
	req request
	cmd wal.Command
}

// process handles one batch in arrival order. State and snapshot requests
// must see every command before them applied, so they first commit the
// commands collected so far.
func (s *Sequencer) process(batch []request) {
	var cmds []pending
	for _, r := range batch {
		if s.fatal != nil {
			r.reply <- response{err: s.fatal}
			continue
		}
		switch r.kind {
		case reqState, reqSnapshot:
			s.commit(cmds)
			cmds = cmds[:0]
			if s.fatal != nil {
				r.reply <- response{err: s.fatal}
				continue
			}
			st := s.state()
			if r.kind == reqState {
				r.reply <- response{state: st}
				continue
			}
			r.reply <- response{err: wal.WriteSnapshot(filepath.Join(s.cfg.Dir, snapshotFile), st)}
		case reqSubmit, reqCancel:
			cmd, err := s.sequence(r)
			if err != nil {
				r.reply <- response{err: err}
				continue
			}
			if err := s.log.Append(cmd); err != nil {
				s.stop(err)
				r.reply <- response{err: s.fatal}
				continue
			}
			cmds = append(cmds, pending{r, cmd})
		}
	}
	s.commit(cmds)
}

// sequence validates a request and turns it into a command with the next
// sequence number. Invalid requests consume no sequence number.
func (s *Sequencer) sequence(r request) (wal.Command, error) {
	next := s.seq + 1
	if r.kind == reqCancel {
		s.seq = next
		return wal.Command{Kind: wal.KindCancel, Seq: next, OrderID: r.cancel}, nil
	}
	o := r.order
	tif := o.TIF
	if tif == 0 {
		tif = engine.DefaultTIF(o.Type)
	}
	// The order ID is the submit command's sequence number: unique and
	// increasing within the market, so an ID can never be reused.
	if _, err := engine.NewOrderTIF(engine.OrderID(next), s.cfg.Market, o.Side, o.Type, tif, o.Price, o.Quantity); err != nil {
		return wal.Command{}, err
	}
	s.seq = next
	return wal.Command{
		Kind: wal.KindSubmit, Seq: next, OrderID: engine.OrderID(next),
		Side: o.Side, Type: o.Type, TIF: tif, Price: o.Price, Quantity: o.Quantity,
	}, nil
}

// commit flushes the batch's commands to the WAL, then applies and answers
// each. Nothing is applied unless the flush succeeded.
func (s *Sequencer) commit(cmds []pending) {
	if len(cmds) == 0 {
		return
	}
	if s.fatal == nil {
		if err := s.log.Flush(s.cfg.Sync == SyncEveryBatch); err != nil {
			s.stop(err)
		}
		s.flushes++
		s.flushedCmds += uint64(len(cmds))
	}
	for _, p := range cmds {
		if s.fatal != nil {
			p.req.reply <- response{err: s.fatal}
			continue
		}
		res, order, err := s.apply(p.cmd)
		if err != nil && !isRejection(err) {
			s.stop(err)
			p.req.reply <- response{err: s.fatal}
			continue
		}
		resp := response{err: err}
		if p.cmd.Kind == wal.KindSubmit {
			resp.submit = SubmitResult{Seq: p.cmd.Seq, Order: order, Trades: res}
		} else {
			resp.cancel = CancelResult{Seq: p.cmd.Seq, Order: order}
		}
		p.req.reply <- resp
	}
}

// apply runs one logged command through the matcher. It is the only code
// that mutates the book, and both live processing and recovery use it, so
// replay follows exactly the same path. An engine rejection is returned as
// the error and is not fatal.
func (s *Sequencer) apply(c wal.Command) ([]engine.Trade, engine.Order, error) {
	switch c.Kind {
	case wal.KindSubmit:
		o, err := engine.NewOrderTIF(c.OrderID, s.cfg.Market, c.Side, c.Type, c.TIF, c.Price, c.Quantity)
		if err != nil {
			// Only valid orders are logged, so this is corruption or a bug.
			return nil, engine.Order{}, fmt.Errorf("logged order is invalid: %w", err)
		}
		trades, err := s.matcher.Submit(o, c.Seq)
		return trades, *o, err
	case wal.KindCancel:
		o, err := s.matcher.Cancel(c.OrderID)
		if err != nil {
			return nil, engine.Order{}, err
		}
		return nil, *o, nil
	}
	return nil, engine.Order{}, fmt.Errorf("unknown command kind %s", c.Kind)
}

// isRejection reports whether err is a normal, state-dependent engine
// outcome rather than a failure.
func isRejection(err error) bool {
	return errors.Is(err, engine.ErrFOKNotFillable) ||
		errors.Is(err, engine.ErrPostOnlyWouldTrade) ||
		errors.Is(err, engine.ErrOrderNotResting)
}

func (s *Sequencer) stop(err error) {
	if s.fatal == nil {
		s.fatal = fmt.Errorf("%w: %w", ErrStopped, err)
	}
}

// state copies the book and counters. Orders are listed in matching
// priority, so the copy is deterministic.
func (s *Sequencer) state() wal.Snapshot {
	st := wal.Snapshot{Market: s.cfg.Market, Seq: s.seq, LastTradeID: s.matcher.LastTradeID()}
	for _, side := range []engine.Side{engine.Buy, engine.Sell} {
		for o := range s.book.Orders(side) {
			st.Orders = append(st.Orders, *o)
		}
	}
	return st
}
