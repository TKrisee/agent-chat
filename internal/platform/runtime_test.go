package platform

import (
	"path/filepath"
	"testing"
)

func TestPreviewRuntimeDoesNotManageLoginOrStartSleepKeeperWhenDisabled(t *testing.T) {
	runtime := New(Config{Executable: "/private/tmp/preview/slop-machine", DataDirectory: "/private/tmp/preview/data"})
	if err := runtime.SetLoginPreference(true); err != nil {
		t.Fatal(err)
	}
	runtime.WorkActivity(true)
	if runtime.sleep != nil {
		t.Fatal("work kept the computer awake with the setting off")
	}
	runtime.Close()
}

func TestDiskUsesExistingAncestorForPendingDataPath(t *testing.T) {
	if _, err := Disk("relative"); err == nil {
		t.Fatal("relative admission path accepted")
	}
	data, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	actual, err := Disk(filepath.Join(data, "candidate", "nested"))
	if err != nil {
		t.Skipf("disk capacity unavailable on this platform: %v", err)
	}
	if actual.Capacity == 0 || actual.Free > actual.Capacity || actual.Floor != max(20*GB, actual.Capacity/10) {
		t.Fatalf("wrong volume floor: %+v", actual)
	}
	gb := 10
	if explicit := actual.WithFreeFloor(&gb); explicit.Free != actual.Free || explicit.Capacity != actual.Capacity || explicit.Floor != 10*GB {
		t.Fatalf("10 GB override: %+v", explicit)
	}
	if automatic := actual.WithFreeFloor(nil); automatic != actual {
		t.Fatalf("automatic floor changed: %+v", automatic)
	}
}

func TestKeepAwakeHoldsOnlyWhileAgentsWork(t *testing.T) {
	if hold, err := holdAwake(); err != nil {
		t.Skipf("no sleep blocker on this system: %v", err)
	} else {
		hold.stop()
	}
	runtime := New(Config{})
	defer runtime.Close()
	runtime.KeepAwake(true)
	if runtime.sleep != nil {
		t.Fatal("awake without work")
	}
	runtime.WorkActivity(true)
	if runtime.sleep == nil {
		t.Fatal("work did not keep the computer awake")
	}
	hold := runtime.sleep
	runtime.WorkActivity(false)
	select {
	case <-hold.done:
	default:
		t.Fatal("the hold outlived the work")
	}
}
