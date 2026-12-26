package main

import (
	"errors"
	"log"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/TKrisee/slop-machine/internal/platform"
	"golang.org/x/sys/windows"
)

// The download has no console window, so what the app has to say goes to a
// file, unless its output was sent somewhere.
func init() {
	hidden := platform.HiddenConsole()
	if _, err := os.Stdout.Stat(); err != nil {
		if err := logToFile(); err != nil {
			slog.Warn("no log file", "error", err)
		}
	}
	if hidden != nil {
		slog.Warn("programs may open windows of their own", "error", hidden)
	}
}

func logToFile() error {
	folder, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(folder, "Slop Machine.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	os.Stdout, os.Stderr = file, file
	log.SetOutput(file)
	// Go writes a crash to the handle.
	return errors.Join(windows.SetStdHandle(windows.STD_OUTPUT_HANDLE, windows.Handle(file.Fd())),
		windows.SetStdHandle(windows.STD_ERROR_HANDLE, windows.Handle(file.Fd())))
}
