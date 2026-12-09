//go:build windows

package secrets

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"unsafe"
)

const (
	credentialTypeGeneric    = 1
	credentialPersistMachine = 2
	errorNotFound            = 1168
)

var (
	advapi32       = syscall.NewLazyDLL("advapi32.dll")
	procCredWriteW = advapi32.NewProc("CredWriteW")
	procCredReadW  = advapi32.NewProc("CredReadW")
	procCredDelete = advapi32.NewProc("CredDeleteW")
	procCredFree   = advapi32.NewProc("CredFree")
)

type filetime struct {
	low  uint32
	high uint32
}

type credential struct {
	flags              uint32
	kind               uint32
	targetName         *uint16
	comment            *uint16
	lastWritten        filetime
	credentialBlobSize uint32
	credentialBlob     *byte
	persist            uint32
	attributeCount     uint32
	attributes         uintptr
	targetAlias        *uint16
	userName           *uint16
}

type credentialStore struct{}

func (credentialStore) Set(_ context.Context, key, secret string) error {
	target, err := syscall.UTF16PtrFromString(key)
	if err != nil {
		return err
	}
	user, err := syscall.UTF16PtrFromString("symmetryd")
	if err != nil {
		return err
	}

	blob := []byte(secret)
	var blobPtr *byte
	if len(blob) > 0 {
		blobPtr = &blob[0]
	}
	entry := credential{
		kind:               credentialTypeGeneric,
		targetName:         target,
		credentialBlobSize: uint32(len(blob)),
		credentialBlob:     blobPtr,
		persist:            credentialPersistMachine,
		userName:           user,
	}

	result, _, callErr := procCredWriteW.Call(uintptr(unsafe.Pointer(&entry)), 0)
	if result == 0 {
		return fmt.Errorf("CredWriteW %s: %w", key, callErr)
	}
	return nil
}

func (credentialStore) Get(_ context.Context, key string) (string, bool, error) {
	target, err := syscall.UTF16PtrFromString(key)
	if err != nil {
		return "", false, err
	}

	var entry *credential
	result, _, callErr := procCredReadW.Call(
		uintptr(unsafe.Pointer(target)),
		uintptr(credentialTypeGeneric),
		0,
		uintptr(unsafe.Pointer(&entry)),
	)
	if result == 0 {
		if errors.Is(callErr, syscall.Errno(errorNotFound)) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("CredReadW %s: %w", key, callErr)
	}
	defer procCredFree.Call(uintptr(unsafe.Pointer(entry)))

	if entry.credentialBlob == nil || entry.credentialBlobSize == 0 {
		return "", true, nil
	}
	blob := unsafe.Slice(entry.credentialBlob, entry.credentialBlobSize)
	return string(blob), true, nil
}

func (credentialStore) Delete(_ context.Context, key string) error {
	target, err := syscall.UTF16PtrFromString(key)
	if err != nil {
		return err
	}

	result, _, callErr := procCredDelete.Call(uintptr(unsafe.Pointer(target)), uintptr(credentialTypeGeneric), 0)
	if result == 0 && !errors.Is(callErr, syscall.Errno(errorNotFound)) {
		return fmt.Errorf("CredDeleteW %s: %w", key, callErr)
	}
	return nil
}
