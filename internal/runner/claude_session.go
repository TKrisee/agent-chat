package runner

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// A worker can be stopped in the middle of its part, such as when the app is
// closed. Claude Code keeps its session under an ID made from the part's
// folder, which no other part ever gets. The next worker in that folder goes
// on with it, and knows what it did.

// claudeSessionID is the ID of the session kept for a folder, a UUID.
func claudeSessionID(folder string) string {
	id := sha256.Sum256([]byte(folder))
	id[6], id[8] = id[6]&0x0f|0x80, id[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:16])
}

// keptSession lists what Claude Code keeps of a folder's session: nothing when
// there is none.
func keptSession(folder string) []string {
	home, _ := os.UserHomeDir()
	config := cmp.Or(os.Getenv("CLAUDE_CONFIG_DIR"), filepath.Join(home, ".claude"))
	files, _ := filepath.Glob(filepath.Join(config, "projects", "*", claudeSessionID(folder)+"*"))
	return files
}

// ForgetSession deletes the session kept for a folder.
func ForgetSession(folder string) error {
	var failure error
	for _, file := range keptSession(folder) {
		failure = errors.Join(failure, os.RemoveAll(file))
		_ = os.Remove(filepath.Dir(file)) // stays while other sessions are in it
	}
	return failure
}
