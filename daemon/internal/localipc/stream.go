package localipc

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// MaxFrameBytes bounds one newline-delimited JSON frame so a malformed or
// hostile owner never forces unbounded buffering.
const MaxFrameBytes = 4 << 20

// Frame is one newline-delimited JSON message on an exec stream.
type Frame struct {
	// Stream is "stdout" or "stderr" for data frames.
	Stream string `json:"stream,omitempty"`
	// Data is the raw chunk bytes for a data frame.
	Data []byte `json:"data,omitempty"`
	// Exit terminates the stream with the command's exit status.
	Exit *Exit `json:"exit,omitempty"`
}

// Exit is the terminal frame of one exec stream.
type Exit struct {
	Code  int    `json:"code"`
	Error string `json:"error,omitempty"`
}

// FrameWriter serializes concurrent stdout/stderr writers into one frame
// stream. Callers flush after each frame so live output reaches the client.
type FrameWriter struct {
	mu      sync.Mutex
	w       io.Writer
	flusher func() error
	err     error
	exited  bool
}

// NewFrameWriter wraps w. flush may be nil; when non-nil it runs after each
// frame while the writer lock is held.
func NewFrameWriter(w io.Writer, flush func() error) *FrameWriter {
	return &FrameWriter{w: w, flusher: flush}
}

// StreamWriter returns an io.Writer that emits data frames for stream.
func (f *FrameWriter) StreamWriter(stream string) io.Writer {
	return frameStream{writer: f, stream: stream}
}

// Write emits one data frame on stream.
func (f *FrameWriter) Write(stream string, data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return 0, f.err
	}
	if f.exited {
		return 0, errors.New("local ipc: stream already terminated")
	}
	if err := f.writeLocked(Frame{Stream: stream, Data: data}); err != nil {
		return 0, err
	}
	return len(data), nil
}

// Exit emits the terminal frame. It reports the first write error, including
// the case where the peer disconnected before the terminal frame.
func (f *FrameWriter) Exit(code int, message string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.exited {
		return nil
	}
	f.exited = true
	if f.err != nil {
		return f.err
	}
	return f.writeLocked(Frame{Exit: &Exit{Code: code, Error: message}})
}

func (f *FrameWriter) writeLocked(frame Frame) error {
	raw, err := json.Marshal(frame)
	if err != nil {
		f.err = err
		return err
	}
	raw = append(raw, '\n')
	if _, err := f.w.Write(raw); err != nil {
		f.err = err
		return err
	}
	if f.flusher != nil {
		if err := f.flusher(); err != nil {
			f.err = err
			return err
		}
	}
	return nil
}

type frameStream struct {
	writer *FrameWriter
	stream string
}

func (s frameStream) Write(p []byte) (int, error) {
	return s.writer.Write(s.stream, p)
}

// FrameReader decodes frames until the terminal exit frame.
type FrameReader struct {
	reader *bufio.Scanner
}

// NewFrameReader wraps r.
func NewFrameReader(r io.Reader) *FrameReader {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64<<10), MaxFrameBytes)
	return &FrameReader{reader: scanner}
}

// Next reads the next frame. io.EOF before an exit frame is reported as an
// unexpected termination so a truncated stream never looks successful.
func (f *FrameReader) Next() (Frame, error) {
	for {
		if !f.reader.Scan() {
			if err := f.reader.Err(); err != nil {
				return Frame{}, err
			}
			return Frame{}, io.ErrUnexpectedEOF
		}
		line := f.reader.Bytes()
		if len(line) == 0 {
			continue
		}
		var frame Frame
		if err := json.Unmarshal(line, &frame); err != nil {
			return Frame{}, fmt.Errorf("local ipc: decode frame: %w", err)
		}
		switch {
		case frame.Exit != nil:
			return frame, nil
		case frame.Stream == "stdout" || frame.Stream == "stderr":
			return frame, nil
		default:
			return Frame{}, fmt.Errorf("local ipc: unknown frame stream %q", frame.Stream)
		}
	}
}
