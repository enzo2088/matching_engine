package wal

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
)

// Record framing: every command is stored as
//
//	length(4) crc32c(4) payload(length)
//
// where crc32c is the Castagnoli CRC of the payload.
const (
	headerSize = 8
	// maxRecordSize bounds the length field. It is far above any command, so
	// a larger value can only be garbage.
	maxRecordSize = 1 << 16
	// maxFrame is the largest valid frame: a header and a submit command.
	maxFrame = headerSize + submitSize
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// Writer appends commands to a log file. Append only buffers; Flush writes
// the buffer and, if asked, fsyncs. It is not safe for concurrent use; the
// market's sequencer is its only user.
//
// After any error the file may end in a partial record. The caller must stop
// writing (fail-stop); the next Replay truncates the partial record.
type Writer struct {
	f   *os.File
	buf []byte
}

// OpenWriter opens path for appending, creating it if needed. Call Replay on
// the same path first, so a torn tail is truncated before new records follow
// it.
func OpenWriter(path string) (*Writer, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	// Make the file's directory entry durable, in case it was just created.
	if err := syncDir(filepath.Dir(path)); err != nil {
		f.Close()
		return nil, err
	}
	return &Writer{f: f}, nil
}

// Append encodes c into the write buffer. Nothing reaches the file until
// Flush.
func (w *Writer) Append(c Command) error {
	start := len(w.buf)
	w.buf = append(w.buf, make([]byte, headerSize)...)
	buf, err := AppendCommand(w.buf, c)
	if err != nil {
		w.buf = w.buf[:start]
		return err
	}
	w.buf = buf
	payload := w.buf[start+headerSize:]
	binary.LittleEndian.PutUint32(w.buf[start:], uint32(len(payload)))
	binary.LittleEndian.PutUint32(w.buf[start+4:], crc32.Checksum(payload, castagnoli))
	return nil
}

// Flush writes buffered records in one write call. If sync is true it then
// fsyncs, so the records survive a power loss. Grouping many commands into
// one Flush is what makes group commit cheap.
func (w *Writer) Flush(sync bool) error {
	if len(w.buf) > 0 {
		_, err := w.f.Write(w.buf)
		w.buf = w.buf[:0]
		if err != nil {
			return err
		}
	}
	if sync {
		return w.f.Sync()
	}
	return nil
}

// Close closes the file. It does not flush: the sequencer flushes before it
// applies any command, so unflushed records were never acknowledged.
func (w *Writer) Close() error { return w.f.Close() }

// ReplayInfo describes what Replay found.
type ReplayInfo struct {
	Records        int   // records passed to fn
	TruncatedBytes int64 // bytes of torn tail removed from the end of the file
}

// Replay reads every record in path in order and passes it to fn. A missing
// file is an empty log.
//
// A crash during a write can leave a torn tail: a partial or garbled last
// record (shorter than the largest frame), or zero bytes after the last
// complete record. Replay truncates such a tail and reports it in ReplayInfo.
// Any other bad record is corruption: Replay returns ErrCorrupt without
// changing the file, because truncating there would silently drop the valid
// commands after it.
//
// Limitation: a crash can in principle persist a later page of a batch before
// an earlier one, leaving non-zero garbage followed by records. Replay reports
// that as corruption rather than guessing; none of that batch was
// acknowledged, so an operator may truncate at the reported offset.
//
// If fn returns an error, Replay stops and returns it.
func Replay(path string, fn func(Command) error) (ReplayInfo, error) {
	var info ReplayInfo
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return info, nil
	}
	if err != nil {
		return info, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return info, err
	}
	size := st.Size()

	r := bufio.NewReaderSize(f, 1<<16)
	var hdr [headerSize]byte
	payload := make([]byte, 0, submitSize)
	var off int64 // start of the record being read

	// bad decides what to do with an unreadable record at off.
	bad := func(reason string) (ReplayInfo, error) {
		zero, err := allZero(f, off, size)
		if err != nil {
			return info, err
		}
		// A torn write damages only the last record, so it leaves fewer
		// bytes than the largest frame. More bytes than that cannot be one
		// torn record, even if a garbled length field claims otherwise.
		torn := zero || (tornAt(reason) && size-off <= maxFrame)
		if !torn {
			return info, fmt.Errorf("%w: %s at offset %d of %s", ErrCorrupt, reason, off, path)
		}
		if err := f.Truncate(off); err != nil {
			return info, err
		}
		if err := f.Sync(); err != nil {
			return info, err
		}
		info.TruncatedBytes = size - off
		return info, nil
	}

	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if err == io.EOF {
				return info, nil
			}
			if err == io.ErrUnexpectedEOF {
				return bad(reasonShort)
			}
			return info, err
		}
		n := int64(binary.LittleEndian.Uint32(hdr[0:4]))
		end := off + headerSize + n
		if n == 0 || n > maxRecordSize {
			if end > size {
				return bad(reasonShort)
			}
			return bad("invalid record length")
		}
		if int64(cap(payload)) < n {
			payload = make([]byte, n)
		}
		payload = payload[:n]
		if _, err := io.ReadFull(r, payload); err != nil {
			if err == io.ErrUnexpectedEOF || err == io.EOF {
				return bad(reasonShort)
			}
			return info, err
		}
		if crc32.Checksum(payload, castagnoli) != binary.LittleEndian.Uint32(hdr[4:8]) {
			if end == size {
				return bad(reasonLastChecksum)
			}
			return bad("checksum mismatch")
		}
		c, err := DecodeCommand(payload)
		if err != nil {
			// The checksum matched, so these bytes were written on purpose:
			// a format mismatch or a bug, never a torn write.
			return info, fmt.Errorf("%w (offset %d of %s)", err, off, path)
		}
		if err := fn(c); err != nil {
			return info, err
		}
		info.Records++
		off = end
	}
}

// Reasons that by themselves mark a torn tail: the record runs past the end
// of the file, or it is the last record and its checksum fails.
const (
	reasonShort        = "record runs past end of file"
	reasonLastChecksum = "last record fails checksum"
)

func tornAt(reason string) bool {
	return reason == reasonShort || reason == reasonLastChecksum
}

// allZero reports whether bytes [off, size) of f are all zero. Some
// filesystems extend a file's size before its data reaches disk, so a crash
// can leave zeros after the last complete record.
func allZero(f *os.File, off, size int64) (bool, error) {
	buf := make([]byte, 32<<10)
	sr := io.NewSectionReader(f, off, size-off)
	for {
		n, err := sr.Read(buf)
		for _, b := range buf[:n] {
			if b != 0 {
				return false, nil
			}
		}
		if err == io.EOF {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// syncDir fsyncs a directory so that file creations and renames in it are
// durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
