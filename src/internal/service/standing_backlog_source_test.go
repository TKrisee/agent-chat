package service

import (
	"compress/zlib"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func standingGitFixture(t *testing.T, repository string) (string, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, body []byte) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	object := func(kind string, body []byte) [20]byte {
		t.Helper()
		raw := append([]byte(fmt.Sprintf("%s %d\x00", kind, len(body))), body...)
		id := sha1.Sum(raw)
		name := hex.EncodeToString(id[:])
		path := filepath.Join(root, ".git", "objects", name[:2], name[2:])
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		file, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		compressed := zlib.NewWriter(file)
		if _, err = compressed.Write(raw); err != nil {
			t.Fatal(err)
		}
		if err = compressed.Close(); err != nil {
			t.Fatal(err)
		}
		if err = file.Close(); err != nil {
			t.Fatal(err)
		}
		return id
	}
	payload := []byte("separately sourced asset bytes")
	lfsOID := fmt.Sprintf("%x", sha256.Sum256(payload))
	pointer := object("blob", []byte(fmt.Sprintf("%soid sha256:%s\nsize %d\n", candidateLFSPointerVersion, lfsOID, len(payload))))
	readme := object("blob", []byte("pinned fixture program input\n"))
	nested := object("tree", append([]byte("100644 child.txt\x00"), readme[:]...))
	tree := []byte{}
	for _, entry := range []struct {
		name, mode string
		oid        [20]byte
	}{
		{".codex", "40000", nested}, {"asset-a", "100644", pointer}, {"asset-b", "100644", pointer}, {"external-module", "160000", [20]byte{99}}, {"nested", "40000", nested}, {"program.txt", "100644", readme},
	} {
		tree = append(tree, []byte(entry.mode+" "+entry.name+"\x00")...)
		tree = append(tree, entry.oid[:]...)
	}
	treeID := object("tree", tree)
	commitID := object("commit", []byte(fmt.Sprintf("tree %x\nauthor Fixture <fixture@example.test> 946684800 +0000\ncommitter Fixture <fixture@example.test> 946684800 +0000\n\nFrozen fixture\n", treeID)))
	commit := hex.EncodeToString(commitID[:])
	write(".git/config", []byte("[core]\n\trepositoryformatversion = 0\n[remote \"origin\"]\n\turl = "+repository+".git\n"))
	write(".git/HEAD", []byte("ref: refs/heads/main\n"))
	write(".git/refs/heads/main", []byte(commit+"\n"))
	write(".git/refs/remotes/origin/main", []byte(commit+"\n"))
	write(".git/lfs/objects/"+lfsOID[:2]+"/"+lfsOID[2:4]+"/"+lfsOID, payload)
	return root, commit
}

