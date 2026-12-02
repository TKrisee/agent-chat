package service

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

var errPersistentReservation = errors.New("persistent workspace reservation unavailable")

// Reservations are durable before filesystem creation; an existing unowned
// directory is never adopted. A token marker permits recovery after a crash.
func (s *Service) provisionPersistentAgent(tx *sql.Tx, project, agentID string) (string, error) {
	if !projectID.MatchString(project) || !clientID.MatchString(agentID) {
		return "", fmt.Errorf("%w: invalid identity", errPersistentReservation)
	}
	switch project {
	case "attachments", "codex", "scratch", "workspaces", "recovery", "managed", "versions", "_root":
		return "", fmt.Errorf("%w: reserved project", errPersistentReservation)
	}
	base, err := filepath.EvalSymlinks(s.dir)
	if err != nil {
		return "", err
	}
	root := filepath.Join(base, project)
	path := filepath.Join(root, "workspaces", agentID)
	if _, err = tx.Exec(`INSERT INTO persistent_project_workspaces(project_id,path,identity) VALUES(?,?,?) ON CONFLICT(project_id) DO NOTHING`, project, root, "pending:"+newID()); err != nil {
		return "", err
	}
	if _, err = tx.Exec(`INSERT INTO persistent_agent_workspaces(project_id,agent_id,path,identity) VALUES(?,?,?,?) ON CONFLICT(project_id,agent_id) DO NOTHING`, project, agentID, path, "pending:"+newID()); err != nil {
		return "", err
	}
	var gotRoot, gotPath string
	if err = tx.QueryRow(`SELECT p.path,a.path FROM persistent_project_workspaces p JOIN persistent_agent_workspaces a ON a.project_id=p.project_id WHERE p.project_id=? AND a.agent_id=?`, project, agentID).Scan(&gotRoot, &gotPath); err != nil {
		return "", err
	}
	if gotRoot != root {
		if err = s.relocatePersistentProject(tx, project, gotRoot, root); err != nil {
			return "", err
		}
		if err = tx.QueryRow(`SELECT p.path,a.path FROM persistent_project_workspaces p JOIN persistent_agent_workspaces a ON a.project_id=p.project_id WHERE p.project_id=? AND a.agent_id=?`, project, agentID).Scan(&gotRoot, &gotPath); err != nil {
			return "", err
		}
	}
	if gotRoot != root || gotPath != path {
		return "", fmt.Errorf("%w: reservation changed", errPersistentReservation)
	}
	return path, nil
}

// A whole app data directory can be moved while stopped. Rebind only when the
// old location disappeared, every materialized directory retains its identity,
// and no existing job can still rely on a saved path.
func (s *Service) relocatePersistentProject(tx *sql.Tx, project, oldRoot, newRoot string) error {
	if _, err := os.Lstat(oldRoot); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: previous workspace remains present", errPersistentReservation)
	}
	var identity string
	if err := tx.QueryRow(`SELECT identity FROM persistent_project_workspaces WHERE project_id=? AND path=?`, project, oldRoot).Scan(&identity); err != nil {
		return err
	}
	actual, err := persistentDirectoryIdentity(newRoot)
	if err != nil || actual != identity {
		return fmt.Errorf("%w: relocated project identity changed", errPersistentReservation)
	}
	var active int
	if err = tx.QueryRow(`SELECT count(*) FROM jobs j WHERE j.status IN ('pending','submitted','running','uncertain') AND (EXISTS(SELECT 1 FROM persistent_workspace_jobs w WHERE w.job_id=j.id AND w.project_id=?) OR EXISTS(SELECT 1 FROM clean_workspace_jobs c WHERE c.job_id=j.id AND c.project_id=?))`, project, project).Scan(&active); err != nil {
		return err
	}
	if active != 0 {
		return fmt.Errorf("%w: unsettled jobs", errPersistentReservation)
	}
	type entry struct{ id, path, identity string }
	var entries []entry
	rows, err := tx.Query(`SELECT agent_id,path,identity FROM persistent_agent_workspaces WHERE project_id=?`, project)
	if err != nil {
		return err
	}
	for rows.Next() {
		var e entry
		if err = rows.Scan(&e.id, &e.path, &e.identity); err != nil {
			rows.Close()
			return err
		}
		entries = append(entries, e)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, e := range entries {
		if e.path != filepath.Join(oldRoot, "workspaces", e.id) {
			return fmt.Errorf("%w: previous agent path changed", errPersistentReservation)
		}
		next := filepath.Join(newRoot, "workspaces", e.id)
		if !strings.HasPrefix(e.identity, "pending:") {
			actual, err = persistentDirectoryIdentity(next)
			if err != nil || actual != e.identity {
				return fmt.Errorf("%w: relocated agent identity changed", errPersistentReservation)
			}
		}
		if _, err = tx.Exec(`UPDATE persistent_agent_workspaces SET path=? WHERE project_id=? AND agent_id=?`, next, project, e.id); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`UPDATE persistent_project_workspaces SET path=? WHERE project_id=? AND path=?`, newRoot, project, oldRoot)
	return err
}

