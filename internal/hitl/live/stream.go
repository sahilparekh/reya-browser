package live

import (
	"context"
	"errors"
	"sync"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/page"

	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// frame is the latest picture of a tab.
type frame struct {
	seq  uint32
	meta Meta
	msg  []byte // the encoded binary message, shared by every viewer (read-only)
	at   time.Time
}

// stream is one screencast of one tab, shared by every viewer of that tab. It starts with the
// first viewer and stops a moment after the last one leaves.
type stream struct {
	h         *Hub
	key       streamKey
	cs        *cdp.Session
	ackEvery  time.Duration
	quality   int64
	maxW      int64
	maxH      int64
	acks      chan int64
	done      chan struct{} // closed when the stream stops
	stopOnce  sync.Once
	removeEvs []func()

	mu       sync.Mutex
	viewers  map[*viewer]struct{}
	latest   *frame
	seq      uint32
	metas    [8]frame // recent frames' metadata by seq, for mapping input
	hidden   bool
	stopping *time.Timer
	settle   *time.Timer
	dropped  uint64
}

type streamKey struct{ session, tab string }

func newStream(h *Hub, key streamKey, cs *cdp.Session) *stream {
	return &stream{h: h, key: key, cs: cs, ackEvery: time.Second / time.Duration(h.o.FPS),
		quality: int64(h.o.Quality), maxW: int64(h.o.MaxWidth), maxH: int64(h.o.MaxHeight),
		acks: make(chan int64, 32), done: make(chan struct{}), viewers: map[*viewer]struct{}{}}
}

// start subscribes to the tab's frames and asks the browser for them.
func (s *stream) start(ctx context.Context) error {
	rf := s.cs.OnEvent("Page.screencastFrame", s.onFrame)
	rv := s.cs.OnEvent("Page.screencastVisibilityChanged", s.onVisibility)
	s.mu.Lock()
	s.removeEvs = append(s.removeEvs, rf, rv)
	s.mu.Unlock()
	select {
	case <-s.done:
		s.removeHandlers()
		return errors.New("live: the stream stopped while starting")
	default:
	}
	s.dropped = s.cs.DroppedEvents()
	if err := s.startCast(ctx); err != nil {
		s.removeHandlers()
		return err
	}
	s.h.track(s.ackLoop)
	s.h.track(s.watch)
	return nil
}

func (s *stream) startCast(ctx context.Context) error {
	yes := true
	q := s.quality
	_, err := cdproto.Call(ctx, s.cs, page.StartScreencast, page.StartScreencastParams{
		Format: page.StartScreencastFormatJpeg, Quality: &q, MaxWidth: s.maxW, MaxHeight: s.maxH,
		EveryNthFrame: 1, SendLastFrame: &yes,
	})
	return err
}

// removeHandlers drops the event handlers. It must not run with s.mu held: removing a handler
// waits for a run of it, which may need s.mu.
func (s *stream) removeHandlers() {
	s.mu.Lock()
	rs := s.removeEvs
	s.removeEvs = nil
	s.mu.Unlock()
	for _, r := range rs {
		r()
	}
}

// onFrame runs on the protocol session's event goroutine: it decodes the frame, keeps it as the
// latest, wakes the viewers and queues the acknowledgement. It must return quickly.
func (s *stream) onFrame(ev cdp.Event) {
	var f page.EventScreencastFrame
	if err := jsonv2.Unmarshal(ev.Params, &f); err != nil || f.Metadata == nil {
		return
	}
	select {
	case s.acks <- f.SessionID:
	default:
	}
	m := Meta{DeviceWidth: f.Metadata.DeviceWidth, DeviceHeight: f.Metadata.DeviceHeight,
		PageScale: f.Metadata.PageScaleFactor, OffsetTop: f.Metadata.OffsetTop,
		ScrollX: f.Metadata.ScrollOffsetX, ScrollY: f.Metadata.ScrollOffsetY, Tab: s.key.tab}
	if t := float64(f.Metadata.Timestamp); t > 0 {
		m.TS = int64(t * 1000)
	}
	if m.TS == 0 {
		m.TS = time.Now().UnixMilli()
	}
	s.publish(m, f.Data, true)
}

// publish makes a picture the latest frame and wakes the viewers. fromCast marks a screencast
// frame.
func (s *stream) publish(m Meta, jpeg []byte, fromCast bool) {
	s.mu.Lock()
	s.seq++
	fr := &frame{seq: s.seq, meta: m, msg: encodeFrame(s.seq, m, jpeg), at: time.Now()}
	s.latest = fr
	s.metas[fr.seq%uint32(len(s.metas))] = frame{seq: fr.seq, meta: m}
	vs := make([]*viewer, 0, len(s.viewers))
	for v := range s.viewers {
		vs = append(vs, v)
	}
	if fromCast && s.settle != nil {
		s.settle.Stop() // a new frame came: the page is not quiet yet
	}
	s.mu.Unlock()
	for _, v := range vs {
		v.wake()
	}
}

// settleAfter is how long a stream waits after the last screencast frame before it takes a still.
const settleAfter = 400 * time.Millisecond

func (s *stream) armSettle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settle == nil {
		s.settle = time.AfterFunc(settleAfter, s.settleCapture)
	} else {
		s.settle.Reset(settleAfter)
	}
}

