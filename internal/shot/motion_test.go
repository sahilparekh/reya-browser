package shot

import (
	"context"
	"errors"
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

// motionHead styles a magenta password field on a green page and keeps the
// page's main thread busy about three quarters of the time, so frames,
// timers and protocol calls interleave as they do on a starved machine.
const motionHead = `<!doctype html><html><head><style>
html,body{margin:0;background:#00ff00}
#m{position:absolute;top:50px;left:0;width:150px;height:30px;background:#ff00ff;color:#ff00ff;border:0;outline:0}
`

const motionBusy = `<script>setInterval(()=>{const t=performance.now()+12;while(performance.now()<t){}},16)</script>`

func motionPages() map[string]string {
	field := `</style></head><body><input id="m" type="password" value="hunter22">`
	return map[string]string{
		// A CSS animation of a layout property.
		"app.test/css-left": motionHead + `@keyframes slide{from{left:0}to{left:600px}}
#m{animation:slide .7s linear infinite alternate}` + field + motionBusy + `</body></html>`,
		// A CSS animation of a transform: never a layout shift.
		"app.test/css-transform": motionHead + `@keyframes tx{from{transform:none}to{transform:translateX(600px)}}
#m{animation:tx .7s linear infinite alternate}` + field + motionBusy + `</body></html>`,
		// A CSS transition of a transform, started by a timer.
		"app.test/css-transition": motionHead + `#m{transition:transform .25s linear}#m.on{transform:translateX(600px)}` + field +
			`<script>const m=document.getElementById('m');setInterval(()=>m.classList.toggle('on'),300)</script>` + motionBusy + `</body></html>`,
		// Script moving the field every animation frame, back and forth.
		"app.test/raf": motionHead + field +
			`<script>const m=document.getElementById('m');let f=0;(function step(){f++;m.style.left=(f%2?600:0)+'px';requestAnimationFrame(step)})()</script>` + motionBusy + `</body></html>`,
		// Script moving the field from a timer, back and forth.
		"app.test/interval": motionHead + field +
			`<script>const m=document.getElementById('m');let on=false;setInterval(()=>{on=!on;m.style.left=on?'600px':'0px'},23)</script>` + motionBusy + `</body></html>`,
		// Script sliding the field from a timer and jumping it back.
		"app.test/sawtooth": motionHead + field +
			`<script>const m=document.getElementById('m');let x=0;setInterval(()=>{x=(x+37)%600;m.style.left=x+'px'},10)</script>` + motionBusy + `</body></html>`,
		// A container that moves the field.
		"app.test/parent": motionHead + `@keyframes slide{from{left:0}to{left:600px}}
#w{position:absolute;top:0;left:0;width:200px;height:120px;animation:slide .5s steps(2) infinite}` +
			`</style></head><body><div id="w"><input id="m" type="password" value="hunter22"></div>` + motionBusy + `</body></html>`,
	}
}

// starve keeps every CPU of this process busy and slows the tab's renderer
// down (test-only emulation) until the test ends. Every CPU of the machine is
// taken, so the test that calls it must hold every browser slot
// (browserslot.AcquireAll): a browser of another test process running beside
// it would be starved as well.
func starve(t *testing.T, s *cdp.Session) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var sink atomic.Uint64
	for range runtime.NumCPU() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			x := uint64(1)
			for ctx.Err() == nil {
				for range 1 << 16 {
					x = x*6364136223846793005 + 1
				}
				sink.Add(x & 1)
			}
		}()
	}
	if err := s.Call(tctx(t), "Emulation.setCPUThrottlingRate", map[string]any{"rate": 4}, nil); err != nil {
		t.Fatalf("throttle: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
}

// motionRounds is how many captures each case takes; MOTION_ROUNDS raises
// it for soak runs.
func motionRounds() int {
	if n, err := strconv.Atoi(os.Getenv("MOTION_ROUNDS")); err == nil && n > 0 {
		return n
	}
	return 4
}

// TestCaptureMovingFieldNeverShows captures fields moved in every way a
// page can move them, under starvation: each capture either fails with
// SCREENSHOT_MASK_FAILED or shows none of the field.
func TestCaptureMovingFieldNeverShows(t *testing.T) {
	chrometest.Require(t)
	browserslot.AcquireAll(t) // starve takes the whole machine
	pages := motionPages()
	e := newEnv(t, pages)
	for _, name := range []string{"css-left", "css-transform", "css-transition", "raf", "interval", "sawtooth", "parent"} {
		t.Run(name, func(t *testing.T) {
			s := e.open(t, "https://app.test/"+name, 0, targets.OpenOptions{})
			starve(t, s)
			failed, clean := 0, 0
			for i := range motionRounds() {
				// Under starvation a capture takes longer than its
				// default budget on a slow runner; only its outcome is
				// judged here.
				o := Options{Format: PNG, Timeout: slow(DefaultTimeout)}
				if i%2 == 0 {
					o.Worlds = e.w // judges animations by their keyframes
				}
				img, err := Capture(tctx(t), s, o)
				if err != nil {
					if !errors.Is(err, ErrMaskFailed) || action.CodeOf(err) != CodeMaskFailed {
						t.Fatalf("capture %d: err = %v, want %s", i, err, CodeMaskFailed)
					}
					failed++
					continue
				}
				if n := count(decodeAny(t, img), isMagenta); n > 0 {
					t.Fatalf("capture %d: %d pixels of the moving field show (%d attempts)", i, n, img.Attempts)
				}
				clean++
			}
			t.Logf("%s: %d failed closed, %d fully masked", name, failed, clean)
		})
	}
}

// TestCaptureStillAnimationsDoNotBlock: animations that move nothing (a
// pulsing glow on the field, a drifting page background) and motion away
// from the field do not fail the capture.
func TestCaptureStillAnimationsDoNotBlock(t *testing.T) {
	pages := map[string]string{
		"app.test/still": motionHead + `@keyframes glow{from{box-shadow:0 0 0 #00ff00}to{box-shadow:0 0 6px #00ff00}}
@keyframes drift{from{background-position:0 0}to{background-position:100px 0}}
@keyframes spin{to{transform:rotate(360deg)}}
@keyframes hop{from{left:300px}to{left:500px}}
body{animation:drift 2s linear infinite}
#m{animation:glow .8s ease-in-out infinite alternate}
#spin{position:absolute;top:200px;left:20px;width:40px;height:40px;background:#0000ff;animation:spin 1s linear infinite}
#hop{position:absolute;top:300px;left:300px;width:40px;height:40px;background:#0000ff;animation:hop .5s steps(2) infinite}
</style></head><body><input id="m" type="password" value="hunter22"><div id="spin"></div><div id="hop"></div></body></html>`,
	}
	e := newEnv(t, pages)
	s := e.open(t, "https://app.test/still", 0, targets.OpenOptions{})
	for i := range 3 {
		img, err := Capture(tctx(t), s, Options{Format: PNG, Worlds: e.w})
		if err != nil {
			t.Fatalf("capture %d: %v", i, err)
		}
		if n := count(decodeAny(t, img), isMagenta); n > 0 {
			t.Fatalf("capture %d: %d sensitive pixels left", i, n)
		}
	}
}

// TestCaptureWaitsForAnimationToEnd: a field sliding in once is captured
// after the slide, not refused.
func TestCaptureWaitsForAnimationToEnd(t *testing.T) {
	pages := map[string]string{
		"app.test/slide-in": motionHead + `@keyframes in{from{transform:translateX(400px)}to{transform:none}}
#m.go{animation:in .6s ease-out}` + `</style></head><body><input id="m" type="password" value="hunter22"></body></html>`,
	}
	e := newEnv(t, pages)
	s := e.open(t, "https://app.test/slide-in", 0, targets.OpenOptions{})
	e.eval(t, s, `function(){document.getElementById('m').classList.add('go');return 1}`, nil)
	start := time.Now()
	img, err := Capture(tctx(t), s, Options{Format: PNG, Worlds: e.w})
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	if n := count(decodeAny(t, img), isMagenta); n > 0 {
		t.Fatalf("%d sensitive pixels left", n)
	}
	if img.Attempts < 2 {
		t.Errorf("attempts = %d, want the first refused while the field slid", img.Attempts)
	}
	t.Logf("captured after %d attempts in %v", img.Attempts, time.Since(start))
}

func TestStillProperty(t *testing.T) {
	for _, p := range []string{"opacity", "background-color", "border-top-color", "border-inline-start-color", "box-shadow", " Color "} {
		if !stillProperty(p) {
			t.Errorf("%q should move nothing", p)
		}
	}
	for _, p := range []string{"transform", "translate", "left", "margin-top", "width", "text-shadow", "filter", "--x", "all", ""} {
		if stillProperty(p) {
			t.Errorf("%q can move a field", p)
		}
	}
}

func TestTreeRelatives(t *testing.T) {
	// Document 0: #document(1) > html(2) > body(3) > {div(4) > input(5), iframe(6)};
	// document 1 (in the iframe): #document(10) > div(11) > input(12).
	res := &snapshotResult{Strings: []string{"none", "matrix(1, 0, 0, 1, 5, 0)"}}
	res.Documents = make([]snapshotDoc, 2)
	d0 := &res.Documents[0]
	d0.Nodes.BackendNodeID = []int64{1, 2, 3, 4, 5, 6}
	d0.Nodes.ParentIndex = []int64{-1, 0, 1, 2, 3, 2}
	d0.Nodes.ContentDocumentIndex.Index = []int64{5}
	d0.Nodes.ContentDocumentIndex.Value = []int64{1}
	d0.Layout.NodeIndex = []int64{3, 4}
	d0.Layout.Styles = [][]int64{{0, 1, 0, 0, 0}, {0, 0, 0, 0, 0}} // the div is transformed
	d1 := &res.Documents[1]
	d1.Nodes.BackendNodeID = []int64{10, 11, 12}
	d1.Nodes.ParentIndex = []int64{-1, 0, 1}
	tr := buildTree(res)

	got := map[cdproto.BackendNodeID]bool{}
	tr.relatives(4, got)
	for _, id := range []cdproto.BackendNodeID{1, 2, 3, 4, 5} {
		if !got[id] {
			t.Errorf("relatives of the div miss %d", id)
		}
	}
	if got[6] || got[12] {
		t.Errorf("relatives of the div include unrelated nodes: %v", got)
	}
	up := map[cdproto.BackendNodeID]bool{}
	tr.ancestors(12, up)
	for _, id := range []cdproto.BackendNodeID{12, 11, 10, 6, 3, 2, 1} {
		if !up[id] {
			t.Errorf("ancestors of the frame's input miss %d (the frame's document hangs under its owner)", id)
		}
	}
	if !tr.transformed(5) || tr.transformed(12) || tr.transformed(3) {
		t.Errorf("transformed: input %v, frame input %v, body %v", tr.transformed(5), tr.transformed(12), tr.transformed(3))
	}
	var nilTree *tree
	one := map[cdproto.BackendNodeID]bool{}
	nilTree.relatives(7, one)
	if len(one) != 1 || !one[7] || nilTree.transformed(7) {
		t.Errorf("a missing tree knows only the node itself: %v", one)
	}
}
