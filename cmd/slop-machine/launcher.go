package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	launcherName = ".launcher.sock"
	// A second start leaves this file before it connects. Only a program that
	// may write in the data folder can, so not a worker's command behind the
	// write fence: that could read the link from the browser's arguments.
	openRequestName = ".open-request"
)

func privateDataDirectory(directory string) (string, error) {
	if err := os.MkdirAll(directory, 0700); err != nil {
		return "", fmt.Errorf("create data directory: %w", err)
	}
	directory, err := filepath.Abs(directory)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(directory)
}

func listenLauncher(directory string) (*net.UnixListener, error) {
	path := filepath.Join(directory, launcherName)
	// Only the process holding the data-directory lock may remove a stale socket.
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, errors.New("launcher path exists and is not a socket")
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return listener, nil
}

// serveLauncher opens the app for each second start that asks. The reply is an
// empty line, or the error. It never holds the sign-in link: any program of
// the operator can connect.
func serveLauncher(listener *net.UnixListener, directory string, open func() error) {
	for {
		connection, err := listener.AcceptUnix()
		if err != nil {
			return
		}
		reply := ""
		if os.Remove(filepath.Join(directory, openRequestName)) != nil {
			reply = "only a second start of Slop Machine can ask this"
		} else if err := open(); err != nil {
			reply = err.Error()
		}
		_ = connection.SetWriteDeadline(time.Now().Add(time.Second))
		_, _ = fmt.Fprintln(connection, reply)
		_ = connection.Close()
	}
}

// requestOpen asks the running app to open itself in the browser. It waits
// for an app that is still starting, and longer than openOnScreen may take.
func requestOpen(ctx context.Context, directory string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*openTimeout)
	defer cancel()
	request := filepath.Join(directory, openRequestName)
	if err := os.WriteFile(request, nil, 0600); err != nil {
		return err
	}
	defer os.Remove(request)
	path := filepath.Join(directory, launcherName)
	dialer := net.Dialer{}
	for {
		connection, err := dialer.DialContext(ctx, "unix", path)
		if err == nil {
			defer connection.Close()
			deadline, _ := ctx.Deadline()
			_ = connection.SetReadDeadline(deadline)
			reply, err := bufio.NewReader(io.LimitReader(connection, 1024)).ReadString('\n')
			if err != nil {
				return fmt.Errorf("read the running app's reply: %w", err)
			}
			if reply = strings.TrimSuffix(reply, "\n"); reply != "" {
				return errors.New(reply)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}
