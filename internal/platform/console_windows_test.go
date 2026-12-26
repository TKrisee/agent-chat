package platform

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

const consoleEnv = "PLATFORM_TEST_CONSOLE"

// The test binary is also the app without a console and the console program
// it starts.
func init() {
	switch os.Getenv(consoleEnv) {
	case "app":
		if err := HiddenConsole(); err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		program := exec.Command(os.Args[0])
		program.Env = append(os.Environ(), consoleEnv+"=program")
		program.Stdout = os.Stdout
		if program.Run() != nil {
			os.Exit(1)
		}
		os.Exit(0)
	case "program":
		_, err := windows.GetConsoleCP()
		window, _, _ := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleWindow").Call()
		fmt.Printf("console: %t, window: %t", err == nil, windows.IsWindowVisible(windows.HWND(window)))
		os.Exit(0)
	}
}

func TestProgramsOfAnAppWithoutAConsoleOpenNoWindow(t *testing.T) {
	app := exec.Command(os.Args[0])
	app.Env = append(os.Environ(), consoleEnv+"=app")
	app.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS}
	if out, err := app.Output(); err != nil || string(out) != "console: true, window: false" {
		t.Fatalf("%s, %v", out, err)
	}
}
