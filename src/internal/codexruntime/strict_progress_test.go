package codexruntime

import (
	"context"
	"strings"
	"testing"
)

func TestStrictProgressOnly(t *testing.T) {
	r := &Runner{cfg: Config{JQPath: "jq"}}
	valid := `{"text":"","actions":[{"type":"report_progress","project":"alpha","title":"","body":"Exact progress","recipient":"root"}],"attachments":[]}`
	for _, tc := range []struct {
		payload, body string
		ok            bool
	}{{valid, "Exact progress", true}, {valid, "different", false}, {strings.Replace(valid, `"attachments":[]`, `"attachments":[{"path":"/tmp/x","name":"x","media_type":"text/plain"}]`, 1), "Exact progress", false}, {strings.Replace(valid, `"actions":[`, `"actions":[{"type":"post_group"},`, 1), "Exact progress", false}, {strings.Replace(valid, `"recipient":"root"`, `"recipient":"other"`, 1), "Exact progress", false}, {strings.Replace(valid, `"recipient":"root"`, `"recipient":"root","task":false`, 1), "Exact progress", false}, {`{`, "Exact progress", false}} {
		if got := r.IsStrictProgressOnly(context.Background(), []byte(tc.payload), "alpha", tc.body); got != tc.ok {
			t.Fatalf("want %v got %v", tc.ok, got)
		}
	}
}
