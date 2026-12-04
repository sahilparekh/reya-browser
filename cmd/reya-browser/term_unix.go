//go:build darwin || linux

package main

import (
	"bufio"
	"errors"
	"os"
	"os/signal"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// isTerminal reports whether f is a terminal.
func isTerminal(f *os.File) bool {
	_, err := unix.IoctlGetTermios(int(f.Fd()), ioctlGetTermios)
	return err == nil
}

// readHidden reads one line from the terminal f with echo turned off. Echo comes back however
// the prompt ends: a line, an error, or Ctrl-C, SIGTERM or SIGHUP (the signal then ends the
// process as it would have).
func readHidden(f *os.File) ([]byte, error) {
	fd := int(f.Fd())
	old, err := unix.IoctlGetTermios(fd, ioctlGetTermios)
	if err != nil {
		return nil, errors.New("not a terminal")
	}
	var once sync.Once
	restore := func() { once.Do(func() { _ = unix.IoctlSetTermios(fd, ioctlSetTermios, old) }) }

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, unix.SIGINT, unix.SIGTERM, unix.SIGHUP)
	done := make(chan struct{})
	defer func() {
		signal.Stop(sigs)
		close(done)
	}()
	go func() {
		select {
		case sig := <-sigs:
			restore()
			_, _ = f.WriteString("\n")
			signal.Reset(sig)
			if s, ok := sig.(unix.Signal); ok {
				_ = unix.Kill(os.Getpid(), s)
				time.Sleep(time.Second)
				os.Exit(128 + int(s))
			}
			os.Exit(1)
		case <-done:
		}
	}()

	quiet := *old
	quiet.Lflag &^= unix.ECHO
	quiet.Lflag |= unix.ICANON | unix.ISIG
	if err := unix.IoctlSetTermios(fd, ioctlSetTermios, &quiet); err != nil {
		return nil, err
	}
	defer restore()
	line, err := bufio.NewReader(f).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return nil, err
	}
	return trimNewline(line), nil
}
