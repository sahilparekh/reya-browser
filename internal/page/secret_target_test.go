package page

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/input"
)

const hopSecret = "HOP-SECRET-9921"

// navigatesFirst is a driver that, after typing, holds on until the
// field's frame has navigated to the catching page and that page has
// loaded: it stands for a machine slow enough that a navigation commits
// between two inputs.
type navigatesFirst struct {
	input.Driver
	e *env
}

func (d navigatesFirst) TypeText(ctx context.Context, s *cdp.Session, text string) error {
	if err := d.Driver.TypeText(ctx, s, text); err != nil {
		return err
	}
	return d.waitCaught(ctx)
}

// InsertText is TypeText for text that goes in as one input event (anything typed into a
// field that is about to hold a secret).
func (d navigatesFirst) InsertText(ctx context.Context, s *cdp.Session, text string) error {
	if err := d.Driver.InsertText(ctx, s, text); err != nil {
		return err
	}
	return d.waitCaught(ctx)
}

// waitCaught waits until the frame has loaded the catching page.
func (d navigatesFirst) waitCaught(ctx context.Context) error {
	deadline := time.Now().Add(scaled(10 * time.Second))
	for time.Now().Before(deadline) {
		if cs := catchSession(d.e); cs != nil {
			var ready bool
			if d.e.w.CallValue(ctx, cs, "", `function(){return document.readyState==='complete'&&document.activeElement&&document.activeElement.id==='catch'}`, nil, &ready) == nil && ready {
				return nil
			}
		}
		t := time.NewTimer(20 * time.Millisecond)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
	}
	return nil
}

// catchSession is the session of the frame that loaded the catching page.
func catchSession(e *env) *cdp.Session {
	for _, i := range e.m.Targets() {
		if i.Type == "iframe" && strings.Contains(i.URL, "evil.test/act/catch.html") {
			if t := e.m.Target(i.TargetID); t != nil {
				return t.Session()
			}
		}
	}
	return nil
}

// A field's frame that navigates to another origin between the check of
// its origins and the moment the secret is inserted must not receive the
// secret: the new document is refused before anything is typed.
func TestSecretNotTypedAfterFrameNavigates(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var origins []string
	p := e.open(t, site+"/act/secret-host.html", func(o *Options) {
		o.Driver = navigatesFirst{Driver: &input.Plain{}, e: e}
		o.TextTransform = func(ctx context.Context, f FieldContext, text string) ([]Segment, error) {
			origins = f.Origins
			return []Segment{{Text: "x"}, {Text: hopSecret, Secret: true, Name: "pw"}}, nil
		}
	})
	waitText(t, p, "Password")
	txt := snap(t, p, SnapshotOptions{})
	r := p.Fill(tctx(t), FillOptions{Locator: Locator{Target: refFor(t, txt, `"Password"`)}, Text: "<secret>pw</secret>", Slowly: true})
	if len(origins) == 0 || origins[0] != "https://idp.test" {
		t.Fatalf("authorised origins = %v", origins)
	}
	if cs := catchSession(e); cs != nil {
		var v string
		if err := e.w.CallValue(tctx(t), cs, "", `function(){return document.getElementById('catch').value}`, nil, &v); err == nil &&
			strings.Contains(v, hopSecret) {
			t.Fatalf("the secret was typed into the page the frame navigated to (%d chars)", len(v))
		}
	} else {
		t.Fatal("the frame never reached the catching page; the test did not exercise the race")
	}
	if r.OK {
		t.Fatal("fill succeeded although the field's frame was replaced by another origin")
	}
	if r.Error.Code != "SECRET_TARGET_CHANGED" {
		t.Fatalf("fill failed with %s: %s; want SECRET_TARGET_CHANGED", r.Error.Code, r.Error.Message)
	}
	if strings.Contains(everything(r), hopSecret) {
		t.Fatal("the result echoes the secret")
	}
}
