package checks

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// Read process exit through kqueue before reaping the leader. Its PID still
// identifies this command group when cancellation or cleanup signals it.
func waitCheck(ctx context.Context, cmd *exec.Cmd, stdout, stderr *os.File) waitResult {
	killAndWait := func() error {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		return cmd.Wait()
	}
	queue, err := syscall.Kqueue()
	if err != nil {
		_ = killAndWait()
		return waitResult{err: err}
	}
	defer syscall.Close(queue)
	changes := []syscall.Kevent_t{{Ident: uint64(cmd.Process.Pid), Filter: syscall.EVFILT_PROC, Flags: syscall.EV_ADD | syscall.EV_ONESHOT, Fflags: syscall.NOTE_EXIT}}
	if _, err := syscall.Kevent(queue, changes, nil, nil); err != nil && !errors.Is(err, syscall.ESRCH) {
		_ = killAndWait()
		return waitResult{err: err}
	} else if errors.Is(err, syscall.ESRCH) {
		return waitResult{err: killAndWait(), outputLimited: overOutput(stdout, stderr), timedOut: errors.Is(ctx.Err(), context.DeadlineExceeded), cancelled: errors.Is(ctx.Err(), context.Canceled)}
	}
	events := make([]syscall.Kevent_t, 1)
	for {
		if err := ctx.Err(); err != nil {
			return waitResult{err: killAndWait(), timedOut: errors.Is(err, context.DeadlineExceeded), cancelled: errors.Is(err, context.Canceled)}
		}
		if overOutput(stdout, stderr) {
			return waitResult{err: killAndWait(), outputLimited: true}
		}
		tick := syscall.NsecToTimespec(int64(20 * time.Millisecond))
		n, err := syscall.Kevent(queue, nil, events, &tick)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			_ = killAndWait()
			return waitResult{err: err}
		}
		if n > 0 {
			return waitResult{err: killAndWait(), outputLimited: overOutput(stdout, stderr), timedOut: errors.Is(ctx.Err(), context.DeadlineExceeded), cancelled: errors.Is(ctx.Err(), context.Canceled)}
		}
	}
}

func overOutput(files ...*os.File) bool {
	for _, file := range files {
		info, err := file.Stat()
		if err != nil || info.Size() > outputLimit {
			return true
		}
	}
	return false
}
