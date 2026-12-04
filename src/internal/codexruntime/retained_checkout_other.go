//go:build !darwin

package codexruntime

import "errors"

func canonicalRetainedIdentity(string) (string, error) {
	return "", errors.New("retained checkout tooling is unavailable on this platform")
}
