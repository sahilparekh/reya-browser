//go:build !darwin && !linux

package main

import "errors"

func sessionLeader(int) (bool, error) { return false, errors.New("not supported on this system") }
