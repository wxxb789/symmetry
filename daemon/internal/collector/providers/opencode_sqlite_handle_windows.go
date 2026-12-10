//go:build windows

package providers

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"os"
	"reflect"
	"unsafe"

	"golang.org/x/sys/windows"
	"modernc.org/libc"
	"modernc.org/libc/sys/types"
	sqlite3 "modernc.org/sqlite/lib"
)

// sqliteMainFileID extracts the exact OS physical file identity from the
// live SQLite driver connection's own main database handle via
// SQLITE_FCNTL_WIN32_GET_HANDLE, proving SQLite is reading the exact same
// physical file pinned by Go rather than relying on pathname re-opening.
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
		ph := tls.Alloc(ptrSize)
		defer tls.Free(ptrSize)
		libc.Xmemset(tls, ph, 0, types.Size_t(ptrSize))

		rc := sqlite3.Xsqlite3_file_control(
			tls,
			dbPtr,
			zMain,
			int32(sqlite3.SQLITE_FCNTL_WIN32_GET_HANDLE),
			ph,
		)
		if rc != sqlite3.SQLITE_OK {
			return fmt.Errorf("sqlite3_file_control(WIN32_GET_HANDLE) failed: rc=%d", rc)
		}
		raw := libc.GoBytes(ph, ptrSize)
		var handleVal uintptr
		if ptrSize == 8 {
			handleVal = uintptr(binary.LittleEndian.Uint64(raw))
		} else {
			handleVal = uintptr(binary.LittleEndian.Uint32(raw))
		}
		h := windows.Handle(handleVal)
		if h == 0 || h == windows.InvalidHandle {
			return fmt.Errorf("sqlite main database returned invalid win32 handle")
		}
		var info windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(h, &info); err != nil {
			return fmt.Errorf("GetFileInformationByHandle on sqlite main handle: %w", err)
		}
		fileID = fmt.Sprintf("%d:%d:%d", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow)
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
