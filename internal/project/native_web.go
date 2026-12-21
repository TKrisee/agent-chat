package project

func nativeWebForScope(role string, selected turnScope) bool {
	if (role != "lead" && role != "worker" && role != "narrow") || selected.OfflineOnly || selected.StatusOnly {
		return false
	}
	for _, selection := range selected.Picks {
		switch selection.Name {
		case "how", "why", "teach", "correct", "blast-radius":
			return false
		}
	}
	return true
}
