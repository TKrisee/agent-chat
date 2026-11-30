//go:build darwin || linux

package service

func persistentDirectoryIdentity(path string) (string, error) { return workspaceIdentity(path) }
