package collector

import (
	"bufio"
	"bytes"
	"errors"
	"io"
)

// ReadRecordAt reads one newline-terminated JSONL line starting at offset from
// path after checking expectedFileID (when non-empty). Decoders use it to
// reconstruct model/tool/deferred metadata from opaque continuation offsets
// without storing raw transcript text in durable cursor state.
// ReadRecordAtFn is the native-record reader used by the engine-owned deferral
// queue. Tests replace it to exercise transient and terminal I/O fencing.
var ReadRecordAtFn = ReadRecordAt

func ReadRecordAt(path string, offset int64, expectedFileID string) ([]byte, error) {
	file, info, err := OpenRegularFile(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if expectedFileID != "" {
		if actual := FileID(file, info); actual != "" && actual != expectedFileID {
			return nil, ErrSourceChangedDuringRead
		}
	}
	if offset < 0 || offset >= info.Size() {
		return nil, io.EOF
	}
	readLimit := info.Size() - offset
	bufSz := int(min(readLimit, int64(4<<10)))
	if bufSz < 16 {
		bufSz = 16
	}
	reader := bufio.NewReaderSize(io.NewSectionReader(file, offset, readLimit), bufSz)
	var line []byte
	for {
		fragment, readErr := reader.ReadSlice('\n')
		line = append(line, fragment...)
		if readErr == nil {
			return bytes.TrimSuffix(line, []byte("\n")), nil
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		return nil, readErr
	}
}
