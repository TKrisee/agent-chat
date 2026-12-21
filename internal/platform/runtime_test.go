package platform

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPreviewRuntimeDoesNotManageLoginOrStartSleepKeeperWhenDisabled(t *testing.T) {
	runtime := New(Config{Executable: "/private/tmp/preview/agentchat", DataDirectory: "/private/tmp/preview/data"})
	runtime.InspectLogin(t.Context())
	runtime.SetLoginPreference(t.Context(), true)
	runtime.WorkActivity(true)
	status := runtime.Status()
	if status.LoginState != "unavailable" || status.KeepAwakeState != "idle" || runtime.sleep != nil {
		t.Fatalf("unexpected preview runtime state: %+v", status)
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
	if _, err := os.Stat(data); err != nil {
		t.Fatal(err)
	}
	actual, err := Disk(filepath.Join(data, "candidate", "nested"))
	if err != nil {
		t.Skipf("disk capacity unavailable on this platform: %v", err)
	}
	if actual.Capacity == 0 || actual.Free > actual.Capacity || actual.Floor != max(20*GB, actual.Capacity/10) {
		t.Fatalf("wrong volume floor: %+v", actual)
	}
	for _, gb := range []int{10, 20, 50} {
		explicit := actual.WithFreeFloor(&gb)
		if explicit.Free != actual.Free || explicit.Capacity != actual.Capacity || explicit.Floor != uint64(gb)*GB {
			t.Fatalf("%d GB override: %+v", gb, explicit)
		}
	}
	if automatic := actual.WithFreeFloor(nil); automatic != actual {
		t.Fatalf("automatic floor changed: %+v", automatic)
	}
}
