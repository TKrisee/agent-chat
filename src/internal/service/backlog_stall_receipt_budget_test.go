package service

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

func TestStalledBacklogIssueDescriptionPreservesScopeAsReceiptsGrow(t *testing.T) {
	const issue = "Original tracked issue with acceptance criteria."
	const delivery = "\nSaved delivery (preserve): exact artifact contract.\nUnmet delivery prerequisites: INL-2073 (queued)."
	var receipts []stalledBacklogReceipt
	for i := 1; i <= 30; i++ {
		receipts = append(receipts, stalledBacklogReceipt{
			seq:    int64(i),
			label:  fmt.Sprintf("task %d, accepted report %q", i, fmt.Sprintf("receipt-%02d", i)),
			detail: ": " + strings.Repeat("recorded original scope ", 160),
		})
	}
	got, compacted := stalledBacklogIssueDescription(issue, delivery, receipts)
	if !compacted || len(got) > len(issue+delivery)+8192 || !strings.HasPrefix(got, issue+delivery) ||
		!strings.Contains(got, `accepted report "receipt-30"`) ||
		strings.Index(got, "receipt-30") >= strings.Index(got, "receipt-29") ||
		!strings.Contains(got, "outside this planning turn") {
		t.Fatalf("overflow lost or overran the authoritative scope, receipt order or lookup hint: %d bytes", len(got))
	}
	if len(receipts) != 30 || receipts[0].seq != 1 {
		t.Fatal("presentation must not reorder the proof history")
	}

	one, compacted := stalledBacklogIssueDescription(issue, delivery, receipts[:1])
	want := issue + "\nPreviously accepted work for this issue (compare exact records; do not duplicate):\n" +
		receipts[0].label + receipts[0].detail + delivery
	if one != want || compacted {
		t.Fatal("existing small planner offers changed")
	}
}

func TestStalledBacklogIssueDescriptionHardLimit(t *testing.T) {
	const delivery = "\nSaved delivery. Unmet delivery prerequisites."
	near := strings.Repeat("x", 32768-len(delivery)-1)
	receipts := []stalledBacklogReceipt{{seq: 1, label: "accepted report A", detail: ": accepted work"}}
	if got, compacted := stalledBacklogIssueDescription(near, delivery, receipts); got != near+delivery || !compacted {
		t.Fatal("optional history displaced or overflowed the exact near-limit scope")
	}
	if got, compacted := stalledBacklogIssueDescription(near+"x", delivery, nil); got != near+"x"+delivery || compacted {
		t.Fatal("exact-bound authoritative scope did not fit")
	}
	if got, _ := stalledBacklogIssueDescription(near+"xx", delivery, nil); got != "" {
		t.Fatal("irreducibly oversized prerequisites must be withheld without truncation")
	}
}

func TestStalledBacklogReportsIrreduciblyOversizedScopeOnce(t *testing.T) {
	f := newStalledBackboneFixture(t)
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE backlog_snapshot_issues SET brief=? WHERE snapshot_id=? AND issue_id=?", strings.Repeat("x", 32768), f.snapshot, stalledFirstIssue); err != nil {
			return err
		}
		for range 2 {
			if _, err := f.s.scheduleStalledBacklogPreparation(tx, f.snapshot, "", ""); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM workflow_notices n JOIN messages m ON m.id=n.message_id
		WHERE event_key=? AND m.text LIKE '%required issue, delivery or prerequisite text exceeds%'`,
		"backlog-required-scope-too-large:"+f.snapshot+":"+stalledFirstIssue+":r1")
}
