//go:build windows

package platform

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	winIDApproveOnce   int32 = 1001
	winIDApproveAlways int32 = 1002
	winIDDeny          int32 = 1003

	tdfAllowDialogCancellation uint32 = 0x0008
	tdfCallbackTimer           uint32 = 0x0800

	tdnCreated     uint32  = 0
	tdnTimer       uint32  = 4
	tdmClickButton uintptr = 0x0400 + 102 // WM_USER + 102

	hwndTopMost   = ^uintptr(0) // HWND(-1)
	swpNoSize     = 0x0001
	swpNoMove     = 0x0002
	swpNoActivate = 0x0010
	flashwAll     = 0x0003

	mbYesNo         uintptr = 0x00000004
	mbIconQuestion  uintptr = 0x00000020
	mbDefButton2    uintptr = 0x00000100
	mbSetForeground uintptr = 0x00010000
	mbTopMost       uintptr = 0x00040000

	idYes     = 6
	idTimeout = 32000
)

var (
	kernel32DLL                 = windows.NewLazySystemDLL("kernel32.dll")
	procCreateActCtxW           = kernel32DLL.NewProc("CreateActCtxW")
	procActivateActCtx          = kernel32DLL.NewProc("ActivateActCtx")
	procDeactivateActCtx        = kernel32DLL.NewProc("DeactivateActCtx")
	procReleaseActCtx           = kernel32DLL.NewProc("ReleaseActCtx")
	procGetCurrentThreadId      = kernel32DLL.NewProc("GetCurrentThreadId")

	user32DLL                    = windows.NewLazySystemDLL("user32.dll")
	procMessageBoxTimeoutW       = user32DLL.NewProc("MessageBoxTimeoutW")
	procSendMessageW             = user32DLL.NewProc("SendMessageW")
	procSetWindowPos             = user32DLL.NewProc("SetWindowPos")
	procSetForegroundWindow      = user32DLL.NewProc("SetForegroundWindow")
	procGetForegroundWindow      = user32DLL.NewProc("GetForegroundWindow")
	procGetWindowThreadProcessId = user32DLL.NewProc("GetWindowThreadProcessId")
	procAttachThreadInput        = user32DLL.NewProc("AttachThreadInput")
	procBringWindowToTop         = user32DLL.NewProc("BringWindowToTop")
	procFlashWindowEx            = user32DLL.NewProc("FlashWindowEx")

	taskDialogCallbackOnce sync.Once
	taskDialogCallbackPtr  uintptr
	taskDialogStates       sync.Map
	taskDialogNextID       atomic.Uintptr
)

type taskDialogState struct {
	ctx                context.Context
	requestedAttention bool
}

func (s *taskDialogState) onTimer(hwnd uintptr, requestAttention, deny func(uintptr)) {
	if windowsApprovalInterruption(s.ctx) != "" {
		deny(hwnd)
		return
	}
	if !s.requestedAttention {
		s.requestedAttention = true
		requestAttention(hwnd)
	}
}

const comCtlV6Manifest = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0">
  <dependency>
    <dependentAssembly>
      <assemblyIdentity type="win32" name="Microsoft.Windows.Common-Controls" version="6.0.0.0" processorArchitecture="*" publicKeyToken="6595b64144ccf1df" language="*"/>
    </dependentAssembly>
  </dependency>
