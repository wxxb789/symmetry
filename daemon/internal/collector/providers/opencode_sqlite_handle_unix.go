//go:build linux || darwin

package providers

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"os"
	"reflect"
	"syscall"
	"unsafe"

	"modernc.org/libc"
	"modernc.org/libc/sys/types"
	sqlite3 "modernc.org/sqlite/lib"
)

// sqliteMainFileID extracts the exact OS physical file identity (dev:ino) from
// the live SQLite driver connection's own main database file descriptor via
// SQLITE_FCNTL_FILE_POINTER + fstat(2), proving SQLite is reading the exact
// same physical inode pinned by Go without any pathname re-open TOCTOU.
func sqliteMainFileID(_ context.Context, conn *sql.Conn) (string, error) {
	var fileID string
	err := conn.Raw(func(driverConn any) error {
		v := reflect.ValueOf(driverConn)
		if v.Kind() != reflect.Pointer || v.IsNil() {
			return fmt.Errorf("unexpected sqlite driver conn type %T", driverConn)
		}
		elem := v.Elem()
		dbField := elem.FieldByName("db")
		tlsField := elem.FieldByName("tls")
		if !dbField.IsValid() || !tlsField.IsValid() {
			return fmt.Errorf("sqlite driver conn missing internal db/tls fields")
		}
		dbPtr := uintptr(dbField.Uint())
		tls := (*libc.TLS)(unsafe.Pointer(tlsField.Pointer()))
		if dbPtr == 0 || tls == nil {
			return fmt.Errorf("sqlite driver conn handle unavailable")
		}
		zMain, err := libc.CString("main")
		if err != nil {
			return err
		}
		defer libc.Xfree(tls, zMain)

		const ptrSize = int(unsafe.Sizeof(uintptr(0)))
		pFilePtr := tls.Alloc(ptrSize)
		defer tls.Free(ptrSize)
		libc.Xmemset(tls, pFilePtr, 0, types.Size_t(ptrSize))

		rc := sqlite3.Xsqlite3_file_control(
			tls,
			dbPtr,
			zMain,
			int32(sqlite3.SQLITE_FCNTL_FILE_POINTER),
			pFilePtr,
		)
		if rc != sqlite3.SQLITE_OK {
			return fmt.Errorf("sqlite3_file_control(FILE_POINTER) failed: rc=%d", rc)
		}
		rawPtr := libc.GoBytes(pFilePtr, ptrSize)
		pFile := decodeNativeUintptr(rawPtr)
		if pFile == 0 {
			return fmt.Errorf("sqlite main database returned nil file pointer")
		}
		var sample sqlite3.TunixFile
		fdOff := unsafe.Offsetof(sample.Fh)
		fdBytes := libc.GoBytes(pFile+fdOff, 4)
		fd := decodeNativeInt32(fdBytes)
		if fd < 0 {
			return fmt.Errorf("sqlite main database returned invalid fd %d", fd)
		}
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			return fmt.Errorf("fstat on sqlite main fd %d: %w", fd, err)
		}
		fileID = fmt.Sprintf("%d:%d", st.Dev, st.Ino)
		return nil
	})
	return fileID, err
}

func sqliteMainSameFile(ctx context.Context, conn *sql.Conn, _ *os.File, _ os.FileInfo, pinFileID string) (string, bool, error) {
	driverFileID, err := sqliteMainFileID(ctx, conn)
	if err != nil {
		return "", false, err
	}
	if pinFileID == "" || driverFileID == "" {
		return driverFileID, false, nil
	}
	return driverFileID, driverFileID == pinFileID, nil
}

func decodeNativeUintptr(raw []byte) uintptr {
	if len(raw) >= 8 {
		return uintptr(binary.NativeEndian.Uint64(raw))
	}
	return uintptr(binary.NativeEndian.Uint32(raw))
}

func decodeNativeInt32(raw []byte) int {
	return int(int32(binary.NativeEndian.Uint32(raw)))
}
