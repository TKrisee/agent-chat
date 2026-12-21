package project

import (
	"context"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

func validateLaunchReview(tree string, review *review) error {
	if review == nil || review.Launch == nil {
		return nil
	}
	if review.Verdict != "accept" {
		return errors.New("a review can describe a launch only for an accepted checked candidate")
	}
	spec := review.Launch
	switch spec.Kind {
	case "open":
		if spec.Path == "." || !fs.ValidPath(spec.Path) || len(spec.Path) > 512 ||
			strings.ContainsAny(spec.Path, "\\\x00\r\n") || len(spec.Command) != 0 || spec.URL != "" || spec.Ready != "" {
			return errors.New("launch.open requires a relative path to a checked artifact")
		}
		ext := strings.ToLower(filepath.Ext(spec.Path))
		if ext != ".html" && ext != ".htm" {
			return errors.New("launch.open currently supports checked HTML files")
		}
		path := filepath.Join(tree, filepath.FromSlash(spec.Path))
		actual, err := filepath.EvalSymlinks(path)
		if err != nil || actual != path {
			return errors.New("launch.open must name a real checked file without symlinks")
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return errors.New("launch.open must name a regular checked file")
		}
	case "run":
		if spec.Path != "" || len(spec.Command) == 0 || len(spec.Command) > 32 || len(spec.Ready) > 512 {
			return errors.New("launch.run requires a fixed local server argv and loopback URL")
		}
		for _, arg := range spec.Command {
			if len(arg) > 1024 || strings.ContainsAny(arg, "\x00\r\n") {
				return errors.New("launch.run argv contains an unsupported argument")
			}
		}
		address, err := url.Parse(spec.URL)
		if err != nil || address.Scheme != "http" || address.User != nil ||
			address.Hostname() != "127.0.0.1" || address.Fragment != "" || address.RawQuery != "" {
			return errors.New("launch.run URL must be a plain 127.0.0.1 HTTP address")
		}
		port, err := strconv.Atoi(address.Port())
		if err != nil || port < 1024 || port > 65535 || strconv.Itoa(port) != address.Port() {
			return errors.New("launch.run URL must specify a port between 1024 and 65535")
		}
		switch spec.Command[0] {
		case "python3":
			fixed := []string{"python3", "-m", "http.server", address.Port(), "--bind", "127.0.0.1"}
			if !slices.Equal(spec.Command, fixed) &&
				!(len(spec.Command) == len(fixed)+2 && slices.Equal(spec.Command[:len(fixed)], fixed) &&
					spec.Command[len(fixed)] == "--directory" && fs.ValidPath(spec.Command[len(fixed)+1])) {
				return errors.New("launch.run requires the fixed loopback static-server recipe")
			}
		case "node":
			if len(spec.Command) != 2 || !fs.ValidPath(spec.Command[1]) ||
				!slices.Contains([]string{".js", ".mjs", ".cjs"}, filepath.Ext(spec.Command[1])) {
				return errors.New("launch.run requires just node and a checked relative server script")
			}
			path := filepath.Join(tree, filepath.FromSlash(spec.Command[1]))
			actual, err := filepath.EvalSymlinks(path)
			if err != nil || actual != path {
				return errors.New("launch.run must name a real checked script without symlinks")
			}
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() {
				return errors.New("launch.run must name a regular checked script")
			}
		default:
			return errors.New("launch.run requires a supported local server recipe without a shell")
		}
	default:
		return errors.New("launch kind must be open or run")
	}
	return nil
}

func (e *Engine) validateMultiLaunch(ctx context.Context, s *projectState, intent *multiDeliveryIntent, review *review) error {
	if review == nil || review.Launch == nil {
		return nil
	}
	if review.Launch.Folder == "" {
		return errors.New("launch must name a delivered project folder")
	}
	member, err := s.member(review.Launch.Folder)
	if err != nil {
		return err
	}
	for i, item := range intent.Members {
		if s.Members[i].ID != member.ID {
			continue
		}
		if item.Candidate == nil || item.Checked != item.Candidate.Candidate {
			return errors.New("launch must name a checked folder being delivered in this milestone")
		}
		head, err := e.cfg.Workspaces.WorktreeHead(ctx, item.Candidate.Worktree)
		if err != nil || head != item.Checked {
			return errors.New("the checked launch folder is unavailable")
		}
		if err := validateLaunchReview(item.Candidate.Worktree.Path, review); err != nil {
			return err
		}
		review.Launch.Folder = member.ID
		return nil
	}
	return errors.New("launch folder is absent from the checked milestone")
}
