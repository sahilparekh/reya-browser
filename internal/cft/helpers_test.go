package cft

import (
	"archive/zip"
	"bytes"
	"crypto/md5"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// zent is one entry of a synthetic archive.
type zent struct {
	name   string
	body   string
	mode   os.FileMode // 0 means 0644 file (or dir when name ends in "/")
	target string      // symlink target (mode gets ModeSymlink)
}

func buildZip(t testing.TB, ents []zent) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range ents {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		switch {
		case e.target != "":
			h.SetMode(os.ModeSymlink | 0o777)
			h.Method = zip.Store
		case strings.HasSuffix(e.name, "/"):
			h.SetMode(os.ModeDir | 0o755)
		case e.mode != 0:
			h.SetMode(e.mode)
		default:
			h.SetMode(0o644)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		body := e.body
		if e.target != "" {
			body = e.target
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// fakeBrowserScript answers --version like Chrome for Testing.
func fakeBrowserScript(version string) string {
	return "#!/bin/sh\necho \"Google Chrome for Testing " + version + "\"\n"
}

// browserZip builds a plausible archive for platform p whose executable is a
// script printing version. Mac archives get the framework symlink layout.
func browserZip(t testing.TB, p Platform, version string) []byte {
	t.Helper()
	top := "chrome-" + string(p) + "/"
	ents := []zent{{name: top}, {name: top + "ABOUT", body: "about"}}
	if p.isMac() {
		app := top + "Google Chrome for Testing.app/Contents/"
		fw := app + "Frameworks/Google Chrome for Testing Framework.framework/"
		ents = append(ents,
			zent{name: app + "MacOS/Google Chrome for Testing", body: fakeBrowserScript(version), mode: 0o755},
			zent{name: app + "Info.plist", body: "<plist/>"},
			zent{name: fw + "Versions/" + version + "/Resources/en.lproj/x.strings", body: "x"},
			zent{name: fw + "Versions/" + version + "/Google Chrome for Testing Framework", body: "lib", mode: 0o755},
			zent{name: fw + "Versions/Current", target: version},
			zent{name: fw + "Resources", target: "Versions/Current/Resources"},
			zent{name: fw + "Google Chrome for Testing Framework", target: "Versions/Current/Google Chrome for Testing Framework"},
		)
	} else if p.isWindows() {
		// The real archive has a <version>.manifest beside chrome.exe; Windows reads the
		// version from there when the executable has no version resource (as here).
		ents = append(ents,
			zent{name: top + "chrome.exe", body: "MZ fake", mode: 0o755},
			zent{name: top + version + ".manifest", body: "<assembly/>"},
			zent{name: top + "resources.pak", body: strings.Repeat("pak", 1000)},
		)
	} else {
		ents = append(ents,
			zent{name: top + "chrome", body: fakeBrowserScript(version), mode: 0o755},
			zent{name: top + "chrome_crashpad_handler", body: "x", mode: 0o755},
			zent{name: top + "resources.pak", body: strings.Repeat("pak", 1000)},
		)
	}
	return buildZip(t, ents)
}

// cdn is a fake index + storage server.
type cdn struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	files    map[string][]byte // path -> body
	etags    map[string]string
	hits     map[string]int
	ranges   []string
	cut      map[string]int // path -> remaining requests to truncate
	cutAt    map[string]int // path -> bytes sent before cutting
	md5      bool           // send x-goog-hash
	badMD5   bool
	delay    time.Duration
	releases []fakeRelease
}

type fakeRelease struct {
	channel   string // "Stable", ... or ""
	version   string
	platforms []Platform
}

func newCDN(t *testing.T, tls bool) *cdn {
	c := &cdn{t: t, files: map[string][]byte{}, etags: map[string]string{}, hits: map[string]int{},
		cut: map[string]int{}, cutAt: map[string]int{}, md5: true}
	h := http.HandlerFunc(c.serve)
	if tls {
		c.srv = httptest.NewTLSServer(h)
	} else {
		c.srv = httptest.NewServer(h)
	}
	t.Cleanup(c.srv.Close)
	return c
}

func (c *cdn) base() string { return c.srv.URL + "/cft" }

func dlPath(version string, p Platform) string {
	return "/dl/" + version + "/" + string(p) + "/chrome-" + string(p) + ".zip"
}

// addRelease publishes version for the platforms, with a fake browser archive
// for each.
func (c *cdn) addRelease(channel, version string, ps ...Platform) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.releases = append(c.releases, fakeRelease{channel, version, ps})
	for _, p := range ps {
		pth := dlPath(version, p)
		c.files[pth] = browserZip(c.t, p, version)
		c.etags[pth] = `"` + version + `-` + string(p) + `"`
	}
}

func (c *cdn) setFile(pth string, body []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.files[pth] = body
	c.etags[pth] = fmt.Sprintf(`"%x"`, md5.Sum(body))
}

func (c *cdn) hitCount(pth string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits[pth]
}

func (c *cdn) index(name string) []byte {
	type dl struct {
		Platform string `json:"platform"`
		URL      string `json:"url"`
	}
	type rel struct {
		Channel   string          `json:"channel,omitempty"`
		Milestone string          `json:"milestone,omitempty"`
		Version   string          `json:"version"`
		Revision  string          `json:"revision"`
		Downloads map[string][]dl `json:"downloads"`
	}
	mk := func(r fakeRelease) rel {
		out := rel{Version: r.version, Revision: "1", Downloads: map[string][]dl{}}
		for _, p := range r.platforms {
			out.Downloads["chrome"] = append(out.Downloads["chrome"], dl{string(p), c.srv.URL + dlPath(r.version, p)})
			out.Downloads["chromedriver"] = append(out.Downloads["chromedriver"], dl{string(p), c.srv.URL + "/dl/driver.zip"})
		}
		return out
	}
	var doc any
	switch name {
	case indexLastKnownGood:
		ch := map[string]rel{}
		for _, r := range c.releases {
			if r.channel != "" {
				x := mk(r)
				x.Channel = r.channel
				ch[r.channel] = x
			}
		}
		doc = map[string]any{"timestamp": "2026-12-04T00:00:00Z", "channels": ch}
	case indexKnownGood:
		var vs []rel
		for _, r := range c.releases {
			vs = append(vs, mk(r))
		}
		doc = map[string]any{"timestamp": "2026-12-04T00:00:00Z", "versions": vs}
	case indexMilestones:
		ms := map[string]rel{}
		for _, r := range c.releases {
			m := strconv.Itoa(majorOf(r.version))
			if old, ok := ms[m]; !ok || compareVersions(r.version, old.Version) > 0 {
				x := mk(r)
				x.Milestone = m
				ms[m] = x
			}
		}
		doc = map[string]any{"timestamp": "2026-12-04T00:00:00Z", "milestones": ms}
	}
	b, _ := json.Marshal(doc)
	return b
}

func (c *cdn) serve(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	c.hits[r.URL.Path]++
	if rg := r.Header.Get("Range"); rg != "" {
		c.ranges = append(c.ranges, rg)
	}
	delay := c.delay
	c.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	if name, ok := strings.CutPrefix(r.URL.Path, "/cft/"); ok {
		c.mu.Lock()
		b := c.index(name)
		c.mu.Unlock()
		etag := fmt.Sprintf(`"%x"`, md5.Sum(b))
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(b)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/redirect/") {
		http.Redirect(w, r, strings.TrimPrefix(r.URL.Path, "/redirect"), http.StatusFound)
		return
	}
	c.mu.Lock()
	body, ok := c.files[r.URL.Path]
	etag := c.etags[r.URL.Path]
	cutN := c.cut[r.URL.Path]
	if cutN > 0 {
		c.cut[r.URL.Path]--
	}
	cutAt := c.cutAt[r.URL.Path]
	sendMD5, bad := c.md5, c.badMD5
	c.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("ETag", etag)
	if sendMD5 {
		sum := md5.Sum(body)
		if bad {
			sum[0] ^= 0xff
		}
		w.Header().Add("X-Goog-Hash", "crc32c=AAAAAA==")
		w.Header().Add("X-Goog-Hash", "md5="+base64.StdEncoding.EncodeToString(sum[:]))
	}
	if cutN > 0 {
		// Announce the full length, send part of it, then drop the connection.
		start := 0
		if rg := r.Header.Get("Range"); rg != "" {
			fmt.Sscanf(rg, "bytes=%d-", &start)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(body)-1, len(body)))
			w.Header().Set("Content-Length", strconv.Itoa(len(body)-start))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusOK)
		}
		end := min(start+cutAt, len(body))
		w.Write(body[start:end])
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, err := hj.Hijack()
			if err == nil {
				conn.Close()
			}
		}
		return
	}
	http.ServeContent(w, r, path.Base(r.URL.Path), time.Time{}, bytes.NewReader(body))
}

