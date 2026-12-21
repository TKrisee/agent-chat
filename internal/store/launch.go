package store

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/url"
	"strconv"
	"strings"
)

type LaunchSpec struct {
	Folder  string   `json:"folder,omitempty"`
	Kind    string   `json:"kind"`
	Path    string   `json:"path,omitempty"`
	Command []string `json:"command,omitempty"`
	URL     string   `json:"url,omitempty"`
	Ready   string   `json:"ready,omitempty"`
}

type LaunchPreview struct {
	Folder             string `json:"folder,omitempty"`
	Kind               string `json:"kind"`
	Label              string `json:"label"`
	Running            bool   `json:"running,omitempty"`
	MergedCheckSkipped bool   `json:"mergedCheckSkipped,omitempty"`
	URL                string `json:"url,omitempty"`
}
type LaunchTarget struct {
	ProjectID, Folder, Commit string
	Spec                      *LaunchSpec
	LegacyStaticPath          string
	MergedCheckSkipped        bool
}
type LaunchResult struct {
	URL     string `json:"url,omitempty"`
	Running bool   `json:"running"`
}

func validLaunch(spec LaunchSpec) bool {
	switch spec.Kind {
	case "open":
		return spec.Path != "." && len(spec.Path) <= 512 && fs.ValidPath(spec.Path) &&
			!strings.ContainsAny(spec.Path, "\\\x00\r\n") && len(spec.Command) == 0 && spec.URL == "" && spec.Ready == ""
	case "run":
		if spec.Path != "" || len(spec.Command) == 0 || len(spec.Command) > 32 || strings.TrimSpace(spec.Command[0]) == "" || len(spec.Ready) > 512 {
			return false
		}
		for _, arg := range spec.Command {
			if len(arg) > 1024 || strings.ContainsAny(arg, "\x00\r\n") {
				return false
			}
		}
		target, err := url.Parse(spec.URL)
		if err != nil || target.Scheme != "http" || target.User != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "::1") {
			return false
		}
		port, err := strconv.Atoi(target.Port())
		return err == nil && port >= 1024 && port <= 65535
	default:
		return false
	}
}

func launchPreview(spec *LaunchSpec, skipped bool) *LaunchPreview {
	if spec == nil {
		return nil
	}
	if spec.Kind == "open" {
		return &LaunchPreview{Kind: "open", Label: "Open project", MergedCheckSkipped: skipped, Folder: spec.Folder}
	}
	return &LaunchPreview{Kind: "run", Label: "Run project", MergedCheckSkipped: skipped, Folder: spec.Folder}
}

func (s *Store) ProjectLaunchTarget(ctx context.Context, principal, projectID string) (LaunchTarget, error) {
	return projectLaunchTarget(ctx, s.db, principal, projectID)
}

func projectLaunchTarget(ctx context.Context, q querier, principal, projectID string) (LaunchTarget, error) {
	var target LaunchTarget
	var raw, card []byte
	err := q.QueryRowContext(ctx, `
SELECT p.id,p.folder,d.commit_id,m.card,l.spec
FROM projects p JOIN deliveries d ON d.project_id=p.id JOIN messages m ON m.id=d.message_id
LEFT JOIN delivery_launches l ON l.message_id=m.id
WHERE p.id=? AND p.owner_id=? AND NOT EXISTS (
 SELECT 1 FROM messages pending JOIN channels c ON c.id=pending.channel_id
 WHERE c.project_id=p.id AND pending.kind='delivery' AND pending.seq>m.seq
 AND json_extract(CAST(pending.card AS TEXT),'$.pending')=1
) ORDER BY m.seq DESC LIMIT 1`, projectID, principal).
		Scan(&target.ProjectID, &target.Folder, &target.Commit, &card, &raw)
	if err != nil {
		return LaunchTarget{}, recordError(err)
	}
	var delivery MessageCard
	if err := json.Unmarshal(card, &delivery); err != nil {
		return LaunchTarget{}, err
	}
	if delivery.DeliveryCard == nil || delivery.Commit != target.Commit || delivery.Folder != target.Folder {
		return LaunchTarget{}, ErrNotFound
	}
	target.MergedCheckSkipped = delivery.MergedCheckSkipped
	if delivery.Pending {
		return LaunchTarget{}, ErrNotFound
	}
	if len(raw) == 0 {
		if len(delivery.Folders) > 0 || target.MergedCheckSkipped || !validDeliveryLaunchCheck(delivery.Check, target.Commit) {
			return LaunchTarget{}, ErrNotFound
		}
		target.LegacyStaticPath = "site/index.html"
		return target, nil
	}
	var spec LaunchSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return LaunchTarget{}, err
	}
	if !validLaunch(spec) {
		return LaunchTarget{}, ErrInvalid
	}
	input := DeliveryInput{Launch: &spec, Commit: target.Commit, Folders: delivery.Folders, Check: delivery.Check, MergedCheckSkipped: delivery.MergedCheckSkipped}
	if !validLaunchReceipt(input) {
		return LaunchTarget{}, ErrNotFound
	}
	if len(delivery.Folders) > 0 {
		var selected DeliveryFolder
		for _, folder := range delivery.Folders {
			if folder.ID == spec.Folder {
				selected = folder
				break
			}
		}
		if selected.ID == MainFolderID {
			if selected.Path != target.Folder {
				return LaunchTarget{}, ErrNotFound
			}
		} else {
			var path string
			if err := q.QueryRowContext(ctx, "SELECT path FROM project_folders WHERE project_id=? AND id=?", projectID, selected.ID).Scan(&path); err != nil {
				return LaunchTarget{}, recordError(err)
			}
			if path != selected.Path {
				return LaunchTarget{}, ErrNotFound
			}
		}
		target.Folder, target.Commit = selected.Path, selected.Commit
	}

	target.Spec = &spec
	return target, nil
}

func validLaunchReceipt(input DeliveryInput) bool {
	if input.Launch == nil {
		return false
	}
	if len(input.Folders) == 0 {
		return (input.Launch.Folder == "" || input.Launch.Folder == MainFolderID) &&
			(input.MergedCheckSkipped && input.Check == nil || validDeliveryLaunchCheck(input.Check, input.Commit))
	}
	if input.MergedCheckSkipped || input.Check == nil || !input.Check.Passed || input.Check.TreeID == "" ||
		input.Check.ExitCode == nil || *input.Check.ExitCode != 0 {
		return false
	}
	var selected bool
	for _, folder := range input.Folders {
		if folder.Pending || folder.Commit == "" {
			return false
		}
		if folder.ID == input.Launch.Folder {
			selected = true
		}
	}
	return selected
}

func validDeliveryLaunchCheck(check *CheckSummary, commit string) bool {
	return check != nil && check.Passed && check.TreeID == commit && check.ExitCode != nil && *check.ExitCode == 0
}

func (s *Store) NotifyProjectLaunch(ctx context.Context, principal, projectID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	project, channel, err := lookupProjectChannel(ctx, tx, principal, projectID)
	if err != nil {
		return err
	}
	target, err := projectLaunchTarget(ctx, tx, principal, projectID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	project.Launch = launchPreview(target.Spec, target.MergedCheckSkipped)
	if err := addEvent(ctx, tx, channel.ID, principal, "project.updated", project); err != nil {
		return err
	}
	return s.commitEvents(tx)
}
