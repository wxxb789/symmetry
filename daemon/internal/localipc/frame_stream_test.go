package localipc_test

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/wxxb789/symmetry/daemon/internal/localipc"
)

func TestFramesPreserveStreamsAndEndWithOneExit(t *testing.T) {
	t.Parallel()
	var wire bytes.Buffer
	writer := localipc.NewFrameWriter(&wire, nil)
	binary := []byte{0, '\n', 0xff}
	_, _ = writer.StreamWriter("stdout").Write(binary)
	_, _ = writer.StreamWriter("stderr").Write([]byte("oops"))
	if err := writer.Exit(3, "failed"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Exit(0, ""); err != nil {
		t.Fatalf("second Exit: %v", err)
	}
	if _, err := writer.Write("stdout", []byte("late")); err == nil {
		t.Fatal("write after exit succeeded")
	}

	reader := localipc.NewFrameReader(iotest.OneByteReader(&wire))
	for _, want := range []localipc.Frame{
		{Stream: "stdout", Data: binary},
		{Stream: "stderr", Data: []byte("oops")},
		{Exit: &localipc.Exit{Code: 3, Error: "failed"}},
	} {
		got, err := reader.Next()
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("frame = %+v, %v; want %+v", got, err, want)
		}
	}
	if wire.Len() != 0 {
		t.Fatalf("bytes after the exit frame: %q", wire.String())
	}
}

func TestFrameReaderFailsClosed(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		stream string
		want   error
	}{
		"no exit frame":  {"", io.ErrUnexpectedEOF},
		"malformed":      {"{not json}\n", nil},
		"unknown stream": {`{"stream":"stdlog"}` + "\n", nil},
		"oversized":      {`{"stream":"stdout","data":"` + strings.Repeat("A", localipc.MaxFrameBytes) + `"}` + "\n", nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			frame, err := localipc.NewFrameReader(strings.NewReader(test.stream)).Next()
			if err == nil || (test.want != nil && !errors.Is(err, test.want)) {
				t.Fatalf("Next = %+v, %v", frame, err)
			}
		})
	}
}
