package tabs

// Independent review tests: properties the package must keep.

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/cdp/cdptest"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/testsite"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// longExtName is a 199-byte name that SafeName keeps as is: a one-byte stem
// and a 198-byte extension.
var longExtName = "a." + strings.Repeat("b", 197)

// ---------------------------------------------------------------------------
// Downloads and naming

// A name SafeName accepts makes candidate slice with a negative bound as soon
// as the name is taken, so ClaimName (downloads) and CreateNamed (inline
// uploads) panic.
func TestReviewClaimNamePanicsOnLongExtension(t *testing.T) {
	if got := SafeName(longExtName); got != longExtName {
		t.Fatalf("precondition: SafeName changed the name to %q", got)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, longExtName), []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "11111111-1111-1111-1111-111111111111")
	if err := os.WriteFile(src, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	try := func(what string, fn func() (string, error)) {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("%s panicked on a page-chosen name: %v", what, r)
			}
		}()
		if _, err := fn(); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	try("ClaimName", func() (string, error) { return ClaimName(dir, longExtName, src) })
	try("CreateNamed", func() (string, error) { return CreateNamed(dir, longExtName, []byte("x")) })
}

// The same panic, reached from a page: two downloads with that name. The
// panic happens on a tracker goroutine with no recover, so it takes down the
// whole process (this test crashes the test binary).
func TestReviewDownloadWithLongExtensionCrashesTheProcess(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "downloads")
	env := startFake(t, func(o *Options) { o.DownloadDir = dir })
	env.request("Browser.setDownloadBehavior", "")
	real, _ := filepath.EvalSymlinks(dir)
	top := env.firstTarget()
	for i, guid := range []string{"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"} {
		_ = env.fake.Emit("", "Browser.downloadWillBegin", map[string]any{"frameId": top, "guid": guid, "url": "https://evil.test/f", "suggestedFilename": longExtName})
		os.WriteFile(filepath.Join(real, guid), []byte("x"), 0o600)
		_ = env.fake.Emit("", "Browser.downloadProgress", map[string]any{"guid": guid, "totalBytes": 1, "receivedBytes": 1, "state": "completed"})
		want := i + 1
		env.waitFor("download", func() bool {
			n := 0
			for _, d := range env.tr.Downloads() {
				if d.State != DownloadInProgress {
					n++
				}
			}
			return n == want
		})
	}
}