// newManager builds a Manager against the fake CDN with a fresh cache.
func newManager(t *testing.T, c *cdn, p Platform, mut ...func(*Options)) *Manager {
	t.Helper()
	o := Options{Dir: t.TempDir() + "/cache", IndexBaseURL: c.base(), Platform: p, ProgressInterval: time.Nanosecond,
		HTTPClient: c.srv.Client()}
	for _, f := range mut {
		f(&o)
	}
	m, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// canRunScripts reports whether this host can execute a #!/bin/sh script.
func canRunScripts() bool {
	if runtime.GOOS == "windows" {
		return false
	}
	_, err := os.Stat("/bin/sh")
	return err == nil
}

// writeELF writes a minimal 64-bit little-endian ELF shared object with the
// given machine, DT_NEEDED entries and DT_RUNPATH.
func writeELF(t testing.TB, file string, machine uint16, needed []string, runpath string) {
	t.Helper()
	dynstr := []byte{0}
	addStr := func(s string) uint64 {
		off := uint64(len(dynstr))
		dynstr = append(dynstr, s...)
		dynstr = append(dynstr, 0)
		return off
	}
	var dyn bytes.Buffer
	put := func(tag int64, val uint64) {
		binary.Write(&dyn, binary.LittleEndian, tag)
		binary.Write(&dyn, binary.LittleEndian, val)
	}
	for _, n := range needed {
		put(1, addStr(n)) // DT_NEEDED
	}
	if runpath != "" {
		put(29, addStr(runpath)) // DT_RUNPATH
	}
	put(0, 0)
	shstr := []byte("\x00.dynstr\x00.dynamic\x00.shstrtab\x00")
	align := func(n int) int { return (n + 7) &^ 7 }
	offDynstr := 64
	offDyn := align(offDynstr + len(dynstr))
	offShstr := offDyn + dyn.Len()
	offSh := align(offShstr + len(shstr))
	var out bytes.Buffer
	hdr := struct {
		Ident                                          [16]byte
		Type, Machine                                  uint16
		Version                                        uint32
		Entry, Phoff, Shoff                            uint64
		Flags                                          uint32
		Ehsize, Phentsize, Phnum, Shentsize, Shnum, Sh uint16
	}{Type: 3, Machine: machine, Version: 1, Shoff: uint64(offSh), Ehsize: 64, Phentsize: 56, Shentsize: 64, Shnum: 4, Sh: 3}
	copy(hdr.Ident[:], []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	binary.Write(&out, binary.LittleEndian, hdr)
	pad := func(to int) {
		for out.Len() < to {
			out.WriteByte(0)
		}
	}
	out.Write(dynstr)
	pad(offDyn)
	out.Write(dyn.Bytes())
	out.Write(shstr)
	pad(offSh)
	type sh struct {
		Name, Type             uint32
		Flags, Addr, Off, Size uint64
		Link, Info             uint32
		Addralign, Entsize     uint64
	}
	secs := []sh{
		{},
		{Name: 1, Type: 3, Off: uint64(offDynstr), Size: uint64(len(dynstr)), Addralign: 1},
		{Name: 9, Type: 6, Off: uint64(offDyn), Size: uint64(dyn.Len()), Link: 1, Addralign: 8, Entsize: 16},
		{Name: 18, Type: 3, Off: uint64(offShstr), Size: uint64(len(shstr)), Addralign: 1},
	}
	for _, s := range secs {
		binary.Write(&out, binary.LittleEndian, s)
	}
	if err := os.WriteFile(file, out.Bytes(), 0o755); err != nil {
		t.Fatal(err)
	}
}
