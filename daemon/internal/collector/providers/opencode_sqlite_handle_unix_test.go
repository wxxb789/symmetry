//go:build linux || darwin

package providers

import (
	"encoding/binary"
	"testing"
	"unsafe"
)

// P2-2: Verify native-endian pointer and int32 file descriptor decoding match
// host memory representation without byte-swapping on big-endian targets.
func TestR4SQLiteHandleNativeEndianDecode(t *testing.T) {
	var wantPtr uintptr = 0x12345678
	if unsafe.Sizeof(uintptr(0)) == 8 {
		wantPtr = 0x0102030405060708
	}
	rawPtr := make([]byte, unsafe.Sizeof(uintptr(0)))
	if len(rawPtr) == 8 {
		binary.NativeEndian.PutUint64(rawPtr, uint64(wantPtr))
	} else {
		binary.NativeEndian.PutUint32(rawPtr, uint32(wantPtr))
	}
	if got := decodeNativeUintptr(rawPtr); got != wantPtr {
		t.Fatalf("decodeNativeUintptr = 0x%x, want 0x%x", got, wantPtr)
	}

	for _, wantFD := range []int{0, 7, 1024, -1} {
		rawFD := make([]byte, 4)
		binary.NativeEndian.PutUint32(rawFD, uint32(int32(wantFD)))
		if got := decodeNativeInt32(rawFD); got != wantFD {
			t.Fatalf("decodeNativeInt32(%d) = %d, want %d", wantFD, got, wantFD)
		}
	}
}
