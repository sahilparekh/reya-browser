// Package rrweb holds the vendored rrweb recorder and replayer (https://github.com/rrweb-io/rrweb,
// MIT License), pinned to one release: the record bundle runs in Reya Browser's isolated world of
// a recorded page, and the replay bundle with its style sheet runs in the dashboard's player.
//
// The bundles are stored gzip-compressed (dist/, with the licence and a note of where each file
// came from and its sha256). Each is checked against its published sha256 when it is first used,
// so a changed file fails loudly instead of running.
package rrweb

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"sync"
)

// Version is the vendored rrweb release.
const Version = "2.3.1"

// Published sha256 of the uncompressed files (see dist/SOURCE).
const (
	recordSHA256 = "5a4a59b5b7f3c024b5763977b816e1455f3854b1b998748536a1e0fb84340f7f"
	replaySHA256 = "5a4682f0d42a024d53c9f53d7f733281a0f568ff51cd69dddcae265668346fc3"
	cssSHA256    = "50473c8091a0ec28099118371a4af33141b4059461281e683d6d528b8e7703c6"
)

var (
	//go:embed dist/record.umd.min.cjs.gz
	recordGz []byte
	//go:embed dist/replay.umd.min.cjs.gz
	replayGz []byte
	//go:embed dist/style.css
	replayCSS []byte
	//go:embed dist/LICENSE
	license string
	//go:embed dist/licenses/*.txt
	depLicenses embed.FS
)

// bundled are the other packages whose code the bundles include, with the licence file each
// was published with (dist/licenses).
var bundled = []struct{ name, version, file, in string }{
	{"postcss", "8.5.32", "postcss.txt", "the replay bundle"},
	{"nanoid", "3.3.20", "nanoid.txt", "the replay bundle"},
	{"picocolors", "1.1.1", "picocolors.txt", "the replay bundle (its browser build)"},
	{"mitt", "3.0.1", "mitt.txt", "the replay bundle"},
	{"@xstate/fsm", "1.6.5", "xstate-fsm.txt", "the replay bundle"},
	{"base64-arraybuffer", "1.0.2", "base64-arraybuffer.txt", "both bundles"},
	{"tslib", "2.x", "tslib.txt", "the replay bundle (helpers; the notice is also kept in the file)"},
}

// Notice is the attribution printed by the licenses command.
const Notice = `DOM recording and replay: rrweb ` + Version + ` (https://github.com/rrweb-io/rrweb),
Copyright (c) 2018 Contributors (https://github.com/rrweb-io/rrweb/graphs/contributors),
MIT License. Its bundles also include postcss, nanoid, mitt, @xstate/fsm and base64-arraybuffer
(MIT), picocolors (ISC) and tslib (0BSD). The licence texts follow, rrweb's first.`

// License returns rrweb's licence text followed by the licence of every package its bundles
// include, each as that package published it.
func License() string {
	var b strings.Builder
	b.WriteString(license)
	for _, d := range bundled {
		text, err := depLicenses.ReadFile("dist/licenses/" + d.file)
		if err != nil {
			continue
		}
		fmt.Fprintf(&b, "\n---- %s %s, in %s ----\n\n", d.name, d.version, d.in)
		b.Write(text)
	}
	return b.String()
}

// patch is one in-memory change to the record bundle: old must occur exactly once.
type patch struct{ old, new, why string }

// recordPatches keep the recorder from changing the page's DOM. The first is a statement that
// marks an input whose type changed away from password with an attribute (every input is masked
// here anyway); the other two add a throwaway iframe to the page to get unpatched built-ins, which
// rrweb does only when its built-ins look patched by the page. An isolated world's built-ins never
// are, so those never run; the patch makes sure, by failing inside rrweb's own try blocks before
// anything is added.
var recordPatches = []patch{
	{`t.setAttribute("data-rr-is-password","true")`, `void 0`, "attribute on a page element"},
	{`l.style.display="none",document.body.appendChild(l);`, `l.style.display="none",(()=>{throw 0})();`, "iframe for unpatched prototypes"},
	{`document.body.appendChild(e),Array.from=`, `(()=>{throw 0})(),Array.from=`, "iframe for an unpatched Array.from"},
}

var (
	recordOnce sync.Once
	recordSrc  string
	recordErr  error

	replayOnce sync.Once
	replaySrc  []byte
	replayErr  error
)

// RecordScript returns the record bundle as it runs in a page: checked against its published
// hash, with the patches above applied and the source map comment removed. It defines no global
// when run with `exports` and `module` in scope (the UMD wrapper then fills module.exports).
func RecordScript() (string, error) {
	recordOnce.Do(func() {
		b, err := unpack(recordGz, recordSHA256)
		if err != nil {
			recordErr = fmt.Errorf("rrweb: record bundle: %w", err)
			return
		}
		s := string(b)
		for _, p := range recordPatches {
			if n := strings.Count(s, p.old); n != 1 {
				recordErr = fmt.Errorf("rrweb: record bundle: the %s statement occurs %d times, want 1", p.why, n)
				return
			}
			s = strings.Replace(s, p.old, p.new, 1)
		}
		s = strings.TrimRight(s, "\n")
		if i := strings.LastIndex(s, "\n//# sourceMappingURL="); i >= 0 && !strings.Contains(s[i+1:], "\n") {
			s = s[:i+1]
		}
		recordSrc = s
	})
	return recordSrc, recordErr
}

// ReplayGzip returns the replay bundle gzip-compressed, as stored.
func ReplayGzip() []byte { return replayGz }

// ReplayScript returns the replay bundle, checked against its published hash.
func ReplayScript() ([]byte, error) {
	replayOnce.Do(func() {
		replaySrc, replayErr = unpack(replayGz, replaySHA256)
		if replayErr != nil {
			replayErr = fmt.Errorf("rrweb: replay bundle: %w", replayErr)
		}
	})
	return replaySrc, replayErr
}

// ReplayCSS returns the replayer's style sheet, checked against its published hash.
func ReplayCSS() ([]byte, error) {
	if err := check(replayCSS, cssSHA256); err != nil {
		return nil, fmt.Errorf("rrweb: replay style sheet: %w", err)
	}
	return replayCSS, nil
}

func unpack(gz []byte, sum string) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(zr, 8<<20))
	if err != nil {
		return nil, err
	}
	if err := check(b, sum); err != nil {
		return nil, err
	}
	return b, nil
}

func check(b []byte, sum string) error {
	h := sha256.Sum256(b)
	if got := hex.EncodeToString(h[:]); got != sum {
		return fmt.Errorf("sha256 %s, want %s", got, sum)
	}
	return nil
}
