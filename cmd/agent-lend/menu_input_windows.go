package main

import (
	"context"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

var readConsoleInput = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReadConsoleInputW")

// INPUT_RECORD with the 16-byte union interpreted as KEY_EVENT_RECORD.
type consoleKeyRecord struct {
	eventType uint16
	_         uint16
	down      int32
	repeat    uint16
	virtual   uint16
	scan      uint16
	char      uint16
	control   uint32
}

func consoleMenuReader(in *os.File) (menuReader, error) {
	h := windows.Handle(in.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		return nil, err
	}
	// x/term enables VT input for child TUIs. For menus use Win32 key
	// events directly. The caller restores the original mode on return.
	if err := windows.SetConsoleMode(h, mode&^windows.ENABLE_VIRTUAL_TERMINAL_INPUT); err != nil {
		return nil, err
	}
	return func(ctx context.Context) (string, error) {
		for {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			status, err := windows.WaitForSingleObject(h, 50)
			if err != nil {
				return "", err
			}
			if status == uint32(windows.WAIT_TIMEOUT) {
				continue
			}
			var rec consoleKeyRecord
			var count uint32
			ok, _, callErr := readConsoleInput.Call(uintptr(h), uintptr(unsafe.Pointer(&rec)), 1, uintptr(unsafe.Pointer(&count)))
			if ok == 0 {
				return "", callErr
			}
			if count == 0 || rec.eventType != windows.KEY_EVENT || rec.down == 0 {
				continue
			}
			switch rec.virtual {
			case windows.VK_UP:
				return "up", nil
			case windows.VK_DOWN:
				return "down", nil
			case windows.VK_PRIOR:
				return "pgup", nil
			case windows.VK_NEXT:
				return "pgdn", nil
			case windows.VK_ESCAPE:
				return "esc", nil
			case windows.VK_RETURN:
				return "\r", nil
			}
			if rec.char > 0 && rec.char < 128 && rec.char != '\r' && rec.char != '\n' {
				return string(rune(rec.char)), nil
			}
		}
	}, nil
}
