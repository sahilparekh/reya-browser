package agent

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/runtime"
)

// A GET form puts the typed value in the next page's address. A page that sends its full
// address as the referrer (Referrer-Policy unsafe-url or no-referrer-when-downgrade, both
// common on sites that want full referrers in their analytics) hands that address to the next
// site the tab goes to, in the Referer header and in document.referrer. The request hook reads
// headers too, so that site is covered (and the tab that went there is covered anyway).

func sec5RefPages(r *rig) {
	html := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, body)
	}
	r.svcSite.HandleFunc("app.test", "GET /sec5/search", func(w http.ResponseWriter, _ *http.Request) {
		html(w, `<!doctype html><meta charset="utf-8"><title>Key</title>
<form action="/sec5/result"><input id="key" name="k" type="text" aria-label="Key"><button>Go</button></form>`)
	})
	r.svcSite.HandleFunc("app.test", "GET /sec5/result", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Referrer-Policy", "no-referrer-when-downgrade")
		html(w, `<!doctype html><meta charset="utf-8"><title>Result</title><p>Saved</p>
<a id="partner" href="https://evil.test/sec5/partner">Our partner</a>`)
	})
	r.svcSite.HandleFunc("evil.test", "GET /sec5/partner", func(w http.ResponseWriter, _ *http.Request) {
		html(w, `<!doctype html><title>Partner</title><p>Partner page</p>`)
	})
}

func TestReviewRefererCarriesSecretToCoveredSite(t *testing.T) {
	r := startRig(t)
	sec5RefPages(r)
	r.must("open", `{"url":"https://app.test/sec5/search"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>","submit":"enter"}`)
	waitSnapshot(r, "Saved", 10*time.Second)
	r.must("click", `{"target":"#partner"}`)
	waitSnapshot(r, "Partner page", 10*time.Second)
	evalRefused(t, r, "on the site the referrer went to",
		`{"expression":"decodeURIComponent(document.referrer).split('').reverse().join('')"}`)
	r.must("tabs", `{"action":"new","url":"https://evil.test/sec5/partner"}`)
	evalRefused(t, r, "in a new tab on the site the referrer went to", `{"expression":"1"}`)
}

// lateMessages is a browser connection on which some messages arrive late: one that hold
// picks is kept back until the first message after picks has gone by, and is handed over a
// moment (wait) after that one. The browser tells a request's raw headers from its network
// process and a page's arrival from another, so the two can come in either order; this fixes
// the order for a test.
type lateMessages struct {
	cdp.Transport
	hold, after func(msg []byte) bool
	wait        time.Duration

	start sync.Once
	out   chan lateMessage
	done  chan struct{}
	stop  sync.Once
	moved atomic.Int32
}

type lateMessage struct {
	msg []byte
	err error
}

func (l *lateMessages) send(m lateMessage) bool {
	select {
	case l.out <- m:
		return true
	case <-l.done:
		return false
	}
}

func (l *lateMessages) pump() {
	var held [][]byte
	for {
		m, err := l.Transport.ReadMessage()
		if err != nil {
			l.send(lateMessage{err: err})
			return
		}
		if l.hold(m) {
			held = append(held, m)
			continue
		}
		if !l.send(lateMessage{msg: m}) {
			return
		}
		if len(held) > 0 && l.after(m) {
			late := held
			held = nil
			time.AfterFunc(l.wait, func() {
				for _, m := range late {
					l.send(lateMessage{msg: m})
				}
				l.moved.Add(1)
			})
		}
	}
}

func (l *lateMessages) ReadMessage() ([]byte, error) {
	l.start.Do(func() { go l.pump() })
	select {
	case m := <-l.out:
		return m.msg, m.err
	case <-l.done:
		return nil, io.EOF
	}
}

func (l *lateMessages) Close() error {
	l.stop.Do(func() { close(l.done) })
	return l.Transport.Close()
}

// The same flow, with the order the failure needs: the raw headers of the request that takes
// the tab to the other site (its Referer, which holds the typed value) are told after the tab
// is told to be there. They are the words of the page that sent the request, one of the
// secret's own, however late they are told: nothing is withheld and no strike is recorded.
// The site the value went to is covered all the same.
func TestReviewRefererToldAfterThePageArrivedIsTheSendersOwn(t *testing.T) {
	late := &lateMessages{
		wait: 400 * time.Millisecond, out: make(chan lateMessage), done: make(chan struct{}),
		hold: func(m []byte) bool {
			return bytes.Contains(m, []byte(`"Network.requestWillBeSentExtraInfo"`)) &&
				bytes.Contains(m, []byte("/sec5/result")) && bytes.Contains(m, []byte("evil.test"))
		},
		after: func(m []byte) bool {
			return bytes.Contains(m, []byte(`"Page.frameNavigated"`)) && bytes.Contains(m, []byte("evil.test/sec5/partner"))
		},
	}
	r := startRigWith(t, func(o *runtime.Options) {
		o.Launch.Transport = func(tr cdp.Transport) cdp.Transport {
			late.Transport = tr
			return late
		}
	})
	sec5RefPages(r)
	r.must("open", `{"url":"https://app.test/sec5/search"}`)
	r.must("fill", `{"target":"#key","value":"<secret>APP_PASS</secret>","submit":"enter"}`)
	waitSnapshot(r, "Saved", 10*time.Second)
	r.must("click", `{"target":"#partner"}`)
	waitSnapshot(r, "Partner page", 10*time.Second)
	for deadline := time.Now().Add(10 * time.Second); late.moved.Load() == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the raw headers of the request were not told late: the test did not test the order")
		}
	}
	// What the late headers bring about is settled by the time the next calls have run.
	time.Sleep(500 * time.Millisecond)
	if snap := waitSnapshot(r, "Partner page", 10*time.Second); !strings.Contains(snap, "Partner page") {
		t.Errorf("the tab no longer shows the page it went to:\n%s", snap)
	}
	noStrikes(t, r, "after a page of the secret's own site sent its address on as a referrer")
	evalRefused(t, r, "on the site the referrer went to",
		`{"expression":"decodeURIComponent(document.referrer).split('').reverse().join('')"}`)
}
