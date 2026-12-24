package platform

func awakeCommand(pid string) []string {
	return []string{"caffeinate", "-i", "-w", pid}
}
