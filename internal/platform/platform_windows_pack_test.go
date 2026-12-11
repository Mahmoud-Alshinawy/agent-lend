package platform

import (
	"encoding/binary"
	"testing"
)

func TestPackTaskDialogButtons(t *testing.T) {
	t.Parallel()

	buttons := []taskDialogButtonSpec{
		{id: 1001, textPtr: 0x1122334455667788},
		{id: 1002, textPtr: 0x0102030405060708},
	}

	buf64 := packTaskDialogButtons(buttons, 8)
	if len(buf64) != 24 {
		t.Fatalf("64-bit packed button slice len = %d, want 24", len(buf64))
	}
	if got := int32(binary.LittleEndian.Uint32(buf64[0:4])); got != 1001 {
		t.Errorf("button[0].id = %d, want 1001", got)
	}
	if got := binary.LittleEndian.Uint64(buf64[4:12]); got != 0x1122334455667788 {
		t.Errorf("button[0].textPtr = %x, want 1122334455667788", got)
	}
	if got := int32(binary.LittleEndian.Uint32(buf64[12:16])); got != 1002 {
		t.Errorf("button[1].id = %d, want 1002", got)
	}

	buf32 := packTaskDialogButtons(buttons, 4)
	if len(buf32) != 16 {
		t.Fatalf("32-bit packed button slice len = %d, want 16", len(buf32))
	}
}

func TestPackTaskDialogConfig(t *testing.T) {
	t.Parallel()

	spec := taskDialogConfigSpec{
		flags:          0x0808,
		windowTitlePtr: 0x1000,
		mainInstrPtr:   0x2000,
		contentPtr:     0x3000,
		buttonCount:    3,
		buttonsPtr:     0x4000,
		defaultButton:  1003,
		callbackPtr:    0x5000,
	}

	buf64 := packTaskDialogConfig(spec, 8)
	if len(buf64) != 160 {
		t.Fatalf("64-bit TASKDIALOGCONFIG size = %d, want 160", len(buf64))
	}
	if cbSize := binary.LittleEndian.Uint32(buf64[0:4]); cbSize != 160 {
		t.Errorf("cbSize = %d, want 160", cbSize)
	}
	// Verify dwFlags offset: cbSize(4) + hwndParent(8) + hInstance(8) = 20.
	if flags := binary.LittleEndian.Uint32(buf64[20:24]); flags != 0x0808 {
		t.Errorf("dwFlags at offset 20 = 0x%x, want 0x0808", flags)
	}
	// Verify cButtons offset: 20 + dwFlags(4) + dwCommonButtons(4) + 4*ptr(32) = 60.
	if cButtons := binary.LittleEndian.Uint32(buf64[60:64]); cButtons != 3 {
		t.Errorf("cButtons at offset 60 = %d, want 3", cButtons)
	}
	// Verify pButtons offset: 64..72, nDefaultButton offset: 72..76.
	if defBtn := int32(binary.LittleEndian.Uint32(buf64[72:76])); defBtn != 1003 {
		t.Errorf("nDefaultButton at offset 72 = %d, want 1003", defBtn)
	}

	buf32 := packTaskDialogConfig(spec, 4)
	if len(buf32) != 96 {
		t.Fatalf("32-bit TASKDIALOGCONFIG size = %d, want 96", len(buf32))
	}
}
