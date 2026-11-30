package service

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSelectedWorkerReferencesThroughStartGate(t *testing.T) {
	for _, mode := range []string{"authorized", "operator_share", "parent_followup", "tampered", "changed_po", "private_root_dm", "foreign", "unlinked"} {
		t.Run(mode, func(t *testing.T) {
			f := newFastHandoffE2E(t)
			ref := newID()
			other := newID()
			var selected atomic.Bool
			content := []byte("synthetic approved fixture bytes")
			rootPath, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			err = f.s.write(func(tx *sql.Tx) error {
				if e := addMessage(tx, newID(), operator, root, "operator", "secret unrelated fixture", "", ""); e != nil {
					return e
				}
				if mode == "parent_followup" {
					if _, e := tx.Exec(`INSERT INTO agents VALUES(?,'Independent','worker','alpha','model','medium')`, other); e != nil {
						return e
					}
				}
				if _, e := tx.Exec(`INSERT INTO project_workspace_roots(project_id,path) VALUES('alpha',?)`, rootPath); e != nil {
					return e
				}
				if _, e := tx.Exec(`DELETE FROM jobs WHERE source_id=? AND kind='assignment'`, f.priorAssignment); e != nil {
					return e
				}
				msg := newID()
				to := groupPrefix + "alpha"
				project := "alpha"
				if mode == "private_root_dm" || mode == "operator_share" {
					to = root
					project = ""
				}
				if mode == "foreign" {
					otherPO := newID()
					if _, e := tx.Exec(`INSERT INTO projects VALUES('other','Other',?,'/tmp',0)`, otherPO); e != nil {
						return e
					}
					if _, e := tx.Exec(`INSERT INTO agents VALUES(?,'Other PO','po','other','model','medium')`, otherPO); e != nil {
						return e
					}
					to = groupPrefix + "other"
					project = "other"
				}
				if e := addMessage(tx, msg, operator, to, "operator", "fixture reference", project, ""); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO attachments(id,message_id,name,media_type,content) VALUES(?,?,'fixture.txt','text/plain',?)`, ref, msg, content); e != nil {
					return e
				}
				if mode == "unlinked" {
					ref = newID()
				}
				if mode == "operator_share" {
					return nil
				}
				po, e := getAgent(tx, f.po)
				if e != nil {
					return e
				}
				return f.s.enqueue(tx, po, "alpha", f.task, f.priorAssignment, "assignment", "Inspect fixture.")
			})
			if err != nil {
				t.Fatal(err)
			}
			if mode == "operator_share" {
				form := url.Values{"id": {newID()}, "attachment": {ref}}
				r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode()))
				r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				r.SetPathValue("id", f.task)
				w := httptest.NewRecorder()
				f.s.shareOperatorTaskReference(w, r)
				if w.Code != http.StatusAccepted {
					t.Fatalf("share: %d %s", w.Code, w.Body.String())
				}
				err = f.s.write(func(tx *sql.Tx) error {
					po, e := getAgent(tx, f.po)
					if e != nil {
						return e
					}
					return f.s.enqueue(tx, po, "alpha", f.task, f.priorAssignment, "assignment", "Inspect fixture.")
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				switch req.Kind {
				case "assignment":
					if mode == "parent_followup" {
						return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: other, Title: "Independent", Body: "Independent fixture."}}}, nil
					}
					if !req.ReferenceSelection {
						t.Error("selection capability missing")
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Inspect selected reference", Body: "Read selected reference.", ReferenceIDs: []string{ref}}}}, nil
				case "work":
					if mode != "authorized" && mode != "operator_share" && mode != "parent_followup" && mode != "tampered" && mode != "changed_po" {
						t.Errorf("unauthorized worker launched: %s", mode)
					}
					if req.Workspace != filepath.Join(rootPath, req.ID) {
						return runtimeapi.Result{}, fmt.Errorf("unexpected workspace")
					}
					if mode == "tampered" {
						if err := os.WriteFile(filepath.Join(req.Scratch, "references", ref), []byte("changed"), 0600); err != nil {
							return runtimeapi.Result{}, err
						}
					}
					if mode == "changed_po" {
						if _, err := f.s.db.Exec(`UPDATE projects SET po_id=? WHERE id='alpha'`, root); err != nil {
							return runtimeapi.Result{}, err
						}
					}
					if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
						return runtimeapi.Result{}, err
					}
					if req.AgentID == other {
						runtimeapi.NotifyStart(ctx)
						return runtimeapi.Result{Text: "independent fixture"}, nil
					}
					if !strings.Contains(req.Instructions, fmt.Sprintf("%x", sha256.Sum256(content))) {
						return runtimeapi.Result{}, fmt.Errorf("pinned hash missing")
					}
					var paths []string
					for _, m := range req.Context {
						if strings.Contains(m.Text, "secret unrelated fixture") {
							t.Error("private message leaked")
						}
						for _, a := range m.Attachments {
							if a.ID == ref {
								paths = append(paths, a.Path)
							}
						}
					}
					if len(paths) != 1 || paths[0] != filepath.Join(req.Scratch, "references", ref) {
						return runtimeapi.Result{}, fmt.Errorf("wrong reference path")
					}
					got, e := os.ReadFile(paths[0])
					if e != nil || sha256.Sum256(got) != sha256.Sum256(content) {
						return runtimeapi.Result{}, fmt.Errorf("reference bytes differ: %v", e)
					}
					runtimeapi.NotifyStart(ctx)
					output := filepath.Join(req.Workspace, "fixture-result.txt")
					if err := os.WriteFile(output, []byte("verified fixture output"), 0600); err != nil {
						return runtimeapi.Result{}, err
					}
					return runtimeapi.Result{Text: "fixture read", Attachments: []runtimeapi.Attachment{{Path: output, Name: "fixture-result.txt", MediaType: "text/plain"}}}, nil
				case "po_followup":
					if mode == "parent_followup" && selected.CompareAndSwap(false, true) {
						if !req.ParentPlanning || !req.ReferenceSelection {
							t.Error("ordinary parent planning lacks capability")
						}
						return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Inspect selected reference", Body: "Read selected reference.", ReferenceIDs: []string{ref}}}}, nil
					}
					return runtimeapi.Result{Text: "No additional work."}, nil
				case "review":
					var owner string
					if err := f.s.db.QueryRow(`SELECT agent_id FROM jobs WHERE task_id=? AND kind='work'`, req.TaskID).Scan(&owner); err != nil {
						return runtimeapi.Result{}, err
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Recipient: owner}, {Type: "report", Body: "Verified fixture receipt."}}}, nil
				default:
					return runtimeapi.Result{}, fmt.Errorf("unexpected kind %s", req.Kind)
				}
			})
			stop := runTest(t, f.s, runner)
			defer stop()
			until := time.Now().Add(15 * time.Second)
			for {
				var assignmentStatus string
				var children, starts int
				err := f.s.db.QueryRow(`SELECT status,(SELECT count(*) FROM po_work_items WHERE parent_task_id=?),(SELECT count(*) FROM workflow_notices n JOIN jobs j ON n.event_key='start:'||j.id JOIN po_work_items i ON i.child_task_id=j.task_id WHERE i.parent_task_id=?) FROM jobs WHERE source_id=? AND kind='assignment'`, f.task, f.task, f.priorAssignment).Scan(&assignmentStatus, &children, &starts)
				if err != nil {
					t.Fatal(err)
				}
				if mode == "tampered" || mode == "changed_po" {
					var terminal int
					if err := f.s.db.QueryRow(`SELECT count(*) FROM jobs j JOIN po_work_items i ON i.child_task_id=j.task_id WHERE i.parent_task_id=? AND j.kind='work' AND j.status='completed' AND j.diagnostic LIKE '%reference%'`, f.task).Scan(&terminal); err != nil {
						t.Fatal(err)
					}
					if terminal == 0 {
						if time.Now().After(until) {
							t.Fatalf("%s: no terminal reference diagnostic", mode)
						}
						time.Sleep(20 * time.Millisecond)
						continue
					}
				}
				if mode == "authorized" || mode == "operator_share" || mode == "parent_followup" {
					var reviewed int
					if err := f.s.db.QueryRow(`SELECT count(*) FROM tasks c JOIN po_work_items i ON i.child_task_id=c.id WHERE i.parent_task_id=? AND c.title='Inspect selected reference' AND c.status='completed'`, f.task).Scan(&reviewed); err != nil {
						t.Fatal(err)
					}
					if reviewed == 0 {
						if time.Now().After(until) {
							rows, e := f.s.db.Query(`SELECT kind,status,COALESCE(diagnostic,'') FROM jobs ORDER BY rowid`)
							if e == nil {
								for rows.Next() {
									var k, s, d string
									_ = rows.Scan(&k, &s, &d)
									t.Logf("job %s %s %s", k, s, d)
								}
								rows.Close()
							}
							t.Fatal("selected worker receipt not accepted and reported")
						}
						time.Sleep(20 * time.Millisecond)
						continue
					}
				}
				if assignmentStatus == "completed" && (((mode == "authorized" || mode == "operator_share") && children == 1 && starts == 1) || (mode == "parent_followup" && children == 2 && starts == 2) || ((mode == "tampered" || mode == "changed_po") && children == 1 && starts == 0) || (mode != "authorized" && mode != "operator_share" && mode != "parent_followup" && mode != "tampered" && mode != "changed_po" && children == 0 && starts == 0)) {
					break
				}
				if time.Now().After(until) {
					t.Fatalf("mode=%s assignment=%s children=%d starts=%d", mode, assignmentStatus, children, starts)
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}
