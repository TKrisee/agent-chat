package platform

import (
	"runtime"
	"sync"
	"syscall"
)

const (
	esContinuous     = 0x80000000
	esSystemRequired = 0x00000001
)

// holdAwake asks Windows to stay awake with SetThreadExecutionState. The
// request belongs to one locked thread and ends when it clears it or the app
// exits.
func holdAwake() (*awakeHold, error) {
	set := syscall.NewLazyDLL("kernel32.dll").NewProc("SetThreadExecutionState")
	if err := set.Find(); err != nil {
		return nil, err
	}
	release := make(chan struct{})
	started := make(chan error, 1)
	hold := &awakeHold{done: make(chan struct{}), stop: sync.OnceFunc(func() { close(release) })}
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(hold.done)
		if previous, _, err := set.Call(esContinuous | esSystemRequired); previous == 0 {
			started <- err
			return
		}
		started <- nil
		<-release
		_, _, _ = set.Call(esContinuous)
	}()
	if err := <-started; err != nil {
		return nil, err
	}
	return hold, nil
}
