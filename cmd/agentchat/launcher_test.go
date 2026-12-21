package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLauncherUsesExistingLockedInstance(t *testing.T) {
	// Darwin's Unix socket path limit is shorter than some test directory paths.
	directory, err := os.MkdirTemp("/tmp", "agentchat-launcher.")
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
	expected := "http://127.0.0.1:12345/#t=" + strings.Repeat("a", 64)
	go func() {
		defer close(done)
		serveLauncher(listener, func() (string, error) { return expected, nil })
	}()
	t.Cleanup(func() { _ = listener.Close(); <-done })
	info, err := os.Lstat(filepath.Join(directory, launcherName))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0600 {
		t.Fatalf("unexpected launcher socket mode: %v", info.Mode())
	}
	if address, err := requestLaunchURL(context.Background(), directory); err != nil || address != expected {
		t.Fatalf("relaunch did not return the existing instance URL: %v", err)
	}
}
