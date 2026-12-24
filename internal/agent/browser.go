package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/page"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/stealth/pace"
	"github.com/sahilparekh/reya-browser/internal/tabs"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// ---- tabs ----

func (a *Agent) tabs(ctx context.Context, c *tools.Call) (*tools.Result, error) {
	p, bad := decode[tools.TabsParams](a, ctx, c)
	if bad != nil {
		return bad, nil
	}
	acc := session.Drive
	if p.Action == "list" || p.Action == "" {
		acc = session.Read
	}
	return a.run(ctx, c, p.Session, acc, func(ctx context.Context, b *runtime.Browser) (*tools.Result, error) {
		return a.tabsCore(ctx, b, p, false)
	})
}

func (a *Agent) tabsCore(ctx context.Context, b *runtime.Browser, p tools.TabsParams, quiet bool) (*tools.Result, error) {
	before := b.Tabs.ActiveTab()
	var paced *tools.Notice
	seq := b.DocumentSeq()
	if p.Action == "new" && strings.TrimSpace(p.URL) != "" {
		n, err := a.pace(ctx, b, p.URL, pace.Navigation)
		if err != nil {
			return nil, err
		}
		paced = n
	}
	req := tabs.TabsRequest{Action: p.Action, Tab: p.Tab, URL: p.URL, Follow: p.Follow}
	late := p.Action == "new" && b.HoldsValue(p.URL)
	if late {
		req.URL = ""
	}
	res, err := b.Tabs.HandleTabs(ctx, req)
	if err != nil {
		return nil, err
	}
	if late {
		pg, _, err := b.Page(res.Active)
		if err != nil {
			return nil, err
		}
		if nav := pg.Navigate(ctx, page.NavigateOptions{Common: page.Common{Observe: "none"}, URL: p.URL}); nav.Error != nil {
			return nil, nav.Error
		}
		if res, err = b.Tabs.HandleTabs(ctx, tabs.TabsRequest{Action: "list"}); err != nil {
			return nil, err
		}
	}
	r := &tools.Result{OK: true, Tab: res.Active, Data: res, Text: renderTabs(res)}
	if p.Action == "new" || p.Action == "close" || (p.Action == "switch" && res.Active != before) {
		r.Changed = true
	}
	if !quiet && res.Active != "" && (p.Action == "switch" || p.Action == "new" || (p.Action == "close" && res.Active != before)) {
		a.observeInto(ctx, b, r, res.Active, "diff", a.maxTokens)
	}
	if paced != nil {
		r.Notices = append(r.Notices, *paced)
	}
	if p.Action == "new" {
		a.checkWall(ctx, b, r, res.Active, seq, p.URL)
	}
	return r, nil
}

// renderTabs renders a tab list, one line per tab.
func renderTabs(res tabs.TabsResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "active %s · follow %s\n", res.Active, res.Follow)
	for _, t := range res.Tabs {
		mark := " "
		if t.Active {
			mark = "*"
		}
		line := fmt.Sprintf("%s %s %s", mark, t.ID, t.Kind)
		if t.Opener != nil && *t.Opener != "" {
			line += " (from " + *t.Opener + ")"
		}
		line += " · " + clip(t.Title, 80) + " · " + clip(t.URL, 200)
		if t.Dialog != "" {
			line += " · dialog " + t.Dialog + " waiting"
		}
		b.WriteString(line + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// ---- dialog ----

// dialogAnswerTimeout bounds answering a dialog.
const dialogAnswerTimeout = 20 * time.Second

func (a *Agent) dialog(ctx context.Context, c *tools.Call) (*tools.Result, error) {
	p, bad := decode[tools.DialogParams](a, ctx, c)
	if bad != nil {
		return bad, nil
	}
	acc := session.Drive
	if p.Action == "list" {
		acc = session.Read
	}
	return a.run(ctx, c, p.Session, acc, func(ctx context.Context, b *runtime.Browser) (*tools.Result, error) {
		return a.dialogCore(ctx, b, p, false)
	})
}

func (a *Agent) dialogCore(ctx context.Context, b *runtime.Browser, p tools.DialogParams, quiet bool) (*tools.Result, error) {
	req := tabs.DialogRequest{Action: p.Action, ID: p.ID, Kind: p.Kind, Account: p.Account}
	if p.Text != "" {
		t := p.Text
		req.Text = &t
	}
	// An answer is one browser call (after a prompt's placeholders are resolved): bound it, so
	// a page that stopped responding cannot hold the call.
	dctx, cancel := context.WithTimeout(ctx, dialogAnswerTimeout)
	defer cancel()
	res, err := b.Tabs.HandleDialog(dctx, req)
	if err != nil {
		return nil, err
	}
	r := &tools.Result{OK: true, Tab: res.Tab, Data: res}
	if p.Action == "list" {
		r.Text = renderDialogs(res.Pending)
		return r, nil
	}
	r.Changed = true
	if !quiet && res.Tab != "" {
		a.observeInto(ctx, b, r, res.Tab, "diff", a.maxTokens)
	}
	return r, nil
}

func renderDialogs(ds []tabs.Dialog) string {
	if len(ds) == 0 {
		return "no dialog is waiting"
	}
	var b strings.Builder
	for _, d := range ds {
		line := fmt.Sprintf("%s %s on %s", d.ID, d.Kind, d.Tab)
		switch {
		case d.Type != "":
			line += fmt.Sprintf(" · %s: %q", d.Type, clip(d.Message, 300))
		case d.Title != "":
			line += fmt.Sprintf(" · %q, %d accounts", clip(d.Title, 200), len(d.Accounts))
		case d.Mode != "":
			line += " · file chooser (" + d.Mode + ")"
		}
		b.WriteString(line + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// ---- downloads ----

func (a *Agent) downloads(ctx context.Context, c *tools.Call) (*tools.Result, error) {
	p, bad := decode[tools.DownloadsParams](a, ctx, c)
	if bad != nil {
		return bad, nil
	}
	return a.run(ctx, c, p.Session, session.Read, func(ctx context.Context, b *runtime.Browser) (*tools.Result, error) {
		res, err := b.Tabs.HandleDownloads(ctx, tabs.DownloadsRequest{Action: p.Action, ID: p.ID, TimeoutMS: p.TimeoutMS})
		if err != nil {
			return nil, err
		}
		// A download's name and address are its tab's to choose: each is shown as that tab's
		// text may be, whatever tab this call is for.
		res.Downloads = slices.Clone(res.Downloads)
		for i := range res.Downloads {
			d := &res.Downloads[i]
			d.Name, d.Path, d.URL, d.Error = b.Shown(d.Tab, d.Name), b.Shown(d.Tab, d.Path), b.Shown(d.Tab, d.URL), b.Shown(d.Tab, d.Error)
		}
		r := &tools.Result{OK: true, Data: res, Text: renderDownloads(res)}
		for _, d := range res.Downloads {
			if d.Path != "" && d.State == "completed" {
				r.Artifacts = append(r.Artifacts, tools.Artifact{Kind: "download", ID: d.ID, Path: d.Path, Bytes: d.Bytes})
			}
		}
		return r, nil
	})
}

func renderDownloads(res tabs.DownloadsResult) string {
	if len(res.Downloads) == 0 {
		return "no downloads yet"
	}
	var b strings.Builder
	for _, d := range res.Downloads {
		line := fmt.Sprintf("%s %s · %s · %d bytes", d.ID, d.State, clip(d.Name, 120), d.Bytes)
		if d.Error != "" {
			line += " · " + clip(d.Error, 200)
		}
		b.WriteString(line + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}
