package platform

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ProgramsWriting names the programs that have files under the folders open
// for writing, such as an editor with the project in it. Those of this app
// and what it started don't count. It asks lsof, and without that, as on
// Windows, it names none: there the system itself keeps open files.
func ProgramsWriting(ctx context.Context, folders []string) []string {
	return programsWriting(ctx, folders, os.Getpid())
}

func programsWriting(ctx context.Context, folders []string, self int) []string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "lsof", "-w", "-n", "-P", "+c", "0", "-F", "pRcan")
	cmd.Env = append(os.Environ(), "LC_ALL=en_US.UTF-8") // or it writes accented letters as codes
	out, _ := cmd.Output()                               // it fails when a single process can't be read
	folders = slices.Clone(folders)
	for i, folder := range folders {
		if real, err := filepath.EvalSymlinks(folder); err == nil {
			folders[i] = real
		}
	}
	type program struct {
		parent int
		name   string
		writes bool
	}
	programs := map[int]*program{}
	now, writing := &program{}, false
	for line := range strings.Lines(string(out)) {
		field, value := line[0], strings.TrimSuffix(line[1:], "\n")
		switch field {
		case 'p':
			pid, _ := strconv.Atoi(value)
			now, writing = &program{}, false
			programs[pid] = now
		case 'R':
			now.parent, _ = strconv.Atoi(value)
		case 'c':
			now.name = value
		case 'a':
			writing = value == "w" || value == "u"
		case 'n':
			now.writes = now.writes || writing && slices.ContainsFunc(folders, func(folder string) bool {
				return strings.HasPrefix(value, folder+string(filepath.Separator))
			})
		}
	}
	// A program's helpers aren't named beside it.
	var names []string
	for pid, p := range programs {
		if !p.writes {
			continue
		}
		name, ours := p.name, false
		for up := pid; programs[up] != nil && up != programs[up].parent; up = programs[up].parent {
			ours = ours || up == self
			if programs[up].writes {
				name = programs[up].name
			}
		}
		if !ours {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.CompactFunc(names, func(a, b string) bool { return strings.HasPrefix(b, a) })
}
