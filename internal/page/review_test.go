package page

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/snapshot"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

const reviewSecret = "TOPSECRET-4417"

func secretXform(v string) TextTransform {
	return func(ctx context.Context, f FieldContext, text string) ([]Segment, error) {
		return []Segment{{Text: v, Secret: true, Name: "pw"}}, nil
	}
}

// everything is every string an agent could read from a result.
func everything(r *action.Result) string {
	b, _ := json.Marshal(r)
	return string(b)
}

// TestReviewMaskCoversText (holds): Mask reaches URL, title, notices,
// snapshot text and the error.
func TestReviewMaskCoversText(t *testing.T) {
	p := &Page{o: Options{Mask: func(s string) string { return strings.ReplaceAll(s, reviewSecret, "[secret:pw]") }}}
	r := &action.Result{Tool: "x", URL: "https://a.test/?" + reviewSecret, Snapshot: &action.Observation{Text: reviewSecret},
		Error: action.New(action.CodePageError, "m "+reviewSecret, "h "+reviewSecret)}
	r.AddNotice("n", reviewSecret, nil)
	p.finish(r, time.Now())
	if strings.Contains(everything(r), reviewSecret) {
		t.Fatalf("leak: %s", everything(r))
	}
}

// TestReviewMaskSkipsData guards a fixed bug: Options.Mask is documented as applied to
// every text returned to the agent, but finish skips Result.Data (eval
// values, typed values, batch step data) and Notice.Data.
func TestReviewMaskSkipsData(t *testing.T) {
	p := &Page{o: Options{Mask: func(s string) string { return strings.ReplaceAll(s, reviewSecret, "[secret:pw]") }}}
	r := &action.Result{Tool: "eval"}
	r.Set("value", "token="+reviewSecret)
	r.AddNotice("value_reformatted", "x", map[string]any{"value": reviewSecret})
	p.finish(r, time.Now())
	if strings.Contains(everything(r), reviewSecret) {
		t.Fatalf("Mask did not cover Data / Notice.Data: %s", everything(r))
	}
}

// TestReviewSecretValueAfterRerender guards a fixed bug: a secret typed into a plain text
// field is hidden only while the field keeps its node identity. After the
// page re-renders the field (new node, same value) the snapshot prints it.
func TestReviewSecretValueAfterRerender(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/review/rerender-field.html", func(o *Options) { o.TextTransform = secretXform(reviewSecret) })
	ctx := tctx(t)
	txt := snap(t, p, SnapshotOptions{})
	ref := refFor(t, txt, `"Username"`)
	// Secrets are typed one key at a time and the fixture re-renders the field 30 ms after each
	// key, so on a slow machine the re-render may land mid-secret: the fill then stops with
	// SECRET_TARGET_CHANGED, which is as good here; what matters is that nothing shows it.
	r := p.Fill(ctx, FillOptions{Locator: Locator{Target: ref}, Text: "<secret>pw</secret>"})
	if !r.OK && r.Error.Code != "SECRET_TARGET_CHANGED" {
		t.Fatalf("fill failed: %s: %s", r.Error.Code, r.Error.Message)
	}
	if strings.Contains(everything(r), reviewSecret) {
		t.Fatalf("fill result leaks: %s", everything(r))
	}
	mustOK(t, p.Wait(ctx, WaitOptions{DOMStable: true})) // let the page re-render (fixture timer is 30 ms)
	after := snap(t, p, SnapshotOptions{})
	if strings.Contains(after, reviewSecret) {
		t.Fatalf("snapshot after re-render prints the secret:\n%s", after)
	}
}

