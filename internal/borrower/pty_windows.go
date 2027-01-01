//go:build windows

package borrower

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// conPTY runs a child under a Windows pseudo console (ConPTY), in pure Go.
type conPTY struct {
	hpc     windows.Handle
	process windows.Handle
	in      *os.File
	out     *os.File
	mu      sync.Mutex // serialize resize and close on the pseudo console
}

func startPlatformPTY(path string, args, env []string, dir string, cols, rows int) (childPTY, error) {
	// npm installs agents as .cmd shims, which CreateProcess can't start.
	if ext := strings.ToLower(filepath.Ext(path)); ext == ".cmd" || ext == ".bat" {
		comspec := os.Getenv("ComSpec")
		if comspec == "" {
			comspec = `C:\Windows\System32\cmd.exe`
		}
		args = append([]string{"/d", "/c", path}, args...)
		path = comspec
	}
	var inR, inW, outR, outW windows.Handle
	if err := windows.CreatePipe(&inR, &inW, nil, 0); err != nil {
		return nil, err
	}
	if err := windows.CreatePipe(&outR, &outW, nil, 0); err != nil {
		_ = windows.CloseHandle(inR)
		_ = windows.CloseHandle(inW)
		return nil, err
	}
	var hpc windows.Handle
	if err := windows.CreatePseudoConsole(windows.Coord{X: int16(cols), Y: int16(rows)}, inR, outW, 0, &hpc); err != nil {
		for _, h := range []windows.Handle{inR, inW, outR, outW} {
			_ = windows.CloseHandle(h)
		}
		return nil, err
	}
	// The pseudo console holds its own copies of these ends.
	_ = windows.CloseHandle(inR)
	_ = windows.CloseHandle(outW)
	p := &conPTY{hpc: hpc, in: os.NewFile(uintptr(inW), "conpty-in"), out: os.NewFile(uintptr(outR), "conpty-out")}

	attrs, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		_ = p.Close()
		return nil, err
	}
	defer attrs.Delete()
	// The attribute value is the HPCON itself, not a pointer to it.
	if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, *(*unsafe.Pointer)(unsafe.Pointer(&hpc)), unsafe.Sizeof(hpc)); err != nil {
		_ = p.Close()
		return nil, err
	}
	si := &windows.StartupInfoEx{ProcThreadAttributeList: attrs.List()}
	si.Cb = uint32(unsafe.Sizeof(*si))
	// Prevent CreateProcess from copying redirected/non-inherited parent stdio
	// handles (e.g. under CI or SSH); zero std handles with STARTF_USESTDHANDLES
	// lets ConPTY attach fresh CONIN$/CONOUT$ handles to the child.
	si.Flags = windows.STARTF_USESTDHANDLES

	cmdLine, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(append([]string{path}, args...)))
	if err != nil {
		_ = p.Close()
		return nil, err
	}
	appName, err := windows.UTF16PtrFromString(path)
	if err != nil {
		_ = p.Close()
		return nil, err
	}
	var dirPtr *uint16
	if dir != "" {
		if dirPtr, err = windows.UTF16PtrFromString(dir); err != nil {
			_ = p.Close()
			return nil, err
		}
	}
	block := envBlock(env)
	var pi windows.ProcessInformation
	flags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT)
	if err := windows.CreateProcess(appName, cmdLine, nil, nil, false, flags, &block[0], dirPtr, &si.StartupInfo, &pi); err != nil {
		_ = p.Close()
		return nil, err
	}
	_ = windows.CloseHandle(pi.Thread)
	p.process = pi.Process
	return p, nil
}

// envBlock builds a UTF-16, double-NUL-terminated environment block.
func envBlock(env []string) []uint16 {
	var out []uint16
	for _, kv := range env {
		if strings.IndexByte(kv, 0) >= 0 {
			continue
		}
		out = append(out, utf16.Encode([]rune(kv))...)
		out = append(out, 0)
	}
	if len(out) == 0 {
		out = append(out, 0)
	}
	return append(out, 0)
}

func (p *conPTY) Read(b []byte) (int, error)  { return p.out.Read(b) }
func (p *conPTY) Write(b []byte) (int, error) { return p.in.Write(b) }

func (p *conPTY) Resize(cols, rows int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hpc == 0 {
		return os.ErrClosed
	}
	return windows.ResizePseudoConsole(p.hpc, windows.Coord{X: int16(cols), Y: int16(rows)})
}

func (p *conPTY) Wait() (int, error) {
	if p.process == 0 {
		return 1, errors.New("process not started")
	}
	if _, err := windows.WaitForSingleObject(p.process, windows.INFINITE); err != nil {
		return 1, err
	}
	var code uint32
	if err := windows.GetExitCodeProcess(p.process, &code); err != nil {
		return 1, err
	}
	// The output pipe stays open until the pseudo console closes.
	p.closeConsole()
	return int(code), nil
}

func (p *conPTY) Kill() error {
	if p.process == 0 {
		return nil
	}
	return windows.TerminateProcess(p.process, 1)
}

// Signal types Ctrl+C for the child. Windows leaves too little time to do
// more when the window closes or the user signs out.
func (p *conPTY) Signal(sig os.Signal) error {
	if sig != os.Interrupt {
		return errors.ErrUnsupported
	}
	_, err := p.in.Write([]byte{3})
	return err
}

func (p *conPTY) closeConsole() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hpc != 0 {
		windows.ClosePseudoConsole(p.hpc)
		p.hpc = 0
	}
}

func (p *conPTY) Close() error {
	p.closeConsole()
	_ = p.in.Close()
	_ = p.out.Close()
	if p.process != 0 {
		_ = windows.CloseHandle(p.process)
		p.process = 0
	}
	return nil
}
