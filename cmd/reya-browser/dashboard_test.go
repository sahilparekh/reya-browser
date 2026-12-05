package main

import (
	"bytes"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

func fakeTerminal(t *testing.T, terminal bool) *[]string {
	t.Helper()
	oldTerm, oldOpen := stdoutIsTerminal, openBrowser
	opened := &[]string{}
	stdoutIsTerminal = func() bool { return terminal }
	openBrowser = func(u string) error {
		*opened = append(*opened, u)
		return nil
	}
	t.Cleanup(func() { stdoutIsTerminal, openBrowser = oldTerm, oldOpen })
	return opened
}

func TestDashboardCommandUsageAndRefusals(t *testing.T) {
	daemonHome(t)
	fakeTerminal(t, true)
	for _, args := range [][]string{{"dashboard", "a", "b"}, {"dashboard", "--signout", "a"}, {"dashboard", "--signout", "--open"}, {"dashboard", "--bogus"}} {
		if code, _, _ := cmd(args...); code != hitlExitUsage {
			t.Errorf("%q: exit %d", args, code)
		}
	}
	if code, _, errs := cmd("dashboard"); code != hitlExitNotRunning || !strings.Contains(errs, "not running") {
		t.Errorf("no service: %d %q", code, errs)
	}

	// The link is never written where a program reads it.
	fakeTerminal(t, false)
	code, out, errs := cmd("dashboard")
	if code != hitlExitFailed || out != "" || !strings.Contains(errs, "only to a terminal") {
		t.Errorf("not a terminal: %d %q %q", code, out, errs)
	}
}

var linkRE = regexp.MustCompile(`http://127\.0\.0\.1:\d+/ui/login\?code=[A-Za-z0-9_%-]+`)

func TestDashboardCommandWithAService(t *testing.T) {
	daemonHome(t)
	p := newInProc(t, nil)
	var sout, serr bytes.Buffer
	if code := startWith(nil, &sout, &serr, p.spawn); code != 0 {
		t.Fatalf("start: %d\n%s\n%s", code, sout.String(), serr.String())
	}
	fakeTerminal(t, true)

	code, out, errs := cmd("dashboard")
	link := linkRE.FindString(out)
	if code != 0 || link == "" || !strings.Contains(out, "works once") {
		t.Fatalf("dashboard: %d %q %q", code, out, errs)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusSeeOther || len(res.Cookies()) != 1 {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}
	res, err = client.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("second use of the link: %d", res.StatusCode)
	}

	// --open hands the link to the browser and prints nothing that signs in.
	opened := fakeTerminal(t, false)
	code, out, errs = cmd("dashboard", "--open")
	if code != 0 || len(*opened) != 1 || !linkRE.MatchString((*opened)[0]) || strings.Contains(out, "code=") {
		t.Fatalf("--open: %d %q %q %v", code, out, errs, *opened)
	}

	if code, _, errs := cmd("dashboard", "no-such-session", "--open"); code != hitlExitFailed || !strings.Contains(errs, "no-such-session") {
		t.Errorf("unknown session: %d %q", code, errs)
	}
	if code, out, errs := cmd("dashboard", "--signout"); code != 0 || !strings.Contains(out, "signed 1 browser(s) out") {
		t.Errorf("--signout: %d %q %q", code, out, errs)
	}
}
