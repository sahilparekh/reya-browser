package proc

import (
	"bytes"
	"encoding/binary"
)

// parseProcargs2 decodes a macOS kern.procargs2 buffer: a native-endian int32 argc, the
// executable path, NUL padding, then argc NUL-terminated argument strings (followed by the
// environment, which is ignored). It lives in a portable file so its tests run everywhere.
func parseProcargs2(b []byte) ([]string, bool) {
	if len(b) < 4 {
		return nil, false
	}
	argc := int(int32(binary.NativeEndian.Uint32(b[:4])))
	b = b[4:]
	// Skip the executable path and the padding after it.
	i := bytes.IndexByte(b, 0)
	if i < 0 {
		return nil, false
	}
	b = b[i:]
	for len(b) > 0 && b[0] == 0 {
		b = b[1:]
	}
	if argc < 0 || argc > len(b) {
		return nil, false
	}
	args := make([]string, 0, argc)
	for range argc {
		j := bytes.IndexByte(b, 0)
		if j < 0 {
			return nil, false
		}
		args = append(args, string(b[:j]))
		b = b[j+1:]
	}
	return args, true
}

// procargsExe returns the executable path recorded in a kern.procargs2 buffer, or "".
func procargsExe(b []byte) string {
	if len(b) < 4 {
		return ""
	}
	b = b[4:]
	i := bytes.IndexByte(b, 0)
	if i <= 0 {
		return ""
	}
	return string(b[:i])
}
