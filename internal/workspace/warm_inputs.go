package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

type WarmFolder struct{ Path, Mode string }

type warmInput struct {
	WarmFolder
	Identity    string
	IgnoreStamp string
}
type warmInputRecord struct {
	Ready  bool
	Owner  string
	Inputs []warmInput
}

func (m *Manager) warmInputRecord(tree Worktree) string { return tree.Path + ".warm-inputs.json" }

func (m *Manager) readWarmInputs(tree Worktree) (warmInputRecord, error) {
	var record warmInputRecord
	raw, err := os.ReadFile(m.warmInputRecord(tree))
	if errors.Is(err, os.ErrNotExist) {
		return warmInputRecord{Owner: tree.Identity}, nil
	}
	if err != nil {
		return record, err
	}
	if err = json.Unmarshal(raw, &record); err != nil || record.Owner != tree.Identity {
		return record, ErrUnsafe
	}
	return record, nil
}

func (m *Manager) writeWarmInputs(tree Worktree, record warmInputRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(m.root, "warm-inputs-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), m.warmInputRecord(tree))
}

func warmPath(path string) bool {
	if !fs.ValidPath(path) || path == "." || strings.ContainsAny(path, "\\:\x00\r\n") {
		return false
	}
	for _, piece := range strings.Split(path, "/") {
		if strings.EqualFold(piece, ".git") || appScratchPath(piece) {
			return false
		}
	}
	return true
}

func (m *Manager) verifyWarmPath(ctx context.Context, root, path string) error {
	tracked, err := m.git(ctx, root, nil, "ls-files", "-z", "--", path)
	if err != nil {
		return err
	}
	if len(tracked) != 0 {
		return fmt.Errorf("%w: warm folder %s contains tracked paths", ErrUnsafe, path)
	}
	if _, err := m.git(ctx, root, nil, "check-ignore", "--quiet", "--", path+"/"); err != nil {
		if exitCode(err, 1) {
			return fmt.Errorf("%w: warm folder %s must be Git-ignored", ErrUnsafe, path)
		}
		return err
	}
	return nil
}

// PrepareWarmInputs copies only declared ignored directories into a verified
// private checkout. A warm lease may reuse its already-materialized inputs.
func (m *Manager) PrepareWarmInputs(ctx context.Context, tree Worktree, folders []WarmFolder, allowLinks ...bool) ([]string, error) {
	if len(folders) == 0 {
		if _, err := os.Lstat(m.warmInputRecord(tree)); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
	}
	if err := m.verifyWorktree(ctx, tree); err != nil {
		return nil, err
	}
	if err := m.verifyProject(ctx, tree.Project); err != nil {
		return nil, err
	}
	folders = slices.Clone(folders)
	slices.SortFunc(folders, func(a, b WarmFolder) int { return strings.Compare(strings.ToLower(a.Path), strings.ToLower(b.Path)) })
	if err := m.ValidateWarmFolders(ctx, tree.Project, folders); err != nil {
		return nil, err
	}
	for _, folder := range folders {
		if folder.Mode == "link" && (len(allowLinks) == 0 || !allowLinks[0]) {
			return nil, fmt.Errorf("%w: warm folder %s cannot be enforced read-only here; switch it to copy", ErrPending, folder.Path)
		}
	}
	record, err := m.readWarmInputs(tree)
	if err != nil {
		return nil, err
	}
	if record.Ready && sameWarmInputs(record, folders) {
		var roots []string
		for _, prior := range record.Inputs {
			if prior.Mode == "link" {
				target, err := m.verifyIgnoredWarmLink(ctx, tree, prior)
				if err != nil {
					return nil, err
				}
				if err := validateWarmLinkContents(ctx, target); err != nil {
					return nil, fmt.Errorf("%w: warm link %s has unsafe contents; switch it to copy", err, prior.Path)
				}
				roots = append(roots, target)
				continue
			}
			if err := m.verifyWarmPath(ctx, tree.Path, prior.Path); err != nil {
				return nil, err
			}
			if id, err := directoryIdentity(filepath.Join(tree.Path, prior.Path)); err != nil || id != prior.Identity {
				return nil, ErrStale
			}
		}
		return roots, nil
	}
	if len(record.Inputs) > 0 {
		if err := m.clearWarmInputs(ctx, tree); err != nil {
			return nil, err
		}
	}
	owner, err := os.OpenRoot(tree.Project.Folder)
	if err != nil {
		return nil, err
	}
	defer owner.Close()
	checkout, err := os.OpenRoot(tree.Path)
	if err != nil {
		return nil, err
	}
	defer checkout.Close()
	var roots []string
	for _, folder := range folders {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := m.verifyWarmPath(ctx, tree.Project.Folder, folder.Path); err != nil {
			return nil, err
		}
		if err := m.verifyWarmPath(ctx, tree.Path, folder.Path); err != nil {
			return nil, err
		}
		sourcePath := filepath.Join(tree.Project.Folder, folder.Path)
		actual, err := filepath.EvalSymlinks(sourcePath)
		if err != nil || actual != sourcePath {
			return nil, fmt.Errorf("%w: warm source %s is missing or crosses a symlink", ErrUnsafe, folder.Path)
		}
		source, err := owner.OpenRoot(folder.Path)
		if err != nil {
			return nil, err
		}
		info, statErr := source.Stat(".")
		parent := filepath.Dir(folder.Path)
		// Refuse existing symlink components, including links inside the checkout.
		if err := warmParents(checkout, parent); err != nil {
			source.Close()
			return nil, err
		}
		if folder.Mode == "link" {
			source.Close()
			if err := validateWarmLinkContents(ctx, sourcePath); err != nil {
				return nil, fmt.Errorf("%w: warm link %s has unsafe contents; switch it to copy", err, folder.Path)
			}
			id, err := directoryIdentity(sourcePath)
			if err != nil {
				return nil, err
			}
			stamp, err := warmIgnoreStamp(tree, folder.Path)
			if err != nil {
				return nil, err
			}
			if err := checkout.Symlink(sourcePath, folder.Path); err != nil {
				return nil, err
			}

			record.Ready = false
			record.Inputs = append(record.Inputs, warmInput{WarmFolder: folder, Identity: id, IgnoreStamp: stamp})
			if err := m.writeWarmInputs(tree, record); err != nil {
				return nil, err
			}
			roots = append(roots, sourcePath)
			continue
		}
		if err := checkout.Mkdir(folder.Path, 0700); err != nil {
			source.Close()
			return nil, fmt.Errorf("could not create private warm folder %s: %w", folder.Path, err)
		}
		identity, err := directoryIdentity(filepath.Join(tree.Path, folder.Path))
		if err != nil {
			source.Close()
			return nil, err
		}
		record.Ready = false
		record.Inputs = append(record.Inputs, warmInput{WarmFolder: folder, Identity: identity})
		if err := m.writeWarmInputs(tree, record); err != nil {
			source.Close()
			return nil, err
		}
		var copyErr error
		if statErr != nil || !info.IsDir() {
			copyErr = ErrUnsafe
		} else {
			if dest, err := checkout.OpenRoot(folder.Path); err != nil {
				copyErr = err
			} else {
				copyErr = copyWarmTree(ctx, source, dest)
				dest.Close()
			}
		}
		source.Close()
		if copyErr != nil {
			return nil, errors.Join(copyErr, m.clearWarmInputs(ctx, tree))
		}
	}
	if len(record.Inputs) > 0 {
		record.Ready = true
		if err := m.writeWarmInputs(tree, record); err != nil {
			return nil, err
		}
	}
	return roots, nil
}

func (m *Manager) ValidateWarmFolders(ctx context.Context, project Project, folders []WarmFolder) error {
	if len(folders) == 0 {
		return nil
	}
	if err := m.verifyProject(ctx, project); err != nil {
		return err
	}
	folders = slices.Clone(folders)
	slices.SortFunc(folders, func(a, b WarmFolder) int { return strings.Compare(strings.ToLower(a.Path), strings.ToLower(b.Path)) })
	for i, folder := range folders {
		if !warmPath(folder.Path) || (folder.Mode != "copy" && folder.Mode != "link") {
			return ErrUnsafe
		}

		folded := strings.ToLower(folder.Path)
		for _, prior := range folders[:i] {
			p := strings.ToLower(prior.Path)
			if p == folded || strings.HasPrefix(folded, p+"/") {
				return ErrUnsafe
			}
		}
	}
	for _, folder := range folders {
		path := filepath.Join(project.Folder, folder.Path)
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil || resolved != path {
			return fmt.Errorf("%w: warm source %s is missing or crosses a symlink", ErrUnsafe, folder.Path)
		}
		if _, err := directoryIdentity(path); err != nil {
			return fmt.Errorf("%w: warm source %s must be a directory", ErrUnsafe, folder.Path)
		}
		if err := m.verifyWarmPath(ctx, project.Folder, folder.Path); err != nil {
			return err
		}
	}
	return nil
}

func sameWarmInputs(record warmInputRecord, folders []WarmFolder) bool {
	if len(record.Inputs) != len(folders) {
		return false
	}
	for i, input := range record.Inputs {
		if input.WarmFolder != folders[i] {
			return false
		}
	}
	return true
}

func warmParents(root *os.Root, path string) error {
	if path == "." {
		return nil
	}
	if err := warmParents(root, filepath.Dir(path)); err != nil {
		return err
	}
	info, err := root.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return root.Mkdir(path, 0700)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return ErrUnsafe
	}
	return nil
}

