package shell

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/TKrisee/slop-machine/internal/platform"
	"mvdan.cc/sh/moreinterp/coreutils"
	"mvdan.cc/sh/v3/interp"
	"mvdan.cc/sh/v3/syntax"
)

func init() {
	if len(os.Args) < 2 || os.Args[1] != internalArg {
		return
	}
	// Without a console its commands would open windows, but they would run.
	_ = platform.HiddenConsole()
	err := run(os.Args[2:])
	if status, ok := interp.IsExitStatus(err); ok {
		os.Exit(int(status))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "sh:", err)
		os.Exit(2)
	}
	os.Exit(0)
}

// run takes sh's own arguments: options such as -euo pipefail, then -c and a
// line, a script or neither for standard input, then the script's arguments.
func run(args []string) error {
	var settings []string
	command := false
	for len(args) > 0 && len(args[0]) > 1 && strings.ContainsRune("-+", rune(args[0][0])) {
		arg := args[0]
		args = args[1:]
		if arg == "--" {
			break
		}
		if strings.HasPrefix(arg, "--") {
			continue // bash's own, such as --login and --norc
		}
		for _, flag := range arg[1:] {
			switch flag {
			case 'c':
				command = true
			case 'i', 'l', 's': // the same here with or without
			case 'o':
				if len(args) == 0 {
					return errors.New("-o needs a name")
				}
				settings, args = append(settings, arg[:1]+"o", args[0]), args[1:]
			default:
				settings = append(settings, arg[:1]+string(flag))
			}
		}
	}
	var source io.Reader = os.Stdin
	name := "sh"
	switch {
	case command && len(args) == 0:
		return errors.New("-c needs a command")
	case command:
		source, args = strings.NewReader(args[0]), args[1:]
		if len(args) > 0 {
			args = args[1:] // $0
		}
	case len(args) > 0:
		name = args[0]
		file, err := os.Open(name)
		if err != nil {
			return err
		}
		defer file.Close()
		source, args = file, args[1:]
	}
	program, err := syntax.NewParser().Parse(source, name)
	if err != nil {
		return err
	}
	runner, err := interp.New(interp.StdIO(os.Stdin, os.Stdout, os.Stderr),
		interp.Params(append(append(settings, "--"), args...)...),
		interp.ExecHandlers(coreutils.ExecHandler, nested))
	if err != nil {
		return err
	}
	return runner.Run(context.Background(), program)
}

// nested runs sh and bash with this shell too.
func nested(next interp.ExecHandlerFunc) interp.ExecHandlerFunc {
	return func(ctx context.Context, args []string) error {
		if name := strings.TrimSuffix(filepath.Base(args[0]), ".exe"); name == "sh" || name == "bash" {
			self, err := os.Executable()
			if err != nil {
				return err
			}
			args = append([]string{self, internalArg}, args[1:]...)
		}
		return next(ctx, args)
	}
}