func TestStandingSourceBindsExistingSnapshotAndSharesWorkerInput(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("standing source is enabled only on the verified Darwin sandbox")
	}
	const repository = "https://example.test/fixture/source"
	f := newStalledBackboneFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	checkout, revision := standingGitFixture(t, repository)
	authority, operation := newID(), newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		return addMessage(tx, authority, operator, root, "operator", "Recorded exact repository read authority for this fixture.", "", "")
	}); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"id": {operation}, "authority": {authority}, "snapshot": {f.snapshot}, "repository": {repository}, "revision": {revision}, "checkout": {checkout}}
	assoc := func() int {
		r := httptest.NewRequest(http.MethodPost, "/api/projects/alpha/backlog-source", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		f.s.Handler(nil).ServeHTTP(w, r)
		if w.Code >= 400 {
			t.Log(w.Body.String())
		}
		return w.Code
	}
	if a, b := assoc(), assoc(); a != 202 || b != 200 {
		t.Fatalf("expected registration and exact retry, got %d and %d", a, b)
	}
	var exportedRoot, digest string
	if err := f.s.db.QueryRow("SELECT source_root,manifest_sha256 FROM standing_backlog_sources WHERE id=?", operation).Scan(&exportedRoot, &digest); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(exportedRoot, ".codex")); !os.IsNotExist(err) {
		t.Fatalf("runtime configuration was exported: %v", err)
	}
	manifestBytes, err := readRetainedBaseManifest(filepath.Dir(exportedRoot), digest)
	if err != nil || !strings.Contains(string(manifestBytes), "runtime-metadata\t\".codex\"\t") {
		t.Fatalf("runtime configuration omission was not recorded: %v", err)
	}
	form.Set("revision", strings.Repeat("a", 40))
	if a := assoc(); a != 409 {
		t.Fatalf("different pinned revision retry returned %d", a)
	}
	form.Set("revision", revision)
	form.Set("repository", "https://example.test/other/source")
	if a := assoc(); a != 409 {
		t.Fatalf("different project source identity retry returned %d", a)
	}
	var shared, manifest, excluded string
	if err := f.s.db.QueryRow("SELECT source_root,manifest_sha256,excluded_modules FROM standing_backlog_sources WHERE id=?", operation).Scan(&shared, &manifest, &excluded); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := discardStandingSource(filepath.Dir(shared)); err != nil {
			t.Errorf("dispose exported test source: %v", err)
		}
	})
	if !strings.Contains(excluded, "external-module @ ") || manifest == "" {
		t.Fatalf("source provenance missing: %q, %q", manifest, excluded)
	}
	if _, err := os.ReadFile(filepath.Join(shared, "nested", "child.txt")); err != nil {
		t.Fatalf("verified nested tree missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(shared, "external-module")); !os.IsNotExist(err) {
		t.Fatalf("excluded Gitlink was materialized: %v", err)
	}
	a, _ := os.Stat(filepath.Join(shared, "asset-a"))
	b, _ := os.Stat(filepath.Join(shared, "asset-b"))
	if a == nil || b == nil || os.SameFile(a, b) {
		t.Fatal("the verified read-only export contains shared hardlinks")
	}
	requests := make(chan runtimeapi.Request, 8)
	failures := make(chan error, 8)
	done := make(chan error, 1)
	report := func(err error) (runtimeapi.Result, error) {
		select {
		case failures <- err:
		default:
		}
		return runtimeapi.Result{}, err
	}
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
			return report(err)
		}
		runtimeapi.NotifyStart(ctx)
		if req.BacklogPlan != nil && req.BacklogPlan.PreparationOnly {
			if req.StandingSource != nil || !strings.Contains(req.Instructions, revision) {
				return report(fmt.Errorf("wrong preparation source disclosure"))
			}
			if !strings.Contains(req.Instructions, "Prioritize distinct production changes") ||
				!strings.Contains(req.Instructions, "later delivery gates") ||
				!strings.Contains(req.Instructions, "when the issue calls for them") {
				return report(fmt.Errorf("source-aware planning must favor concrete production changes while keeping useful tooling and delivery gates"))
			}
			if len(req.BacklogPlan.Issues) != 2 {
				return runtimeapi.Result{Text: "No further independent change is needed."}, nil
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: runtimeapi.BacklogPlanPreparationAction, Project: "alpha", BacklogIssueID: stalledFirstIssue, BacklogIssueRevision: "r1",
					BacklogDisposition: "ready", Recipient: f.first, Title: "Implement private rule change", Body: "Change the pinned program rule and return the source patch. The integrated fixture build remains deferred."},
				{Type: runtimeapi.BacklogPlanPreparationAction, Project: "alpha", BacklogIssueID: stalledSecondIssue, BacklogIssueRevision: "r1",
					BacklogDisposition: "ready", Recipient: f.second, Title: "Deliver required offline checker", Body: "Return the separate checker requested by this issue for comparing two saved rule outputs."},
			}}, nil
		}
		if req.Kind == "work" {
			input := req.StandingSource
			if input == nil || input.Root != shared || input.Revision != revision || input.ManifestSHA256 != manifest ||
				req.Scratch != "" || req.Workspace == shared || req.Workspace == f.fencedWorkspace {
				return report(fmt.Errorf("worker does not own the exact shared-source/private-workspace pair"))
			}
			raw, err := os.ReadFile(filepath.Join(input.Root, "program.txt"))
			if err != nil || string(raw) != "pinned fixture program input\n" {
				return report(fmt.Errorf("worker cannot read pinned source: %v", err))
			}
			name, contents := "check-rule.sh", "#!/bin/sh\ncmp \"$1\" \"$2\"\n"
			if req.AgentID == f.first {
				name = "program.patch"
				contents = "--- a/program.txt\n+++ b/program.txt\n@@ -1 +1 @@\n-pinned fixture program input\n+fixture program with the updated rule\n"
			}
			output := filepath.Join(req.Workspace, name)
			if err = os.WriteFile(output, []byte(contents), 0600); err != nil {
				return report(err)
			}
			requests <- req
			return runtimeapi.Result{Text: "Returned the scoped private deliverable.", Attachments: []runtimeapi.Attachment{{Path: output, Name: name, MediaType: "text/plain"}}}, nil
		}
		return runtimeapi.Result{Text: "No other side effects."}, nil
	})
	go func() { done <- f.s.Run(ctx, runner) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("scheduler: %v", err)
		}
	}()
	receive := func() runtimeapi.Request {
		t.Helper()
		select {
		case req := <-requests:
			return req
		case err := <-failures:
			t.Fatal(err)
		case <-time.After(12 * time.Second):
			t.Fatal("source-bound worker did not actually start")
		}
		return runtimeapi.Request{}
	}
	first, second := receive(), receive()
	if first.Workspace == second.Workspace {
		t.Fatal("private worker workspaces were shared")
	}
	waitProjectPlanCount(t, f.s, 2, `SELECT count(*) FROM standing_backlog_source_jobs src JOIN job_attempt_timing a ON a.job_id=src.job_id AND a.invoked_at IS NOT NULL WHERE src.standing_source_id=?`, operation)
	waitProjectPlanCount(t, f.s, 2, `SELECT count(*) FROM attachments artifact
	 JOIN messages receipt ON receipt.id=artifact.message_id AND receipt.role='worker'
	 JOIN jobs work ON work.task_id=receipt.task_id AND work.agent_id=receipt.sender AND work.kind='work'
	 JOIN standing_backlog_source_jobs src ON src.job_id=work.id
	 WHERE src.standing_source_id=? AND ((work.agent_id=? AND artifact.name='program.patch') OR (work.agent_id=? AND artifact.name='check-rule.sh'))`, operation, f.first, f.second)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM standing_backlog_sources WHERE snapshot_id=?", f.snapshot)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='uncertain'", f.fencedWorkerJob)
}