func copyWarmTree(ctx context.Context, source, dest *os.Root) error {
	return fs.WalkDir(source.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path == "." {
			return nil
		}
		if !warmPath(path) {
			return ErrUnsafe
		}
		switch {
		case entry.IsDir():
			return dest.Mkdir(path, 0700)
		case entry.Type()&os.ModeSymlink != 0:
			target, err := source.Readlink(path)
			normalized := filepath.Clean(filepath.Join(filepath.Dir(path), target))
			if err != nil || filepath.IsAbs(target) || !warmPath(normalized) {
				return ErrUnsafe
			}
			// A relative link must resolve within the copied subtree in the source.
			if _, err := source.Stat(normalized); err != nil {
				return ErrUnsafe
			}
			return dest.Symlink(target, path)
		case entry.Type().IsRegular():
			in, err := source.Open(path)
			if err != nil {
				return err
			}
			defer in.Close()
			info, err := in.Stat()
			if err != nil || !info.Mode().IsRegular() {
				return ErrUnsafe
			}
			return copyWarmFile(ctx, in, dest, path, 0600|info.Mode().Perm()&0111)
		default:
			return ErrUnsafe
		}
	})
}

func copyWarmBytes(ctx context.Context, in *os.File, dest *os.Root, path string, mode fs.FileMode) error {
	out, err := dest.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, warmCopyReader{ctx: ctx, reader: in})
	return errors.Join(err, out.Close())
}

