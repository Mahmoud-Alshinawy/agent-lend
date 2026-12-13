package config

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The file and its temporary predecessor contain only current-user DPAPI
// ciphertext. Never use CRYPTPROTECT_LOCAL_MACHINE or fall back to plaintext.
func protectGemini(b []byte) ([]byte, error)   { return geminiDPAPI(b, true) }
func unprotectGemini(b []byte) ([]byte, error) { return geminiDPAPI(b, false) }

func geminiDPAPI(b []byte, protect bool) ([]byte, error) {
	if len(b) == 0 {
		return nil, errors.New("empty credential")
	}
	in := windows.DataBlob{Size: uint32(len(b)), Data: &b[0]}
	var out windows.DataBlob
	var err error
	if protect {
		err = windows.CryptProtectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out)
	} else {
		err = windows.CryptUnprotectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out)
	}
	if err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	data := unsafe.Slice(out.Data, out.Size)
	defer clear(data)
	return append([]byte(nil), data...), nil
}
