package detect

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/targets"
)

// recView is what the recording probe page (probe/rec.html) saw, from the page's own world.
type recView struct {
	Seq          int      `json:"seq"`
	Globals      []string `json:"globals"`
	Foreign      []string `json:"foreign"`
	ForeignCount int      `json:"foreignCount"`
	Messages     []string `json:"messages"`
	Patched      []string `json:"patched"`
	Resources    []string `json:"resources"`
	Frames       int      `json:"frames"`
	RRAttrs      int      `json:"rrAttrs"`
}

// recDwell is how long the recording probe runs while recorded: long enough for many batches, a
// full snapshot on request and the page's changes to a password field, a style sheet, a shadow
// root and its address.
const recDwell = 3 * time.Second

// recordingChecks opens the recording probe while the DOM recorder runs and checks that the page
// saw nothing of it. Timing is not checked: recording costs the page's main thread some time,
// which a page can measure only against a baseline it does not have.
func (h *Harness) recordingChecks(ctx context.Context) ([]Check, error) {
	batches, bytes := h.domBatches.Load(), h.domBytes.Load()
	tg, err := h.m.Open(ctx, "https://"+ProbeHost+"/probe/rec.html", targets.OpenOptions{})
	if err != nil {
		return nil, fmt.Errorf("detect: opening the recording probe: %w", err)
	}
	s := tg.Session()
	defer h.closeTab(tg.ID())
	var first recView
	if err := h.readJSON(ctx, s, "rec", func(raw string) bool { return json.Unmarshal([]byte(raw), &first) == nil }); err != nil {
		return nil, fmt.Errorf("detect: the recording probe did not report: %w", err)
	}
	select {
	case <-time.After(recDwell / 2):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	// A full snapshot while the page runs: rrweb's snapshot walks every node and style sheet.
	snapErr := h.dom.Snapshot(ctx, s)
	select {
	case <-time.After(recDwell / 2):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var v recView
	if err := h.readJSON(ctx, s, "rec", func(raw string) bool {
		return json.Unmarshal([]byte(raw), &v) == nil && v.Seq >= first.Seq+10
	}); err != nil {
		return nil, fmt.Errorf("detect: the recording probe stopped reporting: %w", err)
	}
	nb, nby := h.domBatches.Load()-batches, h.domBytes.Load()-bytes

	c := &checker{}
	var active []string
	if nb == 0 {
		active = append(active, "the recorder sent nothing, so the other recording checks prove nothing")
	}
	if snapErr != nil {
		active = append(active, "a full snapshot could not be asked for: "+snapErr.Error())
	}
	c.add("recording", "recording.active", active, fmt.Sprintf("%d batches, %d bytes of events in %s", nb, nby, recDwell))
	list := func(xs []string) []string {
		if len(xs) == 0 {
			return nil
		}
		return []string{strings.Join(xs, ", ")}
	}
	c.add("recording", "recording.globals", list(v.Globals), fmt.Sprintf("%d new globals", len(v.Globals)))
	var dom []string
	if v.ForeignCount > 0 {
		dom = append(dom, fmt.Sprintf("%d changes the page did not make: %s", v.ForeignCount, strings.Join(v.Foreign, ", ")))
	}
	if v.RRAttrs > 0 {
		dom = append(dom, fmt.Sprintf("%d elements marked by the recorder", v.RRAttrs))
	}
	if v.Frames > 0 {
		dom = append(dom, fmt.Sprintf("%d frames added", v.Frames))
	}
	c.add("recording", "recording.dom", dom, fmt.Sprintf("%d foreign changes, %d marks, %d frames", v.ForeignCount, v.RRAttrs, v.Frames))
	c.add("recording", "recording.prototypes", list(v.Patched), fmt.Sprintf("%d built-ins look patched", len(v.Patched)))
	c.add("recording", "recording.messages", list(v.Messages), fmt.Sprintf("%d messages", len(v.Messages)))
	c.add("recording", "recording.requests", list(v.Resources), fmt.Sprintf("%d requests", len(v.Resources)))
	return c.checks, nil
}