func (m *Manager) clearWarmInputs(ctx context.Context, tree Worktree) error {
	record, err := m.readWarmInputs(tree)
	if err != nil || len(record.Inputs) == 0 {
		return err
	}
	root, err := os.OpenRoot(tree.Path)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, input := range record.Inputs {
		if !warmPath(input.Path) || (input.Mode != "copy" && input.Mode != "link") {
			return ErrUnsafe
		}
		if input.Mode == "link" {
			if _, err := m.verifyIgnoredWarmLink(ctx, tree, input); err != nil {
				return err
			}
			continue
		}
		if err := m.verifyWarmPath(ctx, tree.Path, input.Path); err != nil {
			return err
		}
		if err := verifyWarmRemoval(root, input.Path); err != nil {
			return err
		}
		id, err := directoryIdentity(filepath.Join(tree.Path, input.Path))
		if err != nil || id != input.Identity {
			return ErrStale
		}
	}
	record.Ready = false
	for len(record.Inputs) > 0 {
		input := record.Inputs[len(record.Inputs)-1]
		if input.Mode == "link" {
			if err := root.Remove(input.Path); err != nil {
				return err
			}
		} else if err := root.RemoveAll(input.Path); err != nil {
			return err
		}
		record.Inputs = record.Inputs[:len(record.Inputs)-1]
		if err := m.writeWarmInputs(tree, record); err != nil {
			return err
		}
	}
	return os.Remove(m.warmInputRecord(tree))
}

func verifyWarmRemoval(root *os.Root, path string) error {
	info, err := root.Stat(".")
	if err != nil {
		return err
	}
	base, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ErrUnsafe
	}
	return fs.WalkDir(root.FS(), path, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Dev != base.Dev || (!info.IsDir() && !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0) {
			return ErrUnsafe
		}
		return nil
	})
}

