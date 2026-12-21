//go:build !darwin

package platform

import (
	"context"
	"errors"
)

func diskBytes(string) (uint64, uint64, error) {
	return 0, 0, errors.New("storage admission requires macOS")
}
func inspectLogin(context.Context, Config) (string, string) {
	return "unavailable", "Login registration requires macOS."
}
func setLogin(context.Context, Config, bool) (string, string) {
	return "unavailable", "Login registration requires macOS."
}
