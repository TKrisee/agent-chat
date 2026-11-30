//go:build !darwin && !linux && !windows

package service

import "errors"

func persistentDirectoryIdentity(string) (string, error) {
	return "", errors.New("persistent workspace identity unavailable")
}