func (m *Manager) verifyWarmLink(tree Worktree, input warmInput) (string, error) {
	target := filepath.Join(tree.Project.Folder, input.Path)
	link, err := os.Readlink(filepath.Join(tree.Path, input.Path))
	if err != nil || link != target {
		return "", ErrStale
	}
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil || resolved != target {
		return "", ErrStale
	}
	id, err := directoryIdentity(target)
	if err != nil || id != input.Identity {
		return "", ErrStale
	}
	return target, nil
}

type warmCopyReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r warmCopyReader) Read(buffer []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(buffer)
}

func (m *Manager) rejectWarmCapture(tree Worktree, paths []string) error {
	record, err := m.readWarmInputs(tree)
	if err != nil {
		return err
	}
	for _, input := range record.Inputs {
		folder := strings.ToLower(input.Path)
		for _, path := range paths {
			name := strings.ToLower(path)
			if name == folder || strings.HasPrefix(name, folder+"/") || strings.HasPrefix(folder, name+"/") {
				return fmt.Errorf("%w: warm folder %s cannot be included in the repository change", ErrUnsafe, input.Path)
			}
		}
	}
	return nil
}

func validateWarmLinkContents(ctx context.Context, path string) error {
	if strings.ContainsAny(path, "*?[]()\\\n\r") {
		return ErrUnsafe
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Stat(".")
	if err != nil {
		return err
	}
	base, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ErrUnsafe
	}
	return fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Dev != base.Dev || (!info.IsDir() && !info.Mode().IsRegular()) {
			return ErrUnsafe
		}
		return nil
	})
}

// visibleWarmLinks suppresses only the exact app-owned link entries. Git
// directory-only ignore rules don't match their symlink representation.
func (m *Manager) visibleWarmLinks(ctx context.Context, tree Worktree) (map[string]bool, error) {
	record, err := m.readWarmInputs(tree)
	if err != nil {
		return nil, err
	}
	var links map[string]bool
	for _, input := range record.Inputs {
		if input.Mode != "link" {
			continue
		}
		if _, err := m.verifyIgnoredWarmLink(ctx, tree, input); err != nil {
			return nil, err
		}
		if links == nil {
			links = make(map[string]bool)
		}
		links[input.Path] = true
	}
	return links, nil
}

func (m *Manager) verifyIgnoredWarmLink(ctx context.Context, tree Worktree, input warmInput) (string, error) {
	// Git cannot check a directory-style pattern through a symlink.
	// Revalidate the exact rules that approved this path before linking.
	stamp, err := warmIgnoreStamp(tree, input.Path)
	if err != nil || stamp != input.IgnoreStamp {
		return "", fmt.Errorf("%w: ignore rules for warm link %s changed; switch it to copy or restore the ignore rules", ErrUnsafe, input.Path)
	}
	tracked, err := m.git(ctx, tree.Path, nil, "ls-files", "-z", "--", input.Path)
	if err != nil {
		return "", err
	}
	if len(tracked) != 0 {
		return "", ErrUnsafe
	}
	return m.verifyWarmLink(tree, input)
}

func warmIgnoreStamp(tree Worktree, path string) (string, error) {
	root, err := os.OpenRoot(tree.Path)
	if err != nil {
		return "", err
	}
	defer root.Close()
	common, err := os.OpenRoot(tree.Project.CommonDir)
	if err != nil {
		return "", err
	}
	defer common.Close()
	hash := sha256.New()
	add := func(r *os.Root, p string) error {
		info, err := r.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(hash, "%q:missing\n", p)
			return nil
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() > 1<<20 {
			return ErrUnsafe
		}
		file, err := r.Open(p)
		if err != nil {
			return err
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, (1<<20)+1))
		if err != nil {
			return err
		}
		if len(data) > 1<<20 {
			return ErrUnsafe
		}
		fmt.Fprintf(hash, "%q:%x\n", p, sha256.Sum256(data))
		return nil
	}
	if err := add(common, "info/exclude"); err != nil {
		return "", err
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if err := add(root, filepath.Join(dir, ".gitignore")); err != nil {
			return "", err
		}
		if dir == "." {
			break
		}
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}
