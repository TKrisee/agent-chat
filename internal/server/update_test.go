package server

import (
	"context"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/update"
)

type fakeUpdates struct{ checks int }

func (f *fakeUpdates) Status(context.Context) update.Status {
	return update.Status{State: "unchecked", Current: "v1.1.0"}
}

func (f *fakeUpdates) Check(context.Context) update.Status {
	f.checks++
	return update.Status{State: "available", Current: "v1.1.0", Latest: "v1.2.0", URL: "https://github.com/TKrisee/slop-machine/releases/tag/v1.2.0"}
}

func TestUpdateStatusAndCheck(t *testing.T) {
	handler := newHandler(t, openStore(t, nil), "127.0.0.1:8413")
	cookie := signIn(t, handler)
	call := func(method, path string, status int, want string) {
		t.Helper()
		if out := apiCall(t, handler, cookie, method, path, "", status); !strings.Contains(out.Body.String(), want) {
			t.Fatalf("%s %s: got %s, want it to contain %q", method, path, out.Body.String(), want)
		}
	}
	call("GET", "/api/update", 200, `"state":"off"`)
	fake := &fakeUpdates{}
	handler.Updates = fake
	call("GET", "/api/update", 200, `"state":"unchecked"`)
	call("POST", "/api/update/check", 200, `"latest":"v1.2.0"`)
	if fake.checks != 1 {
		t.Fatalf("checks = %d", fake.checks)
	}
}

func TestOnlyAStableStampedTagIsShownAsTheVersion(t *testing.T) {
	saved := Version
	t.Cleanup(func() { Version = saved })
	for stamped, want := range map[string]string{"v1.2.0": "v1.2.0", "": "development build", "v1.2.0-rc1": "development build", "1.2.0": "development build", "v01.2.0": "development build"} {
		Version = stamped
		if got, _ := AppVersion(); got != want {
			t.Errorf("Version %q shows %q, want %q", stamped, got, want)
		}
	}
}
