package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"

	"github.com/enzo2088/matching_engine/internal/engine"
	"github.com/enzo2088/matching_engine/internal/fixed"
)

// Snapshot is the complete state of one market after the command with
// sequence number Seq has been applied.
type Snapshot struct {
	Market      string
	Seq         uint64
	LastTradeID engine.TradeID
	// Orders holds every resting order in matching priority: bids then asks,
	// best price first, oldest first within a price. Re-adding them to an
	// empty book in this order rebuilds the same queues.
	Orders []engine.Order
}

// Snapshot encoding:
//
//	magic(8) marketLen(2) market seq(8) lastTradeID(8) count(4)
//	count × order: id(8) side(1) type(1) tif(1) price(8) qty(8) remaining(8) seq(8)
//	crc32c(4) over everything before it
const (
	snapshotMagic = "MESNAP\x00\x01" // last byte is the format version
	orderSize     = 43
)

// EncodeSnapshot returns the binary encoding of s. Equal snapshots encode to
// equal bytes, so tests can compare states byte for byte.
func EncodeSnapshot(s Snapshot) ([]byte, error) {
	if len(s.Market) > 0xFFFF {
		return nil, fmt.Errorf("wal: market name too long")
	}
	b := make([]byte, 0, len(snapshotMagic)+2+len(s.Market)+20+len(s.Orders)*orderSize+4)
	b = append(b, snapshotMagic...)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(s.Market)))
	b = append(b, s.Market...)
	b = binary.LittleEndian.AppendUint64(b, s.Seq)
	b = binary.LittleEndian.AppendUint64(b, uint64(s.LastTradeID))
	b = binary.LittleEndian.AppendUint32(b, uint32(len(s.Orders)))
	for _, o := range s.Orders {
		b = binary.LittleEndian.AppendUint64(b, uint64(o.ID))
		b = append(b, byte(o.Side), byte(o.Type), byte(o.TIF))
		b = binary.LittleEndian.AppendUint64(b, uint64(o.Price.Raw()))
		b = binary.LittleEndian.AppendUint64(b, uint64(o.Quantity.Raw()))
		b = binary.LittleEndian.AppendUint64(b, uint64(o.Remaining.Raw()))
		b = binary.LittleEndian.AppendUint64(b, o.Seq)
	}
	return binary.LittleEndian.AppendUint32(b, crc32.Checksum(b, castagnoli)), nil
}

// DecodeSnapshot parses an encoded snapshot. It checks the checksum and the
// structure; the book checks each order when it is re-added.
func DecodeSnapshot(b []byte) (Snapshot, error) {
	var s Snapshot
	if len(b) < len(snapshotMagic)+4 {
		return s, fmt.Errorf("%w: snapshot too short", ErrCorrupt)
	}
	body, sum := b[:len(b)-4], binary.LittleEndian.Uint32(b[len(b)-4:])
	if crc32.Checksum(body, castagnoli) != sum {
		return s, fmt.Errorf("%w: snapshot checksum mismatch", ErrCorrupt)
	}
	if string(body[:len(snapshotMagic)]) != snapshotMagic {
		return s, fmt.Errorf("%w: not a snapshot or unsupported version", ErrCorrupt)
	}
	r := reader{b: body[len(snapshotMagic):]}
	s.Market = string(r.bytes(int(r.u16())))
	s.Seq = r.u64()
	s.LastTradeID = engine.TradeID(r.u64())
	n := r.u32()
	if r.err == nil && uint64(n)*orderSize != uint64(len(r.b)) {
		return s, fmt.Errorf("%w: snapshot has %d bytes for %d orders", ErrCorrupt, len(r.b), n)
	}
	s.Orders = make([]engine.Order, 0, n)
	for i := uint32(0); i < n && r.err == nil; i++ {
		o := engine.Order{Market: s.Market}
		o.ID = engine.OrderID(r.u64())
		o.Side = engine.Side(r.u8())
		o.Type = engine.OrderType(r.u8())
		o.TIF = engine.TimeInForce(r.u8())
		o.Price = fixed.FromRaw(int64(r.u64()))
		o.Quantity = fixed.FromRaw(int64(r.u64()))
		o.Remaining = fixed.FromRaw(int64(r.u64()))
		o.Seq = r.u64()
		s.Orders = append(s.Orders, o)
	}
	if r.err != nil {
		return Snapshot{}, r.err
	}
	return s, nil
}

// WriteSnapshot stores s at path atomically: it writes a temporary file,
// fsyncs it, renames it over path, and fsyncs the directory. A crash at any
// point leaves either the old snapshot or the new one, never a mix.
func WriteSnapshot(path string, s Snapshot) error {
	b, err := EncodeSnapshot(s)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// ReadSnapshot loads the snapshot at path. ok is false if there is none.
func ReadSnapshot(path string) (s Snapshot, ok bool, err error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Snapshot{}, false, nil
	}
	if err != nil {
		return Snapshot{}, false, err
	}
	s, err = DecodeSnapshot(b)
	if err != nil {
		return Snapshot{}, false, fmt.Errorf("%s: %w", path, err)
	}
	return s, true, nil
}

// reader reads fixed-size little-endian fields and records the first short
// read, so decoding can check the error once at the end.
type reader struct {
	b   []byte
	err error
}

func (r *reader) take(n int) []byte {
	if r.err != nil {
		return nil
	}
	if len(r.b) < n {
		r.err = fmt.Errorf("%w: snapshot truncated", ErrCorrupt)
		return nil
	}
	out := r.b[:n]
	r.b = r.b[n:]
	return out
}

func (r *reader) bytes(n int) []byte { return r.take(n) }

func (r *reader) u8() uint8 {
	if b := r.take(1); b != nil {
		return b[0]
	}
	return 0
}

func (r *reader) u16() uint16 {
	if b := r.take(2); b != nil {
		return binary.LittleEndian.Uint16(b)
	}
	return 0
}

func (r *reader) u32() uint32 {
	if b := r.take(4); b != nil {
		return binary.LittleEndian.Uint32(b)
	}
	return 0
}

func (r *reader) u64() uint64 {
	if b := r.take(8); b != nil {
		return binary.LittleEndian.Uint64(b)
	}
	return 0
}