// TestReviewSecretEchoOnAppend guards a fixed bug: p.secrets only affects snapshots. A
// later Append fill into the same field read the whole field back and
// returned it (data.value), secret prefix included. Appending to a field that
// holds a typed secret is now refused outright, and the refusal shows nothing.
func TestReviewSecretEchoOnAppend(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	calls := 0
	p := e.open(t, site+"/act/form.html", func(o *Options) {
		o.TextTransform = func(ctx context.Context, f FieldContext, text string) ([]Segment, error) {
			calls++
			if calls == 1 {
				return []Segment{{Text: reviewSecret, Secret: true, Name: "pw"}}, nil
			}
			return []Segment{{Text: text}}, nil
		}
	})
	txt := snap(t, p, SnapshotOptions{})
	ref := refFor(t, txt, `"Full name"`)
	mustOK(t, p.Fill(tctx(t), FillOptions{Locator: Locator{Target: ref}, Text: "x"}))
	r := p.Fill(tctx(t), FillOptions{Locator: Locator{Target: ref}, Text: "-suffix", Append: true})
	mustFail(t, r, vault.CodeFieldEditRefused)
	if strings.Contains(everything(r), reviewSecret) {
		t.Fatalf("append result leaks the earlier secret: %s", everything(r))
	}
}

// TestReviewTypeOriginsIgnoreFrame guards a fixed bug: Type hands the text transform the
// top page's origin even when the target (or the focus) is inside a
// cross-site frame, so a secret bound to the top page's origin can be typed
// into another origin's field.
func TestReviewTypeOriginsIgnoreFrame(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var got []string
	p := e.open(t, site+"/snap/frames.html", func(o *Options) {
		o.TextTransform = func(ctx context.Context, f FieldContext, text string) ([]Segment, error) {
			got = f.Origins
			return []Segment{{Text: text}}, nil
		}
	})
	waitText(t, p, "Card number")
	txt := snap(t, p, SnapshotOptions{})
	ref := refFor(t, txt, `"Card number"`)
	mustOK(t, p.Type(tctx(t), TypeOptions{Locator: Locator{Target: ref}, Text: "4111"}))
	if len(got) == 0 || !strings.Contains(got[0], "idp.test") {
		t.Fatalf("origins given to the transform for a field in idp.test: %v", got)
	}
}

func clickLogTarget(t *testing.T, p *Page, name, want string) {
	t.Helper()
	waitText(t, p, strings.Trim(name, `"`))
	txt := snap(t, p, SnapshotOptions{})
	ref := refFor(t, txt, name)
	r := p.Click(tctx(t), ClickOptions{Locator: Locator{Target: ref}, Common: Common{TimeoutMS: scaledMS(3000), Observe: "none"}})
	if !r.OK {
		t.Fatalf("click %s failed: %s %s", name, r.Error.Code, r.Error.Message)
	}
	h, err := p.resolve(tctx(t), mustSpec(t, ref))
	if err != nil {
		t.Fatal(err)
	}
	var l []logEntry
	if h.sess == p.s {
		l = pageLog(t, p, h.sess, cdprotoFrame(h.key.FrameID))
	} else {
		l = pageLog(t, p, h.sess, "")
	}
	if findLog(l, "click", want) == nil {
		t.Fatalf("click on %s did not reach #%s; frame log: %v", name, want, l)
	}
}

// TestReviewScaledSameSiteFrameClick guards a fixed bug: an iframe under a CSS transform.
func TestReviewScaledSameSiteFrameClick(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/review/scaled-same.html")
	clickLogTarget(t, p, `"Inner button"`, "inner-btn")
}

// TestReviewScaledCrossSiteFrameClick guards a fixed bug: a cross-site frame under a CSS
// transform: frame offset ignores the scale.
func TestReviewScaledCrossSiteFrameClick(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/review/scaled-cross.html")
	clickLogTarget(t, p, `"Pay now"`, "pay")
}

// TestReviewEvalCancelLeavesScriptRunning guards a fixed bug: cancelling the caller's
// context during a runaway script does not terminate it; the tab stays
// frozen for every later call.
func TestReviewEvalCancelLeavesScriptRunning(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/act/form.html")
	cctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	p.Eval(cctx, EvalOptions{Expression: "while(true){}", Common: Common{TimeoutMS: 20000}})
	r := p.Eval(tctx(t), EvalOptions{Expression: "1+1", Common: Common{TimeoutMS: scaledMS(3000)}})
	if !r.OK {
		t.Fatalf("tab is still frozen after the cancelled eval: %s %s", r.Error.Code, r.Error.Message)
	}
}

