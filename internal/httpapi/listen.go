package httpapi

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/osperm"
	"github.com/sahilparekh/reya-browser/internal/profile"
)

// maxSocketPath is the longest Unix socket path every supported system takes (macOS allows 103
// bytes plus the terminating zero).
const maxSocketPath = 103

// Listen opens a TCP listener on a loopback address such as "127.0.0.1:9333", "[::1]:0" or
// "localhost:9333" (which means 127.0.0.1). Any other address is refused: the API serves this
// machine only.
func Listen(addr string) (net.Listener, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("httpapi: listen address %q: %w", addr, err)
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("httpapi: %q is not a loopback address; the API serves this machine only", addr)
	}
	return net.Listen("tcp", net.JoinHostPort(ip.String(), port))
}

// ListenRemote opens a TCP listener on any address, including ones other machines reach. It is
// only for a service whose configuration explicitly allows remote access, with both tokens set
// by the user; Listen, which refuses anything but loopback, is for everything else. Requests
// still need a Host in AllowedHosts.
func ListenRemote(addr string) (net.Listener, error) {
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return nil, fmt.Errorf("httpapi: listen address %q: %w", addr, err)
	}
	return net.Listen("tcp", addr)
}

// ListenUnix opens a Unix socket at path, readable and writable by this user only (0600). Its
// directory must exist, belong to this user and be closed to group and others, and must not be
// a symbolic link. Closing the listener removes the socket.
//
// A server holds a lock on path+".lock" for as long as it listens, so whether a socket is live
// is decided by ownership, not by connecting (a busy server can refuse connections too): a
// socket whose lock is held belongs to a live server and is left alone; a socket whose lock
// file exists but is free was left by a server that is gone and is replaced. A socket without
// a lock file was not made here and is never replaced: the listen fails.
func ListenUnix(path string) (net.Listener, error) {
	if len(path) > maxSocketPath {
		return nil, fmt.Errorf("httpapi: socket path is %d bytes, over the %d the system takes; use a shorter directory", len(path), maxSocketPath)
	}
	if err := checkPrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	lockPath := path + ".lock"
	_, statErr := os.Lstat(lockPath)
	hadLock := statErr == nil
	lock, held, err := profile.TryLock(lockPath)
	if err != nil {
		return nil, fmt.Errorf("httpapi: socket lock: %w", err)
	}
	if held {
		return nil, fmt.Errorf("httpapi: another server is listening on %s (it holds %s)", path, lockPath)
	}
	keep := false
	defer func() {
		if !keep {
			lock.Unlock()
		}
	}()
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode().Type() != fs.ModeSocket {
			return nil, fmt.Errorf("httpapi: %s exists and is not a socket", path)
		}
		if !hadLock {
			// Not one of ours: say what is known, and leave no lock file that would let a
			// later start take the socket for stale.
			_ = os.Remove(lockPath)
			c, err := net.DialTimeout("unix", path, time.Second)
			if err == nil {
				_ = c.Close()
				return nil, fmt.Errorf("httpapi: another server is listening on %s", path)
			}
			return nil, fmt.Errorf("httpapi: %s exists and could not be checked (%v); stop the server that uses it, or remove it if none does", path, err)
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("httpapi: removing a stale socket: %w", err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("httpapi: %w", err)
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("httpapi: %w", err)
	}
	// The directory is private, so nobody else can reach the socket before its mode is set. On
	// Windows the socket file is given the private access list: connecting to an AF_UNIX
	// socket there needs write access to the file.
	if err := osperm.Restrict(path, 0o600); err != nil {
		_ = l.Close()
		return nil, fmt.Errorf("httpapi: %w", err)
	}
	keep = true
	return &lockedListener{Listener: l, lock: lock}, nil
}

// lockedListener holds the socket's lock until it is closed.
type lockedListener struct {
	net.Listener
	lock *profile.FileLock
	once sync.Once
}

// Close closes the listener (which removes the socket), then releases the lock.
func (l *lockedListener) Close() error {
	err := l.Listener.Close()
	l.once.Do(l.lock.Unlock)
	return err
}

// checkPrivateDir refuses a directory that is a symbolic link, is open to group or others, or
// belongs to another user.
func checkPrivateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("httpapi: socket directory: %w", err)
	}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("httpapi: socket directory %s is a symbolic link", dir)
	case !fi.IsDir():
		return fmt.Errorf("httpapi: %s is not a directory", dir)
	case osperm.TooOpen(dir, fi, 0o077):
		return fmt.Errorf("httpapi: socket directory %s is open to other users (%s); make it 0700", dir, osperm.Describe(fi))
	}
	return checkOwner(fi, dir)
}
