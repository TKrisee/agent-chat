package main

import (
	"bufio"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const launcherName = ".launcher.sock"

func privateDataDirectory(directory string) (string, error) {
	if err := os.MkdirAll(directory, 0700); err != nil {
		return "", fmt.Errorf("create data directory: %w", err)
	}
	directory, err := filepath.Abs(directory)
	if err != nil {
		return "", err
	}
	directory, err = filepath.EvalSymlinks(directory)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(directory)
	if err != nil {
		return "", err
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != uint32(os.Getuid()) || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return "", errors.New("Agent Chat data directory must be owned by this user and private (0700)")
	}
	return directory, nil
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

func serveLauncher(listener *net.UnixListener, launchURL func() (string, error)) {
	for {
		connection, err := listener.AcceptUnix()
		if err != nil {
			return
		}
		_ = connection.SetWriteDeadline(time.Now().Add(time.Second))
		if address, err := launchURL(); err == nil {
			_, _ = fmt.Fprintln(connection, address)
		}
		_ = connection.Close()
	}
}

func requestLaunchURL(ctx context.Context, directory string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	path := filepath.Join(directory, launcherName)
	dialer := net.Dialer{}
	for {
		connection, err := dialer.DialContext(ctx, "unix", path)
		if err == nil {
			defer connection.Close()
			deadline, _ := ctx.Deadline()
			_ = connection.SetReadDeadline(deadline)
			line, err := bufio.NewReader(io.LimitReader(connection, 256)).ReadString('\n')
			if err != nil {
				return "", fmt.Errorf("read existing instance launch URL: %w", err)
			}
			address := strings.TrimSuffix(line, "\n")
			if !validLaunchURL(address) {
				return "", errors.New("existing instance returned an invalid local launch URL")
			}
			return address, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func validLaunchURL(address string) bool {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Hostname() != "127.0.0.1" ||
		u.Path != "/" || u.RawQuery != "" {
		return false
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil || port == 0 {
		return false
	}
	token, ok := strings.CutPrefix(u.Fragment, "t=")
	if !ok || len(token) != 64 {
		return false
	}
	_, err = hex.DecodeString(token)
	return err == nil
}
