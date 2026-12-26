package platform

import (
	"io"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
)

// HiddenConsole gives the app a console without a window, when it has none.
// The download is linked without one, or its window would open with the app.
// Every console program the app starts would then open a window of its own,
// unless there is a console to share. Windows makes one without a window only
// for a console program that is just starting, so cmd starts and the app
// joins its console.
func HiddenConsole() error {
	if _, err := windows.GetConsoleCP(); err == nil {
		return nil
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	cmd := exec.Command(filepath.Join(system, "cmd.exe"), "/d")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() {
		_ = stdin.Close() // cmd ends, and the console stays with the app
		_ = cmd.Wait()
	}()
	// It has its console once it writes.
	if _, err := io.ReadFull(stdout, make([]byte, 1)); err != nil {
		return err
	}
	joined, _, err := windows.NewLazySystemDLL("kernel32.dll").NewProc("AttachConsole").Call(uintptr(cmd.Process.Pid))
	if joined == 0 {
		return err
	}
	return nil
}
