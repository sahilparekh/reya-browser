//go:build !windows

package main

// currentUserID is only used for the Windows Scheduled Task.
func currentUserID() string { return "" }

// persistentEnv is only used for the Windows Scheduled Task.
func persistentEnv(string) (string, bool) { return "", false }
