package browser

import (
	"os"
	"path"
	"strings"
)

// versionBeside returns the highest four-part version that names a directory or a
// "<version>.manifest" file in dir, or "". Chrome and Edge installers keep each version's files
// in Application\<version>\ next to the executable; Chrome for Testing's Windows archive has a
// <version>.manifest next to chrome.exe.
func versionBeside(dir string) string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	best, bestKey := "", [4]int{}
	for _, e := range ents {
		name := e.Name()
		if !e.IsDir() {
			v, ok := strings.CutSuffix(name, ".manifest")
			if !ok {
				continue
			}
			name = v
		}
		key, ok := fourPart(name)
		if !ok {
			continue
		}
		if best == "" || lessVersion(bestKey, key) {
			best, bestKey = name, key
		}
	}
	return best
}

// fourPart parses "a.b.c.d" with decimal parts.
func fourPart(s string) ([4]int, bool) {
	var v [4]int
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return v, false
	}
	for i, p := range parts {
		if p == "" || len(p) > 9 {
			return v, false
		}
		n := 0
		for _, c := range p {
			if c < '0' || c > '9' {
				return v, false
			}
			n = n*10 + int(c-'0')
		}
		v[i] = n
	}
	return v, true
}

func lessVersion(a, b [4]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// productFromPath guesses the product name of a Windows browser executable from its path, for
// when the file carries no version resource. The name is what channelFromVersion reads.
func productFromPath(exe string) string {
	p := strings.ToLower(strings.ReplaceAll(exe, `\`, "/"))
	base := path.Base(p)
	switch {
	case base == "msedge.exe":
		return "Microsoft Edge"
	case strings.Contains(p, "chrome for testing") || strings.Contains(p, "/chrome-win"):
		return "Google Chrome for Testing"
	case strings.Contains(p, "/chromium/"):
		return "Chromium"
	case strings.Contains(p, "/chrome beta/"):
		return "Google Chrome Beta"
	}
	return "Google Chrome"
}
