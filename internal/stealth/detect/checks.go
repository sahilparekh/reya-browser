package detect

import (
	"encoding/json"
	"fmt"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/stealth"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

// checker collects checks.
type checker struct{ checks []Check }

// add records a check that fails when problems is not empty.
func (c *checker) add(group, id string, problems []string, evidence string) {
	ck := Check{ID: id, Group: group, Status: Pass, Evidence: evidence}
	if len(problems) > 0 {
		ck.Status, ck.Note = Fail, strings.Join(problems, "; ")
	}
	c.checks = append(c.checks, ck)
}

// set records a check with a given status.
func (c *checker) set(group, id string, st Status, evidence, note string) {
	c.checks = append(c.checks, Check{ID: id, Group: group, Status: st, Evidence: evidence, Note: note})
}

// ctxView is one place a page script can read the identity from.
type ctxView struct {
	name string
	v    *identityView
}

// expected is what the identity should make every context report.
type expected struct {
	ua       string // headless only; "" means the browser's own
	brands   []brand
	platform string // userAgentData.platform
	tz       string
	locale   string // navigator.language
	langs    []string
	intl     string // Intl default locale
}

func (h *Harness) expected() expected {
	p := h.persona
	e := expected{tz: p.Timezone, locale: p.Locale}
	if p.AcceptLanguage != "" {
		e.langs = strings.Split(p.AcceptLanguage, ",")
	}
	if p.Locale != "" {
		e.intl = stealth.ChromeUILocale(p.Locale)
	}
	if ua, ok := h.id.UserAgent(); ok {
		e.ua = ua.String
		for _, b := range ua.Metadata.Brands {
			e.brands = append(e.brands, brand{Brand: b.Brand, Version: b.Version})
		}
		e.platform = ua.Metadata.Platform
	}
	return e
}

// evaluate turns what a run saw into checks.
func (h *Harness) evaluate(obs *observation) *Report {
	rep := h.newReport()
	c := &checker{}
	r := &obs.result
	exp := h.expected()

	// The contexts that carry the full identity.
	ctxs := []ctxView{{"page", &r.Page}, {"worker", &r.Worker}, {"shared worker", &r.Shared}, {"service worker", &r.SW}}
	for _, f := range []*frameMessage{r.SameFrame, r.CrossFrame} {
		if f != nil && f.Data != nil {
			ctxs = append(ctxs, ctxView{f.Tag + "-site frame", f.Data})
		}
	}
	for _, via := range []string{"open", "link"} {
		if p := obs.popups[via]; p != nil && p.Data != nil {
			ctxs = append(ctxs, ctxView{"popup(" + via + ")", p.Data})
		}
	}

	h.probeChecks(c, obs)
	h.automationChecks(c, obs)
	h.identityChecks(c, obs, ctxs, exp)
	h.environmentChecks(c, obs)
	if obs.inputRan {
		inputChecks(c, obs)
	}
	if obs.popupsRan {
		popupChecks(c, obs)
	}
	rep.Checks = c.checks
	return rep
}

// probeChecks fail when a probe did not report, so a broken fixture never
// passes for a clean browser.
func (h *Harness) probeChecks(c *checker, obs *observation) {
	r := &obs.result
	var p []string
	p = append(p, r.Errors...)
	for _, x := range []struct {
		name string
		err  string
	}{{"page", r.Page.Error}, {"worker", r.Worker.Error}, {"shared worker", r.Shared.Error}, {"service worker", r.SW.Error},
		{"environment", r.Env.Error}, {"notification", r.Notification.Error}, {"ipc", r.IPC.Error}} {
		if x.err != "" {
			p = append(p, x.name+": "+x.err)
		}
	}
	for _, f := range []struct {
		name string
		m    *frameMessage
	}{{"same-site frame", r.SameFrame}, {"cross-site frame", r.CrossFrame}} {
		switch {
		case f.m == nil:
			p = append(p, f.name+" did not report")
		case f.m.Error != "" || f.m.Data == nil:
			p = append(p, f.name+": "+f.m.Error)
		}
	}
	c.add("probe", "probe.complete", p, orNone(p, "the page, 3 workers and 2 frames reported"))
	c.add("probe", "probe.launch-flags", h.launchFlagProblems(), "the browser was started through the product's flag builder")
	c.targetInit(obs.initFails)
}

// targetInit checks that no target ran before its init hooks finished. A
// hook failure on a target the product then kept from running (closed, or
// left paused) is the fail-closed outcome, and a late reply to the resume,
// which is sent only once every hook finished (or, on a target whose
// replies are held until it runs, sent its calls), does not mean the target
// ran unprepared: both are listed but pass. Any other failure fails.
func (c *checker) targetInit(fails []initFailure) {
	withheld := map[string]bool{}
	for _, f := range fails {
		if f.hook == targets.HookWithheld {
			withheld[f.target] = true
		}
	}
	var bad, safe []string
	for _, f := range fails {
		if f.hook == "resume" || withheld[f.target] {
			safe = append(safe, f.text)
		} else {
			bad = append(bad, f.text)
		}
	}
	switch {
	case len(bad) > 0:
		c.add("probe", "probe.target-init", []string{"a target's init hooks failed and it was run anyway, so it may have run unprepared"}, strings.Join(append(bad, safe...), " | "))
	case len(safe) > 0:
		c.add("probe", "probe.target-init", nil, fmt.Sprintf("no target ran unprepared; %d withheld, failures: %s", len(withheld), strings.Join(safe, " | ")))
	default:
		c.add("probe", "probe.target-init", nil, "every target's init hooks succeeded")
	}
}

// launchFlagProblems checks that the browser's command line carries the
// features every product launch turns off, so the probes measure the
// product's browser and not a differently started one.
func (h *Harness) launchFlagProblems() []string {
	var off []string
	for _, a := range h.b.Args() {
		if v, ok := strings.CutPrefix(a, "--disable-features="); ok {
			off = append(off, strings.Split(v, ",")...)
		}
	}
	var p []string
	for _, f := range browser.DisabledFeatures {
		if !slices.Contains(off, f) {
			p = append(p, fmt.Sprintf("the browser was started without --disable-features=%s", f))
		}
	}
	return p
}

// automationNames are words automation tools put in stack traces.
var automationNames = regexp.MustCompile(`(?i)pptr:|__puppeteer|puppeteer_evaluation|__playwright|utilityscript|playwright|selenium|webdriver|chromedriver`)

func (h *Harness) automationChecks(c *checker, obs *observation) {
	r, live := &obs.result, &obs.live

	// navigator.webdriver.
	var p []string
	ev := []string{}
	wd := func(name string, v *bool, mustExist bool) {
		switch {
		case v == nil && mustExist:
			p = append(p, name+" has no navigator.webdriver")
			ev = append(ev, name+"=undefined")
		case v == nil:
			ev = append(ev, name+"=undefined")
		default:
			ev = append(ev, name+"="+strconv.FormatBool(*v))
			if *v {
				p = append(p, name+" reports navigator.webdriver true")
			}
		}
	}
	wd("early", live.Early.Webdriver, true)
	wd("page", r.Page.Webdriver, true)
	wd("blank frame", r.BlankFrame.Webdriver, true)
	for _, f := range []*frameMessage{r.SameFrame, r.CrossFrame} {
		if f != nil && f.Data != nil {
			wd(f.Tag+"-site frame", f.Data.Webdriver, true)
		}
	}
	// Workers have no webdriver property; it must not be true there.
	wd("worker", r.Worker.Webdriver, false)
	wd("shared worker", r.Shared.Webdriver, false)
	wd("service worker", r.SW.Webdriver, false)
	for _, via := range []string{"open", "link"} {
		if pp := obs.popups[via]; pp != nil {
			wd("popup("+via+")", pp.First.Webdriver, true)
		}
	}
	if !r.Env.WebdriverOnProto {
		p = append(p, "navigator.webdriver is not the native prototype getter")
	}
	c.add("automation", "automation.webdriver", p, strings.Join(ev, " "))

	// Known globals and attributes, and binding-shaped functions.
	type mk struct {
		name string
		m    *markers
	}
	all := []mk{{"page at start", &live.EarlyMarkers}, {"page", &live.Markers}, {"page result", &r.Markers}}
	for _, f := range []*frameMessage{r.SameFrame, r.CrossFrame} {
		if f != nil && f.Data != nil && f.Data.Markers != nil {
			all = append(all, mk{f.Tag + "-site frame", f.Data.Markers})
		}
	}
	for _, via := range []string{"open", "link"} {
		if pp := obs.popups[via]; pp != nil && pp.Markers != nil {
			all = append(all, mk{"popup(" + via + ")", pp.Markers})
		}
	}
	var gp, bp []string
	for _, x := range all {
		if n := slices.Concat(x.m.Globals, x.m.DocProps, x.m.RootAttrs); len(n) > 0 {
			gp = append(gp, fmt.Sprintf("%s: %v", x.name, n))
		}
		if len(x.m.Bindings) > 0 {
			bp = append(bp, fmt.Sprintf("%s: %v", x.name, x.m.Bindings))
		}
		if x.m.Error != "" {
			gp = append(gp, x.name+": "+x.m.Error)
		}
	}
	c.add("automation", "automation.globals", gp, orNone(gp, fmt.Sprintf("no automation names in %d windows", len(all))))
	c.add("automation", "automation.binding-globals", bp, orNone(bp, "no empty-named native functions on any window"))

	var ap []string
	if len(live.Added) > 0 {
		ap = append(ap, fmt.Sprintf("globals appeared after the page started: %v", live.Added))
	}
	c.add("automation", "automation.global-pollution", ap, fmt.Sprintf("added %v", live.Added))

	// Console serialization (the Runtime domain).
	rt := live.RT
	ev2 := fmt.Sprintf("%d checks, %d positive; last %s", rt.Checks, rt.Hits, rtString(rt.Last))
	var rp []string
	switch {
	case rt.Checks == 0:
		rp = append(rp, "the check never ran")
	case rt.Hits > 0:
		rp = append(rp, "console arguments were serialized for a protocol client (first: "+rtString(rt.First)+")")
	}
	c.add("automation", "automation.runtime-enable", rp, ev2)

	// Main-world execution.
	var mp []string
	if len(live.Hooked) == 0 {
		mp = append(mp, "the page's hooks were not installed")
	}
	if len(live.HookCalls) > 0 {
		mp = append(mp, fmt.Sprintf("a script that is not the page's called %v in the page's world", live.HookCalls))
	}
	c.add("automation", "automation.main-world-execution", mp, fmt.Sprintf("%d functions watched, calls %v", len(live.Hooked), live.HookCalls))

	// Script names in stack traces.
	var sp []string
	for _, s := range live.Stacks {
		sp = append(sp, foreignFrames(s)...)
	}
	c.add("automation", "automation.source-url", sp, fmt.Sprintf("%d stacks captured from foreign calls; foreign script names %v", len(live.Stacks), sp))

	// The isolated world's name.
	blob, _ := json.Marshal([]any{obs.result, obs.live, obs.events, obs.extra, obs.popups})
	var wp []string
	if obs.world != "" && strings.Contains(strings.ToLower(string(blob)), strings.ToLower(obs.world)) {
		wp = append(wp, "the isolated world's name is visible to the page")
	}
	c.add("automation", "automation.isolated-world-name", wp, fmt.Sprintf("searched %d bytes the page could see", len(blob)))

	// Content-Security-Policy in force.
	var cp []string
	if r.CSP.EvalAllowed {
		cp = append(cp, "eval ran although the page's policy forbids it (policy bypassed)")
	}
	if r.CSP.Error == "" && !r.CSP.EvalAllowed {
		cp = append(cp, "the policy check did not run")
	}
	c.add("automation", "automation.csp-bypass", cp, fmt.Sprintf("eval allowed %v (%s)", r.CSP.EvalAllowed, r.CSP.Error))

	// The document came from the network stack.
	var dp []string
	if r.Navigation.Missing || r.Navigation.NextHopProtocol == "" {
		dp = append(dp, "the document has no network protocol (served by the automation, not loaded)")
	}
	c.add("automation", "automation.document-interception", dp, fmt.Sprintf("nextHopProtocol %q", r.Navigation.NextHopProtocol))

	var pp []string
	if !r.PopupBlocking.Blocked {
		pp = append(pp, "a popup without a user gesture opened (popup blocking is off)")
	}
	c.add("automation", "automation.popup-blocking", pp, fmt.Sprintf("blocked %v", r.PopupBlocking.Blocked))

	var ip []string
	switch {
	case r.IPC.Last == "":
		ip = append(ip, "the check did not run")
	case r.IPC.Last == "?n=299" && r.IPC.Threw == 0:
		ip = append(ip, "all 300 history updates went through (flooding protection is off)")
	}
	c.add("automation", "automation.ipc-flooding-protection", ip, fmt.Sprintf("last %q, threw %d", r.IPC.Last, r.IPC.Threw))

	var tp []string
	switch {
	case r.Partition == nil:
		tp = append(tp, "the framed page did not report")
	case r.Partition.Error != "":
		tp = append(tp, r.Partition.Error)
	case r.Partition.Seen != nil && *r.Partition.Seen == r.PartitionToken:
		tp = append(tp, "a frame below another site saw the top-level page's storage (partitioning is off)")
	}
	seen := "nothing"
	if r.Partition != nil && r.Partition.Seen != nil {
		seen = strconv.Quote(*r.Partition.Seen)
	}
	c.add("automation", "automation.storage-partitioning", tp, "framed page saw "+seen)

	var np []string
	if len(r.Env.Native.NonNative) > 0 {
		np = append(np, fmt.Sprintf("not native: %v", r.Env.Native.NonNative))
	}
	if len(r.Env.NavigatorOwn) > 0 {
		np = append(np, fmt.Sprintf("navigator has own properties %v", r.Env.NavigatorOwn))
	}
	c.add("automation", "automation.native-functions", np, orNone(np, "15 natives intact, navigator has no own properties"))
}

func rtString(r *rtResult) string {
	if r == nil {
		return "none"
	}
	return fmt.Sprintf("{stack getter %d, name reads %d, prepareStackTrace %d}", r.StackGetter, r.NameReads, r.Prepare)
}

// probeOrigins are the only script origins the probe pages load.
var probeOrigins = []string{"https://" + ProbeHost + "/", "https://" + OtherHost + "/"}

var lineCol = regexp.MustCompile(`(:\d+)+$`)

// foreignFrames returns the stack frames of s that name a script other than
// the probe's own (an anonymous evaluation is not named and is fine here;
// the main-world check counts it).
func foreignFrames(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n")[1:] {
		line = strings.TrimSpace(line)
		at, ok := strings.CutPrefix(line, "at ")
		if !ok {
			continue
		}
		loc := at
		if i := strings.LastIndex(at, "("); i >= 0 && strings.HasSuffix(at, ")") {
			loc = at[i+1 : len(at)-1]
		}
		loc = lineCol.ReplaceAllString(loc, "")
		switch {
		case automationNames.MatchString(at):
			out = append(out, line)
		case loc == "<anonymous>" || loc == "native" || loc == "":
		case slices.ContainsFunc(probeOrigins, func(o string) bool { return strings.HasPrefix(loc, o) }):
		default:
			out = append(out, line)
		}
	}
	return out
}

