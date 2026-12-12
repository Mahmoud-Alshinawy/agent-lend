//go:build windows

package platform

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	winIDApproveOnce   int32 = 1001
	winIDApproveAlways int32 = 1002
	winIDDeny          int32 = 1003

	tdfAllowDialogCancellation uint32 = 0x0008
	tdfCallbackTimer           uint32 = 0x0800

	tdnTimer       uint32  = 4
	tdmClickButton uintptr = 0x0400 + 102 // WM_USER + 102

	mbYesNo        uintptr = 0x00000004
	mbIconQuestion uintptr = 0x00000020
	mbDefButton2   uintptr = 0x00000100
	mbTopMost      uintptr = 0x00040000

	idYes     = 6
	idTimeout = 32000
)

var (
	comctl32DLL            = windows.NewLazySystemDLL("comctl32.dll")
	procTaskDialogIndirect = comctl32DLL.NewProc("TaskDialogIndirect")

	user32DLL              = windows.NewLazySystemDLL("user32.dll")
	procMessageBoxTimeoutW = user32DLL.NewProc("MessageBoxTimeoutW")
	procMessageBoxW        = user32DLL.NewProc("MessageBoxW")
	procSendMessageW       = user32DLL.NewProc("SendMessageW")

	taskDialogCallbackOnce sync.Once
	taskDialogCallbackPtr  uintptr
	taskDialogStates       sync.Map
	taskDialogNextID       atomic.Uintptr
)

type taskDialogState struct {
	ctx       context.Context
	timeoutMs uint32
	timedOut  atomic.Bool
}

func getTaskDialogCallback() uintptr {
	taskDialogCallbackOnce.Do(func() {
		taskDialogCallbackPtr = syscall.NewCallback(func(hwnd uintptr, msg uint32, wParam uintptr, lParam uintptr, refData uintptr) uintptr {
			if msg != tdnTimer {
				return 0
			}
			v, ok := taskDialogStates.Load(refData)
			if !ok {
				return 0
			}
			st := v.(*taskDialogState)
			if uint32(wParam) >= st.timeoutMs {
				st.timedOut.Store(true)
				_, _, _ = procSendMessageW.Call(hwnd, tdmClickButton, uintptr(winIDDeny), 0)
			} else if st.ctx.Err() != nil {
				_, _, _ = procSendMessageW.Call(hwnd, tdmClickButton, uintptr(winIDDeny), 0)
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

	if procTaskDialogIndirect.Find() == nil {
		if res, err := p.approveTaskDialog(ctx, req); err == nil {
			return res, nil
		}
	}

	// Safe fallback: drop AllowAlwaysLabel and show 2-button Allow Once / Deny dialog
	// so the user can never accidentally grant permanent approval.
	return p.approveMessageBox(ctx, req)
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

	timeoutMs := uint32(req.Timeout.Milliseconds())
	if timeoutMs == 0 {
		timeoutMs = 1
	}
	st := &taskDialogState{
		ctx:       ctx,
		timeoutMs: timeoutMs,
	}
	token := taskDialogNextID.Add(1)
	taskDialogStates.Store(token, st)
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
	hr, _, _ := procTaskDialogIndirect.Call(
		uintptr(unsafe.Pointer(&cfgBytes[0])),
		uintptr(unsafe.Pointer(&chosen)),
		0,
		0,
	)

	// Keep UTF-16 buffers and packed arrays alive across the syscall.
	runtime.KeepAlive(titleUTF16)
	runtime.KeepAlive(instrUTF16)
	runtime.KeepAlive(bodyUTF16)
	runtime.KeepAlive(approveUTF16)
	runtime.KeepAlive(alwaysUTF16)
	runtime.KeepAlive(denyUTF16)
	runtime.KeepAlive(packedButtons)
	runtime.KeepAlive(cfgBytes)

	if int32(hr) != 0 {
		return ApprovalResult{}, fmt.Errorf("TaskDialogIndirect failed: HRESULT 0x%x", uint32(hr))
	}
	if st.timedOut.Load() {
		return ApprovalResult{Outcome: TimedOut, Backend: "TaskDialogIndirect"}, nil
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
	if ctx.Err() != nil {
		return ApprovalResult{Outcome: Denied, Backend: "MessageBoxTimeoutW"}, nil
	}
	titleUTF16, err := windows.UTF16PtrFromString(req.Title)
	if err != nil {
		return ApprovalResult{}, err
	}
	bodyUTF16, err := windows.UTF16PtrFromString(req.Body)
	if err != nil {
		return ApprovalResult{}, err
	}

	flags := mbYesNo | mbIconQuestion | mbDefButton2 | mbTopMost

	if procMessageBoxTimeoutW.Find() == nil {
		timeoutMs := uintptr(req.Timeout.Milliseconds())
		if timeoutMs == 0 {
			timeoutMs = 1
		}
		ret, _, _ := procMessageBoxTimeoutW.Call(
			0,
			uintptr(unsafe.Pointer(bodyUTF16)),
			uintptr(unsafe.Pointer(titleUTF16)),
			flags,
			0,
			timeoutMs,
		)
		runtime.KeepAlive(titleUTF16)
		runtime.KeepAlive(bodyUTF16)

		if ctx.Err() != nil {
			return ApprovalResult{Outcome: Denied, Backend: "MessageBoxTimeoutW"}, nil
		}
		switch int(ret) {
		case idYes:
			return ApprovalResult{Outcome: ApprovedOnce, Backend: "MessageBoxTimeoutW"}, nil
		case idTimeout:
			return ApprovalResult{Outcome: TimedOut, Backend: "MessageBoxTimeoutW"}, nil
		default:
			return ApprovalResult{Outcome: Denied, Backend: "MessageBoxTimeoutW"}, nil
		}
	}

	if procMessageBoxW.Find() != nil {
		return ApprovalResult{}, ErrNoApprovalBackend
	}
	ret, _, _ := procMessageBoxW.Call(
		0,
		uintptr(unsafe.Pointer(bodyUTF16)),
		uintptr(unsafe.Pointer(titleUTF16)),
		flags,
	)
	runtime.KeepAlive(titleUTF16)
	runtime.KeepAlive(bodyUTF16)

	if ctx.Err() != nil {
		return ApprovalResult{Outcome: Denied, Backend: "MessageBoxW"}, nil
	}
	if int(ret) == idYes {
		return ApprovalResult{Outcome: ApprovedOnce, Backend: "MessageBoxW"}, nil
	}
	return ApprovalResult{Outcome: Denied, Backend: "MessageBoxW"}, nil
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
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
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
