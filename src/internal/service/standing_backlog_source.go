package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"agentchat/src/internal/runtimeapi"
)

type standingSourceRequest struct {
	id, project, snapshot, authority, repository, revision, checkout string
}

type standingBacklogSource struct {
	id, checkout, authority string
	Repository              string   `json:"repository"`
	Revision                string   `json:"revision"`
	ManifestSHA256          string   `json:"manifest_sha256"`
	UnavailableModules      []string `json:"unavailable_modules,omitempty"`
	root, excluded          string
	total                   int64
	count                   int
}

func (fragment standingBacklogSource) native() *runtimeapi.StandingSourceInput {
	return &runtimeapi.StandingSourceInput{Repository: fragment.Repository, Revision: fragment.Revision, Root: fragment.root,
		ManifestSHA256: fragment.ManifestSHA256, UnavailableModules: fragment.UnavailableModules}
}

func scanStandingSource(r interface{ Scan(...any) error }) (source standingBacklogSource, err error) {
	err = r.Scan(&source.id, &source.Repository, &source.Revision, &source.root, &source.ManifestSHA256, &source.excluded,
		&source.total, &source.count, &source.checkout, &source.authority)
	if source.excluded != "" {
		source.UnavailableModules = strings.Split(source.excluded, "\n")
	}
	return source, err
}

const standingSourceColumns = "src.id,src.repository,src.revision,src.source_root,src.manifest_sha256,src.excluded_modules,src.total_bytes,src.file_count,src.checkout,src.authority_id"

func currentStandingSource(tx *sql.Tx, snapshot string) (standingBacklogSource, error) {
	return scanStandingSource(tx.QueryRow(`SELECT `+standingSourceColumns+` FROM standing_backlog_sources src
 JOIN backlog_snapshots b ON b.id=src.snapshot_id AND b.project_id=src.project_id AND b.po_id=src.po_id AND b.grant_origin=src.grant_origin AND b.goal_revision=src.goal_revision
 JOIN authorized_root_backlog_intakes authority ON authority.origin_id=b.grant_origin AND authority.project_id=b.project_id AND authority.po_id=b.po_id
 JOIN projects p ON p.id=b.project_id AND p.po_id=b.po_id AND p.stopped=0
 JOIN project_goals goal ON goal.project_id=p.id AND goal.status='active'
 JOIN project_goal_revisions revision ON revision.project_id=p.id AND revision.revision=b.goal_revision
 JOIN messages operator_note ON operator_note.id=src.authority_id AND operator_note.sender='operator' AND operator_note.recipient='root'
  AND operator_note.role='operator' AND operator_note.room_id='dm:operator:root'
  AND (operator_note.project_id IS NULL OR operator_note.project_id=p.id) AND operator_note.task_id IS NULL
 WHERE b.id=? AND b.status='planning' AND src.active=1`, snapshot))
}