func orNone(problems []string, ok string) string {
	if len(problems) == 0 {
		return ok
	}
	return strings.Join(problems, "; ")
}

// osToken maps userAgentData.platform to the word the user agent string
// carries and the navigator.platform values that go with it.
var osTokens = map[string]struct {
	ua        string
	platforms []string
}{
	"macOS":   {"Macintosh", []string{"MacIntel"}},
	"Windows": {"Windows", []string{"Win32"}},
	"Linux":   {"Linux", []string{"Linux x86_64", "Linux aarch64", "Linux armv8l", "Linux armv7l", "Linux i686"}},
}

var chromeMajor = regexp.MustCompile(`Chrome/(\d+)\.`)

func (h *Harness) identityChecks(c *checker, obs *observation, ctxs []ctxView, exp expected) {
	r, live := &obs.result, &obs.live
	pg := &r.Page

	// Headless marker anywhere.
	var hp []string
	look := func(where, s string) {
		if !stealth.HeadlessFree(s) {
			hp = append(hp, fmt.Sprintf("%s: %q", where, s))
		}
	}
	for _, x := range ctxs {
		look(x.name+" userAgent", x.v.UA)
		for _, b := range x.v.Brands {
			look(x.name+" brand", b.Brand)
		}
		if x.v.High != nil {
			for _, b := range x.v.High.FullVersionList {
				look(x.name+" full version list", b.Brand)
			}
		}
		for k, v := range x.v.Headers {
			look(x.name+" "+k, v)
		}
		for k, v := range x.v.Nav {
			look(x.name+" document "+k, v)
		}
	}
	for k, v := range r.Nav {
		look("page document "+k, v)
	}
	look("page at start", live.Early.UA)
	for _, b := range live.Early.Brands {
		look("page at start brand", b)
	}
	look("blank frame", r.BlankFrame.UA)
	c.add("identity", "identity.headless-marker", hp, orNone(hp, fmt.Sprintf("no headless marker in %d contexts and their requests", len(ctxs))))

	// One user agent everywhere, the expected one in headless.
	var up []string
	want := pg.UA
	if exp.ua != "" && pg.UA != exp.ua {
		up = append(up, fmt.Sprintf("page user agent %q, the identity sets %q", pg.UA, exp.ua))
	}
	others := []struct{ name, ua string }{{"page at start", live.Early.UA}, {"blank frame", r.BlankFrame.UA}}
	for _, x := range ctxs {
		others = append(others, struct{ name, ua string }{x.name, x.v.UA})
	}
	for _, x := range others {
		if x.ua != want {
			up = append(up, fmt.Sprintf("%s user agent %q differs from the page's", x.name, x.ua))
		}
	}
	c.add("identity", "identity.user-agent", up, fmt.Sprintf("%q in %d contexts", want, len(others)+1))

	// Client hints.
	var cp []string
	if len(pg.Brands) == 0 {
		cp = append(cp, "the page has no userAgentData brands")
	}
	if exp.brands != nil && !slices.Equal(pg.Brands, exp.brands) {
		cp = append(cp, fmt.Sprintf("page brands %v, the identity sets %v", pg.Brands, exp.brands))
	}
	if exp.platform != "" && pg.UAPlatform != exp.platform {
		cp = append(cp, fmt.Sprintf("page userAgentData.platform %q, want %q", pg.UAPlatform, exp.platform))
	}
	hi := pg.High
	switch {
	case hi == nil:
		cp = append(cp, "no high-entropy client hints ("+pg.HighError+")")
	case hi.UAFullVersion == "" || hi.Architecture == "" || hi.Bitness == "" || len(hi.FullVersionList) == 0:
		// platformVersion is judged by identity.platform-version: it is
		// empty on Linux in every real browser.
		cp = append(cp, fmt.Sprintf("high-entropy client hints are empty: %+v", *hi))
	}
	for _, x := range ctxs[1:] {
		if !slices.Equal(x.v.Brands, pg.Brands) {
			cp = append(cp, fmt.Sprintf("%s brands %v differ from the page's", x.name, x.v.Brands))
		}
		if x.v.UAPlatform != pg.UAPlatform || x.v.Mobile != pg.Mobile {
			cp = append(cp, fmt.Sprintf("%s userAgentData platform %q mobile %v differ from the page's", x.name, x.v.UAPlatform, x.v.Mobile))
		}
		if hi != nil && x.v.High != nil && (x.v.High.UAFullVersion != hi.UAFullVersion || x.v.High.PlatformVersion != hi.PlatformVersion ||
			x.v.High.Architecture != hi.Architecture || !slices.Equal(x.v.High.FullVersionList, hi.FullVersionList)) {
			cp = append(cp, fmt.Sprintf("%s high-entropy hints %+v differ from the page's", x.name, *x.v.High))
		}
	}
	if !slices.Equal(r.BlankFrame.Brands, pg.Brands) {
		cp = append(cp, fmt.Sprintf("blank frame brands %v differ from the page's", r.BlankFrame.Brands))
	}
	if m := chromeMajor.FindStringSubmatch(pg.UA); m != nil {
		for _, b := range pg.Brands {
			if b.Brand == "Chromium" && b.Version != m[1] {
				cp = append(cp, fmt.Sprintf("user agent says Chrome %s, the Chromium brand %s", m[1], b.Version))
			}
		}
	}
	if pg.Mobile {
		cp = append(cp, "a desktop browser reports mobile")
	}
	c.add("identity", "identity.client-hints", cp, fmt.Sprintf("brands %s, platform %q, full version %s", brandList(pg.Brands), pg.UAPlatform, fullVersion(hi)))

	// Request headers agree with what scripts read.
	var rp []string
	hdr := func(where string, hd map[string]string, v *identityView, needCH bool) {
		if hd == nil {
			rp = append(rp, where+": no headers echoed ("+v.FetchError+")")
			return
		}
		if hd["User-Agent"] != v.UA {
			rp = append(rp, fmt.Sprintf("%s User-Agent %q differs from navigator.userAgent", where, hd["User-Agent"]))
		}
		if al := hd["Accept-Language"]; len(v.Languages) > 0 && !strings.HasPrefix(al, v.Languages[0]) {
			rp = append(rp, fmt.Sprintf("%s Accept-Language %q does not start with %s", where, al, v.Languages[0]))
		}
		ch := hd["Sec-Ch-Ua"]
		if ch == "" && !needCH {
			// Workers' own requests carry no client hints in Chrome.
			return
		}
		if want := stealth.SecCHUA(toBV(v.Brands)); ch != want {
			rp = append(rp, fmt.Sprintf("%s Sec-CH-UA %q, the brands say %q", where, ch, want))
		}
		if hd["Sec-Ch-Ua-Mobile"] != "?0" && !v.Mobile {
			rp = append(rp, fmt.Sprintf("%s Sec-CH-UA-Mobile %q", where, hd["Sec-Ch-Ua-Mobile"]))
		}
		if hd["Sec-Ch-Ua-Platform"] != strconv.Quote(v.UAPlatform) {
			rp = append(rp, fmt.Sprintf("%s Sec-CH-UA-Platform %q, userAgentData says %q", where, hd["Sec-Ch-Ua-Platform"], v.UAPlatform))
		}
		if pv, ok := hd["Sec-Ch-Ua-Platform-Version"]; ok && pv != "" && v.High != nil && pv != strconv.Quote(v.High.PlatformVersion) {
			rp = append(rp, fmt.Sprintf("%s Sec-CH-UA-Platform-Version %s, userAgentData says %q", where, pv, v.High.PlatformVersion))
		}
	}
	hdr("page document", r.Nav, pg, true)
	for _, x := range ctxs {
		worker := strings.Contains(x.name, "worker")
		hdr(x.name+" fetch", x.v.Headers, x.v, !worker)
		if x.v.Nav != nil {
			hdr(x.name+" document", x.v.Nav, x.v, true)
		}
	}
	platformVersionCheck(c, r.Nav, ctxs)
	c.add("identity", "identity.request-headers", rp, orNone(rp, fmt.Sprintf("document and fetch headers agree in %d contexts", len(ctxs))))

	// Platform.
	var pp []string
	tok, ok := osTokens[pg.UAPlatform]
	switch {
	case !ok:
		pp = append(pp, fmt.Sprintf("unknown userAgentData.platform %q", pg.UAPlatform))
	default:
		if !strings.Contains(pg.UA, tok.ua) {
			pp = append(pp, fmt.Sprintf("user agent does not say %s", tok.ua))
		}
		if !slices.Contains(tok.platforms, pg.Platform) {
			pp = append(pp, fmt.Sprintf("navigator.platform %q does not go with %s", pg.Platform, pg.UAPlatform))
		}
	}
	for _, x := range ctxs[1:] {
		if x.v.Platform != pg.Platform {
			pp = append(pp, fmt.Sprintf("%s navigator.platform %q differs from the page's", x.name, x.v.Platform))
		}
	}
	c.add("identity", "identity.platform", pp, fmt.Sprintf("navigator.platform %q, userAgentData %q", pg.Platform, pg.UAPlatform))

	// Languages.
	var lp []string
	if len(pg.Languages) == 0 || pg.Language != pg.Languages[0] {
		lp = append(lp, fmt.Sprintf("navigator.language %q is not the first of %v", pg.Language, pg.Languages))
	}
	if exp.locale != "" && pg.Language != exp.locale {
		lp = append(lp, fmt.Sprintf("navigator.language %q, the persona's %q", pg.Language, exp.locale))
	}
	if exp.langs != nil && !slices.Equal(pg.Languages, exp.langs) {
		lp = append(lp, fmt.Sprintf("navigator.languages %v, the persona's %v", pg.Languages, exp.langs))
	}
	for _, x := range ctxs[1:] {
		if x.v.Language != pg.Language || !slices.Equal(x.v.Languages, pg.Languages) {
			lp = append(lp, fmt.Sprintf("%s languages %q %v differ from the page's", x.name, x.v.Language, x.v.Languages))
		}
	}
	if !slices.Equal(r.BlankFrame.Languages, pg.Languages) {
		lp = append(lp, fmt.Sprintf("blank frame languages %v differ", r.BlankFrame.Languages))
	}
	c.add("identity", "identity.languages", lp, fmt.Sprintf("%q %v, Accept-Language %q", pg.Language, pg.Languages, r.Nav["Accept-Language"]))

	// Intl's default locale.
	var ip, known []string
	if exp.intl != "" && pg.Locale != exp.intl {
		ip = append(ip, fmt.Sprintf("page Intl locale %q, the persona's interface locale %q", pg.Locale, exp.intl))
	}
	if pg.NumberLocale != pg.Locale {
		ip = append(ip, fmt.Sprintf("page number locale %q differs from its date locale %q", pg.NumberLocale, pg.Locale))
	}
	for _, x := range ctxs[1:] {
		if x.v.Locale == pg.Locale && x.v.NumberLocale == pg.NumberLocale {
			continue
		}
		msg := fmt.Sprintf("%s Intl locale %q/%q differs from the page's %q", x.name, x.v.Locale, x.v.NumberLocale, pg.Locale)
		// A headless macOS browser sets the locale per renderer process;
		// a worker in a process of its own keeps the browser's.
		if h.opts.Headless && runtime.GOOS == "darwin" && (x.name == "shared worker" || x.name == "service worker") {
			known = append(known, msg)
			continue
		}
		ip = append(ip, msg)
	}
	switch {
	case len(ip) > 0:
		c.add("identity", "identity.intl-locale", ip, fmt.Sprintf("page %q", pg.Locale))
	case len(known) > 0:
		c.set("identity", "identity.intl-locale", Known, strings.Join(known, "; "),
			"headless macOS sets the locale per renderer process; workers in a process of their own keep the browser's")
	default:
		c.add("identity", "identity.intl-locale", nil, fmt.Sprintf("%q in %d contexts", pg.Locale, len(ctxs)))
	}

	// Time zone.
	var zp []string
	if exp.tz != "" && pg.TZ != exp.tz {
		zp = append(zp, fmt.Sprintf("page time zone %q, the persona's %q", pg.TZ, exp.tz))
	}
	for _, x := range ctxs {
		if x.v.TZ != pg.TZ {
			zp = append(zp, fmt.Sprintf("%s time zone %q differs from the page's %q", x.name, x.v.TZ, pg.TZ))
		}
		if x.v.IntlOffsetJan == nil || x.v.IntlOffsetJul == nil || *x.v.IntlOffsetJan != x.v.OffsetJan || *x.v.IntlOffsetJul != x.v.OffsetJul {
			zp = append(zp, fmt.Sprintf("%s getTimezoneOffset %d/%d disagrees with its zone's rules %v/%v",
				x.name, x.v.OffsetJan, x.v.OffsetJul, intOrNil(x.v.IntlOffsetJan), intOrNil(x.v.IntlOffsetJul)))
		}
	}
	c.add("identity", "identity.timezone", zp, fmt.Sprintf("%q, offsets %d/%d", pg.TZ, pg.OffsetJan, pg.OffsetJul))

	// Hardware values.
	var wp []string
	for _, x := range ctxs[1:] {
		if x.v.HardwareConcurrency != pg.HardwareConcurrency || x.v.DeviceMemory != pg.DeviceMemory {
			wp = append(wp, fmt.Sprintf("%s cores %d memory %g differ from the page's", x.name, x.v.HardwareConcurrency, x.v.DeviceMemory))
		}
	}
	if pg.HardwareConcurrency < 1 {
		wp = append(wp, "no hardwareConcurrency")
	}
	c.add("identity", "identity.hardware", wp, fmt.Sprintf("cores %d, memory %g GB", pg.HardwareConcurrency, pg.DeviceMemory))
}

