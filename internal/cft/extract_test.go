package cft

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// extractInto writes the archive to disk and extracts it into a fresh
// directory below a sentinel parent, returning the destination and the error.
func extractInto(t *testing.T, z []byte, mut ...func(*Limits)) (string, error) {
	t.Helper()
	base := t.TempDir()
	src := filepath.Join(base, "a.zip")
	if err := os.WriteFile(src, z, 0o600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(base, "root", "dest")
	if err := os.MkdirAll(dest, 0o700); err != nil {
		t.Fatal(err)
	}
	l := Limits{}
	for _, f := range mut {
		f(&l)
	}
	m := &Manager{limits: l.withDefaults(), platform: PlatformLinux64}
	return dest, m.extract(context.Background(), Release{Version: "1.2.3.4"}, src, dest)
}

// rawZip builds an archive with exact control over the declared sizes.
func rawZip(t *testing.T, name string, method uint16, data []byte, crc uint32, declared uint64) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	h := &zip.FileHeader{Name: name, Method: method, CRC32: crc, CompressedSize64: uint64(len(data)), UncompressedSize64: declared}
	h.SetMode(0o644)
	w, err := zw.CreateRaw(h)
	if err != nil {
		t.Fatal(err)
	}
	w.Write(data)
	zw.Close()
	return buf.Bytes()
}

func deflate(b []byte) []byte {
	var buf bytes.Buffer
	fw, _ := flate.NewWriter(&buf, flate.BestCompression)
	fw.Write(b)
	fw.Close()
	return buf.Bytes()
}

// dupCentralRecord appends a copy of the first central directory record under
// another name of the same length, so two entries share one data range.
func dupCentralRecord(t *testing.T, z []byte, newName string) []byte {
	t.Helper()
	eocd := bytes.LastIndex(z, []byte{0x50, 0x4b, 0x05, 0x06})
	cdSize := binary.LittleEndian.Uint32(z[eocd+12:])
	cdOff := binary.LittleEndian.Uint32(z[eocd+16:])
	rec := z[cdOff:]
	nameLen := int(binary.LittleEndian.Uint16(rec[28:]))
	recLen := 46 + nameLen + int(binary.LittleEndian.Uint16(rec[30:])) + int(binary.LittleEndian.Uint16(rec[32:]))
	if len(newName) != nameLen {
		t.Fatal("name length must match")
	}
	dup := bytes.Clone(rec[:recLen])
	copy(dup[46:], newName)
	out := bytes.Clone(z[:eocd])
	out = append(out, dup...)
	tail := bytes.Clone(z[eocd:])
	n := binary.LittleEndian.Uint16(tail[10:]) + 1
	binary.LittleEndian.PutUint16(tail[8:], n)
	binary.LittleEndian.PutUint16(tail[10:], n)
	binary.LittleEndian.PutUint32(tail[12:], cdSize+uint32(recLen))
	return append(out, tail...)
}

