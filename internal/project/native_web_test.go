package project

import (
	"testing"

	"github.com/TKrisee/slop-machine/internal/skills"
)

// The web is for an ordinary Lead or worker turn, the shell's network only for
// a worker that owns a copy, whatever skill the part uses.
func TestWebAndShellNetworkMatchTheTurnsScope(t *testing.T) {
	t.Parallel()
	library := noSkills(t)
	cases := []struct {
		role     string
		writable bool
		scope    turnScope
		web, net bool
	}{
		{role: "worker", writable: true, web: true, net: true},
		{role: "narrow", writable: true, web: true, net: true},
		{role: "worker", web: true},
		{role: "conflict", writable: true},
		{role: "lead", web: true},
		{role: "routing"},
		{role: "intake"},
		{role: "lead", scope: turnScope{AttachmentOnly: true}},
		{role: "worker", writable: true, scope: turnScope{ReplyOnly: true}, web: true},
		{role: "narrow", writable: true, scope: turnScope{AttachmentOnly: true}},
		{role: "worker", writable: true, scope: turnScope{Picks: []skills.Skill{{Name: "blast-radius"}}}, web: true, net: true},
	}
	for _, test := range cases {
		backend := &policyFixtureRunner{}
		engine := newEngine(Config{Runner: backend, Skills: library})
		ch, err := engine.open(t.Context(), t.TempDir(), test.role, "", "", test.writable, test.scope)
		if err != nil {
			t.Fatal(err)
		}
		closeChannel(ch)
		opts := backend.opens[0]
		if opts.AllowWeb != test.web || opts.AllowWorkerNetwork != test.net {
			t.Fatalf("%s (writable=%v, %+v): web %v, shell network %v", test.role, test.writable, test.scope, opts.AllowWeb, opts.AllowWorkerNetwork)
		}
		if test.net && (opts.Role != "worker" || opts.WritableRoot == "") {
			t.Fatalf("network escaped an owned worker scope: %+v", opts)
		}
	}
}
