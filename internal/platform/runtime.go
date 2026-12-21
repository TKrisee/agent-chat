package platform

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
)

const GB uint64 = 1_000_000_000

type Status struct {
	KeepAwakeState, KeepAwakeNote string
	LoginState, LoginNote         string
}

type Config struct {
	Executable, DataDirectory string
	ManageLogin               bool
}

type Runtime struct {
	cfg                   Config
	mu                    sync.Mutex
	active, awake, closed bool
	sleep                 *sleepProcess
	status                Status
	loginMu               sync.Mutex
}

type sleepProcess struct {
	process *os.Process
	done    chan struct{}
}

func New(config Config) *Runtime {
	runtimeState := &Runtime{cfg: config}
	runtimeState.status.KeepAwakeState = "idle"
	switch {
	case runtime.GOOS != "darwin":
		runtimeState.status.LoginState = "unavailable"
		runtimeState.status.LoginNote = "Login registration is supported only on macOS."
	case !config.ManageLogin:
		runtimeState.status.LoginState = "unavailable"
		runtimeState.status.LoginNote = "This preview does not manage a macOS login item."
	default:
		runtimeState.status.LoginState = "unknown"
		runtimeState.status.LoginNote = "Login registration has not been verified."
	}
	return runtimeState
}

func (r *Runtime) Status() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

func (r *Runtime) WorkActivity(active bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active == active {
		return
	}
	r.active = active
	r.updateSleepLocked()
}

func (r *Runtime) KeepAwake(enabled bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.awake == enabled {
		return
	}
	r.awake = enabled
	r.updateSleepLocked()
}

func (r *Runtime) updateSleepLocked() {
	if r.closed || !r.awake || !r.active {
		if r.sleep != nil {
			_ = r.sleep.process.Kill()
			<-r.sleep.done
			r.sleep = nil
		}
		r.status.KeepAwakeState = "idle"
		r.status.KeepAwakeNote = ""
		return
	}
	if r.sleep != nil {
		return
	}
	if runtime.GOOS != "darwin" {
		r.status.KeepAwakeState = "unavailable"
		r.status.KeepAwakeNote = "Idle-sleep assertions are supported only on macOS."
		return
	}
	cmd := exec.Command("/usr/bin/caffeinate", "-i", "-w", strconv.Itoa(os.Getpid()))
	if err := cmd.Start(); err != nil {
		r.status.KeepAwakeState = "unavailable"
		r.status.KeepAwakeNote = "macOS could not start the idle-sleep assertion."
		return
	}
	child := &sleepProcess{process: cmd.Process, done: make(chan struct{})}
	r.sleep = child
	r.status.KeepAwakeState = "active"
	r.status.KeepAwakeNote = "Closing the lid can still put the Mac to sleep."
	go func() {
		_ = cmd.Wait()
		close(child.done)
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.sleep == child {
			r.sleep = nil
			r.status.KeepAwakeState = "unavailable"
			r.status.KeepAwakeNote = "The idle-sleep assertion exited unexpectedly."
		}
	}()
}

func (r *Runtime) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	r.updateSleepLocked()
}

type DiskUsage struct {
	Capacity, Free, Floor uint64
}

func Disk(path string) (DiskUsage, error) {
	if !filepath.IsAbs(path) {
		return DiskUsage{}, errors.New("storage admission requires an absolute path")
	}
	probe := path
	for {
		_, err := os.Stat(probe)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(probe) == probe {
			return DiskUsage{}, err
		}
		probe = filepath.Dir(probe)
	}
	capacity, free, err := diskBytes(probe)
	if err != nil {
		return DiskUsage{}, err
	}
	return DiskUsage{Capacity: capacity, Free: free, Floor: max(20*GB, capacity/10)}, nil
}

// WithFreeFloor applies the operator's explicit floor to this volume.
func (d DiskUsage) WithFreeFloor(gigabytes *int) DiskUsage {
	if gigabytes != nil {
		d.Floor = uint64(*gigabytes) * GB
	}
	return d
}

type LowDiskError struct{ Free, Floor uint64 }

func (e *LowDiskError) Error() string {
	return fmt.Sprintf("low disk space: %.1f GB free, %.1f GB required", float64(e.Free)/float64(GB), float64(e.Floor)/float64(GB))
}

func (r *Runtime) AdmitWork(path string, floor *int) error {
	usage, err := Disk(path)
	if err != nil {
		return fmt.Errorf("cannot verify free space before starting work: %w", err)
	}
	usage = usage.WithFreeFloor(floor)
	if usage.Free < usage.Floor {
		return &LowDiskError{Free: usage.Free, Floor: usage.Floor}
	}
	return nil
}

func (r *Runtime) SetLoginPreference(ctx context.Context, enabled bool) {
	if !r.cfg.ManageLogin || runtime.GOOS != "darwin" {
		return
	}
	r.loginMu.Lock()
	defer r.loginMu.Unlock()
	state, note := setLogin(ctx, r.cfg, enabled)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status.LoginState, r.status.LoginNote = state, note
}

func (r *Runtime) InspectLogin(ctx context.Context) {
	if !r.cfg.ManageLogin || runtime.GOOS != "darwin" {
		return
	}
	r.loginMu.Lock()
	defer r.loginMu.Unlock()
	state, note := inspectLogin(ctx, r.cfg)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status.LoginState, r.status.LoginNote = state, note
}
