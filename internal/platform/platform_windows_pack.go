package platform

import "encoding/binary"

// taskDialogButtonSpec describes a Win32 TASKDIALOG_BUTTON entry (1-byte packed per pshpack1.h).
type taskDialogButtonSpec struct {
	id      int32
	textPtr uintptr
}

// taskDialogConfigSpec holds the subset of Win32 TASKDIALOGCONFIG fields used for approval prompts.
type taskDialogConfigSpec struct {
	hwndParent      uintptr
	hInstance       uintptr
	flags           uint32
	commonButtons   uint32
	windowTitlePtr  uintptr
	mainIconPtr     uintptr
	mainInstrPtr    uintptr
	contentPtr      uintptr
	buttonCount     uint32
	buttonsPtr      uintptr
	defaultButton   int32
	callbackPtr     uintptr
	callbackDataPtr uintptr
}

// packTaskDialogButtons serializes TASKDIALOG_BUTTON structs with 1-byte packing (pshpack1.h).
// Each entry is 4 + ptrSize bytes (12 bytes on amd64, 8 bytes on 386).
func packTaskDialogButtons(buttons []taskDialogButtonSpec, ptrSize int) []byte {
	entrySize := 4 + ptrSize
	buf := make([]byte, len(buttons)*entrySize)
	off := 0
	for _, b := range buttons {
		binary.LittleEndian.PutUint32(buf[off:], uint32(b.id))
		off += 4
		putPtrLE(buf[off:], b.textPtr, ptrSize)
		off += ptrSize
	}
	return buf
}

// packTaskDialogConfig serializes TASKDIALOGCONFIG with 1-byte packing (pshpack1.h).
// Total cbSize is 160 bytes on 64-bit Windows and 96 bytes on 32-bit Windows.
func packTaskDialogConfig(cfg taskDialogConfigSpec, ptrSize int) []byte {
	// 8 uint32/int32 fields + 16 pointer-sized fields.
	totalSize := 8*4 + 16*ptrSize
	buf := make([]byte, totalSize)
	off := 0

	putU32 := func(v uint32) {
		binary.LittleEndian.PutUint32(buf[off:], v)
		off += 4
	}
	putPtr := func(v uintptr) {
		putPtrLE(buf[off:], v, ptrSize)
		off += ptrSize
	}

	putU32(uint32(totalSize))         // cbSize
	putPtr(cfg.hwndParent)            // hwndParent
	putPtr(cfg.hInstance)             // hInstance
	putU32(cfg.flags)                 // dwFlags
	putU32(cfg.commonButtons)         // dwCommonButtons
	putPtr(cfg.windowTitlePtr)        // pszWindowTitle
	putPtr(cfg.mainIconPtr)           // pszMainIcon / hMainIcon
	putPtr(cfg.mainInstrPtr)          // pszMainInstruction
	putPtr(cfg.contentPtr)            // pszContent
	putU32(cfg.buttonCount)           // cButtons
	putPtr(cfg.buttonsPtr)            // pButtons
	putU32(uint32(cfg.defaultButton)) // nDefaultButton
	putU32(0)                         // cRadioButtons
	putPtr(0)                         // pRadioButtons
	putU32(0)                         // nDefaultRadioButton
	putPtr(0)                         // pszVerificationText
	putPtr(0)                         // pszExpandedInformation
	putPtr(0)                         // pszExpandedControlText
	putPtr(0)                         // pszCollapsedControlText
	putPtr(0)                         // pszFooterIcon / hFooterIcon
	putPtr(0)                         // pszFooter
	putPtr(cfg.callbackPtr)           // pfCallback
	putPtr(cfg.callbackDataPtr)       // lpCallbackData
	putU32(0)                         // cxWidth

	return buf
}

func putPtrLE(dst []byte, v uintptr, ptrSize int) {
	if ptrSize == 8 {
		binary.LittleEndian.PutUint64(dst, uint64(v))
	} else {
		binary.LittleEndian.PutUint32(dst, uint32(v))
	}
}