func standingSourceAuthority(tx *sql.Tx, in standingSourceRequest) (po, grant, goal string, err error) {
	current, err := backlogSnapshotCurrent(tx, in.snapshot)
	if err != nil {
		return "", "", "", err
	}
	if !current {
		return "", "", "", errConflict
	}
	err = tx.QueryRow(`SELECT b.po_id,b.grant_origin,b.goal_revision FROM backlog_snapshots b
  JOIN project_goal_revisions current ON current.project_id=b.project_id AND current.revision=b.goal_revision
  JOIN project_goals goal ON goal.project_id=b.project_id AND goal.status='active'
  JOIN messages operator_note ON operator_note.id=? AND operator_note.sender='operator' AND operator_note.recipient='root'
   AND operator_note.role='operator' AND operator_note.room_id='dm:operator:root' AND operator_note.task_id IS NULL
   AND (operator_note.project_id IS NULL OR operator_note.project_id=b.project_id)
  WHERE b.id=? AND b.project_id=?`, in.authority, in.snapshot, in.project).Scan(&po, &grant, &goal)
	if errors.Is(err, sql.ErrNoRows) {
		err = errConflict
	}
	if err != nil {
		return
	}
	var active bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM backlog_plan_turns t JOIN jobs plan ON plan.source_id=t.source_id AND plan.kind='po_backlog_plan'
	 WHERE t.snapshot_id=? AND plan.status IN ('pending','submitted','running'))`, in.snapshot).Scan(&active)
	if err == nil && active {
		err = fmt.Errorf("%w: the initial snapshot plan is active; finish that plan before binding a different source", errConflict)
	}
	return
}

func (s *Service) registerStandingBacklogSource(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	if err := r.ParseForm(); err != nil || len(r.PostForm) != 6 {
		http.Error(w, "Provide the existing snapshot, operator authority, canonical repository, main revision and acquisition checkout.", 400)
		return
	}
	for _, key := range []string{"id", "snapshot", "authority", "repository", "revision", "checkout"} {
		if len(r.PostForm[key]) != 1 {
			http.Error(w, "Invalid standing source fields.", 400)
			return
		}
	}
	in := standingSourceRequest{id: r.PostForm.Get("id"), project: r.PathValue("id"), snapshot: r.PostForm.Get("snapshot"), authority: r.PostForm.Get("authority"),
		repository: r.PostForm.Get("repository"), revision: r.PostForm.Get("revision"), checkout: r.PostForm.Get("checkout")}
	if !continuationID.MatchString(in.id) || !continuationID.MatchString(in.snapshot) || !continuationID.MatchString(in.authority) ||
		!strings.HasPrefix(in.repository, "https://") || standingRemoteIdentity(in.repository) != in.repository || !fullCandidateRevision.MatchString(in.revision) ||
		len(in.checkout) > 1024 || !filepath.IsAbs(in.checkout) || filepath.Clean(in.checkout) != in.checkout {
		http.Error(w, "Invalid standing source identity.", 400)
		return
	}
	if runtime.GOOS != "darwin" {
		http.Error(w, "The installed runtime cannot isolate a standing read-only source on this host.", 409)
		return
	}
	// Only this bounded local export may outlast the normal HTTP write limit.
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(130 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		http.Error(w, "Unable to reserve the standing source import response.", 500)
		return
	}
	source, existing, err := s.associateStandingBacklogSource(r, in)
	if err != nil {
		switch {
		case errors.Is(err, errConflict), errors.Is(err, errWorkflow):
			http.Error(w, err.Error(), 409)
		case errors.Is(err, errInvalid):
			http.Error(w, err.Error(), 400)
		default:
			http.Error(w, "The standing source could not be verified and registered.", 500)
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if !existing {
		w.WriteHeader(http.StatusAccepted)
		s.signal()
	}
	_ = json.NewEncoder(w).Encode(source)
}

func (s *Service) associateStandingBacklogSource(r *http.Request, in standingSourceRequest) (out standingBacklogSource, existing bool, err error) {
	s.candidateSourceMu.Lock()
	defer s.candidateSourceMu.Unlock()
	var po, grant, goal string
	err = s.write(func(tx *sql.Tx) error {
		var oldProject, oldSnapshot string
		err := tx.QueryRow("SELECT project_id,snapshot_id FROM standing_backlog_sources WHERE id=?", in.id).Scan(&oldProject, &oldSnapshot)
		if err == nil {
			if oldProject != in.project || oldSnapshot != in.snapshot {
				return errConflict
			}
			out, err = scanStandingSource(tx.QueryRow("SELECT "+standingSourceColumns+" FROM standing_backlog_sources src WHERE src.id=?", in.id))
			if err != nil {
				return err
			}
			if out.Repository != in.repository || out.Revision != in.revision || out.authority != in.authority || out.checkout != in.checkout {
				return errConflict
			}
			existing = true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		po, grant, goal, err = standingSourceAuthority(tx, in)
		if err != nil {
			return err
		}
		var prior bool
		if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM standing_backlog_sources WHERE snapshot_id=? AND authority_id=?)", in.snapshot, in.authority).Scan(&prior); err != nil {
			return err
		}
		if prior {
			return errConflict
		}
		return nil
	})
	if err != nil || existing {
		return out, existing, err
	}
	files, err := s.exportStandingSource(r.Context(), in.checkout, in.repository, in.revision)
	if err != nil {
		return out, false, err
	}
	defer func() {
		if err != nil {
			_ = discardStandingSource(filepath.Dir(files.root))
		}
	}()
	err = s.write(func(tx *sql.Tx) error {
		curPO, curGrant, curGoal, e := standingSourceAuthority(tx, in)
		if e != nil {
			return e
		}
		if curPO != po || curGrant != grant || curGoal != goal {
			return errConflict
		}
		var pending bool
		if e = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM standing_backlog_sources src
   JOIN standing_backlog_source_jobs b ON b.standing_source_id=src.id JOIN jobs j ON j.id=b.job_id
   WHERE src.snapshot_id=? AND src.active=1 AND j.status IN ('pending','submitted','running','uncertain'))`, in.snapshot).Scan(&pending); e != nil {
			return e
		}
		if pending {
			return fmt.Errorf("%w: prior source-bound work is unsettled; retain its exact source", errConflict)
		}
		if _, e = tx.Exec("UPDATE standing_backlog_sources SET active=0 WHERE snapshot_id=? AND active=1", in.snapshot); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO standing_backlog_sources(id,project_id,snapshot_id,po_id,grant_origin,goal_revision,authority_id,
    repository,revision,checkout,source_root,manifest_sha256,excluded_modules,total_bytes,file_count,active)
    VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,1)`, in.id, in.project, in.snapshot, po, grant, goal, in.authority, in.repository, in.revision, in.checkout,
			files.root, files.manifest, files.excluded, files.total, files.count); e != nil {
			return e
		}
		out, e = currentStandingSource(tx, in.snapshot)
		if e != nil {
			return e
		}
		return s.scheduleBacklogPlan(tx, in.snapshot)
	})
	return out, false, err
}

func (s *Service) verifyStandingSourceFiles(source standingBacklogSource) error {
	root, err := filepath.EvalSymlinks(source.root)
	data, dataErr := filepath.EvalSymlinks(s.dir)
	if err != nil || dataErr != nil || root != source.root || filepath.Base(root) != "source" || filepath.Dir(filepath.Dir(root)) != data ||
		!strings.HasPrefix(filepath.Base(filepath.Dir(root)), standingBacklogSourcePrefix) {
		return workItemPlanning("the standing source no longer has the registered app-owned root")
	}
	manifest, err := readRetainedBaseManifest(filepath.Dir(root), source.ManifestSHA256)
	if err != nil {
		return err
	}
	expected, err := parseLegacyRetainedManifest(manifest, source.Revision, source.count, source.total)
	if err != nil {
		return err
	}
	if err = filepath.WalkDir(root, func(name string, entry os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		info, e := entry.Info()
		if e != nil {
			return e
		}
		if info.Mode().Perm()&0222 != 0 {
			return errors.New("standing source entry is writable")
		}
		return nil
	}); err != nil {
		return err
	}
	return verifyRetainedCheckoutFiles(root, expected)
}
