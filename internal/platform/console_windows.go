package platform

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// BackgroundCommand prevents a noninteractive helper started by the GUI
// daemon from opening a console window. Never apply this to terminal sessions
// or approval dialogs. Preserve flags used by process-tree management.
func BackgroundCommand(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
	cmd.SysProcAttr.HideWindow = true
}