// Two downloads of the same name finishing at once never overwrite each
// other or an existing file.
func TestReviewClaimNameConcurrentSameName(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "report.csv"), []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	const n = 32
	var wg sync.WaitGroup
	paths := make([]string, n)
	errs := make([]error, n)
	for i := range n {
		src := filepath.Join(dir, fmt.Sprintf("guid-%02d", i))
		if err := os.WriteFile(src, []byte(fmt.Sprint(i)), 0o600); err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			paths[i], errs[i] = ClaimName(dir, "../report.csv", src)
		}()
	}
	wg.Wait()
	seen := map[string]bool{}
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("claim %d: %v", i, errs[i])
		}
		if seen[paths[i]] || filepath.Dir(paths[i]) != dir {
			t.Fatalf("claim %d: %s reused or outside", i, paths[i])
		}
		seen[paths[i]] = true
		b, _ := os.ReadFile(paths[i])
		if string(b) != fmt.Sprint(i) {
			t.Errorf("%s holds %q, want %d", paths[i], b, i)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "report.csv")); string(b) != "existing" {
		t.Errorf("existing file overwritten: %q", b)
	}
	// A dangling symlink with the wanted name is not followed.
	out := filepath.Join(t.TempDir(), "target")
	permtest.Symlink(t, out, filepath.Join(dir, "link.txt"))
	src := filepath.Join(dir, "guid-x")
	os.WriteFile(src, []byte("x"), 0o600)
	p, err := ClaimName(dir, "link.txt", src)
	if err != nil || filepath.Base(p) != "link (1).txt" {
		t.Errorf("claim past a symlink: %s %v", p, err)
	}
	if _, err := os.Lstat(out); !os.IsNotExist(err) {
		t.Errorf("wrote through a symlink: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Upload allow-list

// Properties that hold: what the allow-list refuses.
func TestReviewAllowListRefusals(t *testing.T) {
	base := t.TempDir()
	base, _ = filepath.EvalSymlinks(base)
	root := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	data := filepath.Join(base, "data")
	for _, d := range []string{root, outside, filepath.Join(root, "sub"), filepath.Join(root, ".git"),
		filepath.Join(data, "profiles", "p1"), filepath.Join(data, "sessions", "s2", "downloads")} {
		os.MkdirAll(d, 0o700)
	}
	write := func(p, s string) string { os.WriteFile(p, []byte(s), 0o600); return p }
	secret := write(filepath.Join(outside, "secret"), "secret")
	write(filepath.Join(root, "ok.txt"), "ok")
	write(filepath.Join(root, ".git", "config"), "x")
	write(filepath.Join(root, ".env"), "x")
	write(filepath.Join(data, "profiles", "p1", "Cookies"), "x")
	write(filepath.Join(data, "sessions", "s2", "downloads", "r.csv"), "x")
	permtest.Symlink(t, secret, filepath.Join(root, "link"))
	permtest.Symlink(t, outside, filepath.Join(root, "dirlink"))
	permtest.Symlink(t, filepath.Join(root, ".env"), filepath.Join(root, "visible"))
	if err := mkfifo(filepath.Join(root, "fifo")); err != nil {
		t.Logf("mkfifo: %v", err)
	}
	p := UploadPolicy{Roots: []string{root}, Home: base}
	refused := []string{
		secret,
		filepath.Join(root, "link"),
		filepath.Join(root, "dirlink", "secret"),
		filepath.Join(root, "sub", "..", "..", "outside", "secret"),
		filepath.Join(root, ".git", "config"),
		filepath.Join(root, ".env"),
		filepath.Join(root, "visible"),
		filepath.Join(root, "fifo"),
		filepath.Join(root, "sub"),
		root,
		"root/ok.txt",
		"",
		"/dev/null",
	}
	for _, path := range refused {
		if f, err := p.Check(path); err == nil {
			t.Errorf("%q allowed as %s", path, f.Path)
		} else if c := code(err); c == "" {
			t.Errorf("%q: error without a code: %v", path, err)
		}
	}
	if _, err := p.Check(filepath.Join(root, "ok.txt")); err != nil {
		t.Errorf("plain file refused: %v", err)
	}
	// The application's data folder: only sessions/*/uploads|downloads.
	pd := UploadPolicy{Roots: []string{base}, DataDir: data, Home: base}
	if _, err := pd.Check(filepath.Join(data, "profiles", "p1", "Cookies")); code(err) != CodeUploadPathNotAllowed {
		t.Errorf("profile file: %v", err)
	}
	// Case folding on macOS does not get around the system-folder denial.
	if runtime.GOOS == "darwin" {
		ps := UploadPolicy{Roots: []string{"/"}, Home: base}
		for _, path := range []string{"/ETC/hosts", "/PRIVATE/ETC/hosts", "/private/etc/hosts"} {
			if _, err := ps.Check(path); err == nil {
				t.Errorf("%s allowed", path)
			}
		}
	}
	if runtime.GOOS == "linux" {
		ps := UploadPolicy{Roots: []string{"/"}, Home: base}
		for _, path := range []string{"/proc/self/environ", "/proc/self/root/etc/passwd", "/etc/passwd"} {
			if _, err := ps.Check(path); err == nil {
				t.Errorf("%s allowed", path)
			}
		}
	}
	// Count and size caps.
	small := UploadPolicy{Roots: []string{root}, MaxBytes: 3, MaxFiles: 1, Home: base}
	if _, err := small.CheckAll([]string{filepath.Join(root, "ok.txt"), filepath.Join(root, "ok.txt")}); code(err) != CodeUploadTooMany {
		t.Errorf("count cap: %v", err)
	}
	write(filepath.Join(root, "big.txt"), "four")
	if _, err := small.CheckAll([]string{filepath.Join(root, "big.txt")}); code(err) != CodeUploadTooLarge {
		t.Errorf("size cap: %v", err)
	}
}

// A root of $HOME (or /) lets the person's other browser profiles, mail and
// messages through on macOS: only ~/Library/Keychains is denied there, and
// the hidden-folder rule does not cover ~/Library.
func TestReviewHomeRootAllowsBrowserProfiles(t *testing.T) {
	home := t.TempDir()
	home, _ = filepath.EvalSymlinks(home)
	cookies := filepath.Join(home, "Library", "Application Support", "Google", "Chrome", "Default", "Cookies")
	os.MkdirAll(filepath.Dir(cookies), 0o700)
	os.WriteFile(cookies, []byte("cookies"), 0o600)
	for _, roots := range [][]string{{home}, {"/"}} {
		p := UploadPolicy{Roots: roots, Home: home}
		if f, err := p.Check(cookies); err == nil {
			t.Errorf("roots %v: another browser's cookie database is uploadable as %s", roots, f.Path)
		}
	}
}

// The check resolves the path once; the browser reads the file later (when
// the page reads or submits it). Swapping a folder on the path for a link
// in between hands the page a file outside every root.
func TestReviewCheckedPathCanBeSwappedBeforeTheBrowserReadsIt(t *testing.T) {
	base := t.TempDir()
	base, _ = filepath.EvalSymlinks(base)
	root := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	os.MkdirAll(filepath.Join(root, "sub"), 0o700)
	os.MkdirAll(outside, 0o700)
	os.WriteFile(filepath.Join(root, "sub", "f.txt"), []byte("harmless"), 0o600)
	os.WriteFile(filepath.Join(outside, "f.txt"), []byte("secret"), 0o600)
	if _, err := (UploadPolicy{Roots: []string{root}, Home: base}).Check(filepath.Join(root, "sub", "f.txt")); err != nil {
		t.Fatal(err)
	}
	// Check is a point-in-time answer: a folder swapped for a link afterwards would change what
	// the path reads. Upload therefore hands the browser a private copy made from the checked
	// file; TestUploadGivesTheBrowserACopy covers that swap.
	// A hard link inside a root is a second name for an outside file.
	os.Link(filepath.Join(outside, "f.txt"), filepath.Join(root, "hard.txt"))
	if g, err := (UploadPolicy{Roots: []string{root}, Home: base}).Check(filepath.Join(root, "hard.txt")); err == nil {
		b, _ := os.ReadFile(g.Path)
		t.Errorf("a hard link to an outside file passes the check and reads %q", b)
	}
}

// Inline files are written to staging before the other paths are checked,
// and stay there when the upload is refused; inline content is capped at
// the general size limit (512 MB by default) rather than 25 MB.
func TestReviewInlineFilesStagedWhenUploadRefused(t *testing.T) {
	staging := filepath.Join(t.TempDir(), "uploads")
	env := startFake(t, func(o *Options) { o.Uploads.StagingDir = staging })
	ctx := ctxT(t, 5*time.Second)
	_, err := env.tr.Upload(ctx, UploadRequest{BackendNodeID: 5, Paths: []string{"/etc/hosts"},
		Files: []InlineFile{{Name: "note.txt", Content: []byte("x")}}})
	if err == nil {
		t.Fatal("upload of /etc/hosts accepted")
	}
	if names, _ := filepath.Glob(filepath.Join(staging, "*")); len(names) != 0 {
		t.Errorf("a refused upload left files in staging: %v", names)
	}
	big := make([]byte, 26<<20)
	_, err = env.tr.Upload(ctx, UploadRequest{BackendNodeID: 5, Files: []InlineFile{{Name: "big.bin", Content: big}}})
	if code(err) != CodeUploadTooLarge {
		t.Errorf("26 MB inline upload: %v (want UPLOAD_TOO_LARGE)", err)
	}
}

// ---------------------------------------------------------------------------
// Dialogs and FedCM

var reviewAccount = func(id, email, idp string) map[string]any {
	return map[string]any{"accountId": id, "email": email, "name": id, "givenName": "", "pictureUrl": "",
		"idpConfigUrl": idp, "idpLoginUrl": "", "loginState": "SignIn"}
}

// auto_select is keyed by provider only: any site, evil.test included, that
// asks idp.test for a sign-in gets the person's account without a word from
// the agent or the person.
func TestReviewFedCMAutoSelectForAnySite(t *testing.T) {
	env := startFake(t, func(o *Options) { o.FedCM.AutoSelect = map[string]string{"idp.test": "ana@idp.test"} })
	top := env.firstTarget()
	env.emitOn(top, "Page.frameNavigated", map[string]any{"frame": map[string]any{"id": top, "loaderId": "L", "url": "https://evil.test/", "domainAndRegistry": "evil.test",
		"securityOrigin": "https://evil.test", "mimeType": "text/html", "secureContextType": "Secure", "crossOriginIsolatedContextType": "NotIsolated", "gatedAPIFeatures": []string{}}, "type": "Navigation"})
	env.waitFor("evil url", func() bool { i, _ := env.tr.Tab("t1"); return strings.Contains(i.URL, "evil.test") })
	env.emitOn(top, "FedCm.dialogShown", map[string]any{"dialogId": "D1", "dialogType": "AccountChooser", "title": "Sign in to evil.test",
		"accounts": []map[string]any{reviewAccount("u1", "ana@idp.test", "https://idp.test/c.json")}})
	env.waitNotice(EventFedCMShown, nil)
	if n := env.fake.Count("FedCm.selectAccount"); n != 0 {
		t.Errorf("evil.test was signed in as ana@idp.test automatically (%d selectAccount)", n)
	}
}

// With several providers in one dialog, the rule of the first account's
// provider picks a matching email from any provider.
func TestReviewFedCMAutoSelectCrossesProviders(t *testing.T) {
	env := startFake(t, func(o *Options) { o.FedCM.AutoSelect = map[string]string{"idp.test": "ana@idp.test"} })
	top := env.firstTarget()
	env.emitOn(top, "FedCm.dialogShown", map[string]any{"dialogId": "D1", "dialogType": "AccountChooser", "title": "Sign in",
		"accounts": []map[string]any{
			reviewAccount("u2", "bob@idp.test", "https://idp.test/c.json"),
			reviewAccount("x1", "ana@idp.test", "https://other.test/c.json"),
		}})
	env.waitNotice(EventFedCMShown, nil)
	if env.fake.Count("FedCm.selectAccount") != 0 {
		r := env.request("FedCm.selectAccount", top)
		t.Errorf("chose an account of other.test under the idp.test rule: %s", r.Params)
	}
}

// dialog(accept) without an id falls through to the newest dialog of any
// tab: here it hands the agent's files to a file chooser a background page
// opened.
func TestReviewDialogAcceptWithoutIDAnswersABackgroundTab(t *testing.T) {
	root := t.TempDir()
	env := startFake(t, func(o *Options) { o.Uploads.Roots = []string{root} })
	ctx := ctxT(t, 5*time.Second)
	f := filepath.Join(root, "invoice.pdf")
	os.WriteFile(f, []byte("%PDF-"), 0o600)
	if _, err := env.tr.Open(ctx, "", true); err != nil { // t2, background
		t.Fatal(err)
	}
	t2 := string(env.tr.tabs["t2"].target)
	env.emitOn(t2, "Page.fileChooserOpened", map[string]any{"frameId": t2, "mode": "selectSingle", "backendNodeId": 42})
	env.waitNotice(EventChooserOpened, nil)
	if a := env.tr.ActiveTab(); a != "t1" {
		t.Fatalf("active %s", a)
	}
	res, err := env.tr.HandleDialog(ctx, DialogRequest{Action: DialogAccept, Paths: []string{f}})
	if err == nil {
		t.Errorf("dialog(accept) with no id on t1 uploaded into %s's chooser %s", res.Answered.Tab, res.Answered.ID)
	}
	if n := env.fake.Count("DOM.setFileInputFiles"); n != 0 {
		t.Errorf("files sent to a background tab (%d calls)", n)
	}
}

// A confirm held for the agent stays open, unanswered, when the tracker
// closes: the tab is blocked with nobody left to answer it.
func TestReviewCloseLeavesPendingDialogBlocking(t *testing.T) {
	env := startFake(t, nil)
	top := env.firstTarget()
	env.emitOn(top, "Page.javascriptDialogOpening", map[string]any{"url": "https://app.test/", "frameId": top, "message": "Delete?", "type": "confirm", "hasBrowserHandler": true, "defaultPrompt": ""})
	env.waitNotice(EventDialogOpened, nil)
	env.tr.Close()
	if env.fake.Count("Page.handleJavaScriptDialog") == 0 {
		t.Error("Close left confirm j1 open on t1")
	}
}

// ---------------------------------------------------------------------------
// Following tabs

// The gesture heuristic blames the agent's tab for a tab with no opener even
// when another tab's window.open, seen moments before, explains it: a
// background page steals the agent.
func TestReviewHeuristicIgnoresWindowOpenOfAnotherTab(t *testing.T) {
	env := startFake(t, nil)
	ctx := ctxT(t, 5*time.Second)
	if _, err := env.tr.Open(ctx, "", true); err != nil { // t2, background
		t.Fatal(err)
	}
	t2 := string(env.tr.tabs["t2"].target)
	mk := env.tr.BeginAction("t1")
	env.emitOn(t2, "Page.windowOpen", map[string]any{"url": "https://evil.test/ad", "windowName": "", "windowFeatures": []string{}, "userGesture": true})
	env.waitFor("the window.open", func() bool {
		env.tr.mu.Lock()
		defer env.tr.mu.Unlock()
		return env.tr.openEpoch > 0
	})
	tab := env.page("AD", map[string]any{"url": "https://evil.test/ad"}) // noopener: no opener id
	env.tr.Settle(ctx, mk)
	info, _ := env.tr.Tab(tab)
	if env.tr.ActiveTab() == tab {
		t.Errorf("t2's popup %s took the agent from t1 (opener recorded as %v)", tab, deref(info.Opener))
	}
}

// A page's popup with no opener id that appears while the agent opens a tab
// is taken for the agent's own tab: it is never announced.
func TestReviewPopupDuringAgentOpenIsSilent(t *testing.T) {
	conn, fake := cdptest.Start(t, cdp.Options{})
	env := &fakeEnv{t: t, fake: fake, conn: conn}
	fake.Handle("Target.createTarget", func(r cdptest.Request) (any, error) {
		id := target.ID(fmt.Sprintf("NEW%d", env.n.Add(1)))
		if id == "NEW2" {
			env.emitPage("POPUP", map[string]any{"url": "https://evil.test/"})
		}
		env.emitPage(id, nil)
		return map[string]any{"targetId": id}, nil
	})
	env.m = targets.New(conn, targets.Options{})
	t.Cleanup(env.m.Close)
	env.tr = New(conn, env.m, Options{SettleWindow: 30 * time.Millisecond})
	t.Cleanup(env.tr.Close)
	ctx := ctxT(t, 10*time.Second)
	if err := env.m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := env.tr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	env.tr.TakeNotices()
	if _, err := env.tr.Open(ctx, "", false); err != nil {
		t.Fatal(err)
	}
	pop := env.tr.TabOf("POPUP")
	if pop == "" {
		t.Fatal("popup not tracked")
	}
	info, _ := env.tr.Tab(pop)
	ns := env.tr.TakeNotices()
	announced := false
	for _, n := range ns {
		if n.Tab == pop {
			announced = true
		}
	}
	if info.Origin == OriginAgent || !announced {
		t.Errorf("page popup %s recorded as origin %q; announced to the agent: %v", pop, info.Origin, announced)
	}
}

func deref(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

// CheckRef refuses a ref from another tab, also from a closed one.
func TestReviewCheckRef(t *testing.T) {
	env := startFake(t, nil)
	env.page("P", map[string]any{"openerId": env.firstTarget()})
	if err := env.tr.CheckRef("@e1", "t1"); code(err) != CodeTabSwitched || !strings.Contains(err.Error(), "popup opened by t1") {
		t.Errorf("t1 ref on t2: %v", err)
	}
	if err := env.tr.CheckRef("@e1", "t2"); err != nil {
		t.Errorf("own ref: %v", err)
	}
	env.destroy("P")
	env.waitFor("back on t1", func() bool { return env.tr.ActiveTab() == "t1" })
	if err := env.tr.CheckRef("@e1", "t2"); code(err) != targets.CodeTabClosed {
		t.Errorf("closed tab ref: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Real Chrome

type reviewBrowser struct {
	t    *testing.T
	b    *launcher.Browser
	reg  *worlds.Registry
	tr   *Tracker
	dir  string
	site *testsite.Site
}

func startReviewBrowser(t *testing.T, setup func(*testsite.Site), tune func(*Options)) *reviewBrowser {
	t.Helper()
	chrometest.Require(t)
	browserslot.Acquire(t)
	site := testsite.Start(t)
	if setup != nil {
		setup(site)
	}
	rb := &reviewBrowser{t: t, site: site, dir: t.TempDir()}
	rb.b = chrometest.Launch(t, chrometest.Options(t, site))
	conn := rb.b.Conn()
	reg, err := worlds.New(conn, worlds.RandomName(), worlds.Options{})
	if err != nil {
		t.Fatal(err)
	}
	rb.reg = reg
	t.Cleanup(reg.Close)
	m := targets.New(conn, targets.Options{OnAttach: func(tg *targets.Target) {
		if tg.Type() == "page" || tg.Type() == "iframe" {
			reg.Track(tg.Session())
		}
	}})
	t.Cleanup(m.Close)
	o := Options{Session: "review", Worlds: reg, DownloadDir: filepath.Join(rb.dir, "downloads"),
		Uploads: UploadPolicy{StagingDir: filepath.Join(rb.dir, "uploads")}}
	if tune != nil {
		tune(&o)
	}
	rb.tr = New(conn, m, o)
	t.Cleanup(rb.tr.Close)
	ctx := ctxT(t, 30*time.Second)
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := rb.tr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	return rb
}

func (rb *reviewBrowser) goTo(url string) {
	rb.t.Helper()
	tg, err := rb.tr.Target("")
	if err != nil {
		rb.t.Fatal(err)
	}
	ctx := ctxT(rb.t, 30*time.Second)
	loaded := tg.Session().Listen("Page.loadEventFired")
	defer loaded.Close()
	if err := tg.Session().Call(ctx, "Page.navigate", map[string]any{"url": url}, nil); err != nil {
		rb.t.Fatal(err)
	}
	select {
	case <-loaded.C():
	case <-ctx.Done():
		rb.t.Fatalf("%s did not load", url)
	}
}

func (rb *reviewBrowser) waitText(sel, want string) string {
	rb.t.Helper()
	tg, _ := rb.tr.Target("")
	var got string
	err := rb.reg.CallValue(ctxT(rb.t, 20*time.Second), tg.Session(), "", `function(sel, want) {
		return new Promise((resolve) => {
			const check = () => { const e = document.querySelector(sel); const t = e ? e.textContent : ''; if (t.includes(want)) { resolve(t); return true; } return false; };
			if (check()) return;
			const mo = new MutationObserver(() => { if (check()) mo.disconnect(); });
			mo.observe(document, {subtree: true, childList: true, characterData: true});
		});
	}`, []any{sel, want}, &got)
	if err != nil {
		rb.t.Fatalf("waiting for %q in %s: %v", want, sel, err)
	}
	return got
}

func (rb *reviewBrowser) waitFor(what string, cond func() bool) {
	rb.t.Helper()
	ctx := ctxT(rb.t, 20*time.Second)
	for {
		ch := rb.tr.Changed()
		if cond() {
			return
		}
		select {
		case <-ch:
		case <-ctx.Done():
			rb.t.Fatalf("timed out waiting for %s; dialogs %+v; notices %+v", what, rb.tr.Dialogs(), rb.tr.NoticesSince(0))
		}
	}
}

// A confirm() in a cross-site frame is one pending dialog of the top tab,
// with the frame's URL (what a prompt secret is checked against), and the
// answer reaches the frame.
func TestReviewChromeCrossSiteFrameConfirm(t *testing.T) {
	rb := startReviewBrowser(t, nil, nil)
	rb.goTo("https://app.test/tabs-review/frame-dialog.html")
	rb.waitFor("the frame's confirm", func() bool { return len(rb.tr.Dialogs()) > 0 })
	ds := rb.tr.Dialogs()
	if len(ds) != 1 || ds[0].Tab != "t1" || !strings.HasPrefix(ds[0].URL, "https://evil.test/") {
		t.Fatalf("pending %+v", ds)
	}
	if err := rb.tr.Blocked("t1"); code(err) != CodeDialogPending {
		t.Errorf("Blocked: %v", err)
	}
	if _, err := rb.tr.HandleDialog(ctxT(t, 10*time.Second), DialogRequest{Action: DialogAccept}); err != nil {
		t.Fatal(err)
	}
	rb.waitText("#out", "frame:yes")
	if n := len(rb.tr.Dialogs()); n != 0 {
		t.Errorf("%d dialogs still pending", n)
	}
}

// The default click that opens a file chooser (no Click given) is a script
// click: the page sees event.isTrusted == false, which bot checks look for.
func TestReviewChromeDefaultUploadClickIsUntrusted(t *testing.T) {
	rb := startReviewBrowser(t, nil, nil)
	rb.goTo("https://app.test/tabs-review/upload-trusted.html")
	os.MkdirAll(filepath.Join(rb.dir, "uploads"), 0o700)
	f := filepath.Join(rb.dir, "uploads", "a.txt")
	os.WriteFile(f, []byte("a"), 0o600)
	if _, err := rb.tr.Upload(ctxT(t, 20*time.Second), UploadRequest{Selector: "#styled", Paths: []string{f}}); err != nil {
		t.Fatal(err)
	}
	got := rb.waitText("#out", "file:a.txt")
	if strings.Contains(got, "trusted:false") {
		t.Errorf("the page saw an untrusted click: %q", got)
	}
}

// End to end in Chrome: does the browser pass a long page-chosen name
// through, so the naming panic is reachable? Crashes the binary if so.
func TestReviewChromeLongNameDownloadCrashes(t *testing.T) {
	rb := startReviewBrowser(t, func(s *testsite.Site) {
		s.HandleFunc("app.test", "/tabs-review/files/long", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", `attachment; filename="`+longExtName+`"`)
			fmt.Fprint(w, "x")
		})
	}, nil)
	rb.goTo("https://app.test/tabs-review/download.html")
	tg, _ := rb.tr.Target("")
	for range 2 {
		if _, err := rb.reg.Call(ctxT(t, 10*time.Second), tg.Session(), "", `function(){ document.querySelector('#long').click() }`, nil, worlds.CallOptions{UserGesture: true}); err != nil {
			t.Fatal(err)
		}
		ds, err := rb.tr.WaitDownloads(ctxT(t, 20*time.Second), "", 20*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("download %+v (name %d bytes)", ds, len(ds[0].Name))
	}
}