func (s *Service) bindPersistentWorkspace(tx *sql.Tx, a agent, project, jobID string) (string, bool, error) {
	if project == "" || a.Project != project || (a.Role != "po" && a.Role != "worker") {
		return "", false, nil
	}
	var external int
	if err := tx.QueryRow(`SELECT count(*) FROM project_workspace_roots WHERE project_id=?`, project).Scan(&external); err != nil {
		return "", false, err
	}
	if external != 0 {
		return "", false, nil
	}
	path, err := s.provisionPersistentAgent(tx, project, a.ID)
	if err != nil {
		return "", false, err
	}
	_, err = tx.Exec(`INSERT INTO persistent_workspace_jobs(job_id,project_id,agent_id,path) VALUES(?,?,?,?)`, jobID, project, a.ID, path)
	return path, true, err
}

func persistentReservedDirectory(path, identity string) (string, error) {
	if !strings.HasPrefix(identity, "pending:") {
		actual, e := persistentDirectoryIdentity(path)
		if e != nil || actual != identity {
			return "", errors.New("persistent workspace identity changed")
		}
		return actual, nil
	}
	token := strings.TrimPrefix(identity, "pending:")
	if !clientID.MatchString(token) {
		return "", errors.New("invalid workspace reservation")
	}
	marker := filepath.Join(filepath.Dir(path), ".agentchat-owner-"+filepath.Base(path))
	info, err := os.Lstat(marker)
	if errors.Is(err, os.ErrNotExist) {
		if _, e := os.Lstat(path); !errors.Is(e, os.ErrNotExist) {
			return "", errors.New("unregistered workspace already exists")
		}
		f, e := os.CreateTemp(filepath.Dir(path), ".agentchat-owner-pending-*")
		if e != nil {
			return "", e
		}
		temporary := f.Name()
		defer os.Remove(temporary)
		_, e = f.WriteString(token)
		if e == nil {
			e = f.Sync()
		}
		closeErr := f.Close()
		if e != nil {
			return "", e
		}
		if closeErr != nil {
			return "", closeErr
		}
		if e = os.Link(temporary, marker); e != nil {
			return "", e
		}
	} else if err != nil {
		return "", err
	} else if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("invalid workspace ownership marker")
	}
	b, err := os.ReadFile(marker)
	if err != nil || string(b) != token {
		return "", errors.New("workspace ownership marker changed")
	}
	if err = os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	return persistentDirectoryIdentity(path)
}

