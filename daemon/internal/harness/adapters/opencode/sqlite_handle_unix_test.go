//go:build linux || darwin

package opencode

import (
	"encoding/binary"
	"testing"
)

func TestHandleBytesDecodeInNativeOrder(t *testing.T) {
	t.Parallel()
	pointer := binary.NativeEndian.AppendUint64(nil, 0x0102030405060708)
	want := uint64(0x0102030405060708)
	if got := decodeNativeUintptr(pointer); got != uintptr(want) {
		t.Errorf("pointer = %#x", got)
	}
	if got := decodeNativeInt32(binary.NativeEndian.AppendUint32(nil, 0xfffffffe)); got != -2 {
		t.Errorf("fd = %d", got)
	}
}
