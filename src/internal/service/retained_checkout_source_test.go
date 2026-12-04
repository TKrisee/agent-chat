package service

import (
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestRetainedCheckoutVerifiedTypedSourceAndIdentity(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("retained checkout inode proof requires the supported filesystem")
	}
	s, review, _, worker, other := childReviewFixture(t)
	t.Cleanup(func() { _ = s.Close() })
	var sourceJob, assignment string
	if err := s.db.QueryRow("SELECT id,source_id FROM jobs WHERE task_id=? AND kind='work'", review.Task).Scan(&sourceJob, &assignment); err != nil {
		t.Fatal(err)
	}
	base, err := filepath.EvalSymlinks(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "alpha")
	clean := filepath.Join(root, "clean", sourceJob)
	checkout := filepath.Join(clean, "checkout")
	if err := os.MkdirAll(checkout, 0700); err != nil {
		t.Fatal(err)
	}
	const original = "reviewed input\n"
	file := filepath.Join(checkout, "source.txt")
	if err := os.WriteFile(file, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	rootIdentity, err := workspaceIdentity(root)
	if err != nil {
		t.Fatal(err)
	}
	cleanIdentity, err := workspaceIdentity(clean)
	if err != nil {
		t.Fatal(err)
	}
	hostRequest := runtimeapi.Request{ID: sourceJob, AgentID: worker, ProjectID: "alpha", Role: "worker", Kind: "work", TaskID: review.Task, Workspace: clean}
	encoded, err := json.Marshal(hostRequest)
	if err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf("retained-checkout-v1\ncheckout\t%q\nfile\t%q\t%s\t%d\n", "checkout", "source.txt", retainedBytesSHA([]byte(original)), len(original))
	if err := s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE jobs SET request=?,result=? WHERE id=?", encoded, []byte(`{"text":"source retained","actions":[],"attachments":[]}`), sourceJob); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO persistent_project_workspaces(project_id,path,identity) VALUES('alpha',?,?)", root, rootIdentity); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO clean_workspace_jobs(job_id,project_id,agent_id,path,identity) VALUES(?,'alpha',?,?,?)", sourceJob, worker, clean, cleanIdentity); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO attachments(id,message_id,name,media_type,content) VALUES(?,?,?,'text/tab-separated-values',?)", newID(), review.Source, retainedCheckoutManifestName, []byte(manifest))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	completeBacklogStep(t, s, review, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "accept_result", Recipient: worker}, {Type: "report", Body: "Accepted exact worker checkout"},
	}})
	var accepted string
	if err := s.db.QueryRow("SELECT message_id FROM accepted_task_reports WHERE task_id=?", review.Task).Scan(&accepted); err != nil {
		t.Fatal(err)
	}
	var manifestID string
	if err := s.db.QueryRow("SELECT id FROM attachments WHERE message_id=? AND name=?", review.Source, retainedCheckoutManifestName).Scan(&manifestID); err != nil {
		t.Fatal(err)
	}
	verify := func(w, report, rel string) (retainedCheckoutEvidence, error) {
		t.Helper()
		var result retainedCheckoutEvidence
		err := s.write(func(tx *sql.Tx) error {
			var err error
			result, err = s.retainedCheckoutSource(tx, "alpha", review.Agent, w, sourceJob, report, rel)
			return err
		})
		return result, err
	}
	got, err := verify(worker, accepted, "checkout")
	if err != nil || got.Path != checkout || got.Identity == "" || !strings.HasPrefix(got.ManifestPath, "attachment:") ||
		got.ManifestSHA256 != retainedManifestDigest(map[string]retainedFile{"source.txt": {hash: retainedBytesSHA([]byte(original)), size: int64(len(original))}}) {
		t.Fatalf("bound checkout: %+v %v", got, err)
	}
	for _, input := range []struct{ Worker, Report, Path string }{
		{other, accepted, "checkout"}, {worker, newID(), "checkout"},
		{worker, accepted, "../outside"}, {worker, accepted, filepath.ToSlash(checkout)},
	} {
		if _, err := verify(input.Worker, input.Report, input.Path); err == nil {
			t.Fatalf("unrelated provenance admitted: %+v", input)
		}
	}
	t.Run("receipt manifest requires the exact acceptance link", func(t *testing.T) {
		if _, err := s.db.Exec("DELETE FROM attachment_shares WHERE message_id=? AND attachment_id=?", accepted, manifestID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := s.db.Exec("INSERT INTO attachment_shares(message_id,attachment_id) VALUES(?,?)", accepted, manifestID); err != nil {
				t.Fatal(err)
			}
		})
		if _, err := verify(worker, accepted, "checkout"); err == nil {
			t.Fatal("the complete source receipt did not by itself authorize an unsubscribed manifest")
		}
	})
	t.Run("rogue file", func(t *testing.T) {
		rogue := filepath.Join(checkout, "unlisted.txt")
		if err := os.WriteFile(rogue, []byte("rogue"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(rogue) })
		if _, err := verify(worker, accepted, "checkout"); err == nil {
			t.Fatal("unreviewed entry was admitted")
		}
	})
	t.Run("changed bytes", func(t *testing.T) {
		if err := os.WriteFile(file, []byte("modified input\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.WriteFile(file, []byte(original), 0600) })
		if _, err := verify(worker, accepted, "checkout"); err == nil {
			t.Fatal("changed source bytes were admitted")
		}
	})
	t.Run("hardlink", func(t *testing.T) {
		alias := filepath.Join(clean, "outside.txt")
		if err := os.Link(file, alias); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(alias) })
		if _, err := verify(worker, accepted, "checkout"); err == nil {
			t.Fatal("external write alias was admitted")
		}
	})
	t.Run("path swapped under the lease", func(t *testing.T) {
		saved := checkout + "-saved"
		if err := os.Rename(checkout, saved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(saved, checkout); err != nil {
			t.Fatal(err)
		}
		if err := s.retainedCheckoutIdentity(checkout, got.Identity); err == nil {
			t.Fatal("alias passed the native launch identity fence")
		}
		if err := os.Remove(checkout); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(checkout, 0700); err != nil {
			t.Fatal(err)
		}
		if err := s.retainedCheckoutIdentity(checkout, got.Identity); err == nil {
			t.Fatal("replacement inode passed the native launch identity fence")
		}
	})
}

