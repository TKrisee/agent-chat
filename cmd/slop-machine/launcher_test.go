package main

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/checkscratch"
)

func TestLauncherUsesExistingLockedInstance(t *testing.T) {
	// Darwin's Unix socket path limit is shorter than some test directory paths.
	temp, err := checkscratch.NewTemp("launcher-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = temp.Close() })
	directory, err := privateDataDirectory(temp.Path)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := lockDirectory(directory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	if another, err := lockDirectory(directory); !errors.Is(err, errInstanceRunning) {
		if another != nil {
			_ = another.Close()
		}
		t.Fatalf("second launch did not detect lock: %v", err)
	}

	listener, err := listenLauncher(directory)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	opens, quits := make(chan error, 1), 0
	running, quit := context.WithCancel(t.Context())
	go func() {
		defer close(done)
		serveLauncher(running, listener, directory, "v2", func() error { return <-opens }, func() { quits++; _ = lock.Close() })
	}()
	t.Cleanup(func() { _ = listener.Close(); <-done })
	info, err := os.Lstat(filepath.Join(directory, launcherName))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSocket == 0 || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("unexpected launcher socket mode: %v", info.Mode())
	}
	opens <- nil
	if quit, err := requestOpen(t.Context(), directory, "v2"); err != nil || quit || len(opens) != 0 {
		t.Fatalf("relaunch did not open the running instance: %v", err)
	}
	failure := errors.New("no browser found")
	opens <- failure
	if _, err := requestOpen(t.Context(), directory, "v2"); err == nil || err.Error() != failure.Error() {
		t.Fatalf("relaunch did not report the running instance's error: %v", err)
	}
	opens <- nil
	connection, err := net.Dial("unix", filepath.Join(directory, launcherName))
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if reply, err := io.ReadAll(connection); err != nil || len(reply) < 2 || len(opens) != 1 {
		t.Fatalf("a program that wrote no request opened the running instance: %q, %v", reply, err)
	}
	// The version the operator opens is the one that runs.
	next, err := takeOver(t.Context(), directory, "v3")
	if err != nil || next == nil || quits != 1 || len(opens) != 1 {
		t.Fatalf("the running version did not make room for the opened one: %d quits, %v", quits, err)
	}
	quit()
	if quitting, err := requestOpen(t.Context(), directory, "v2"); err != nil || !quitting {
		t.Fatalf("a start while the app quits was not told to wait: %v", err)
	}
	// Opened again right after Quit, while the app still ends its agents.
	_ = listener.Close()
	go func() { time.Sleep(300 * time.Millisecond); _ = next.Close() }()
	again, err := takeOver(t.Context(), directory, "v3")
	if err != nil || again == nil {
		t.Fatalf("the app did not start after the last one had quit: %v", err)
	}
	_ = again.Close()
}