// Called after the reservation commits and before any native process starts.
func (s *Service) preparePersistentWorkspace(j job) (bool, error) {
	var project, agentID, path, identity, root, rootID string
	err := s.db.QueryRow(`SELECT w.project_id,w.agent_id,w.path,a.identity,p.path,p.identity FROM persistent_workspace_jobs w JOIN persistent_agent_workspaces a ON a.project_id=w.project_id AND a.agent_id=w.agent_id JOIN persistent_project_workspaces p ON p.project_id=w.project_id WHERE w.job_id=?`, j.ID).Scan(&project, &agentID, &path, &identity, &root, &rootID)
	if errors.Is(err, sql.ErrNoRows) {
		if s.isNewWorkspacePath(j, "workspaces", j.Agent) {
			return true, errors.New("persistent workspace binding missing")
		}
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if j.Project != project || j.Agent != agentID || j.Request.Workspace != path {
		return true, errors.New("persistent workspace binding changed")
	}
	base, err := filepath.EvalSymlinks(s.dir)
	if err != nil {
		return true, err
	}
	if root != filepath.Join(base, project) || path != filepath.Join(root, "workspaces", agentID) {
		return true, errors.New("persistent workspace path changed")
	}
	actual, err := persistentReservedDirectory(root, rootID)
	if err != nil {
		return true, err
	}
	if strings.HasPrefix(rootID, "pending:") {
		if _, err = s.db.Exec(`UPDATE persistent_project_workspaces SET identity=? WHERE project_id=? AND identity=?`, actual, project, rootID); err != nil {
			return true, err
		}
	}
	for _, dir := range []string{filepath.Join(root, "shared"), filepath.Join(root, "workspaces")} {
		if err = os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return true, err
		}
		if _, err = persistentDirectoryIdentity(dir); err != nil {
			return true, err
		}
	}
	actual, err = persistentReservedDirectory(path, identity)
	if err != nil {
		return true, err
	}
	if strings.HasPrefix(identity, "pending:") {
		if _, err = s.db.Exec(`UPDATE persistent_agent_workspaces SET identity=? WHERE project_id=? AND agent_id=? AND identity=?`, actual, project, agentID, identity); err != nil {
			return true, err
		}
	}
	return true, nil
}

func (s *Service) verifyPersistentWorkspace(tx *sql.Tx, j job) (bool, error) {
	var project, agentID, path, identity, root, rootID string
	err := tx.QueryRow(`SELECT w.project_id,w.agent_id,w.path,a.identity,p.path,p.identity FROM persistent_workspace_jobs w JOIN persistent_agent_workspaces a ON a.project_id=w.project_id AND a.agent_id=w.agent_id JOIN persistent_project_workspaces p ON p.project_id=w.project_id WHERE w.job_id=?`, j.ID).Scan(&project, &agentID, &path, &identity, &root, &rootID)
	if errors.Is(err, sql.ErrNoRows) {
		if s.isNewWorkspacePath(j, "workspaces", j.Agent) {
			return true, errors.New("persistent workspace binding missing")
		}
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if j.Project != project || j.Agent != agentID || j.Request.Workspace != path {
		return true, errors.New("persistent workspace binding changed")
	}
	var competing int
	if err := tx.QueryRow(`SELECT count(*) FROM persistent_workspace_jobs w JOIN jobs x ON x.id=w.job_id WHERE w.project_id=? AND w.agent_id=? AND x.id!=? AND x.status IN ('submitted','running','uncertain')`, project, agentID, j.ID).Scan(&competing); err != nil {
		return true, err
	}
	if competing != 0 {
		return true, errors.New("persistent workspace has an unresolved writer")
	}
	base, err := filepath.EvalSymlinks(s.dir)
	if err != nil {
		return true, err
	}
	if root != filepath.Join(base, project) || path != filepath.Join(root, "workspaces", agentID) {
		return true, errors.New("persistent workspace path changed")
	}
	for _, p := range []string{root, filepath.Join(root, "workspaces"), path} {
		if _, err = persistentDirectoryIdentity(p); err != nil {
			return true, err
		}
	}
	actual, err := persistentDirectoryIdentity(root)
	if err != nil || actual != rootID {
		return true, fmt.Errorf("persistent project identity changed")
	}
	actual, err = persistentDirectoryIdentity(path)
	if err != nil || actual != identity {
		return true, fmt.Errorf("persistent agent identity changed")
	}
	return true, nil
}

func (s *Service) markPersistentWorkspaceFault(j job, cause error) error {
	return s.write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO persistent_workspace_faults(project_id,agent_id,diagnostic) SELECT project_id,agent_id,? FROM persistent_agent_workspaces WHERE project_id=? AND agent_id=? ON CONFLICT(project_id,agent_id) DO UPDATE SET diagnostic=excluded.diagnostic`, "Persistent workspace identity or custody requires inspection.", j.Project, j.Agent)
		return err
	})
}

func (s *Service) isNewWorkspacePath(j job, group, leaf string) bool {
	if j.Project == "" || leaf == "" {
		return false
	}
	base, err := filepath.EvalSymlinks(s.dir)
	return err == nil && j.Request.Workspace == filepath.Join(base, j.Project, group, leaf)
}
