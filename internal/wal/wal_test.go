package wal

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/enzo2088/matching_engine/internal/engine"
	"github.com/enzo2088/matching_engine/internal/fixed"
)

func sampleCommands() []Command {
	return []Command{
		{Kind: KindSubmit, Seq: 1, OrderID: 1, Side: engine.Sell, Type: engine.Limit, TIF: engine.GTC,
			Price: fixed.MustParse("100.5"), Quantity: fixed.MustParse("2")},
		{Kind: KindSubmit, Seq: 2, OrderID: 2, Side: engine.Buy, Type: engine.Market, TIF: engine.FOK,
			Quantity: fixed.MustParse("0.00000001")},
		{Kind: KindCancel, Seq: 3, OrderID: 1},
		{Kind: KindSubmit, Seq: 4, OrderID: 4, Side: engine.Buy, Type: engine.Limit, TIF: engine.PostOnly,
			Price: fixed.FromRaw(1<<62 + 7), Quantity: fixed.FromRaw(1<<63 - 1)},
	}
}

func TestCommandRoundTrip(t *testing.T) {
	for _, c := range sampleCommands() {
		b, err := AppendCommand(nil, c)
		if err != nil {
			t.Fatal(err)
		}
		got, err := DecodeCommand(b)
		if err != nil {
			t.Fatalf("decode %s: %v", c.Kind, err)
		}
		if got != c {
			t.Errorf("round trip:\n got %+v\nwant %+v", got, c)
		}
	}
}

func TestDecodeCommandRejects(t *testing.T) {
	submit, _ := AppendCommand(nil, sampleCommands()[0])
	cancel, _ := AppendCommand(nil, sampleCommands()[2])
	tests := map[string][]byte{
		"empty":         nil,
		"unknown kind":  append([]byte{9}, submit[1:]...),
		"short submit":  submit[:len(submit)-1],
		"long cancel":   append(append([]byte{}, cancel...), 0),
		"cancel as sub": append([]byte{byte(KindSubmit)}, cancel[1:]...),
	}
	for name, b := range tests {
		if _, err := DecodeCommand(b); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: err = %v, want ErrCorrupt", name, err)
		}
	}
	if _, err := AppendCommand(nil, Command{Kind: 0}); err == nil {
		t.Error("AppendCommand accepted kind 0")
	}
}

// writeLog writes cmds to a new log in dir, one Flush per command, and returns
// its path and the file size after each record.
func writeLog(t *testing.T, cmds []Command) (string, []int64) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "wal.log")
	w, err := OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	var ends []int64
	for _, c := range cmds {
		if err := w.Append(c); err != nil {
			t.Fatal(err)
		}
		if err := w.Flush(true); err != nil {
			t.Fatal(err)
		}
		ends = append(ends, fileSize(t, path))
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return path, ends
}

func replayAll(t *testing.T, path string) ([]Command, ReplayInfo, error) {
	t.Helper()
	var got []Command
	info, err := Replay(path, func(c Command) error {
		got = append(got, c)
		return nil
	})
	return got, info, err
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st.Size()
}

func TestReplayMissingFileIsEmpty(t *testing.T) {
	got, info, err := replayAll(t, filepath.Join(t.TempDir(), "none.log"))
	if err != nil || len(got) != 0 || info != (ReplayInfo{}) {
		t.Fatalf("got %d commands, %+v, %v", len(got), info, err)
	}
}

func TestReplayRoundTrip(t *testing.T) {
	cmds := sampleCommands()
	path, _ := writeLog(t, cmds)
	got, info, err := replayAll(t, path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, cmds) || info.Records != len(cmds) || info.TruncatedBytes != 0 {
		t.Fatalf("replay = %+v, %+v", got, info)
	}
}

func TestBatchedFlushIsOneWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wal.log")
	w, err := OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range sampleCommands() {
		if err := w.Append(c); err != nil {
			t.Fatal(err)
		}
	}
	if fileSize(t, path) != 0 {
		t.Fatal("Append wrote to the file before Flush")
	}
	if err := w.Flush(false); err != nil {
		t.Fatal(err)
	}
	w.Close()
	got, _, err := replayAll(t, path)
	if err != nil || len(got) != len(sampleCommands()) {
		t.Fatalf("got %d commands, %v", len(got), err)
	}
}

// TestReplayTruncatesTornTail cuts the file at every byte inside the last
// record, as a crash mid-write would. Replay must keep the earlier records,
// truncate the rest, and leave a log that accepts new appends.
func TestReplayTruncatesTornTail(t *testing.T) {
	cmds := sampleCommands()
	path, ends := writeLog(t, cmds)
	full, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	keep := ends[len(ends)-2]

	for cut := keep + 1; cut < ends[len(ends)-1]; cut++ {
		if err := os.WriteFile(path, full[:cut], 0o644); err != nil {
			t.Fatal(err)
		}
		got, info, err := replayAll(t, path)
		if err != nil {
			t.Fatalf("cut %d: %v", cut, err)
		}
		if !reflect.DeepEqual(got, cmds[:len(cmds)-1]) {
			t.Fatalf("cut %d: replayed %d commands, want %d", cut, len(got), len(cmds)-1)
		}
		if info.TruncatedBytes != cut-keep || fileSize(t, path) != keep {
			t.Fatalf("cut %d: truncated %d, size %d; want %d, %d", cut, info.TruncatedBytes, fileSize(t, path), cut-keep, keep)
		}
	}

	// The repaired log accepts the lost record again.
	w, err := OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Append(cmds[len(cmds)-1]); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(true); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if got, _, err := replayAll(t, path); err != nil || !reflect.DeepEqual(got, cmds) {
		t.Fatalf("after re-append: %d commands, %v", len(got), err)
	}
}