func TestHostileArchivesRefused(t *testing.T) {
	zeros := make([]byte, 1<<20)
	lying := deflate(zeros)
	cases := []struct {
		name string
		zip  func(t *testing.T) []byte
		lim  func(*Limits)
		want string
	}{
		{"dotdot", func(t *testing.T) []byte { return buildZip(t, []zent{{name: "../evil", body: "x"}}) }, nil, "leaves the destination"},
		{"nested dotdot", func(t *testing.T) []byte { return buildZip(t, []zent{{name: "a/../../evil", body: "x"}}) }, nil, "not a clean path"},
		{"absolute", func(t *testing.T) []byte { return buildZip(t, []zent{{name: "/tmp/evil", body: "x"}}) }, nil, "absolute"},
		{"backslash", func(t *testing.T) []byte { return buildZip(t, []zent{{name: "..\\evil", body: "x"}}) }, nil, "backslash"},
		{"drive letter", func(t *testing.T) []byte { return buildZip(t, []zent{{name: "C:/evil", body: "x"}}) }, nil, "drive letter"},
		{"symlink escape", func(t *testing.T) []byte {
			return buildZip(t, []zent{{name: "d/", body: ""}, {name: "d/s", target: "../../outside"}})
		}, nil, "outside the destination"},
		{"symlink absolute", func(t *testing.T) []byte { return buildZip(t, []zent{{name: "s", target: "/etc"}}) }, nil, "absolute path"},
		{"symlink chain escape", func(t *testing.T) []byte {
			// a/b/s -> ../../t stays inside, but a/b/L -> s/../.. climbs from
			// s's target (the root's child t) to the root's parent.
			return buildZip(t, []zent{{name: "a/b/", body: ""}, {name: "t/", body: ""},
				{name: "a/b/s", target: "../../t"}, {name: "a/b/L", target: "s/../.."}})
		}, nil, "outside the destination"},
		{"symlink loop", func(t *testing.T) []byte {
			return buildZip(t, []zent{{name: "x", target: "y"}, {name: "y", target: "x"}})
		}, nil, "too many levels"},
		{"file under symlink", func(t *testing.T) []byte {
			return buildZip(t, []zent{{name: "sub/", body: ""}, {name: "lnk", target: "sub"}, {name: "lnk/x", body: "x"}})
		}, nil, "under a file or symlink"},
		{"file under file", func(t *testing.T) []byte {
			return buildZip(t, []zent{{name: "f", body: "x"}, {name: "f/x", body: "x"}})
		}, nil, "under a file or symlink"},
		{"duplicate", func(t *testing.T) []byte {
			return buildZip(t, []zent{{name: "a/x", body: "1"}, {name: "a/x", body: "2"}})
		}, nil, "duplicate"},
		{"duplicate case-folded", func(t *testing.T) []byte {
			return buildZip(t, []zent{{name: "a/x", body: "1"}, {name: "A/X", body: "2"}})
		}, nil, "duplicate"},
		{"huge declared size", func(t *testing.T) []byte {
			return rawZip(t, "big", zip.Store, []byte("x"), crc32.ChecksumIEEE([]byte("x")), 5<<30)
		}, nil, "per-entry limit"},
		{"total over limit", func(t *testing.T) []byte {
			return buildZip(t, []zent{{name: "a", body: strings.Repeat("a", 600)}, {name: "b", body: strings.Repeat("b", 600)}})
		}, func(l *Limits) { l.MaxTotal = 1000 }, "total limit"},
		{"too many entries", func(t *testing.T) []byte {
			return buildZip(t, []zent{{name: "a", body: "1"}, {name: "b", body: "2"}, {name: "c", body: "3"}})
		}, func(l *Limits) { l.MaxEntries = 2 }, "more than the limit"},
		{"declares less than it holds", func(t *testing.T) []byte {
			return rawZip(t, "bomb", zip.Deflate, lying, crc32.ChecksumIEEE(zeros), 10)
		}, nil, "bomb"},
		{"bad crc", func(t *testing.T) []byte {
			return rawZip(t, "f", zip.Store, []byte("hello"), 12345, 5)
		}, nil, "checksum"},
		{"device file", func(t *testing.T) []byte {
			var buf bytes.Buffer
			zw := zip.NewWriter(&buf)
			h := &zip.FileHeader{Name: "dev"}
			h.SetMode(os.ModeDevice | 0o644)
			zw.CreateHeader(h)
			zw.Close()
			return buf.Bytes()
		}, nil, "special file"},
		{"overlapping entries", func(t *testing.T) []byte {
			z := buildZip(t, []zent{{name: "aaaa", body: strings.Repeat("z", 1000)}})
			return dupCentralRecord(t, z, "bbbb")
		}, nil, "share compressed data"},
		{"empty", func(t *testing.T) []byte { return buildZip(t, nil) }, nil, "empty"},
		{"not a zip", func(t *testing.T) []byte { return []byte("this is not a zip archive at all") }, nil, "not a readable zip"},
		{"truncated archive", func(t *testing.T) []byte {
			z := browserZip(t, PlatformLinux64, "1.2.3.4")
			return z[:len(z)/2]
		}, nil, "not a readable zip"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var muts []func(*Limits)
			if c.lim != nil {
				muts = append(muts, c.lim)
			}
			dest, err := extractInto(t, c.zip(t), muts...)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want an error containing %q", err, c.want)
			}
			// Nothing appeared beside the destination.
			ents, _ := os.ReadDir(filepath.Dir(dest))
			if len(ents) != 1 {
				t.Errorf("files written outside the destination: %v", ents)
			}
			if _, err := os.Lstat(filepath.Join(filepath.Dir(filepath.Dir(dest)), "evil")); err == nil {
				t.Error("evil file written")
			}
		})
	}
}

