package service

import (
	"bytes"
	"database/sql"
	"os/exec"
	"strings"
	"testing"
)

func TestCurrentRootMarkerRequiresAuthenticatedSource(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	for _, tc := range []struct {
		name, sender, role, text string
		marked                   bool
	}{
		{"operator", operator, "operator", "Create a fictional note.", true},
		{"worker", f.worker, "worker", "Create a fictional note.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := newID()
			err := f.s.write(func(tx *sql.Tx) error {
				if e := addMessage(tx, source, tc.sender, root, tc.role, tc.text, "", ""); e != nil {
					return e
				}
				a, e := getAgent(tx, root)
				if e != nil {
					return e
				}
				return f.s.enqueue(tx, a, "", "", source, "operator_message", tc.text)
			})
			if err != nil {
				t.Fatal(err)
			}
			var request []byte
			if err = f.s.db.QueryRow(`SELECT request FROM jobs WHERE source_id=? AND kind='operator_message'`, source).Scan(&request); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("jq", "-r", `.current_root_request_source // ""`)
			cmd.Stdin = bytes.NewReader(request)
			out, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			got := strings.TrimSpace(string(out))
			if (got == source) != tc.marked {
				t.Fatalf("unexpected marker %q", got)
			}
			cmd = exec.Command("jq", "-er", `.instructions`)
			cmd.Stdin = bytes.NewReader(request)
			out, err = cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(strings.TrimSuffix(string(out), "\n"), "Event: operator_message\n"+tc.text) {
				t.Fatalf("Runner event text not preserved: %q", out)
			}
		})
	}
}
