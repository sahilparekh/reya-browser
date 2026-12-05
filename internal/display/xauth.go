package display

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"
)

// Xauthority address families.
const (
	// FamilyLocal is a local connection; its address is the host name.
	FamilyLocal uint16 = 256
	// FamilyWild matches every address.
	FamilyWild uint16 = 65535
)

// CookieName is the authorization protocol used.
const CookieName = "MIT-MAGIC-COOKIE-1"

// cookieLen is the length of an MIT-MAGIC-COOKIE-1 in bytes.
const cookieLen = 16

// XauthEntry is one entry of an Xauthority file.
type XauthEntry struct {
	Family  uint16
	Address string
	// Number is the display number in decimal; empty matches every display.
	Number string
	Name   string
	Data   []byte
}

// EncodeXauthority renders entries in the Xauthority file format: per entry the family as a
// big-endian 16-bit number, then the address, the display number, the protocol name and the
// protocol data, each as a big-endian 16-bit length followed by that many bytes.
func EncodeXauthority(entries []XauthEntry) ([]byte, error) {
	var b []byte
	for _, e := range entries {
		b = binary.BigEndian.AppendUint16(b, e.Family)
		for _, f := range [][]byte{[]byte(e.Address), []byte(e.Number), []byte(e.Name), e.Data} {
			if len(f) > 0xffff {
				return nil, errors.New("an Xauthority field is longer than 65535 bytes")
			}
			b = binary.BigEndian.AppendUint16(b, uint16(len(f)))
			b = append(b, f...)
		}
	}
	return b, nil
}

// ParseXauthority reads an Xauthority file.
func ParseXauthority(b []byte) ([]XauthEntry, error) {
	var out []XauthEntry
	field := func() ([]byte, error) {
		if len(b) < 2 {
			return nil, io.ErrUnexpectedEOF
		}
		n := int(binary.BigEndian.Uint16(b))
		if len(b) < 2+n {
			return nil, io.ErrUnexpectedEOF
		}
		f := b[2 : 2+n]
		b = b[2+n:]
		return f, nil
	}
	for len(b) > 0 {
		if len(b) < 2 {
			return nil, io.ErrUnexpectedEOF
		}
		e := XauthEntry{Family: binary.BigEndian.Uint16(b)}
		b = b[2:]
		var fs [4][]byte
		for i := range fs {
			f, err := field()
			if err != nil {
				return nil, fmt.Errorf("Xauthority entry %d: %w", len(out)+1, err)
			}
			fs[i] = f
		}
		e.Address, e.Number, e.Name, e.Data = string(fs[0]), string(fs[1]), string(fs[2]), append([]byte(nil), fs[3]...)
		out = append(out, e)
	}
	return out, nil
}

// newCookie returns a random MIT-MAGIC-COOKIE-1.
func newCookie() ([]byte, error) {
	c := make([]byte, cookieLen)
	if _, err := rand.Read(c); err != nil {
		return nil, err
	}
	return c, nil
}

// cookieEntries are the entries for a display's cookie: one for this host and display number
// (what X clients look for first), and a wildcard. Before the number is known (the server's own
// file, written before it starts) only the wildcard is written; the server does not look at
// addresses or numbers.
func cookieEntries(cookie []byte, number string) []XauthEntry {
	var es []XauthEntry
	if number != "" {
		if host, err := os.Hostname(); err == nil && host != "" {
			es = append(es, XauthEntry{Family: FamilyLocal, Address: host, Number: number, Name: CookieName, Data: cookie})
		}
	}
	return append(es, XauthEntry{Family: FamilyWild, Name: CookieName, Data: cookie})
}

// writeXauthority writes entries to path atomically, mode 0600.
func writeXauthority(path string, entries []XauthEntry) error {
	data, err := EncodeXauthority(entries)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".xauth-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op after the rename
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// xSetup performs the X11 connection set-up on c with the cookie and reports whether the server
// accepted it. It is how a new display is known to be ready and to take its cookie.
func xSetup(c net.Conn, cookie []byte, timeout time.Duration) error {
	_ = c.SetDeadline(time.Now().Add(timeout))
	pad := func(n int) int { return (4 - n%4) % 4 }
	req := []byte{'l', 0}
	req = binary.LittleEndian.AppendUint16(req, 11) // protocol major version
	req = binary.LittleEndian.AppendUint16(req, 0)  // minor
	req = binary.LittleEndian.AppendUint16(req, uint16(len(CookieName)))
	req = binary.LittleEndian.AppendUint16(req, uint16(len(cookie)))
	req = append(req, 0, 0)
	req = append(req, CookieName...)
	req = append(req, make([]byte, pad(len(CookieName)))...)
	req = append(req, cookie...)
	req = append(req, make([]byte, pad(len(cookie)))...)
	if _, err := c.Write(req); err != nil {
		return fmt.Errorf("X connection set-up: %w", err)
	}
	var head [8]byte
	if _, err := io.ReadFull(c, head[:]); err != nil {
		return fmt.Errorf("X connection set-up: %w", err)
	}
	switch head[0] {
	case 1:
		return nil
	case 0:
		reason := make([]byte, head[1])
		_, _ = io.ReadFull(c, reason)
		return fmt.Errorf("the X server refused the connection: %s", reason)
	default:
		return errors.New("the X server asked for further authentication")
	}
}
