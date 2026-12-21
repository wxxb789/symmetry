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
// WAL binary format (https://sqlite.org/walformat.html) and fails closed if a
// non-empty `-wal` has a corrupt header, invalid page size, partial/truncated
// frame, or checksum mismatch within the active salt epoch.
//
// Why this is required: SQLite's own WAL recovery intentionally ignores a
// corrupt WAL header or stops silently at the first invalid frame, treating the
// remaining frames as absent. If pending worktree releases or locks sat in a
// corrupt/truncated `-wal`, SQLite's query view would report 0 rows and
// `PRAGMA quick_check` would return `ok`! Failing closed here ensures corrupt
// WAL bytes can never masquerade as a drained daemon.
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
	sawOlderSalt := false
	var olderSalt1, olderSalt2 uint32
	var olderS0, olderS1 uint32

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
			// SQLite reuses WAL file space across checkpoint cycles without
			// shrinking the file: once a frame has a prior checkpoint's salt,
			// every remaining frame from the prior cycle shares that prior
			// epoch's salt (with salt1 strictly less than current salt1 —
			// SQLite increments salt1 by 1 on each reset — or wraparound) and
			// maintains an unbroken cumulative checksum chain from the first
			// older-epoch frame onward. A corrupted frame in the current
			// commit whose salt bytes were overwritten will have an arbitrary
			// salt/checksum mismatch and fail closed here instead of silently
			// truncating the active WAL!
			pageNo := binary.BigEndian.Uint32(frameHdr[0:4])
			if pageNo == 0 {
				return fmt.Errorf("wal trailing frame %d has invalid page number 0", idx)
			}
			frameCk1 := binary.BigEndian.Uint32(frameHdr[16:20])
			frameCk2 := binary.BigEndian.Uint32(frameHdr[20:24])
			if !sawOlderSalt {
				// A legitimate prior checkpoint cycle has salt1 == current salt1 - 1
				// (or a prior increment) and non-zero salt. Any frame that disagrees
				// with the previous checkpoint salt1 (e.g. bit-flipped current frame)
				// fails closed immediately.
				if frameSalt1 != salt1-1 {
					return fmt.Errorf("wal frame %d salt mismatch (got %08x/%08x, active %08x/%08x): cannot prove clean checkpoint boundary", idx, frameSalt1, frameSalt2, salt1, salt2)
				}
				sawOlderSalt = true
				olderSalt1 = frameSalt1
				olderSalt2 = frameSalt2
				// Seed the older epoch's running checksum with the first older frame's
				// recorded cumulative checksum so every subsequent older-epoch frame
				// must form a cryptographically consistent chain.
				olderS0 = frameCk1
				olderS1 = frameCk2
				continue
			}
			if frameSalt1 != olderSalt1 || frameSalt2 != olderSalt2 {
				return fmt.Errorf("wal trailing frame %d salt changed within older suffix (%08x/%08x -> %08x/%08x)", idx, olderSalt1, olderSalt2, frameSalt1, frameSalt2)
			}
			olderS0, olderS1 = walChecksumBytes(bigEndianChecksum, frameHdr[0:8], olderS0, olderS1)
			olderS0, olderS1 = walChecksumBytes(bigEndianChecksum, pageBuf, olderS0, olderS1)
			if olderS0 != frameCk1 || olderS1 != frameCk2 {
				return fmt.Errorf("wal trailing frame %d checksum mismatch within older suffix", idx)
			}
			continue
		}
		if sawOlderSalt {
			return fmt.Errorf("wal frame %d re-entered current salt epoch after older/invalid salt frame", idx)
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
