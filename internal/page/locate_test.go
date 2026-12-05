package page

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"
)

const locatePage = `<!doctype html><meta charset="utf-8"><title>Locate</title>
<form id="login"><label for="em">Email address</label><input id="em" name="email" placeholder="you@example.com" value="prefilled-Field-Value-3391">
<input id="pw" type="password" aria-label="Password"></form>
<div class="row"><button type="button" data-testid="save-btn">Save changes</button><button type="button">Save changes</button></div>
<div id="r123456"><button type="button" class="x">Generated</button></div>
<my-card id="card"></my-card>
<script>customElements.define('my-card', class extends HTMLElement { connectedCallback() {
  this.attachShadow({mode:'open'}).innerHTML = '<button type="button" aria-label="Inner">In shadow</button>'; } });</script>`

// Actions run with a target sink report each element they resolve, with a locator bundle that
// never holds a field's value; without a sink no bundle is built.
func TestLocatorBundle(t *testing.T) {
	e := newEnv(t)
	e.handle("app.test", "/locate", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(locatePage))
	})
	p := e.open(t, site+"/locate")
	var got []ResolvedTarget

	collect := func() []ResolvedTarget { r := got; got = nil; return r }
	ctx := WithTargetSink(tctx(t), func(rt ResolvedTarget) { got = append(got, rt) })

	mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: `[data-testid="save-btn"]`}, Common: Common{Observe: "none"}}))
	ts := collect()
	if len(ts) != 1 || ts[0].Bundle(nil) == nil {
		t.Fatalf("click targets %+v", ts)
	}
	var b struct {
		Tag    string `json:"tag"`
		TestID *struct {
			Attr, Value string
		} `json:"testid"`
		Label, Text, CSS, XPath string
		NameAttr                string `json:"name_attr"`
		Unique                  map[string]bool
		Shadow                  []string
		BBox                    []float64 `json:"bbox_pct"`
	}
	if err := json.Unmarshal(ts[0].Bundle(nil), &b); err != nil {
		t.Fatal(err)
	}
	if b.Tag != "button" || b.TestID == nil || b.TestID.Value != "save-btn" || b.Text != "Save changes" || !b.Unique["css"] ||
		!b.Unique["xpath"] || b.Unique["text"] || len(b.BBox) != 4 {
		t.Fatalf("bundle %s", ts[0].Bundle(nil))
	}

	mustOK(t, p.Fill(ctx, FillOptions{Locator: Locator{Target: "#em"}, Text: "typed-Field-Value-8812", Common: Common{Observe: "none"}}))
	ts = collect()
	if len(ts) != 1 {
		t.Fatalf("fill targets %+v", ts)
	}
	raw := string(ts[0].Bundle(nil))
	if strings.Contains(raw, "Field-Value") {
		t.Fatalf("the bundle holds a field value: %s", raw)
	}
	b.Label, b.NameAttr = "", ""
	_ = json.Unmarshal(ts[0].Bundle(nil), &b)
	if b.Label != "Email address" || b.NameAttr != "email" || b.CSS != "#em" {
		t.Fatalf("field bundle %s", raw)
	}

	mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: "text=Generated"}, Common: Common{Observe: "none"}}))
	ts = collect()
	if len(ts) != 1 || strings.Contains(string(ts[0].Bundle(nil)), "r123456") {
		t.Fatalf("a generated id was used: %s", ts[0].Bundle(nil))
	}

	mustOK(t, p.Click(ctx, ClickOptions{Locator: Locator{Target: `role=button[name="Inner"]`}, Common: Common{Observe: "none"}}))
	ts = collect()
	b.Shadow = nil
	if len(ts) == 1 {
		_ = json.Unmarshal(ts[0].Bundle(nil), &b)
	}
	if len(ts) != 1 || len(b.Shadow) != 1 || !strings.HasPrefix(b.Shadow[0], "my-card") {
		t.Fatalf("shadow bundle %+v", ts)
	}

	// The cost of a bundle: clicks with a sink against clicks without.
	const n = 15
	measure := func(withSink bool) time.Duration {
		var ds []time.Duration
		for range n {
			c := tctx(t)
			if withSink {
				c = WithTargetSink(c, func(ResolvedTarget) {})
			}
			start := time.Now()
			mustOK(t, p.Click(c, ClickOptions{Locator: Locator{Target: `[data-testid="save-btn"]`}, Common: Common{Observe: "none"}}))
			ds = append(ds, time.Since(start))
		}
		sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
		return ds[n/2]
	}
	without, with := measure(false), measure(true)
	t.Logf("median click: %v without a locator bundle, %v with one (difference %v)", without, with, with-without)
}