func TestHostileArchiveThroughInstall(t *testing.T) {
	c := newCDN(t, false)
	c.addRelease("Stable", "140.0.1.2", PlatformLinux64)
	c.setFile(dlPath("140.0.1.2", PlatformLinux64), buildZip(t, []zent{
		{name: "chrome-linux64/chrome", body: "x", mode: 0o755},
		{name: "chrome-linux64/evil", target: "../../../../outside"},
	}))
	m := newManager(t, c, PlatformLinux64)
	_, err := m.Install(context.Background(), "stable")
	if action.CodeOf(err) != CodeInstallInvalid || !strings.Contains(err.Error(), "outside the destination") {
		t.Fatalf("got %v", err)
	}
	// Nothing installed, the refused archive discarded, no staging left.
	if ins, _ := m.List(); len(ins) != 0 {
		t.Error("installed")
	}
	if ents, _ := os.ReadDir(filepath.Join(m.Dir(), "downloads")); len(ents) != 0 {
		t.Errorf("refused archive kept: %v", ents)
	}
	if ents, _ := os.ReadDir(filepath.Join(m.Dir(), "140.0.1.2")); len(ents) != 0 {
		t.Errorf("staging left: %v", ents)
	}
}

func TestExtractModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix modes, and symbolic links that need a privilege on Windows")
	}
	z := buildZip(t, []zent{
		{name: "bin/tool", body: "x", mode: 0o755 | os.ModeSetuid},
		{name: "bin/open", body: "x", mode: 0o777},
		{name: "data/ro", body: "x", mode: 0o400},
		{name: "data/link", target: "ro"},
		{name: "bin/Current", target: "../data"},
	})
	dest, err := extractInto(t, z)
	if err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]os.FileMode{"bin/tool": 0o755, "bin/open": 0o755, "data/ro": 0o600} {
		fi, err := os.Lstat(filepath.Join(dest, rel))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode() != want {
			t.Errorf("%s mode %v, want %v", rel, fi.Mode(), want)
		}
	}
	if got, _ := os.Readlink(filepath.Join(dest, "data", "link")); got != "ro" {
		t.Errorf("link target %q", got)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "bin", "Current", "link")); err != nil || string(b) != "x" {
		t.Errorf("reading through links: %q %v", b, err)
	}
}

func TestEntryName(t *testing.T) {
	for _, ok := range []string{"a", "a/b", "dir/", "chrome-mac-arm64/Google Chrome for Testing.app/Contents/Info.plist", "a..b", "..a"} {
		if _, err := entryName(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "/", "..", "../a", "a/..", "a/../b", "./a", "a//b", "a/./b", "/a", "a\\b", "a\x00b", "C:a", "c:/a"} {
		if _, err := entryName(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestLinkStaysInside(t *testing.T) {
	links := map[string]string{
		"fw/versions/current": "1.0",
		"fw/resources":        "Versions/Current/Resources",
		"up/s":                "../../t",
	}
	for rel, target := range map[string]string{"fw/Versions/Current": "1.0", "fw/Resources": "Versions/Current/Resources", "a/b": "../c", "x": "./y", "r": "fw/Versions/Current/../../.."} {
		if err := linkStaysInside(links, rel, target); err != nil {
			t.Errorf("%s -> %s: %v", rel, target, err)
		}
	}
	for rel, target := range map[string]string{"a": "..", "a/b": "../../c", "up/L": "s/..", "q": "fw/Versions/Current/../../../.."} {
		if err := linkStaysInside(links, rel, target); err == nil {
			t.Errorf("%s -> %s accepted", rel, target)
		}
	}
	var ae *archiveError
	if err := linkStaysInside(links, "a", ".."); !errors.As(err, &ae) {
		t.Errorf("want archiveError, got %T", err)
	}
}