func TestRetainedLegacyPatchChecksCompletePostimage(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("retained checkout inode proof requires the supported filesystem")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("legacy source proof requires Git")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "source.txt")
	const before = "first\nold\nlast\n"
	const after = "first\nnew\nlast\n"
	const added = "new file\n"
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("source.txt", after)
	write("new.txt", added)
	write("untouched.txt", "original\n")
	blob := func(data string) string {
		hash := sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(data), data)))
		return hex.EncodeToString(hash[:])[:7]
	}
	diff := fmt.Sprintf(`diff --git a/source.txt b/source.txt
index %s..%s 100644
--- a/source.txt
+++ b/source.txt
@@ -1,3 +1,3 @@
 first
-old
+new
 last
diff --git a/new.txt b/new.txt
new file mode 100644
index 0000000..%s
--- /dev/null
+++ b/new.txt
@@ -0,0 +1 @@
+new file
`, blob(before), blob(after), blob(added))
	base := func() map[string]retainedFile {
		return map[string]retainedFile{
			"source.txt":    {hash: retainedBytesSHA([]byte(before)), size: int64(len(before))},
			"untouched.txt": {hash: retainedBytesSHA([]byte("original\n")), size: 9},
		}
	}
	files := base()
	if err := proveRetainedLegacyPostimage(dir, files, []byte(diff)); err != nil {
		t.Fatal(err)
	}
	if files["source.txt"].hash != retainedBytesSHA([]byte(after)) || files["new.txt"].hash != retainedBytesSHA([]byte(added)) {
		t.Fatal("postimages were not included in the frozen digest")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != after {
		t.Fatal("inverse proof modified the source checkout")
	}
	write("untouched.txt", "modified\n")
	if err := proveRetainedLegacyPostimage(dir, base(), []byte(diff)); err == nil {
		t.Fatal("unreviewed bytes outside the patch were admitted")
	}
	write("untouched.txt", "original\n")
	write("source.txt", "changed\nnew\nlast\n")
	if err := proveRetainedLegacyPostimage(dir, base(), []byte(diff)); err == nil {
		t.Fatal("changed postimage was admitted")
	}
	if _, err := parseRetainedLegacyPatch([]byte(strings.ReplaceAll(diff, "source.txt", "../source.txt"))); err == nil {
		t.Fatal("legacy diff with a traversal path was admitted")
	}
}
