//go:build !darwin && !linux

package service

import (
	"errors"
	"os"
)

func workspaceIdentity(string) (string, error) {
	return "", errors.New("workspace reuse is unsupported on this platform")
}
func workspaceInfoIdentity(os.FileInfo) (string, error) {
	return "", errors.New("workspace reuse is unsupported on this platform")
}
