package workspace

import (
	"path/filepath"
	"slices"
	"strings"
)

// operatorCredentialPath reports the operator's files whose contents the Lead
// doesn't see: secret files, and the usual credential files of Git, package
// managers and the CLIs.
func operatorCredentialPath(path string) bool {
	return secretFileName(path) || slices.Contains([]string{".git-credentials", ".netrc", "_netrc", ".npmrc", ".pypirc", ".credentials.json"}, strings.ToLower(filepath.Base(path)))
}

// secretFileName reports file names that normally hold secrets: real .env
// files, .envrc and SSH private keys. Templates such as .env.example and
// ordinary names that merely start with "id_" or ".env" are not secrets, and
// agents write them routinely. Private-key contents are caught separately by
// the staged-content scan.
func secretFileName(path string) bool {
	name := strings.ToLower(filepath.Base(path))
	switch name {
	case ".env", ".envrc", "id_rsa", "id_dsa", "id_ecdsa", "id_ed25519", "id_ecdsa_sk", "id_ed25519_sk":
		return true
	}
	if !strings.HasPrefix(name, ".env.") {
		return false
	}
	for _, template := range []string{".example", ".sample", ".template", ".dist", ".defaults"} {
		if strings.HasSuffix(name, template) {
			return false
		}
	}
	return true
}