</assembly>
`

// actCtxW matches Win32 ACTCTXW with native alignment.
type actCtxW struct {
	cbSize                 uint32
	dwFlags                uint32
	lpSource               *uint16
	wProcessorArchitecture uint16
	wLangId                uint16
	lpAssemblyDirectory    *uint16
	lpResourceName         *uint16
	lpApplicationName      *uint16
	hModule                uintptr
}

// withComCtlV6 activates a ComCtl32 v6 SxS context on the current OS thread,
// loads comctl32.dll v6, resolves TaskDialogIndirect, and runs fn while the
// context remains active so dialog controls use v6.
func withComCtlV6(fn func(taskDialogIndirect uintptr) error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	f, err := os.CreateTemp("", "agent-lend-comctl-*.manifest")
	if err != nil {
		return err
	}
	manifestPath := f.Name()
	defer func() { _ = os.Remove(manifestPath) }()
	if _, err := f.WriteString(comCtlV6Manifest); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}

	sourceUTF16, err := windows.UTF16PtrFromString(manifestPath)
	if err != nil {
		return err
	}
	actCtx := actCtxW{
		cbSize:   uint32(unsafe.Sizeof(actCtxW{})),
		lpSource: sourceUTF16,
	}
	hActCtx, _, callErr := procCreateActCtxW.Call(uintptr(unsafe.Pointer(&actCtx)))
	runtime.KeepAlive(sourceUTF16)
	runtime.KeepAlive(&actCtx)
	if hActCtx == ^uintptr(0) {
		return fmt.Errorf("CreateActCtxW failed: %w", callErr)
	}
	defer func() { _, _, _ = procReleaseActCtx.Call(hActCtx) }()

	var cookie uintptr
	ok, _, callErr := procActivateActCtx.Call(hActCtx, uintptr(unsafe.Pointer(&cookie)))
	if ok == 0 {
		return fmt.Errorf("ActivateActCtx failed: %w", callErr)
	}
	defer func() { _, _, _ = procDeactivateActCtx.Call(0, cookie) }()

	hComctl, err := windows.LoadLibraryEx("comctl32.dll", 0, windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	if err != nil {
		return fmt.Errorf("LoadLibraryEx comctl32.dll failed: %w", err)
	}
	defer func() { _ = windows.FreeLibrary(hComctl) }()

	proc, err := windows.GetProcAddress(hComctl, "TaskDialogIndirect")
	if err != nil {
		return fmt.Errorf("GetProcAddress TaskDialogIndirect failed: %w", err)
	}
	return fn(proc)
}

func tryForegroundWindow(hwnd uintptr) bool {
	fg, _, _ := procGetForegroundWindow.Call()
	var curTID, fgTID uintptr
	attached := false
	if fg != 0 && fg != hwnd {
		curTID, _, _ = procGetCurrentThreadId.Call()
		fgTID, _, _ = procGetWindowThreadProcessId.Call(fg, 0)
		if fgTID != 0 && fgTID != curTID {
			if ret, _, _ := procAttachThreadInput.Call(curTID, fgTID, 1); ret != 0 {
				attached = true
				defer func() { _, _, _ = procAttachThreadInput.Call(curTID, fgTID, 0) }()
			}
		}
	}
	_, _, _ = procSetWindowPos.Call(hwnd, hwndTopMost, 0, 0, 0, 0, swpNoSize|swpNoMove)
	_, _, _ = procBringWindowToTop.Call(hwnd)
	_, _, _ = procSetForegroundWindow.Call(hwnd)
	_ = attached
	curFg, _, _ := procGetForegroundWindow.Call()
	return curFg == hwnd
}

func requestTaskDialogAttention(hwnd uintptr) {
	if tryForegroundWindow(hwnd) {
		return
	}

	// FLASHWINFO uses the native pointer alignment for HWND.
	info := struct {
		size      uint32
		hwnd      uintptr
		flags     uint32
		count     uint32
		timeoutMs uint32
	}{hwnd: hwnd, flags: flashwAll, count: 3}
	info.size = uint32(unsafe.Sizeof(info))
	_, _, _ = procFlashWindowEx.Call(uintptr(unsafe.Pointer(&info)))
}

func denyTaskDialog(hwnd uintptr) {
	_, _, _ = procSendMessageW.Call(hwnd, tdmClickButton, uintptr(winIDDeny), 0)
}

func getTaskDialogCallback() uintptr {
	taskDialogCallbackOnce.Do(func() {
		taskDialogCallbackPtr = syscall.NewCallback(func(hwnd uintptr, msg uint32, _, _ uintptr, refData uintptr) uintptr {
			switch msg {
			case tdnCreated:
				// Set the Z order before the dialog is shown, without activating it.
				_, _, _ = procSetWindowPos.Call(hwnd, hwndTopMost, 0, 0, 0, 0, swpNoSize|swpNoMove|swpNoActivate)
			case tdnTimer:
				// The first tick gives the shown dialog one chance to request foreground.
				if state, ok := taskDialogStates.Load(refData); ok {
					state.(*taskDialogState).onTimer(hwnd, requestTaskDialogAttention, denyTaskDialog)
				}
			}
			return 0
		})
	})
	return taskDialogCallbackPtr
}

const windowsToastScript = `
$title = [System.Security.SecurityElement]::Escape($env:AGENT_LEND_TOAST_TITLE)
$body = [System.Security.SecurityElement]::Escape($env:AGENT_LEND_TOAST_BODY)
[Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType = WindowsRuntime] | Out-Null
[Windows.Data.Xml.Dom.XmlDocument, Windows.Data.Xml.Dom.XmlDocument, ContentType = WindowsRuntime] | Out-Null
$xml = New-Object Windows.Data.Xml.Dom.XmlDocument
$xml.LoadXml("<toast><visual><binding template='ToastGeneric'><text>$title</text><text>$body</text></binding></visual></toast>")
$toast = [Windows.UI.Notifications.ToastNotification]::new($xml)
[Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier("agent-lend").Show($toast)
`

type windowsPlatform struct{}

func newOSPlatform() Platform {
	return &windowsPlatform{}
}

func (p *windowsPlatform) RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalResult, error) {
	req = req.withDefaults()
	ctx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	if outcome := windowsApprovalInterruption(ctx); outcome != "" {
		return ApprovalResult{Outcome: outcome}, nil
	}

	if res, err := p.approveTaskDialog(ctx, req); err == nil {
		return res, nil
	}

	// Safe fallback: drop AllowAlwaysLabel and show 2-button Allow Once / Deny dialog
	// so the user can never accidentally grant permanent approval.
	return p.approveMessageBox(ctx, req)
}

func windowsApprovalInterruption(ctx context.Context) ApprovalOutcome {
	switch ctx.Err() {
	case context.Canceled:
		return Denied
	case context.DeadlineExceeded:
		return TimedOut
	}
	// Reject a click past the deadline even if the context timer has not run yet.
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return TimedOut
	}
	return ""
}

func (p *windowsPlatform) approveTaskDialog(ctx context.Context, req ApprovalRequest) (ApprovalResult, error) {
	titleUTF16, err := windows.UTF16PtrFromString("agent-lend")
	if err != nil {
		return ApprovalResult{}, err
	}
	instrUTF16, err := windows.UTF16PtrFromString(req.Title)
	if err != nil {
		return ApprovalResult{}, err
	}
	bodyUTF16, err := windows.UTF16PtrFromString(req.Body)
	if err != nil {
		return ApprovalResult{}, err
	}
	approveUTF16, err := windows.UTF16PtrFromString(req.ApproveLabel)
	if err != nil {
		return ApprovalResult{}, err
	}
	denyUTF16, err := windows.UTF16PtrFromString(req.DenyLabel)
	if err != nil {
		return ApprovalResult{}, err
	}

	buttons := []taskDialogButtonSpec{
		{id: winIDApproveOnce, textPtr: uintptr(unsafe.Pointer(approveUTF16))},
	}
	var alwaysUTF16 *uint16
	if req.AllowAlwaysLabel != "" {
		alwaysUTF16, err = windows.UTF16PtrFromString(req.AllowAlwaysLabel)
		if err != nil {
			return ApprovalResult{}, err
		}
		buttons = append(buttons, taskDialogButtonSpec{
			id:      winIDApproveAlways,
			textPtr: uintptr(unsafe.Pointer(alwaysUTF16)),
		})
	}
	buttons = append(buttons, taskDialogButtonSpec{
		id:      winIDDeny,
		textPtr: uintptr(unsafe.Pointer(denyUTF16)),
	})

	ptrSize := int(unsafe.Sizeof(uintptr(0)))
	packedButtons := packTaskDialogButtons(buttons, ptrSize)

	token := taskDialogNextID.Add(1)
	taskDialogStates.Store(token, &taskDialogState{ctx: ctx})
	defer taskDialogStates.Delete(token)

	cfgBytes := packTaskDialogConfig(taskDialogConfigSpec{
		flags:           tdfAllowDialogCancellation | tdfCallbackTimer,
		windowTitlePtr:  uintptr(unsafe.Pointer(titleUTF16)),
		mainInstrPtr:    uintptr(unsafe.Pointer(instrUTF16)),
		contentPtr:      uintptr(unsafe.Pointer(bodyUTF16)),
		buttonCount:     uint32(len(buttons)),
		buttonsPtr:      uintptr(unsafe.Pointer(&packedButtons[0])),
		defaultButton:   winIDDeny,
		callbackPtr:     getTaskDialogCallback(),
		callbackDataPtr: token,
	}, ptrSize)

	var chosen int32
	var hr uintptr
	err = withComCtlV6(func(taskDialogIndirect uintptr) error {
		hr, _, _ = syscall.SyscallN(
			taskDialogIndirect,
			uintptr(unsafe.Pointer(&cfgBytes[0])),
			uintptr(unsafe.Pointer(&chosen)),
			0,
			0,
		)
		return nil
	})

	// Keep UTF-16 buffers and packed arrays alive across the syscall.
	runtime.KeepAlive(titleUTF16)
	runtime.KeepAlive(instrUTF16)
	runtime.KeepAlive(bodyUTF16)
	runtime.KeepAlive(approveUTF16)
	runtime.KeepAlive(alwaysUTF16)
	runtime.KeepAlive(denyUTF16)
	runtime.KeepAlive(packedButtons)
	runtime.KeepAlive(cfgBytes)

	if err != nil {
		return ApprovalResult{}, err
	}

	if outcome := windowsApprovalInterruption(ctx); outcome != "" {
		return ApprovalResult{Outcome: outcome, Backend: "TaskDialogIndirect"}, nil
	}
	if int32(hr) != 0 {
		return ApprovalResult{}, fmt.Errorf("TaskDialogIndirect failed: HRESULT 0x%x", uint32(hr))
	}
	switch chosen {
	case winIDApproveOnce:
		return ApprovalResult{Outcome: ApprovedOnce, Backend: "TaskDialogIndirect"}, nil
	case winIDApproveAlways:
		if req.AllowAlwaysLabel != "" {
			return ApprovalResult{Outcome: ApprovedAlways, Backend: "TaskDialogIndirect"}, nil
		}
		return ApprovalResult{Outcome: Denied, Backend: "TaskDialogIndirect"}, nil
	default:
		return ApprovalResult{Outcome: Denied, Backend: "TaskDialogIndirect"}, nil
	}
}

func (p *windowsPlatform) approveMessageBox(ctx context.Context, req ApprovalRequest) (ApprovalResult, error) {
	const backend = "MessageBoxTimeoutW"
	if outcome := windowsApprovalInterruption(ctx); outcome != "" {
		return ApprovalResult{Outcome: outcome, Backend: backend}, nil
	}
	// A plain MessageBoxW can wait indefinitely, so require the timed variant.
	if procMessageBoxTimeoutW.Find() != nil {
		return ApprovalResult{}, ErrNoApprovalBackend
	}
	titleUTF16, err := windows.UTF16PtrFromString(req.Title)
	if err != nil {
		return ApprovalResult{}, err
	}
	bodyUTF16, err := windows.UTF16PtrFromString(req.Body)
	if err != nil {
		return ApprovalResult{}, err
	}

	deadline, _ := ctx.Deadline() // RequestApproval always supplies a deadline.
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return ApprovalResult{Outcome: TimedOut, Backend: backend}, nil
	}
	ret, _, _ := procMessageBoxTimeoutW.Call(
		0,
		uintptr(unsafe.Pointer(bodyUTF16)),
		uintptr(unsafe.Pointer(titleUTF16)),
		mbYesNo|mbIconQuestion|mbDefButton2|mbTopMost|mbSetForeground,
		0,
		messageBoxTimeoutMillis(remaining),
	)
	runtime.KeepAlive(titleUTF16)
	runtime.KeepAlive(bodyUTF16)

	if outcome := windowsApprovalInterruption(ctx); outcome != "" {
		return ApprovalResult{Outcome: outcome, Backend: backend}, nil
	}
	switch int(ret) {
	case idYes:
		return ApprovalResult{Outcome: ApprovedOnce, Backend: backend}, nil
	case idTimeout:
		return ApprovalResult{Outcome: TimedOut, Backend: backend}, nil
	default:
		return ApprovalResult{Outcome: Denied, Backend: backend}, nil
	}
}

func messageBoxTimeoutMillis(remaining time.Duration) uintptr {
	// The native timeout is a DWORD, and INFINITE (0xffffffff) disables it.
	return uintptr(max(1, min(remaining.Milliseconds(), math.MaxUint32-1)))
}

func (p *windowsPlatform) Notify(ctx context.Context, n Notification) error {
	n = n.withDefaults()
	ps, err := exec.LookPath("powershell.exe")
	if err != nil {
		return ErrNoNotificationBackend
	}

	cmd := exec.CommandContext(
		ctx,
		ps,
		"-NoProfile",
		"-NonInteractive",
		"-WindowStyle", "Hidden",
		"-Command", windowsToastScript,
	)
	BackgroundCommand(cmd)
	cmd.Env = append(
		os.Environ(),
		"AGENT_LEND_TOAST_TITLE="+n.Title,
		"AGENT_LEND_TOAST_BODY="+n.Body,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("windows toast notification failed: %w (%s)", err, string(out))
	}
	return nil
}

func (p *windowsPlatform) CreateEphemeralDir(prefix string) (*EphemeralDir, error) {
	return createTempEphemeralDir("", prefix, false)
}
