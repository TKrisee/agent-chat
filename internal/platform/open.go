package platform

import (
	"context"
	"os/exec"
	"runtime"
)

// OpenWithSystem opens a file or URL with the system's own opener, as a
// double-click would.
func OpenWithSystem(ctx context.Context, target string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.CommandContext(ctx, "open", target).Run()
	case "windows":
		return exec.CommandContext(ctx, "rundll32", "url.dll,FileProtocolHandler", target).Run()
	default:
		return exec.CommandContext(ctx, "xdg-open", target).Run()
	}
}
