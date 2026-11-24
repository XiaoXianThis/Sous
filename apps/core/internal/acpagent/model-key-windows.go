//go:build windows

package acpagent

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// DPAPI protects the key for the current Windows account, even when the app
// home is on a volume that doesn't implement POSIX file modes.
func protectModelKey(key string) ([]byte, error) {
	raw := []byte(key)
	defer clear(raw)
	in := windows.DataBlob{Size: uint32(len(raw)), Data: unsafe.SliceData(raw)}
	var out windows.DataBlob
	if err := windows.CryptProtectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	return append([]byte(nil), unsafe.Slice(out.Data, out.Size)...), nil
}

func unprotectModelKey(raw []byte) (string, error) {
	in := windows.DataBlob{Size: uint32(len(raw)), Data: unsafe.SliceData(raw)}
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return "", err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	plain := unsafe.Slice(out.Data, out.Size)
	defer clear(plain)
	return string(plain), nil
}
