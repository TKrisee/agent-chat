package workspace

import (
	"context"
	"errors"
	"path"
	"strings"
)

// DeliveryRefusedError names the files Git itself refused to overwrite while
// bringing a checked milestone into the operator's folder. Paths are relative
// to the parent checkout, including the prefix of a submodule.
// Detail is git-lfs's own refusal when large files are missing.
type DeliveryRefusedError struct {
	Paths  []string
	Detail string `json:",omitempty"`
}

func (e *DeliveryRefusedError) Error() string {
	if e.Detail != "" {
		return e.Detail
	}
	return "Git won't update these files in the project folder: " + strings.Join(e.Paths, ", ")
}

func (*DeliveryRefusedError) Unwrap() error { return ErrPending }

// AddFolder adds another folder's refused files under that folder's name.
func (e *DeliveryRefusedError) AddFolder(folder string, other *DeliveryRefusedError) {
	for _, name := range other.Paths {
		e.Paths = append(e.Paths, folder+"/"+name)
	}
	if other.Detail != "" {
		e.Detail = strings.TrimSpace(e.Detail + " " + folder + ": " + other.Detail)
	}
}

// CheckDelivery asks Git whether every fast-forward the delivery still has
// to make in the operator's folders would go through, before anything is
// written.
func (m *Manager) CheckDelivery(ctx context.Context, p Project, d Delivery) error {
	moves, err := d.moves(p)
	if err != nil {
		return err
	}
	refused := &DeliveryRefusedError{}
	for _, mv := range moves {
		tip, done := m.at(ctx, mv)
		if done || !mv.checkedOut {
			continue
		}
		if _, err := m.TargetTip(ctx, mv.repo); err != nil {
			return branchError(mv.path, err) // another branch is open there
		}
		if err := m.rehearse(ctx, mv, tip, refused); err != nil {
			return branchError(mv.path, err)
		}
	}
	if len(refused.Paths) != 0 || refused.Detail != "" {
		return refused
	}
	return nil
}

// rehearse has Git go through the fast-forward without writing a file. Where
// Git refuses, the real fast-forward does too, and names every file in the
// way. git-lfs checks first that every large file is present.
func (m *Manager) rehearse(ctx context.Context, mv move, tip string, refused *DeliveryRefusedError) error {
	folder := mv.repo.Folder
	if err := m.checkLFSObjects(ctx, folder, tip, mv.to); err != nil {
		var lfs *DeliveryRefusedError
		if !errors.As(err, &lfs) {
			return err
		}
		if mv.path != "" {
			lfs.Detail = mv.path + ": " + lfs.Detail
		}
		refused.Detail = strings.TrimSpace(refused.Detail + " " + lfs.Detail)
	}
	// A file that was only touched doesn't count as changed.
	_, _ = m.git(ctx, folder, nil, "update-index", "-q", "--refresh")
	if _, err := m.git(ctx, folder, nil, "read-tree", "-m", "-u", "-n", tip, mv.to); err != nil {
		var named *DeliveryRefusedError
		if err := m.fastForward(ctx, mv); !errors.As(err, &named) {
			return err
		}
		refused.Paths = append(refused.Paths, named.Paths...)
	}
	return nil
}

// addNamed adds the files Git lists, one per tab-indented line, when it
// refuses to overwrite them, under the submodule prefix.
func (e *DeliveryRefusedError) addNamed(prefix string, err error) {
	var gitErr *gitError
	if errors.As(err, &gitErr) {
		for _, line := range strings.Split(gitErr.detail, "\n") {
			if name, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), "\t"); ok {
				e.Paths = append(e.Paths, path.Join(prefix, name))
			}
		}
	}
}
