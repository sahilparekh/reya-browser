package snapshot

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/testsite"
)

// TestCaptureInBrowser captures the fixture pages in real Chrome and
// checks what the snapshot shows and hides.
func TestCaptureInBrowser(t *testing.T) {
	chrometest.Require(t)
	browserslot.Acquire(t) // at most a few browsers at once across packages
	site := testsite.Start(t)
	b := chrometest.Launch(t, chrometest.Options(t, site))
	m := targets.New(b.Conn(), targets.Options{})
	t.Cleanup(m.Close)
	ctx, cancel := context.WithTimeout(context.Background(), scaled(60*time.Second))
	defer cancel()
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	tg, err := m.Open(ctx, "", targets.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s := tg.Session()
	children := func(p *cdp.Session) []*cdp.Session {
		var out []*cdp.Session
		for _, i := range m.Targets() {
			if i.Type == "iframe" && i.Attached && i.ParentSession == p.ID() {
				if c := m.Target(i.TargetID); c != nil {
					out = append(out, c.Session())
				}
			}
		}
		return out
	}
	reg := NewRegistry()
	seq := 0
	// load navigates and captures until every want appears (frames attach
	// and load on their own schedule), then returns the text.
	load := func(t *testing.T, path string, mode Mode, want ...string) (string, *Tree) {
		t.Helper()
		loaded := s.Listen(page.LoadEventFired.Method)
		defer loaded.Close()
		if _, err := cdproto.Call(ctx, s, page.Navigate, page.NavigateParams{URL: "https://app.test/snap/" + path}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-loaded.C():
		case <-ctx.Done():
			t.Fatal("page did not load")
		}
		deadline := time.Now().Add(scaled(10 * time.Second))
		for {
			raw, err := Capture(ctx, s, CaptureOptions{Children: children})
			if err != nil {
				t.Fatal(err)
			}
			tr := Build(raw)
			reg.Observe(tr.Docs)
			seq++
			txt := Render(tr, reg, RenderOptions{Seq: seq, Mode: mode}).Text(TextOptions{MaxTokens: 100000}).Text
			missing := ""
			for _, w := range want {
				if !strings.Contains(txt, w) {
					missing = w
				}
			}
			if missing == "" {
				return txt, tr
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %q never appeared in:\n%s", path, missing, txt)
			}
			<-time.After(50 * time.Millisecond) // poll interval while frames load
		}
	}

	t.Run("Basic", func(t *testing.T) {
		txt, _ := load(t, "basic.html", Interactive, "Continue")
		want := `navigation "Main":
  link "Home" @e1
  link "Help" @e2
main:
  heading "Sign in" [h1]
  form "Sign in":
    textbox "Email" @e3 [required] = "ana@example.com"
    textbox "Password" @e4 = "••••••"
    checkbox "Remember me" @e5 [checked]
    button "Continue" @e6
  link "Create an account" @e7
  alert "Your session expires in 2 minutes"
`
		if body(txt) != want {
			t.Fatalf("got:\n%s", txt)
		}
		again, _ := load(t, "basic.html", Interactive, "Continue")
		if body(again) == body(txt) {
			t.Fatal("a reload kept the old refs")
		}
		if !strings.Contains(again, `button "Continue" @e`) {
			t.Fatalf("reload:\n%s", again)
		}
	})
	t.Run("Hidden", func(t *testing.T) {
		txt, _ := load(t, "hidden.html", Interactive, "Visible button")
		for _, hidden := range []string{"Display none", "Visibility hidden", "Opacity zero", "Aria hidden", "Inert", "Honeypot", "Off canvas", "Clipped"} {
			if strings.Contains(txt, hidden) {
				t.Errorf("%q listed:\n%s", hidden, txt)
			}
		}
		if !strings.Contains(txt, `file-input "Upload resume" @e`) || !strings.Contains(txt, "[hidden]") {
			t.Errorf("hidden file input not listed:\n%s", txt)
		}
	})
	t.Run("StyledControls", func(t *testing.T) {
		// A checkbox or radio hidden behind the label a person clicks is
		// listed, with its state; one with no visible label is not.
		txt, _ := load(t, "styled.html", Interactive, "Corporation")
		for _, w := range []string{`radio "Yes" @e`, `radio "No" @e`, `checkbox "I agree" @e`, `radio "Corporation" @e`} {
			if !strings.Contains(txt, w) {
				t.Errorf("missing %q:\n%s", w, txt)
			}
		}
		for _, hidden := range []string{"Trap", "Ghost"} {
			if strings.Contains(txt, hidden) {
				t.Errorf("%q listed:\n%s", hidden, txt)
			}
		}
		// In full mode a label's text is not printed again next to the
		// control it names.
		full, _ := load(t, "styled.html", Full, "Corporation")
		if strings.Count(full, "Yes") != 1 || strings.Count(full, "I agree") != 1 || !strings.Contains(full, `group "Owned?":`) {
			t.Errorf("full:\n%s", full)
		}
	})
	t.Run("StandIns", func(t *testing.T) {
		// Every hidden control is listed where the page draws something in
		// its place, whatever way it is hidden, and nothing else is.
		for _, mode := range []Mode{Interactive, Full} {
			txt, tr := load(t, "standin.html", mode, "In a component")
			for _, w := range []string{`radio "Not rendered" @e`, `radio "Invisible" @e`, `radio "Off the page" @e`, `radio "Wrapped" @e`,
				`radio "Wrapped deeper" @e`, `checkbox "Laid over" @e`, `checkbox "Named beside" @e`, `checkbox "Second label" @e`,
				`checkbox "In a component" @e`, `checkbox "Cut away" @e`, `checkbox "Cut by a path" @e`, `combobox "Laid over list" @e`, `combobox "Replaced list" @e`, `textbox "Code" @e`,
				`textbox "Clipped text" @e`, `textbox "Opens on click" @e`, `"Day" @e`, `slider "Volume" @e`, `file-input "Attach" @e`,
				`checkbox "Switched off" @e`, `combobox "Country" @e`, `checkbox "Own widget" @e`} {
				if strings.Count(txt, w) != 1 {
					t.Errorf("%v: %d of %q", mode, strings.Count(txt, w), w)
				}
			}
			if strings.Contains(txt, "Trap") {
				t.Errorf("%v: a hidden control with nothing in its place is listed", mode)
			}
			states := map[string]Flag{"Invisible": FlagChecked, "Not rendered": 0, "Switched off": FlagDisabled}
			tr.Walk(func(n *Node) {
				if want, ok := states[n.Name]; ok && n.Tag == "INPUT" && n.Flags&(FlagChecked|FlagDisabled) != want {
					t.Errorf("%v: %q has flags %v", mode, n.Name, n.Flags)
				}
				if n.Name == "Replaced list" && n.Value != "One" {
					t.Errorf("%v: the list shows %q", mode, n.Value)
				}
			})
			// What is drawn is not listed again beside its control.
			for _, once := range []string{"Wrapped deeper", `"Small size"`, `"Red color"`, "Cut away"} {
				if strings.Count(txt, once) != 1 {
					t.Errorf("%v: %q is printed %d times", mode, once, strings.Count(txt, once))
				}
			}
			for _, w := range []string{`options:"One|Two"`, `options:"Small size|Large size"`, `options:"Red color|Blue color"`} {
				if !strings.Contains(txt, w) {
					t.Errorf("%v: missing %s", mode, w)
				}
			}
			if strings.Contains(txt, "generic @e") || strings.Contains(txt, "clickable @e") {
				t.Errorf("%v: a stand-in is listed as a control of its own", mode)
			}
			if t.Failed() {
				t.Fatalf("%v:\n%s", mode, txt)
			}
		}
	})
	t.Run("Select", func(t *testing.T) {
		check := func(t *testing.T, txt string, want ...string) {
			t.Helper()
			for _, w := range want {
				if !regexp.MustCompile(`(?m)^\s*` + w + `$`).MatchString(txt) {
					t.Errorf("lacks %q", w)
				}
			}
			if t.Failed() {
				t.Fatalf("got:\n%s", txt)
			}
		}
		var tr *Tree
		for _, mode := range []Mode{Interactive, Full} {
			var txt string
			txt, tr = load(t, "select.html", mode, "State 1|")
			check(t, txt,
				`combobox "Property deductible" @e\d+ \[collapsed\] = "\$1,000" options:"Please Select\|\$250\|\$500\|\$1,000"`,
				`combobox "Size" @e\d+ \[collapsed\] options:"Small\|Huge \[disabled\]\|Extra large"`,
				`combobox "City" @e\d+ \[collapsed\] = "Bora Bora" options:"Bora Bora\|Walla Walla \[disabled\]"`,
				`combobox "Locked" @e\d+ \[collapsed, disabled\] = "Fixed" options:"Fixed\|Other"`,
				`combobox "State" @e(\d+) \[collapsed\] = "State 1" options:"State 1\|.*\|State 15" \(15 of 51; snapshot scope=@e\d+ for all\)`,
				`combobox "Cover" .* options:"Actual cash value .*…\|Replacement cost" \(shortened; snapshot scope=@e\d+ for all\)`,
				`combobox "Not rendered list" @e\d+ = "One" options:"One\|Two \[disabled\]"`,
				`combobox "Laid over list" @e\d+ \[collapsed\] = "Three" options:"Three\|Four"`,
				`listbox "Not rendered choices" @e\d+ = "Five" options:"Five\|Six"`,
				// These list their options by themselves, each with a ref.
				`listbox "Extras" @e\d+:\n\s*option "Glass" @e\d+\n\s*option "Towing" @e\d+ \[selected\]`,
				`combobox "Fruit" @e\d+ \[expanded\].*`, `option "Apple" @e\d+`)
			if strings.Contains(txt, "Retired") {
				t.Errorf("a hidden option is listed:\n%s", txt)
			}
		}
		scoped := func(name string) string {
			n := tr.Find(func(n *Node) bool { return n.Tag == "SELECT" && n.Name == name })
			if n == nil {
				t.Fatalf("no select %q", name)
			}
			return Render(tr, reg, RenderOptions{Seq: 98, Scope: n}).Text(TextOptions{}).Text
		}
		check(t, scoped("State"), `option "State 1" \[selected\]`, `option "State 51"`)
		check(t, scoped("Cover"), `option "Actual cash value of the property less depreciation, as agreed in writing" \[selected\]`)
		check(t, scoped("Not rendered list"), `option "One" \[selected\]\n\s*option "Two" \[disabled\]`)
	})
	t.Run("Fields", func(t *testing.T) {
		// A field's own line says what it takes and whether it is locked, whatever its role.
		for _, mode := range []Mode{Interactive, Full} {
			txt, _ := load(t, "fields.html", mode, "Message")
			for _, w := range []string{
				`combobox "Search" @e\d+( \[collapsed\])? placeholder:"Enter name or code"`, `textbox "Reference" @e\d+ placeholder:"AB-12345"`,
				`combobox "Locked list" @e\d+ \[(collapsed, )?readonly\] = "kept"`, `textbox "Locked text" @e\d+ \[readonly\] = "kept"`,
				`searchbox "Locked search" @e\d+ \[readonly\] = "kept"`, `spinbutton "Locked number" @e\d+ \[readonly\] = "7"`,
				`textbox "Locked area" @e\d+ \[readonly\] = "kept" placeholder:"Filled in later"`, `datefield "Locked day" @e\d+ \[readonly\] = .*`,
				`textbox "Locked custom" @e\d+ \[readonly\] = "kept" placeholder:"Write here"`,
				`combobox "Locked custom list" @e\d+ \[collapsed, readonly\].*`,
				`combobox "Locked behind" @e\d+ \[readonly\] placeholder:"Pick one"`,
				`checkbox "Tick" @e\d+`, `slider "Level" @e\d+ = "50"`, `combobox "Pick" @e\d+ \[collapsed\] = "One" options:"One\|Two"`,
				`textbox "Only a placeholder" @e\d+`, `textbox "Your Email" @e\d+`, `textbox "Password" @e\d+ placeholder:"8 characters or more"`,
				`textbox "Message" @e\d+ placeholder:"Say something"`,
			} {
				if !regexp.MustCompile(`(?m)^\s*` + w + `$`).MatchString(txt) {
					t.Errorf("%s: lacks %q", mode, w)
				}
			}
			if t.Failed() {
				t.Fatalf("got:\n%s", txt)
			}
		}
	})
	t.Run("Shadow", func(t *testing.T) {
		txt, _ := load(t, "shadow.html", Interactive, "Closed button")
		for _, w := range []string{`button "Open button" @e`, `button "Closed button" @e`, `textbox "Closed field" @e`, `button "Light button" @e`} {
			if !strings.Contains(txt, w) {
				t.Errorf("missing %q:\n%s", w, txt)
			}
		}
	})
	t.Run("Frames", func(t *testing.T) {
		txt, tr := load(t, "frames.html", Interactive, "Inner button", "Pay now", "Verify me")
		for _, w := range []string{`iframe "Same site"`, `iframe "Payment"`, "(idp.test)", "(evil.test)", `textbox "Card number" @e`} {
			if !strings.Contains(txt, w) {
				t.Errorf("missing %q:\n%s", w, txt)
			}
		}
		sessions := map[string]bool{}
		tr.Walk(func(n *Node) {
			if n.Name == "Pay now" || n.Name == "Verify me" || n.Name == "Top button" {
				sessions[n.SessionID] = true
			}
		})
		if len(sessions) != 3 {
			t.Errorf("cross-site frames not captured on their own sessions: %v", sessions)
		}
		t.Log("\n" + txt)
	})
	t.Run("Duplicates", func(t *testing.T) {
		txt, _ := load(t, "dup.html", Interactive, "Open details")
		for _, w := range []string{`button "Save" @e`, `in:"Billing"`, `in:"Shipping"`, `clickable "Open details" @e`} {
			if !strings.Contains(txt, w) {
				t.Errorf("missing %q:\n%s", w, txt)
			}
		}
		full, _ := load(t, "dup.html", Full, "Open details")
		if !strings.Contains(full, "Ana") || !strings.Contains(full, "row:") && !strings.Contains(full, "text:") {
			t.Errorf("full mode lacks text:\n%s", full)
		}
	})
	t.Run("Clicks", func(t *testing.T) {
		// Every element with a click listener of its own has a ref, whatever its role, and
		// one whose role says something keeps the role and what it holds.
		refs := regexp.MustCompile(`@e\d+`)
		lines := func(mode Mode) string {
			txt, _ := load(t, "clicks.html", mode, "Inner button")
			return refs.ReplaceAllString(body(txt), "@")
		}
		want := `clickable "Lookup" @
clickable "Reports" @
clickable "Settings" @
clickable "Layout row" @
heading "Heading three" @ [h3]
article "Blue mug In stock" @:
  heading "Blue mug" [h4]
navigation "Go up" @
clickable "Term" @
clickable "Definition" @
clickable "A quotation that is a good deal longer than the eighty characters a name is pri…" @
clickable "Figure one" @
clickable "go test" @
columnheader "Policy" @
row "34567 Acme LLC Open" @
cell "Closed" @
button "Edit" @
table "City Code Pune P-1 Nashik N-2 Mumbai M-3" @
list "First item Second item" @
dialog "Notice" @
iframe "Framed" (app.test):
  button "Inner button" @
  textbox "Inner field" @
`
		if got := lines(Interactive); got != want {
			t.Errorf("interactive mode:\n%s\nwant:\n%s", got, want)
		}
		// A name made from text is held whole: secrets are masked in it before it is shortened.
		_, tr := load(t, "clicks.html", Interactive, "Inner button")
		if q := tr.Find(func(n *Node) bool { return n.Tag == "BLOCKQUOTE" }); q == nil || !strings.HasSuffix(q.Name, "to its last word") {
			t.Errorf("the quotation's name was cut before it is printed: %+v", q)
		}
		full := lines(Full)
		for _, w := range []string{
			// Full mode prints all text once: whole under a name that was shortened.
			"pri…\" @:\n  text: A quotation that is a good deal longer than the eighty characters a name is printed with, to its last word\n",
			"\nclickable \"Reports\" @\n", "\ntext: Only a label\n",
			"\nrow: Policy | Insured | State:\n  columnheader \"Policy\" @\nrow @: 34567 | Acme LLC | Open\n",
			"\nrow: 45678 | Jane Roe | Closed:\n  cell \"Closed\" @ col:\"State\"\n",
			"M-3\" @:\n  row: City | Code\n  row: Pune | P-1\n  row: Nashik | N-2\n  row: Mumbai | M-3\n",
			"Second item\" @:\n  listitem: First item\n  listitem: Second item\n",
			"\ndialog \"Notice\" @:\n  text: Saved for later\n",
		} {
			if !strings.Contains(full, w) {
				t.Errorf("full mode lacks %q:\n%s", w, full)
			}
		}
	})
	t.Run("Table", func(t *testing.T) {
		full, _ := load(t, "table.html", Full, "Agent Copy", "C-2")
		t.Log("\n" + full)
		for _, w := range []string{
			// An empty cell keeps its place, and each "PDF" names its column.
			`row: 23456 \| Jane Roe \| PDF \|:\n  link "23456" @e\d+ col:"Policy No"\n  link "PDF" @e\d+ col:"Insured Copy"\n`,
			`row: 34567 \| Acme LLC \| \| PDF:\n  link "34567" @e\d+ col:"Policy No"\n  link "PDF" @e\d+ col:"Agent Copy"\n`,
			// Grouped headers give the lower, specific label; a header over
			// both header rows still labels its own column.
			`row: 56789 \| \| Open:\n  link "56789" @e\d+ col:"Policy"\n  link "Open" @e\d+ col:"Agent Copy"\n`,
			`row: 67890 \| Open \|:\n  link "67890" @e\d+ col:"Policy"\n  link "Open" @e\d+ col:"Insured Copy"\n`,
			// An ARIA grid lines up the same way.
			`row: C-1 \| View \|:\n  button "View" @e\d+ col:"Photo"\n`,
			`row: C-2 \| \| View:\n  button "View" @e\d+ col:"Report"\n`,
		} {
			if !regexp.MustCompile(w).MatchString(full) {
				t.Errorf("full mode lacks %q", w)
			}
		}
		inter, _ := load(t, "table.html", Interactive, "Agent Copy", "View")
		t.Log("\n" + inter)
		for _, w := range []string{`col:"Insured Copy"`, `col:"Agent Copy"`, `col:"Photo"`, `col:"Report"`} {
			if !strings.Contains(inter, w) {
				t.Errorf("interactive mode lacks %q", w)
			}
		}
		if strings.Contains(inter, "row:") || strings.Contains(inter, `in:"PDF"`) {
			t.Errorf("interactive mode printed rows or a hint that repeats the name:\n%s", inter)
		}
	})
	t.Run("Large", func(t *testing.T) {
		_, tr := load(t, "large.html", Interactive, "Product number 400 ")
		s := Render(tr, reg, RenderOptions{Seq: 99})
		txt := s.Text(TextOptions{})
		if !txt.Truncated || txt.Tokens > DefaultMaxTokens || txt.Omitted.Below == 0 {
			t.Errorf("default budget: truncated=%v tokens=%d omitted=%+v", txt.Truncated, txt.Tokens, txt.Omitted)
		}
	})
}

// scaled stretches the test's own deadlines on CI machines, which can be
// several times slower than a workstation.
func scaled(d time.Duration) time.Duration {
	if os.Getenv("CI") != "" {
		return 3 * d
	}
	return d
}