func (s *stream) settleCapture() {
	select {
	case <-s.done:
		return
	default:
	}
	s.capture(false)
}

// capture takes a still of the tab and publishes it as a frame: on a viewer's first look at a
// page that is not changing, and after a burst of screencast frames.
func (s *stream) capture(initial bool) {
	if initial {
		s.mu.Lock()
		have := s.latest != nil
		s.mu.Unlock()
		if have {
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go func() {
		select {
		case <-s.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	lm, err := cdproto.Call(ctx, s.cs, page.GetLayoutMetrics, cdproto.Empty{})
	if err != nil || lm.CSSVisualViewport == nil {
		return
	}
	yes, no := true, false
	q := s.quality
	shot, err := cdproto.Call(ctx, s.cs, page.CaptureScreenshot, page.CaptureScreenshotParams{
		Format: page.CaptureScreenshotFormatJpeg, Quality: &q, FromSurface: &yes, CaptureBeyondViewport: &no,
		OptimizeForSpeed: &yes,
	})
	if err != nil || len(shot.Data) == 0 {
		return
	}
	vv := lm.CSSVisualViewport
	scale := vv.Scale
	if scale <= 0 {
		scale = 1
	}
	m := Meta{DeviceWidth: vv.ClientWidth * scale, DeviceHeight: vv.ClientHeight * scale, PageScale: scale,
		ScrollX: vv.PageX, ScrollY: vv.PageY, TS: time.Now().UnixMilli(), Tab: s.key.tab, Still: true}
	if initial {
		s.mu.Lock()
		have := s.latest != nil
		s.mu.Unlock()
		if have {
			return
		}
	}
	s.publish(m, shot.Data, false)
}

func (s *stream) onVisibility(ev cdp.Event) {
	var v page.EventScreencastVisibilityChanged
	if jsonv2.Unmarshal(ev.Params, &v) != nil {
		return
	}
	s.mu.Lock()
	s.hidden = !v.Visible
	s.mu.Unlock()
	s.h.broadcastStatus(s.key.session)
}

// ackLoop acknowledges frames, no faster than the configured frame rate: the browser sends the
// next frame only after an acknowledgement, so this paces the whole screencast.
func (s *stream) ackLoop() {
	var last time.Time
	for {
		select {
		case <-s.done:
			return
		case id := <-s.acks:
			wait := time.Until(last.Add(s.ackEvery))
			if wait > 0 {
				select {
				case <-s.done:
					return
				case <-time.After(wait):
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _ = cdproto.Call(ctx, s.cs, page.ScreencastFrameAck, page.ScreencastFrameAckParams{SessionID: id})
			cancel()
			last = time.Now()
			if wait > 0 {
				// Frames came faster than they are passed on, so the browser may have dropped the
				// last paint of the burst: a still taken once the page is quiet shows it.
				s.armSettle()
			}
		}
	}
}

// watch ends the stream when the tab goes away, and restarts the screencast when the protocol
// session shed one of its frames (a frame never acknowledged would stop the screencast).
func (s *stream) watch() {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-s.cs.Done():
			s.h.endStream(s, "the tab closed")
			return
		case <-t.C:
			if d := s.cs.DroppedEvents(); d != s.dropped {
				s.dropped = d
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_, _ = cdproto.Call(ctx, s.cs, page.StopScreencast, cdproto.Empty{})
				_ = s.startCast(ctx)
				cancel()
			}
		}
	}
}

// stop ends the screencast. It is called once, by the hub, after the stream left its map.
func (s *stream) stop() {
	s.stopOnce.Do(func() {
		close(s.done)
		s.mu.Lock()
		if s.settle != nil {
			s.settle.Stop()
		}
		if s.stopping != nil {
			s.stopping.Stop()
		}
		s.mu.Unlock()
		s.removeHandlers()
		select {
		case <-s.cs.Done():
		default:
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _ = cdproto.Call(ctx, s.cs, page.StopScreencast, cdproto.Empty{})
			cancel()
		}
	})
}

// metaFor returns the metadata of frame seq when it is recent, else that of the latest frame.
func (s *stream) metaFor(seq uint32) (Meta, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if seq != 0 {
		if f := s.metas[seq%uint32(len(s.metas))]; f.seq == seq {
			return f.meta, true
		}
	}
	if s.latest == nil {
		return Meta{}, false
	}
	return s.latest.meta, true
}
