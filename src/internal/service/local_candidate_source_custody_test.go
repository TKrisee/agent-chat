package service

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCandidateSourceCustodyKeepsActiveAndReleasesTerminalWithManifest(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	data, err := filepath.EvalSymlinks(f.s.dir)
	if err != nil {
		t.Fatal(err)
	}
	staging := func() (string, string) {
		t.Helper()
		holder, err := os.MkdirTemp(data, candidateHydratedPrefix)
		if err != nil {
			t.Fatal(err)
		}
		audit, err := beginCandidateSourceAudit(holder, localCandidateSource{Revision: strings.Repeat("a", 40), Paths: []string{"Assets"}})
		if err != nil {
			t.Fatal(err)
		}
		if err = audit.record("Assets/file", strings.Repeat("2", 40), strings.Repeat("3", 64), 8); err != nil {
			t.Fatal(err)
		}
		if err = audit.finish(holder); err != nil {
			t.Fatal(err)
		}
		if err = audit.file.Close(); err != nil {
			t.Fatal(err)
		}
		export := filepath.Join(holder, "source")
		if err = os.MkdirAll(filepath.Join(export, "Assets"), 0700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(export, "Assets", "file"), []byte("fixture!"), 0400); err != nil {
			t.Fatal(err)
		}
		if err = setCandidateSourceDirectoryMode(export, 0500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = discardLocalCandidateExport(export) })
		return holder, export
	}
	holder, source := staging()
	_, orphan := staging()
	unowned, err := os.MkdirTemp(data, candidateHydratedPrefix)
	if err != nil {
		t.Fatal(err)
	}
	origin, relay := newID(), newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		if err := addMessage(tx, origin, operator, root, "operator", "Current synthetic hydration request.", "", ""); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,source_id,kind,status,request,next_at)
		 VALUES(?,'root',?,'operator_message','pending','{}',0)`, relay, origin); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO local_candidate_intents(origin_id,root_job_id,project_id,po_id,uncertain_job_id,
		 goal_status,goal_revision,report_ids,source_binding,source_export,source_revision)
		 SELECT ?,?,'alpha',?,id,'active',?,'fixture','binding',?,?
		 FROM jobs WHERE task_id=? AND kind='assignment'`, origin, relay, f.po, f.revision, source, strings.Repeat("a", 40), f.task); err != nil {
			return err
		}
		return storeCandidateSourceManifest(tx, origin, source)
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.write(func(tx *sql.Tx) error {
		offer, err := f.s.localCandidateSourceOffer(tx, localCandidateIntent{origin: origin, sourceExport: source, sourceRevision: strings.Repeat("a", 40)})
		if err != nil {
			return err
		}
		for _, want := range []string{"Hydrated local source verified", "Source paths: \"Assets\".", "Files: 1.", "Bytes: 8."} {
			if !strings.Contains(offer, want) {
				t.Fatalf("source offer missing %q in %q", want, offer)
			}
		}
		if strings.Contains(offer, source) {
			t.Fatal("source offer disclosed managed path")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The Root completed and the PO took the assignment. Its running or
	// uncertain attempt still needs custody, including after app restart.
	assignment := newID()
	if _, err := f.s.db.Exec(`INSERT INTO jobs(id,agent_id,source_id,kind,status,request,next_at)
		VALUES(?,?,?,'assignment','pending','{}',0)`, assignment, f.po, origin); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.Exec("UPDATE jobs SET status='completed' WHERE id=?", relay); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.Exec("UPDATE local_candidate_intents SET assignment_job_id=? WHERE origin_id=?", assignment, origin); err != nil {
		t.Fatal(err)
	}
	if err = f.s.cleanupCandidateSourceOrphans(); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("managed abandoned export was retained: %v", err)
	}
	if _, err = os.Stat(unowned); err != nil {
		t.Fatalf("unowned directory was removed: %v", err)
	}
	for _, status := range []string{"pending", "running", "uncertain", "completed"} {
		if _, err = f.s.db.Exec("UPDATE jobs SET status=?,result=? WHERE id=?", status, `{"text":"Did not dispatch."}`, assignment); err != nil {
			t.Fatal(err)
		}
		if err = f.s.cleanupOneCandidateSource(); err != nil {
			t.Fatal(err)
		}
		fi, statErr := os.Stat(filepath.Join(source, "Assets"))
		if status == "completed" {
			if !os.IsNotExist(statErr) {
				t.Fatalf("terminal source not reclaimed: %v", statErr)
			}
			continue
		}
		if statErr != nil || !fi.IsDir() {
			t.Fatalf("%s source directory was not retained: %v", status, statErr)
		}
		contents, readErr := os.ReadFile(filepath.Join(source, "Assets", "file"))
		if readErr != nil || string(contents) != "fixture!" {
			t.Fatalf("%s source bytes were not retained: %v", status, readErr)
		}
		// Windows chmod only sets the read-only attribute, not POSIX directory modes.
		if runtime.GOOS != "windows" && fi.Mode().Perm() != 0500 {
			t.Fatalf("%s source directory mode = %04o, want 0500", status, fi.Mode().Perm())
		}
	}
	manifest, err := os.ReadFile(filepath.Join(holder, "manifest.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	var hash string
	if err := f.s.db.QueryRow("SELECT digest FROM local_candidate_source_manifests WHERE origin_id=? AND released=1", origin).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprintf("%x", sha256.Sum256(manifest)) != hash || !strings.Contains(string(manifest), "Assets/file") {
		t.Fatal("terminal source manifest lost its durable audit")
	}
}

func TestCandidateSourceResolvesSafeLogicalModuleNames(t *testing.T) {
	selected := map[string]string{"Assets/Selected": strings.Repeat("a", 40)}
	for _, tc := range []struct {
		entry string
		want  string
	}{
		{"submodule.logical-module-name.path\nAssets/Selected\x00", "logical-module-name"},
		{"submodule.repos/module.path\nAssets/Selected\x00", "repos/module"},
		{"submodule.../outside.path\nAssets/Selected\x00", ""},
		{"submodule.one.path\nAssets/Selected\x00submodule.two.path\nAssets/Selected\x00", ""},
	} {
		names := make(map[string]string)
		err := bindCandidateModuleNames(tc.entry, selected, names)
		if (err == nil) != (tc.want != "") || err == nil && names["Assets/Selected"] != tc.want {
			t.Fatalf("unexpected module name binding: %v %v", names, err)
		}
	}
}
