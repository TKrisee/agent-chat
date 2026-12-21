package runner

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/TKrisee/agent-chat/contract/schemas"
)

func TestEmbeddedTurnSchemas(t *testing.T) {
	w := &wire{}
	for _, name := range []string{"Intake", "LeadTurn", "WorkerReport", "Learning", "LiveCorrection"} {
		raw, err := schemas.Files.ReadFile(name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		normalized, err := w.schema(t.Context(), raw)
		if err != nil {
			t.Fatalf("%s provider preflight: %v", name, err)
		}
		if name == "LiveCorrection" {
			const steer = `{"route":"steer","image":null,"assignments":[{"part_id":"p-widget","instruction":"Keep the widget and sort names.","check":{"cmd":"go test ./...","timeout_s":30},"keep_edits":true}]}`
			if err := w.validate(normalized, steer); err != nil {
				t.Fatalf("valid correction failed schema validation: %v", err)
			}
			if err := w.validate(normalized, strings.Replace(steer, `"keep_edits":true`, `"keep_edits":null`, 1)); err == nil {
				t.Fatal("correction schema accepted unspecified edit reuse")
			}
		}
		if name != "LeadTurn" {
			continue
		}
		const plan = `{"replies":[],"questions":[],"assumptions_changed":[],"review":null,"done":false,"image":null,"plan":{"workspace":null,"revision":1,"based_on_revision":null,"milestone":{"n":1,"title":"Fixture","requirements":["r1"],"try_it":"go test"},"parts":[{"id":"p-part","title":"Fixture","goal":"Verify","requirements":["r1"],"folder":"fixture","depends_on":[],"prepare":null,"check":{"cmd":"go test","timeout_s":10},"skills":[],"new_skill":null,"model":"codex:fixture","effort":"medium","narrow":false,"image":false}],"changes":{"keep":[],"cancel":[],"add":["p-part"]},"check_folder":"fixture","milestone_check":{"cmd":"go test","timeout_s":3600}}}`
		if err := w.validate(normalized, plan); err != nil {
			t.Fatalf("valid embedded result: %v", err)
		}
		for _, change := range [][2]string{{`"p-part"`, `"bad"`}, {`"timeout_s":10`, `"timeout_s":9`}, {`"timeout_s":3600`, `"timeout_s":3601`}} {
			if err := w.validate(normalized, strings.Replace(plan, change[0], change[1], 1)); err == nil {
				t.Errorf("accepted out-of-contract result containing %s", change[1])
			}
		}
	}
}

func TestTurnSchemaFailureIsNotDispatched(t *testing.T) {
	channel := &session{c: &Codex{w: &wire{}}}
	_, err := channel.Start(context.Background(), TurnOptions{RunID: "invalid", Input: "input", Schema: []byte(`{"pattern":"["}`)})
	if !errors.Is(err, ErrTurnNotDispatched) {
		t.Fatalf("pre-dispatch result: %v", err)
	}
}
