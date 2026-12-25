package main

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestLauncherUsesExistingLockedInstance(t *testing.T) {
	// Darwin's Unix socket path limit is shorter than some test directory paths.
	directory, err := os.MkdirTemp("/tmp", "slop-machine-launcher.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	directory, err = privateDataDirectory(directory)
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
	opens := make(chan error, 1)
	go func() {
		defer close(done)
		serveLauncher(listener, directory, func() error { return <-opens })
	}()
	t.Cleanup(func() { _ = listener.Close(); <-done })
	info, err := os.Lstat(filepath.Join(directory, launcherName))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0600 {
		t.Fatalf("unexpected launcher socket mode: %v", info.Mode())
	}
	opens <- nil
	if err := requestOpen(context.Background(), directory); err != nil || len(opens) != 0 {
		t.Fatalf("relaunch did not open the running instance: %v", err)
	}
	failure := errors.New("no browser found")
	opens <- failure
	if err := requestOpen(context.Background(), directory); err == nil || err.Error() != failure.Error() {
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
}
