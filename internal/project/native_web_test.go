package project

import (
	"testing"

	"github.com/TKrisee/agent-chat/internal/skills"
)

func TestNativeWebDispatchRequiresOrdinaryLeadOrWorkerScope(t *testing.T) {
	for _, role := range []string{"lead", "worker", "narrow"} {
		if !nativeWebForScope(role, turnScope{}) {
			t.Fatalf("ordinary %s lost native web", role)
		}
	}
	for _, role := range []string{"routing", "intake", "intake-named", "learning", "conflict"} {
		if nativeWebForScope(role, turnScope{}) {
			t.Fatalf("%s gained native web", role)
		}
	}
	for _, name := range []string{"how", "why", "teach", "correct", "blast-radius"} {
		if nativeWebForScope("worker", turnScope{Picks: []skills.Selection{{Name: name}}}) {
			t.Fatalf("local skill %s gained native web", name)
		}
	}
	if nativeWebForScope("lead", turnScope{OfflineOnly: true}) || nativeWebForScope("lead", turnScope{StatusOnly: true}) {
		t.Fatal("restricted lead gained native web")
	}
}

func TestWorkerShellCapabilitiesMatchPartScope(t *testing.T) {
	cases := []struct {
		role     string
		writable bool
		scope    turnScope
		want     bool
	}{
		{role: "worker", writable: true, want: true},
		{role: "narrow", writable: true, want: true},
		{role: "worker"},
		{role: "conflict", writable: true},
		{role: "lead"},
		{role: "intake-named"},
		{role: "learning"},
		{role: "worker", writable: true, scope: turnScope{OfflineOnly: true}, want: true},
		{role: "narrow", writable: true, scope: turnScope{OfflineOnly: true}, want: true},
		{role: "worker", writable: true, scope: turnScope{OfflineOnly: true, ReplyOnly: true}},
		{role: "worker", writable: true, scope: turnScope{StatusOnly: true}},
		{role: "conflict", writable: true, scope: turnScope{OfflineOnly: true}},
		{role: "worker", writable: true, scope: turnScope{Picks: []skills.Selection{{Name: "blast-radius"}}}, want: true},
	}
	for _, test := range cases {
		backend := &policyFixtureRunner{}
		engine := &Engine{cfg: Config{Runner: backend}}
		ch, err := engine.open(t.Context(), t.TempDir(), test.role, "", "", test.writable, test.scope)
		if err != nil {
			t.Fatal(err)
		}
		closeChannel(ch)
		opts := backend.opens[0]
		if opts.AllowWorkerNetwork != test.want {
			t.Fatalf("shell network for %s (writable=%v): %v, want %v", test.role, test.writable, opts.AllowWorkerNetwork, test.want)
		}
		if test.scope.OfflineOnly || len(test.scope.Picks) > 0 {
			if opts.AllowWeb {
				t.Fatalf("local evidence scope received native web: %s", test.role)
			}
		}
		if test.want && (opts.Role != "worker" || opts.WritableRoot == "") {
			t.Fatalf("network escaped an owned worker scope: %+v", opts)
		}
	}
}