func TestReplayTruncatesZeroTail(t *testing.T) {
	cmds := sampleCommands()
	path, ends := writeLog(t, cmds)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.Write(make([]byte, 100))
	f.Close()

	got, info, err := replayAll(t, path)
	if err != nil || len(got) != len(cmds) {
		t.Fatalf("got %d commands, %v", len(got), err)
	}
	if info.TruncatedBytes != 100 || fileSize(t, path) != ends[len(ends)-1] {
		t.Fatalf("truncated %d, size %d", info.TruncatedBytes, fileSize(t, path))
	}
}

func TestReplayLastRecordBadChecksumIsTorn(t *testing.T) {
	cmds := sampleCommands()
	path, ends := writeLog(t, cmds)
	flipByte(t, path, ends[len(ends)-1]-1)

	got, info, err := replayAll(t, path)
	if err != nil || len(got) != len(cmds)-1 {
		t.Fatalf("got %d commands, %v", len(got), err)
	}
	if fileSize(t, path) != ends[len(ends)-2] || info.TruncatedBytes == 0 {
		t.Fatalf("size %d, truncated %d", fileSize(t, path), info.TruncatedBytes)
	}
}

func TestReplayLastRecordBadLengthIsTorn(t *testing.T) {
	cmds := sampleCommands()
	path, ends := writeLog(t, cmds)
	flipByte(t, path, ends[len(ends)-2]) // low byte of the last record's length

	got, _, err := replayAll(t, path)
	if err != nil || len(got) != len(cmds)-1 || fileSize(t, path) != ends[len(ends)-2] {
		t.Fatalf("got %d commands, size %d, err %v", len(got), fileSize(t, path), err)
	}
}

// TestReplayCorruptionInMiddle checks that damage followed by valid records is
// reported, not truncated away.
func TestReplayCorruptionInMiddle(t *testing.T) {
	tests := []struct {
		name string
		off  func(ends []int64) int64
	}{
		{"payload of first record", func(ends []int64) int64 { return headerSize + 3 }},
		{"checksum of second record", func(ends []int64) int64 { return ends[0] + 5 }},
		{"length of second record", func(ends []int64) int64 { return ends[0] }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, ends := writeLog(t, sampleCommands())
			before := fileSize(t, path)
			flipByte(t, path, tt.off(ends))
			_, _, err := replayAll(t, path)
			if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("err = %v, want ErrCorrupt", err)
			}
			if fileSize(t, path) != before {
				t.Fatal("Replay changed a corrupt file")
			}
		})
	}
}

func TestReplayStopsOnCallbackError(t *testing.T) {
	path, _ := writeLog(t, sampleCommands())
	stop := errors.New("stop")
	n := 0
	_, err := Replay(path, func(Command) error {
		n++
		if n == 2 {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) || n != 2 {
		t.Fatalf("err = %v after %d calls", err, n)
	}
}

func flipByte(t *testing.T, path string, off int64) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b[off] ^= 0xFF
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func sampleSnapshot() Snapshot {
	return Snapshot{
		Market:      "BTC-USD",
		Seq:         42,
		LastTradeID: 17,
		Orders: []engine.Order{
			{ID: 3, Market: "BTC-USD", Side: engine.Buy, Type: engine.Limit, TIF: engine.GTC,
				Price: fixed.MustParse("99"), Quantity: fixed.MustParse("2"), Remaining: fixed.MustParse("1.5"), Seq: 3},
			{ID: 9, Market: "BTC-USD", Side: engine.Sell, Type: engine.Limit, TIF: engine.PostOnly,
				Price: fixed.MustParse("101"), Quantity: fixed.MustParse("1"), Remaining: fixed.MustParse("1"), Seq: 9},
		},
	}
}

func TestSnapshotRoundTrip(t *testing.T) {
	for _, s := range []Snapshot{sampleSnapshot(), {Market: "X", Orders: []engine.Order{}}} {
		path := filepath.Join(t.TempDir(), "snapshot.bin")
		if err := WriteSnapshot(path, s); err != nil {
			t.Fatal(err)
		}
		got, ok, err := ReadSnapshot(path)
		if err != nil || !ok {
			t.Fatalf("ReadSnapshot: ok=%v err=%v", ok, err)
		}
		if !reflect.DeepEqual(got, s) {
			t.Fatalf("round trip:\n got %+v\nwant %+v", got, s)
		}
		if _, err := os.Stat(path + ".tmp"); !errors.Is(err, os.ErrNotExist) {
			t.Error("temporary file left behind")
		}
	}
}

func TestSnapshotEncodingIsDeterministic(t *testing.T) {
	a, _ := EncodeSnapshot(sampleSnapshot())
	b, _ := EncodeSnapshot(sampleSnapshot())
	if !bytes.Equal(a, b) {
		t.Fatal("equal snapshots encoded differently")
	}
}

func TestReadSnapshotMissing(t *testing.T) {
	_, ok, err := ReadSnapshot(filepath.Join(t.TempDir(), "none"))
	if ok || err != nil {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

// TestSnapshotDetectsAnyDamage flips every byte and truncates at every length.
func TestSnapshotDetectsAnyDamage(t *testing.T) {
	good, err := EncodeSnapshot(sampleSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	for i := range good {
		b := append([]byte{}, good...)
		b[i] ^= 0x01
		if _, err := DecodeSnapshot(b); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("flip byte %d: err = %v", i, err)
		}
	}
	for n := 0; n < len(good); n++ {
		if _, err := DecodeSnapshot(good[:n]); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("truncate to %d: err = %v", n, err)
		}
	}
}
