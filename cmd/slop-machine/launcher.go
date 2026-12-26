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

	"github.com/TKrisee/slop-machine/internal/server"
)

const (
	launcherName = ".launcher.sock"
	// A second start leaves this file, with its build, before it connects. Only
	// a program that may write in the data folder can, so not a worker's command
	// behind the write fence: that could read the link from the browser's
	// arguments.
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

// handingOver is the running app's reply to another build.
const handingOver = "handing over"

// build tells two versions of the app apart, and two places of one: the login
// entry must name the place the operator opens it from.
func build() string {
	version, commit := server.AppVersion()
	place, _ := os.Executable()
	return version + " " + commit + " " + place
}

// serveLauncher opens the app for each second start that asks. The version
// the operator opens is the one that runs, so for another build this one
// quits. A start while this one is quitting, when ctx has ended, waits the
// same way. The reply is an empty line, handingOver or the error. It never
// holds the sign-in link: any program of the operator can connect.
func serveLauncher(ctx context.Context, listener *net.UnixListener, directory, own string, open func() error, quit func()) {
	for {
		connection, err := listener.AcceptUnix()
		if err != nil {
			return
		}
		reply, request := "", filepath.Join(directory, openRequestName)
		other, err := os.ReadFile(request)
		if err = errors.Join(err, os.Remove(request)); err != nil {
			reply = "only a second start of Slop Machine can ask this"
		} else if string(other) != own || ctx.Err() != nil {
			reply = handingOver
			quit()
		} else if err := open(); err != nil {
			reply = err.Error()
		}
		_ = connection.SetWriteDeadline(time.Now().Add(time.Second))
		_, _ = fmt.Fprintln(connection, reply)
		_ = connection.Close()
	}
}

// errNoAnswer says the running app is still starting, or already quitting.
var errNoAnswer = errors.New("the running app doesn't answer")

// requestOpen asks the running app to open itself in the browser. It waits
// longer than openOnScreen may take. It reports whether that app is another
// build, which then quits.
func requestOpen(ctx context.Context, directory, own string) (quits bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 2*openTimeout)
	defer cancel()
	request := filepath.Join(directory, openRequestName)
	if err := os.WriteFile(request, []byte(own), 0600); err != nil {
		return false, err
	}
	defer os.Remove(request)
	connection, err := new(net.Dialer).DialContext(ctx, "unix", filepath.Join(directory, launcherName))
	if err != nil {
		return false, errNoAnswer
	}
	defer connection.Close()
	deadline, _ := ctx.Deadline()
	_ = connection.SetReadDeadline(deadline)
	reply, err := bufio.NewReader(io.LimitReader(connection, 1024)).ReadString('\n')
	if err != nil {
		return false, fmt.Errorf("read the running app's reply: %w", err)
	}
	switch reply = strings.TrimSuffix(reply, "\n"); reply {
	case "":
		return false, nil
	case handingOver:
		return true, nil
	}
	return false, errors.New(reply)
}

// takeOver has the running app open itself, or waits for the lock while that
// app quits: for this build, or because the operator pressed Quit. Its
// agents' programs end first. No lock and no error means the running app has
// opened.
func takeOver(ctx context.Context, directory, own string) (*os.File, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for asked := false; ; {
		if !asked {
			quits, err := requestOpen(ctx, directory, own)
			if err == nil && !quits {
				return nil, nil
			}
			if err != nil && !errors.Is(err, errNoAnswer) {
				return nil, fmt.Errorf("Slop Machine is already running but could not open your browser: %w", err)
			}
			asked = quits
		}
		lock, err := lockDirectory(directory)
		if !errors.Is(err, errInstanceRunning) {
			return lock, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w and did not quit", err)
		case <-time.After(200 * time.Millisecond):
		}
	}
}
