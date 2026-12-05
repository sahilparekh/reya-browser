// Package detect measures whether pages can tell a Reya Browser session from
// an ordinary browser, offline.
//
// A Harness starts the browser the way a session does: the persona's launch
// settings and preferences, the identity hook on every page, frame and
// worker, isolated worlds for every script we run, and the session's
// humanized input driver. It is launched through the product's launcher, so
// its command line comes from the same flag builder a session's does. It
// serves its own probe pages (testdata/probe, embedded) on two fixture
// sites over HTTPS through a local proxy of its own, so nothing reaches the
// network, and it imports no test helpers, so a product
// command can run it.
//
// The probe pages look at the browser the way detection scripts do, from
// the page's own point of view: navigator.webdriver and automation globals,
// console serialization by the Runtime domain, scripts running in the page's
// world and the names they carry in stack traces, the user agent and client
// hints in the page, its frames, its workers, its popups and its requests,
// languages, time zone, screen and window, plugins, WebGL, and the input
// events our drivers produce. Each page writes what it saw as JSON into its
// own DOM; the harness reads it from an isolated world, never from the
// page's world, and never by enabling the Runtime domain.
//
// Run also checks that new windows have their size from their document's
// first script, the way a session's tabs and a page's popups come to be:
// the session's window, DefaultWindowOpens tabs opened as a session
// opens them (environment.window-size-new-tab), as many same-site
// window.open popups (environment.window-size, with the probe page), and
// tabs opened behind the active one, compared with a tab Chrome opens in
// the background for a modifier click (Chrome gives either no outer size
// until it is shown; environment.window-size-background-tab). A few
// cross-site popups are reported in
// environment.window-size-cross-site-popup, which never fails on a zero
// first read. Known limitation: a cross-site window.open popup starts in a
// new renderer and can occasionally run its first script before its
// window's bounds arrive, reading outerWidth and outerHeight 0 there; the
// values are right a moment later, which the check does require.
//
// Run returns a Report: one Check per thing a page could look at, with a
// status (pass, fail, known for a documented tell of the mode, n/a) and the
// evidence, a score, and an audit of every protocol call made during the run.
// Report.JSON gives a stable form; Report.Table a text table.
// ExpectedFailures lists the checks known to fail in a mode on an OS, with
// their causes; the real-browser tests and `reya-browser doctor --stealth`
// both read it.
//
//	h, err := detect.Start(ctx, detect.Options{BrowserPath: path, Headless: true, Persona: persona})
//	if err != nil { ... }
//	defer h.Close()
//	rep, err := h.Run(ctx)
//	fmt.Print(rep.Table())
package detect
