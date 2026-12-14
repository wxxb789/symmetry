package localipc

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestFrameRoundTripPreservesStreamAndExit(t *testing.T) {
	var buffer bytes.Buffer
	writer := NewFrameWriter(&buffer, nil)
	stdout := writer.StreamWriter("stdout")
	stderr := writer.StreamWriter("stderr")
	if _, err := stdout.Write([]byte("hello")); err != nil {
		t.Fatalf("write stdout: %v", err)
	}
	if _, err := stderr.Write([]byte("warn")); err != nil {
		t.Fatalf("write stderr: %v", err)
	}
	if err := writer.Exit(3, "boom"); err != nil {
		t.Fatalf("exit frame: %v", err)
	}

	reader := NewFrameReader(&buffer)
	first, err := reader.Next()
	if err != nil {
		t.Fatalf("first frame: %v", err)
	}
	if first.Stream != "stdout" || string(first.Data) != "hello" {
		t.Fatalf("first frame = %+v", first)
	}
	second, err := reader.Next()
	if err != nil {
		t.Fatalf("second frame: %v", err)
	}
	if second.Stream != "stderr" || string(second.Data) != "warn" {
		t.Fatalf("second frame = %+v", second)
	}
	third, err := reader.Next()
	if err != nil {
		t.Fatalf("exit frame: %v", err)
	}
	if third.Exit == nil || third.Exit.Code != 3 || third.Exit.Error != "boom" {
		t.Fatalf("exit frame = %+v", third)
	}
	if err := writer.Exit(0, ""); err != nil {
		t.Fatalf("duplicate exit frame: %v", err)
	}
	if _, err := stdout.Write([]byte("late")); err == nil {
		t.Fatal("a terminated stream accepted late output")
	}
}

func TestFrameReaderRejectsTruncatedAndUnknownFrames(t *testing.T) {
	truncated := NewFrameReader(strings.NewReader(`{"stream":"stdout","data":"aGk="}`))
	if _, err := truncated.Next(); err != nil {
		t.Fatalf("data frame before EOF: %v", err)
	}
	if _, err := truncated.Next(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("stream without an exit frame ended with %v", err)
	}
	if _, err := NewFrameReader(strings.NewReader(`{"stream":`)).Next(); err == nil {
		t.Fatal("malformed frame was accepted")
	}

	unknown := NewFrameReader(strings.NewReader(`{"stream":"control","data":"aGk="}` + "\n"))
	if _, err := unknown.Next(); err == nil {
		t.Fatal("unknown frame stream was accepted")
	}

	oversized := json.RawMessage(`{"stream":"stdout","data":"` + strings.Repeat("A", MaxFrameBytes) + `"}`)
	limit := NewFrameReader(strings.NewReader(string(oversized) + "\n"))
	if _, err := limit.Next(); err == nil {
		t.Fatal("oversized frame was accepted")
	}
}

func TestFrameReaderAcceptsSplitChunks(t *testing.T) {
	var wire bytes.Buffer
	writer := NewFrameWriter(&wire, nil)
	if _, err := writer.Write("stdout", []byte("0123456789")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := writer.Exit(0, ""); err != nil {
		t.Fatalf("exit: %v", err)
	}
	payload := wire.Bytes()

	// Feed the stream one byte at a time so the scanner must assemble frames
	// across arbitrary read boundaries.
	reader := NewFrameReader(&oneByteReader{reader: bytes.NewReader(payload)})
	var got []byte
	for {
		frame, err := reader.Next()
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		if frame.Exit != nil {
			break
		}
		got = append(got, frame.Data...)
	}
	if string(got) != "0123456789" {
		t.Fatalf("assembled = %q", got)
	}
}

type oneByteReader struct {
	reader *bytes.Reader
}

func (r *oneByteReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return r.reader.Read(p[:1])
}

func TestResolveRequiresPathAndName(t *testing.T) {
	if _, err := Resolve("", "serve"); err == nil {
		t.Fatal("empty state path was accepted")
	}
	if _, err := Resolve("state.db", ""); err == nil {
		t.Fatal("empty endpoint name was accepted")
	}
	first, err := Resolve("state.db", "serve")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	second, err := Resolve("state.db", "serve")
	if err != nil {
		t.Fatalf("resolve again: %v", err)
	}
	if first != second {
		t.Fatalf("resolve is not stable: %+v vs %+v", first, second)
	}
	if first.Address == "" || first.Network == "" {
		t.Fatalf("endpoint = %+v", first)
	}
}

func TestServeRefusesWithoutLeaderProof(t *testing.T) {
	endpoint, err := Resolve("state.db", "serve")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if _, err := endpoint.Listen(nil); err == nil {
		t.Fatal("bind without the resident lock proof was accepted")
	}
}
