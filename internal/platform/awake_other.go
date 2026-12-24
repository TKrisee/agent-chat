//go:build !darwin && !windows

package platform

func awakeCommand(pid string) []string {
	return []string{"systemd-inhibit", "--what=idle:sleep", "--who=Agent Chat", "--why=Agents are working",
		"tail", "--pid=" + pid, "-f", "/dev/null"}
}
