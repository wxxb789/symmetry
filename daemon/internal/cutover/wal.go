package cutover

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

const (
	walMagicLittleEndian = 0x377f0682
	walMagicBigEndian    = 0x377f0683
	walFormatVersion     = 3007000
	walHeaderSize        = 32
	walFrameHeaderSize   = 24
)

// verifyWALIntegrity parses an existing `-wal` file against the official SQLite
// WAL binary format (https://sqlite.org/fileformat2.html#walformat) and fails
// closed if a non-empty `-wal` has a corrupt header, invalid page size,
// partial/truncated frame, or ANY frame whose salt/checksum does not form an
// unbroken current-epoch WAL chain.
//
// Why this is required: SQLite's own WAL recovery intentionally ignores a
// corrupt WAL header or stops silently at the first invalid frame, treating the
// remaining frames as absent. If pending worktree releases or locks sat in a
// corrupt/truncated `-wal`, SQLite's query view would report 0 rows and
// `PRAGMA quick_check` would return `ok`!
//
// Likewise, if SQLite has un-truncated older-checkpoint suffix frames after a
// WAL reset (salt mismatch on trailing frames), no offline header-only parser
// can mathematically distinguish a legitimate prior-epoch suffix from a
// corrupted final commit frame whose salt was clobbered — so this verifier
// fails closed on ANY salt-mismatched frame. Operators MUST preserve both
// `state.db` and `state.db-wal` intact and hold cutover until the discrepancy
// is investigated; never blindly checkpoint or truncate away unverified WAL
// bytes.
func verifyWALIntegrity(walPath string) error {
	f, err := os.Open(walPath)
	if err != nil {
		return fmt.Errorf("open wal: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat wal: %w", err)
	}
	size := info.Size()
	if size == 0 {
		return nil // 0-byte truncated WAL after checkpoint is valid and empty.
	}
	if size < walHeaderSize {
		return fmt.Errorf("wal file truncated (%d bytes < %d-byte header)", size, walHeaderSize)
	}

	r := bufio.NewReaderSize(f, 64*1024)
	var hdr [walHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return fmt.Errorf("read wal header: %w", err)
	}

	magic := binary.BigEndian.Uint32(hdr[0:4])
	var bigEndianChecksum bool
	switch magic {
	case walMagicLittleEndian:
		bigEndianChecksum = false
	case walMagicBigEndian:
		bigEndianChecksum = true
	default:
		return fmt.Errorf("invalid wal magic 0x%08x", magic)
	}

	formatVer := binary.BigEndian.Uint32(hdr[4:8])
	if formatVer != walFormatVersion {
		return fmt.Errorf("unsupported wal format version %d", formatVer)
	}

	pageSize := binary.BigEndian.Uint32(hdr[8:12])
	if pageSize < 512 || pageSize > 65536 || (pageSize&(pageSize-1)) != 0 {
		return fmt.Errorf("invalid wal page size %d", pageSize)
	}

	salt1 := binary.BigEndian.Uint32(hdr[16:20])
	salt2 := binary.BigEndian.Uint32(hdr[20:24])
	hdrCk1 := binary.BigEndian.Uint32(hdr[24:28])
	hdrCk2 := binary.BigEndian.Uint32(hdr[28:32])

	calcCk1, calcCk2 := walChecksumBytes(bigEndianChecksum, hdr[0:24], 0, 0)
	if calcCk1 != hdrCk1 || calcCk2 != hdrCk2 {
		return fmt.Errorf("wal header checksum mismatch (got %08x/%08x, want %08x/%08x)", calcCk1, calcCk2, hdrCk1, hdrCk2)
	}

	remaining := size - walHeaderSize
	frameLen := int64(walFrameHeaderSize) + int64(pageSize)
	if remaining%frameLen != 0 {
		return fmt.Errorf("wal contains partial/truncated trailing frame (%d remaining bytes not a multiple of frame size %d)", remaining, frameLen)
	}

	numFrames := remaining / frameLen
	frameHdr := make([]byte, walFrameHeaderSize)
	pageBuf := make([]byte, pageSize)
	s0, s1 := calcCk1, calcCk2

	for idx := int64(0); idx < numFrames; idx++ {
		if _, err := io.ReadFull(r, frameHdr); err != nil {
			return fmt.Errorf("read wal frame %d header: %w", idx, err)
		}
		if _, err := io.ReadFull(r, pageBuf); err != nil {
			return fmt.Errorf("read wal frame %d page: %w", idx, err)
		}

		frameSalt1 := binary.BigEndian.Uint32(frameHdr[8:12])
		frameSalt2 := binary.BigEndian.Uint32(frameHdr[12:16])
		if frameSalt1 != salt1 || frameSalt2 != salt2 {
			return fmt.Errorf("wal frame %d salt mismatch (got %08x/%08x, active %08x/%08x): preserve state.db and state.db-wal and hold cutover until WAL discrepancy is resolved", idx, frameSalt1, frameSalt2, salt1, salt2)
		}

		pageNo := binary.BigEndian.Uint32(frameHdr[0:4])
		if pageNo == 0 {
			return fmt.Errorf("wal frame %d has invalid page number 0", idx)
		}

		frameCk1 := binary.BigEndian.Uint32(frameHdr[16:20])
		frameCk2 := binary.BigEndian.Uint32(frameHdr[20:24])
		s0, s1 = walChecksumBytes(bigEndianChecksum, frameHdr[0:8], s0, s1)
		s0, s1 = walChecksumBytes(bigEndianChecksum, pageBuf, s0, s1)
		if s0 != frameCk1 || s1 != frameCk2 {
			return fmt.Errorf("wal frame %d checksum mismatch (got %08x/%08x, want %08x/%08x)", idx, s0, s1, frameCk1, frameCk2)
		}
	}

	// Ensure no unexpected trailing bytes remain.
	var extra [1]byte
	if n, err := r.Read(extra[:]); n > 0 || (err != nil && !errors.Is(err, io.EOF)) {
		return fmt.Errorf("unexpected trailing bytes in wal")
	}
	return nil
}

func walChecksumBytes(bigEndian bool, data []byte, s0, s1 uint32) (uint32, uint32) {
	for i := 0; i+8 <= len(data); i += 8 {
		var x0, x1 uint32
		if bigEndian {
			x0 = binary.BigEndian.Uint32(data[i : i+4])
			x1 = binary.BigEndian.Uint32(data[i+4 : i+8])
		} else {
			x0 = binary.LittleEndian.Uint32(data[i : i+4])
			x1 = binary.LittleEndian.Uint32(data[i+4 : i+8])
		}
		s0 += x0 + s1
		s1 += x1 + s0
	}
	return s0, s1
}
