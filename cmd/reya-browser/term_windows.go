//go:build windows

package main

import (
	"bufio"
	"errors"
	"os"
	"os/signal"
	"sync"

	"golang.org/x/sys/windows"
)

// isTerminal reports whether f is a console.
func isTerminal(f *os.File) bool {
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(f.Fd()), &mode) == nil
}

// readHidden reads one line from the console f with echo turned off. Echo comes back however
// the prompt ends: a line, an error, or Ctrl-C (which then ends the process).
func readHidden(f *os.File) ([]byte, error) {
	h := windows.Handle(f.Fd())
	var old uint32
	if err := windows.GetConsoleMode(h, &old); err != nil {
		return nil, errors.New("not a terminal")
	}
	var once sync.Once
	restore := func() { once.Do(func() { _ = windows.SetConsoleMode(h, old) }) }

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt)
	done := make(chan struct{})
	defer func() {
		signal.Stop(sigs)
		close(done)
	}()
	go func() {
		select {
		case <-sigs:
			restore()
			_, _ = os.Stderr.WriteString("\n")
			os.Exit(130)
		case <-done:
		}
	}()

	quiet := old&^windows.ENABLE_ECHO_INPUT | windows.ENABLE_LINE_INPUT | windows.ENABLE_PROCESSED_INPUT
	if err := windows.SetConsoleMode(h, quiet); err != nil {
		return nil, err
	}
	defer restore()
	line, err := bufio.NewReader(f).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return nil, err
	}
	return trimNewline(line), nil
}
