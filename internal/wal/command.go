// Package wal persists one market's command stream and snapshots of its book.
//
// The log records inputs, not outputs: each record is a command (submit or
// cancel) with the sequence number the sequencer gave it. Matching is
// deterministic, so replaying the commands in order rebuilds the same book,
// the same trades, and the same trade IDs. Outputs need no separate log.
//
// Commands whose outcome depends on book state are logged even when the
// engine rejects them (FOK not fillable, post-only would trade, cancel of an
// order that is not resting); replay reaches the same rejection. Requests that
// are invalid on their own, such as a zero price, are rejected before they
// get a sequence number and are never logged.
//
// All integers are little-endian. Records use fixed-size fields so the format
// has one encoding per command and needs no schema library.
package wal

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/enzo2088/matching_engine/internal/engine"
	"github.com/enzo2088/matching_engine/internal/fixed"
)

// ErrCorrupt means stored data failed a checksum or could not be decoded.
var ErrCorrupt = errors.New("wal: corrupt data")

// Kind identifies a command.
type Kind uint8

const (
	KindSubmit Kind = iota + 1
	KindCancel
)

func (k Kind) String() string {
	switch k {
	case KindSubmit:
		return "SUBMIT"
	case KindCancel:
		return "CANCEL"
	}
	return fmt.Sprintf("Kind(%d)", uint8(k))
}

// Command is one logged input to a market. For KindCancel only Seq and
// OrderID are meaningful.
type Command struct {
	Kind     Kind
	Seq      uint64
	OrderID  engine.OrderID
	Side     engine.Side
	Type     engine.OrderType
	TIF      engine.TimeInForce
	Price    fixed.Decimal
	Quantity fixed.Decimal
}

// Encoded sizes:
//
//	submit: kind(1) seq(8) id(8) side(1) type(1) tif(1) price(8) qty(8)
//	cancel: kind(1) seq(8) id(8)
const (
	submitSize = 36
	cancelSize = 17
)

// AppendCommand appends the encoding of c to dst.
func AppendCommand(dst []byte, c Command) ([]byte, error) {
	switch c.Kind {
	case KindSubmit, KindCancel:
	default:
		return dst, fmt.Errorf("wal: cannot encode command kind %s", c.Kind)
	}
	dst = append(dst, byte(c.Kind))
	dst = binary.LittleEndian.AppendUint64(dst, c.Seq)
	dst = binary.LittleEndian.AppendUint64(dst, uint64(c.OrderID))
	if c.Kind == KindCancel {
		return dst, nil
	}
	dst = append(dst, byte(c.Side), byte(c.Type), byte(c.TIF))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(c.Price.Raw()))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(c.Quantity.Raw()))
	return dst, nil
}

// DecodeCommand decodes one command. b must be exactly one encoded command.
// It checks structure only; whether the order is valid is the engine's call.
func DecodeCommand(b []byte) (Command, error) {
	if len(b) == 0 {
		return Command{}, fmt.Errorf("%w: empty command", ErrCorrupt)
	}
	c := Command{Kind: Kind(b[0])}
	want := 0
	switch c.Kind {
	case KindSubmit:
		want = submitSize
	case KindCancel:
		want = cancelSize
	default:
		return Command{}, fmt.Errorf("%w: unknown command kind %d", ErrCorrupt, b[0])
	}
	if len(b) != want {
		return Command{}, fmt.Errorf("%w: %s command is %d bytes, want %d", ErrCorrupt, c.Kind, len(b), want)
	}
	c.Seq = binary.LittleEndian.Uint64(b[1:9])
	c.OrderID = engine.OrderID(binary.LittleEndian.Uint64(b[9:17]))
	if c.Kind == KindCancel {
		return c, nil
	}
	c.Side = engine.Side(b[17])
	c.Type = engine.OrderType(b[18])
	c.TIF = engine.TimeInForce(b[19])
	c.Price = fixed.FromRaw(int64(binary.LittleEndian.Uint64(b[20:28])))
	c.Quantity = fixed.FromRaw(int64(binary.LittleEndian.Uint64(b[28:36])))
	return c, nil
}