// TestReviewWaitHangsPastTimeoutWithDialog guards a fixed bug: with a JavaScript dialog
// open every script call blocks, and Wait's polling has no deadline of its
// own, so wait(timeout_ms=1500) returns only when the caller gives up.
func TestReviewWaitHangsPastTimeoutWithDialog(t *testing.T) {
	e := newEnv(t)
	p := e.open(t, site+"/review/alert.html")
	eventually(t, 5*time.Second, func() bool { open, _ := p.dialogOpen(); return open }) // the alert opens after 200 ms
	ctx, cancel := context.WithTimeout(context.Background(), scaled(8*time.Second))
	defer cancel()
	start := time.Now()
	r := p.Wait(ctx, WaitOptions{Text: "never appears", Common: Common{TimeoutMS: 1500}})
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("wait(timeout_ms=1500) took %v (ok=%v)", el, r.OK)
	}
}

// TestReviewTypeSendsKeysToBody guards a fixed bug: type (act) with nothing focused sends
// key events to the page body instead of refusing.
func TestReviewTypeSendsKeysToBody(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/act/keys.html")
	r := p.Type(tctx(t), TypeOptions{Text: "hi there", Common: Common{Observe: "none"}})
	if r.OK {
		var n int
		evalIso(t, p, `function(){var o=document.getElementById('log');return o?o.textContent.length:0}`, &n)
		t.Fatalf("type with the page body focused succeeded (log bytes=%d); want NOT_EDITABLE", n)
	}
}

// TestReviewSelectAndDateUseUntrustedEvents guards a fixed bug: select and date fills set
// the value in script and dispatch synthetic input/change events a page can
// tell from a person's (isTrusted false).
func TestReviewSelectAndDateUseUntrustedEvents(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.open(t, site+"/review/untrusted.html")
	txt := snap(t, p, SnapshotOptions{})
	mustOK(t, p.Select(tctx(t), SelectOptions{Locator: Locator{Target: refFor(t, txt, `"Country"`)}, Values: []string{"France"}}))
	mustOK(t, p.Fill(tctx(t), FillOptions{Locator: Locator{Target: refFor(t, txt, `"Birthday"`)}, Text: "2001-02-03"}))
	l := pageLog(t, p, p.s, "")
	if len(l) == 0 {
		t.Fatal("page saw no input/change events")
	}
	for _, en := range l {
		if en["trusted"] != true {
			t.Errorf("untrusted %v event on #%v", en["type"], en["target"])
		}
	}
}

// TestReviewTextMatcherPanicsOnInvalidUTF8 guards a fixed bug: a glob pattern (wait url or
// title) with invalid UTF-8 reaches regexp.MustCompile and panics.
func TestReviewTextMatcherPanicsOnInvalidUTF8(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("textMatcher panicked: %v", r)
		}
	}()
	_, _ = textMatcher("url", "c*00000\xa800")
}

// A stored value in a long title or name is masked while the text is whole, before the renderer
// shortens it: a value the cut would fall inside must not leave its start in the snapshot. (No
// masker hides "a start before an ellipsis": that would tell an agent whether a value starts
// with text it wrote.)
func TestScrubTreeMasksBeforeTheRendererCuts(t *testing.T) {
	p := &Page{o: Options{Mask: func(s string) string { return strings.ReplaceAll(s, reviewSecret, "[secret:pw]") }}}
	pad := strings.Repeat("x", 80-len(reviewSecret)/2) + " "
	tree := &snapshot.Tree{Title: pad + reviewSecret + " tail", URL: "https://a.test/",
		Root: &snapshot.Node{Role: "RootWebArea", Children: []*snapshot.Node{{Role: "button", Name: pad + reviewSecret + " tail"}}}}
	p.scrubTree(tree, false)
	if strings.Contains(tree.Title, reviewSecret[:4]) || strings.Contains(tree.Root.Children[0].Name, reviewSecret[:4]) {
		t.Fatalf("the tree still holds the value: title %q, name %q", tree.Title, tree.Root.Children[0].Name)
	}
	if got := snapshot.CleanName(tree.Root.Children[0].Name); strings.Contains(got, reviewSecret[:4]) {
		t.Fatalf("the shortened name shows the start of the value: %q", got)
	}
}
