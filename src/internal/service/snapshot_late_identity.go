package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"strings"
)

var trackerIdentityPart = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$`)

func snapshotIdentityDigest(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// The operator attests stable tracker identity through the normal authenticated
// API. A PO result cannot assert or retrofit identity onto an older assignment.
func (s *Service) attestBacklogIdentity(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid tracker identity", http.StatusBadRequest)
		return
	}
	form := r.PostForm
	project := r.PathValue("id")
	id, snapshot, grant := form.Get("id"), form.Get("snapshot"), form.Get("grant")
	source, namespace := form.Get("provider"), form.Get("namespace")
	sourceProject, externalProject := form.Get("source_project"), form.Get("external_project")
	issues, revisions, uids := form["issue_id"], form["revision"], form["issue_uid"]
	children, reports := form["implementation_child"], form["implementation_report"]
	fields := 9
	if _, ok := form["namespace"]; ok {
		fields++
	}
	hasLegacy := len(children) != 0 || len(reports) != 0
	if hasLegacy {
		fields += 2
	}
	if len(form) != fields || !clientID.MatchString(id) || !clientID.MatchString(snapshot) || !clientID.MatchString(grant) ||
		!issueSourcePattern.MatchString(source) || (namespace != "" && !trackerIdentityPart.MatchString(namespace)) ||
		len(form["namespace"]) > 1 || strings.TrimSpace(sourceProject) == "" || len(sourceProject) > 256 || !trackerIdentityPart.MatchString(externalProject) ||
		len(issues) == 0 || len(issues) > 512 || len(issues) != len(revisions) || len(issues) != len(uids) ||
		(hasLegacy && (len(children) != len(issues) || len(reports) != len(issues))) {
		http.Error(w, "Invalid tracker identity", http.StatusBadRequest)
		return
	}
	for _, name := range []string{"id", "snapshot", "grant", "provider", "source_project", "external_project"} {
		if len(form[name]) != 1 {
			http.Error(w, "Invalid tracker identity", http.StatusBadRequest)
			return
		}
	}
	seen := map[string]bool{}
	seenUIDs := map[string]bool{}
	for i, issue := range issues {
		if seen[issue] || seenUIDs[uids[i]] || !backlogIssueID.MatchString(issue) || revisions[i] == "" ||
			len(revisions[i]) > 128 || !trackerIdentityPart.MatchString(uids[i]) {
			http.Error(w, "Invalid tracker issue identity", http.StatusBadRequest)
			return
		}
		seen[issue], seenUIDs[uids[i]] = true, true
		if len(children) != 0 && ((children[i] != "" || reports[i] != "") &&
			(!clientID.MatchString(children[i]) || !clientID.MatchString(reports[i]))) {
			http.Error(w, "Invalid accepted implementation", http.StatusBadRequest)
			return
		}
	}

	err := s.write(func(tx *sql.Tx) error {
		current, err := backlogSnapshotCurrent(tx, snapshot)
		if err != nil {
			return err
		}
		if !current {
			return errConflict
		}
		var po, parent string
		err = tx.QueryRow(`SELECT b.po_id,b.parent_id FROM backlog_snapshots b JOIN messages origin ON origin.id=b.grant_origin
			WHERE b.id=? AND b.project_id=? AND b.grant_origin=? AND b.source_project=? AND origin.sender=? AND origin.recipient=? AND origin.role='operator' AND origin.room_id='dm:operator:root'
			AND b.id=(SELECT id FROM backlog_snapshots WHERE project_id=b.project_id ORDER BY rowid DESC LIMIT 1)`,
			snapshot, project, grant, sourceProject, operator, root).Scan(&po, &parent)
		if errors.Is(err, sql.ErrNoRows) {
			return errConflict
		}
		if err != nil {
			return err
		}
		var otherTracker bool
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM snapshot_external_identities WHERE snapshot_id=?
			AND (provider<>? OR namespace<>? OR external_project<>?))`, snapshot, source, namespace, externalProject).Scan(&otherTracker)
		if err != nil {
			return err
		}
		if otherTracker {
			return errConflict
		}

		var existing int
		if err = tx.QueryRow(`SELECT count(*) FROM snapshot_external_identities WHERE attestation_id=?`, id).Scan(&existing); err != nil {
			return err
		}
		if existing != 0 && existing != len(issues) {
			return errConflict
		}
		if existing == 0 {
			var used bool
			if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE id=?)`, id).Scan(&used); err != nil {
				return err
			}
			if used {
				return errConflict
			}
			if err = addMessage(tx, id, operator, po, "operator", "Recorded exact external tracker identity for this saved snapshot under the original backlog grant.", project, parent); err != nil {
				return err
			}
		}

		for i, issue := range issues {
			var revision string
			err = tx.QueryRow(`SELECT revision FROM backlog_snapshot_issues WHERE snapshot_id=? AND issue_id=?`, snapshot, issue).Scan(&revision)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && revision != revisions[i]) {
				return errConflict
			}
			if err != nil {
				return err
			}
			identity := snapshotIdentityDigest(source, namespace, externalProject, uids[i])
			child, work, report := "", "", ""
			if len(children) != 0 && children[i] != "" {
				child, report = children[i], reports[i]
			}
			if existing > 0 {
				var exact bool
				err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM snapshot_external_identities WHERE snapshot_id=? AND issue_id=? AND revision=?
					AND attestation_id=? AND binding=? AND legacy_child_id=? AND legacy_report_id=?)`,
					snapshot, issue, revision, id, identity, child, report).Scan(&exact)
				if err != nil {
					return err
				}
				if !exact {
					return errConflict
				}
				continue
			}
			if child != "" {
				var tracked bool
				err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM project_tracked_issue_work WHERE project_id=? AND source=? AND issue_id=? AND child_task_id=?)`,
					project, source, issue, child).Scan(&tracked)
				if err != nil {
					return err
				}
				proof, ok, err := distinctAcceptedTask(tx, project, po, child)
				if err != nil {
					return err
				}
				if !tracked || !ok || proof.report != report {
					return errConflict
				}
				work = proof.work
			}
			result, err := tx.Exec(`INSERT INTO snapshot_external_identities VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
				snapshot, issue, revision, source, namespace, externalProject, uids[i], identity, id, child, work, report)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return errConflict
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, errConflict) {
			http.Error(w, "Tracker attestation does not match the current authorized snapshot", http.StatusConflict)
		} else {
			http.Error(w, "Tracker attestation failed", http.StatusInternalServerError)
		}
		return
	}
	w.WriteHeader(http.StatusAccepted)
}