func toBV(l []brand) []stealth.BrandVersion {
	out := make([]stealth.BrandVersion, len(l))
	for i, b := range l {
		out[i] = stealth.BrandVersion{Brand: b.Brand, Version: b.Version}
	}
	return out
}

func brandList(l []brand) string {
	parts := make([]string, len(l))
	for i, b := range l {
		parts[i] = b.Brand + "/" + b.Version
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func fullVersion(h *highEntropy) string {
	if h == nil {
		return "none"
	}
	return strconv.Quote(h.UAFullVersion)
}

func intOrNil(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

// Common automation defaults: a viewport of exactly these sizes is a hint.
var automationViewports = [][2]int{{800, 600}, {1280, 720}}

func (h *Harness) environmentChecks(c *checker, obs *observation) {
	r := &obs.result
	env := &r.Env
	headless := h.opts.Headless

	var pp []string
	pl := env.Plugins
	if pl.Length < 5 || pl.MimeTypes < 2 || !pl.PDFViewerEnabled || pl.PluginArray != "[object PluginArray]" {
		pp = append(pp, "an ordinary Chrome has 5 PDF plugins, 2 MIME types and its PDF viewer enabled")
	}
	c.add("environment", "environment.plugins", pp, fmt.Sprintf("plugins %d, mimeTypes %d, pdfViewerEnabled %v", pl.Length, pl.MimeTypes, pl.PDFViewerEnabled))

	var cp []string
	ch := env.Chrome
	if ch.Type != "object" || ch.App != "object" || ch.CSI != "function" || ch.LoadTimes != "function" {
		cp = append(cp, "window.chrome lacks what an ordinary Chrome has (app, csi, loadTimes)")
	}
	if r.BlankFrame.Chrome != "object" {
		cp = append(cp, "a frame's window.chrome is "+r.BlankFrame.Chrome)
	}
	for _, f := range []*frameMessage{r.SameFrame, r.CrossFrame} {
		if f != nil && f.Data != nil && f.Data.Chrome != "object" {
			cp = append(cp, f.Tag+"-site frame's window.chrome is "+f.Data.Chrome)
		}
	}
	c.add("environment", "environment.chrome-object", cp, fmt.Sprintf("%s keys %v", ch.Type, ch.Keys))

	var np []string
	n := r.Notification
	want := map[string]string{"default": "prompt", "denied": "denied", "granted": "granted"}[n.Permission]
	if n.Missing || want == "" || n.State != want {
		np = append(np, fmt.Sprintf("Notification.permission %q but permissions.query says %q", n.Permission, n.State))
	}
	c.add("environment", "environment.notification-permission", np, fmt.Sprintf("%q / %q", n.Permission, n.State))

	// The window-geometry phase's new tabs and popups count towards
	// environment.window-size.
	var wsp []string
	var wsev string
	if w := obs.windows; w != nil && w.ran {
		wsp, wsev = windowChecks(c, w)
		wsev = "; " + wsev
	}

	var sp []string
	sc, win := env.Screen, env.Window
	if sc == nil || win == nil {
		c.add("environment", "environment.screen", []string{"no screen reported"}, "")
		c.add("environment", "environment.window-size", append([]string{"no window reported"}, wsp...), wsev)
	} else {
		if sc.Width == 800 && sc.Height == 600 {
			sp = append(sp, "an 800x600 screen (a headless default)")
		}
		if sc.AvailWidth > sc.Width || sc.AvailHeight > sc.Height || sc.AvailLeft+sc.AvailWidth > sc.Width || sc.AvailTop+sc.AvailHeight > sc.Height {
			sp = append(sp, "the available area is larger than the screen")
		}
		if !slices.Contains([]int{24, 30, 48}, sc.ColorDepth) {
			sp = append(sp, fmt.Sprintf("colour depth %d", sc.ColorDepth))
		}
		if !env.Media.DeviceWidth || !env.Media.DeviceHeight {
			sp = append(sp, "CSS device-width/height disagree with screen")
		}
		if headless {
			ws := h.id.HeadlessScreen()
			if sc.Width != ws.Width || sc.Height != ws.Height || sc.AvailWidth != ws.AvailWidth || sc.AvailHeight != ws.AvailHeight ||
				sc.ColorDepth != ws.ColorDepth || win.DPR != ws.DPR {
				sp = append(sp, fmt.Sprintf("screen is not the persona's %dx%d avail %dx%d depth %d dpr %g", ws.Width, ws.Height,
					ws.AvailWidth, ws.AvailHeight, ws.ColorDepth, ws.DPR))
			}
		}
		c.add("environment", "environment.screen", sp, fmt.Sprintf("%dx%d avail %dx%d at %d,%d depth %d dpr %g", sc.Width, sc.Height,
			sc.AvailWidth, sc.AvailHeight, sc.AvailLeft, sc.AvailTop, sc.ColorDepth, win.DPR))

		var wp []string
		for _, v := range automationViewports {
			if win.InnerWidth == v[0] && win.InnerHeight == v[1] {
				wp = append(wp, fmt.Sprintf("a %dx%d viewport (an automation default)", v[0], v[1]))
			}
		}
		if win.OuterWidth <= 0 || win.OuterHeight <= 0 {
			wp = append(wp, "the window has no outer size")
		}
		if win.InnerWidth > win.OuterWidth || win.InnerHeight > win.OuterHeight {
			wp = append(wp, "the viewport is larger than the window")
		}
		if win.OuterWidth > sc.Width || win.OuterHeight > sc.Height {
			wp = append(wp, "the window is larger than the screen")
		}
		for _, via := range []string{"open", "link"} {
			if pp := obs.popups[via]; pp != nil && len(pp.First.Win) == 6 && (pp.First.Win[0] <= 0 || pp.First.Win[1] <= 0) {
				wp = append(wp, fmt.Sprintf("the %s tab's window had no outer size at its first script (%v)", via, pp.First.Win))
			}
		}
		wp = append(wp, wsp...)
		c.add("environment", "environment.window-size", wp, fmt.Sprintf("inner %dx%d outer %dx%d at %d,%d (later %v)%s", win.InnerWidth, win.InnerHeight,
			win.OuterWidth, win.OuterHeight, win.ScreenX, win.ScreenY, obs.live.Win, wsev))

		// The steady state, read after the page settled (the load-time
		// values are judged by environment.window-size).
		ow, oh, iw, ih := win.OuterWidth, win.OuterHeight, win.InnerWidth, win.InnerHeight
		if l := obs.live.Win; len(l) == 6 {
			ow, oh, iw, ih = l[0], l[1], l[4], l[5]
		}
		ev := fmt.Sprintf("outer-inner %dx%d", ow-iw, oh-ih)
		switch {
		case oh > ih && ow >= iw:
			c.set("environment", "environment.window-frame", Pass, ev, "")
		case headless:
			c.set("environment", "environment.window-frame", Known, ev, "a headless window has no browser frame: outer size equals the viewport")
		default:
			c.set("environment", "environment.window-frame", Fail, ev, "a visible window has no room for the browser's toolbar")
		}
	}

	h.geometryChecks(c, obs)

	gl := env.WebGL
	ev := fmt.Sprintf("%v %q %q", gl.Available, gl.Vendor, gl.Renderer)
	soft := regexp.MustCompile(`(?i)swiftshader|llvmpipe|software`)
	switch {
	case gl.Available && gl.Renderer != "" && !soft.MatchString(gl.Renderer+gl.Vendor):
		c.set("environment", "environment.webgl", Pass, ev, "")
	case headless || h.opts.SoftwareGL:
		c.set("environment", "environment.webgl", Known, ev, "no GPU in this mode or on this machine: WebGL is missing or software-rendered")
	default:
		c.set("environment", "environment.webgl", Fail, ev, "WebGL is missing or software-rendered on a machine with a GPU")
	}

	m := env.Media
	ev = fmt.Sprintf("pointer fine %v, any fine %v, none %v, hover %v", m.PointerFine, m.AnyPointerFine, m.PointerNone, m.Hover)
	switch {
	case m.PointerFine && m.Hover && !m.PointerNone:
		c.set("environment", "environment.pointer", Pass, ev, "")
	case headless:
		c.set("environment", "environment.pointer", Known, ev, "a headless browser may report no pointing device")
	default:
		c.set("environment", "environment.pointer", Fail, ev, "a desktop browser reports no fine pointer")
	}

	var tp []string
	if env.MaxTouchPoints != 0 && !r.Page.Mobile && r.Page.UAPlatform != "Windows" {
		tp = append(tp, fmt.Sprintf("maxTouchPoints %d on a desktop", env.MaxTouchPoints))
	}
	c.add("environment", "environment.touch", tp, fmt.Sprintf("maxTouchPoints %d, mobile %v", env.MaxTouchPoints, r.Page.Mobile))

	if cn := env.Connection; cn == nil {
		c.set("environment", "environment.connection", NA, "no navigator.connection", "")
	} else if cn.RTT > 0 {
		c.set("environment", "environment.connection", Pass, fmt.Sprintf("rtt %g downlink %g %s", cn.RTT, cn.Downlink, cn.EffectiveType), "")
	} else {
		c.set("environment", "environment.connection", Known, fmt.Sprintf("rtt %g downlink %g %s", cn.RTT, cn.Downlink, cn.EffectiveType),
			"a fresh profile that only reached local fixtures has no round-trip estimate yet")
	}
}

func popupChecks(c *checker, obs *observation) {
	pg := &obs.result.Page
	var ip, ep []string
	if obs.popupErr != "" {
		ip = append(ip, obs.popupErr)
	}
	same := func(where string, q quickView, full bool) []string {
		var p []string
		if q.Error != "" {
			return []string{where + ": " + q.Error}
		}
		if q.UA != pg.UA {
			p = append(p, fmt.Sprintf("%s user agent %q differs from the opener's", where, q.UA))
		}
		if !slices.Equal(q.Brands, pg.Brands) {
			p = append(p, fmt.Sprintf("%s brands %v differ from the opener's", where, q.Brands))
		}
		if !slices.Equal(q.Languages, pg.Languages) {
			p = append(p, fmt.Sprintf("%s languages %v differ", where, q.Languages))
		}
		if q.Webdriver == nil || *q.Webdriver {
			p = append(p, where+" navigator.webdriver is not false")
		}
		if full && q.TZ != pg.TZ {
			p = append(p, fmt.Sprintf("%s time zone %q differs", where, q.TZ))
		}
		return p
	}
	for _, via := range []string{"open", "link"} {
		pr := obs.popups[via]
		if pr == nil {
			ip = append(ip, "the "+via+" tab did not report")
			continue
		}
		if pr.Error != "" || pr.Data == nil {
			ip = append(ip, via+": "+pr.Error)
			continue
		}
		d := pr.Data
		if d.UA != pg.UA || !slices.Equal(d.Brands, pg.Brands) || !slices.Equal(d.Languages, pg.Languages) || d.TZ != pg.TZ ||
			d.Locale != pg.Locale || d.Platform != pg.Platform {
			ip = append(ip, fmt.Sprintf("the %s tab reports %q %v %v %q %q", via, d.UA, d.Brands, d.Languages, d.TZ, d.Locale))
		}
		if want := via == "open"; pr.HasOpener != want {
			ip = append(ip, fmt.Sprintf("the %s tab has opener %v", via, pr.HasOpener))
		}
		ep = append(ep, same(via+" tab's first script", pr.First, true)...)
	}
	if obs.popups["open"] != nil {
		if ov := obs.extra.OpenerView; ov == nil {
			ep = append(ep, "the opener could not read the new window")
		} else {
			ep = append(ep, same("the opener's first look at the new window", *ov, false)...)
		}
		if len(obs.extra.Popups) == 0 {
			ip = append(ip, "the opener did not hear from its popup")
		}
	}
	c.add("popups", "popups.identity", ip, orNone(ip, "window.open tab and target=_blank tab report the opener's identity"))
	c.add("popups", "popups.prepared-early", ep, orNone(ep, "both tabs' first scripts, and the opener's synchronous look, saw the full identity"))
}

// geometryChecks cross-check the screen, the window and the CSS media
// features of the page, its frames and its popups (see geometryProblems and
// colorProblems), and on macOS the screen against the hardware the page can
// see. In headless mode a colour mismatch alone is a known tell: headless
// Chrome reports 8 bits and sRGB to CSS whatever its screen, and a real
// wide-gamut display keeps its 30-bit depth.
func (h *Harness) geometryChecks(c *checker, obs *observation) {
	r := &obs.result
	mac := runtime.GOOS == "darwin"
	top := r.Page.Geo
	p := geometryProblems(top)
	colour := colorProblems(top, mac)
	var pending []string
	if top.complete() {
		var others []namedGeometry
		for _, f := range []*frameMessage{r.SameFrame, r.CrossFrame} {
			if f != nil && f.Data != nil {
				others = append(others, namedGeometry{f.Tag + "-site frame", f.Data.Geo, true})
			}
		}
		for _, via := range []string{"open", "link"} {
			if pp := obs.popups[via]; pp != nil && pp.Data != nil {
				g := pp.Data.Geo
				others = append(others, namedGeometry{"popup(" + via + ")", g, false})
				if unsized(g) {
					continue // reported by geometryAgreement
				}
				for _, q := range geometryProblems(g) {
					p = append(p, "popup("+via+"): "+q)
				}
			}
		}
		var ap []string
		ap, pending = geometryAgreement(top, others)
		p = append(p, ap...)
	}
	ev := top.String()
	if len(pending) > 0 {
		ev += "; not compared: " + strings.Join(pending, ", ")
	}
	// Each colour item is a known tell in headless, whatever else is found.
	if h.opts.Headless && len(colour) > 0 {
		note := "headless Chrome reports 8 bits per colour and sRGB to CSS whatever its screen; the display's own depth is kept: " +
			strings.Join(colour, "; ")
		if len(p) > 0 {
			c.add("environment", "environment.screen-consistency", p, ev+"; known in headless: "+strings.Join(colour, "; "))
		} else {
			c.set("environment", "environment.screen-consistency", Known, ev, note)
		}
	} else {
		c.add("environment", "environment.screen-consistency", append(p, colour...), ev)
	}
	if !mac {
		c.set("environment", "environment.screen-hardware", NA, "not macOS", "")
		return
	}
	hp := hardwareProblems(top, r.Env.WebGL.Renderer)
	c.add("environment", "environment.screen-hardware", hp, fmt.Sprintf("%s; WebGL %q", top.String(), r.Env.WebGL.Renderer))
}
