//go:build !darwin && !windows

package platform

func awakeCommand(pid string) []string {
	return []string{"systemd-inhibit", "--what=idle:sleep", "--who=Slop Machine", "--why=Agents are working",
		"tail", "--pid=" + pid, "-f", "/dev/null"}
}
