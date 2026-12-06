package agent

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/stealth"
	"github.com/sahilparekh/reya-browser/internal/stealth/proxy"
	"github.com/sahilparekh/reya-browser/internal/tools"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// ---- session ----

func (a *Agent) session(ctx context.Context, c *tools.Call) (*tools.Result, error) {
	p, bad := decode[tools.SessionParams](a, ctx, c)
	if bad != nil {
		return bad, nil
	}
	mgr := a.svc.Manager()
	caller := CallerOf(ctx, c)
	name := p.Name
	if name == "" {
		name = c.Session
	}
	switch p.Action {
	case "create":
		return a.sessionCreate(ctx, c, p)
	case "list":
		res := mgr.List(caller)
		notes := a.remoteSessions(ctx, caller, &res)
		out, err := a.finish(ctx, c, &tools.Result{OK: true, Data: res, Text: renderSessions(res)}, nil, nil)
		if out != nil {
			out.Notices = append(out.Notices, notes...)
		}
		return out, err
	case "get":
		info, sn, err := mgr.Get(ctx, caller, name)
		if err != nil {
			return a.finish(ctx, c, nil, sn, err)
		}
		return a.finish(ctx, c, &tools.Result{OK: true, Session: info.Name, Data: info, Text: sessionLine(info)}, sn, nil)
	case "close":
		res, sn, err := a.svc.CloseSession(ctx, caller, name, false)
		if err != nil {
			return a.finish(ctx, c, nil, sn, err)
		}
		return a.finish(ctx, c, &tools.Result{OK: true, Session: res.Name, Changed: true, Data: res}, sn, nil)
	case "release":
		res, sn, err := mgr.Release(ctx, caller, name, false)
		if err != nil {
			return a.finish(ctx, c, nil, sn, err)
		}
		return a.finish(ctx, c, &tools.Result{OK: true, Session: res.Session, Data: res}, sn, nil)
	case "renew":
		ttl := time.Duration(p.LeaseTTLS) * time.Second
		res, sn, err := mgr.Renew(ctx, caller, name, ttl)
		if err != nil {
			return a.finish(ctx, c, nil, sn, err)
		}
		return a.finish(ctx, c, &tools.Result{OK: true, Data: res}, sn, nil)
	case "configure":
		if err := unsupportedSessionParams(p, true); err != nil {
			return a.fail(ctx, c, err)
		}
		if len(p.Block) == 0 {
			return a.fail(ctx, c, invalid("nothing to configure", `pass "block", for example ["images","fonts"]`))
		}
		return a.run(ctx, c, name, session.Drive, func(ctx context.Context, b *runtime.Browser) (*tools.Result, error) {
			return blockAssets(ctx, b, p.Block)
		})
	}
	return a.fail(ctx, c, invalid(fmt.Sprintf("unknown action %q", p.Action), "use create, list, get, close, configure, release or renew"))
}

// unsupportedSessionParams refuses the session settings this build cannot apply.
func unsupportedSessionParams(p tools.SessionParams, configure bool) error {
	switch {
	case configure && (p.Engine != "" || p.Headless != nil || p.Viewport != "" || len(p.Permissions) > 0 || p.Profile != "" ||
		p.Proxy != "" || p.ProxySecret != "" || p.Humanize != "" || p.Locale != "" || p.Timezone != ""):
		return invalid("these settings apply when a session starts", `close the session and create it again with them; configure only changes "block"`)
	}
	return nil
}

func (a *Agent) sessionCreate(ctx context.Context, c *tools.Call, p tools.SessionParams) (*tools.Result, error) {
	if err := unsupportedSessionParams(p, false); err != nil {
		return a.fail(ctx, c, err)
	}
	cfg := session.Config{Name: p.Name, Profile: p.Profile, CreateProfile: p.Profile != "", Engine: p.Engine,
		Headless: p.Headless, Permissions: p.Permissions, LeaseTTL: time.Duration(p.LeaseTTLS) * time.Second,
		Proxy: strings.TrimSpace(p.Proxy), ProxySecret: strings.TrimSpace(p.ProxySecret), Input: p.Humanize,
		Locale: strings.TrimSpace(p.Locale), Timezone: strings.TrimSpace(p.Timezone)}
	if cfg.Locale != "" || cfg.Timezone != "" {
		// Checked before a browser starts; the persona takes the canonical spelling.
		g, err := stealth.Geo{Locale: cfg.Locale, Timezone: cfg.Timezone}.Normalize()
		if err != nil {
			return a.fail(ctx, c, err)
		}
		cfg.Locale, cfg.Timezone = g.Locale, g.Timezone
	}
	if p.Viewport != "" {
		vp, err := parseViewport(p.Viewport)
		if err != nil {
			return a.fail(ctx, c, err)
		}
		cfg.Viewport = vp
	}
	caller := CallerOf(ctx, c)
	s, sn, err := a.svc.Manager().Create(ctx, caller, cfg)
	if err != nil {
		return a.finish(ctx, c, nil, sn, err)
	}
	if len(p.Block) > 0 {
		r, err := a.run(ctx, c, s.Name(), session.Drive, func(ctx context.Context, b *runtime.Browser) (*tools.Result, error) {
			return blockAssets(ctx, b, p.Block)
		})
		if err != nil || r.Error != nil {
			return r, err
		}
	}
	info, sn2, err := a.svc.Manager().Get(ctx, caller, s.Name())
	sn = append(sn, sn2...)
	if err != nil {
		return a.finish(ctx, c, nil, sn, err)
	}
	return a.finish(ctx, c, &tools.Result{OK: true, Session: info.Name, Changed: true, Data: info, Text: sessionLine(info)}, sn, nil)
}

// blockKinds maps the block values the session tool offers onto the request router's resource
// types.
var blockKinds = map[string]string{"images": "image", "fonts": "font", "media": "media"}

func blockAssets(ctx context.Context, b *runtime.Browser, kinds []string) (*tools.Result, error) {
	var assets []string
	ads := false
	for _, k := range kinds {
		if k == "ads" {
			ads = true
			continue
		}
		t, ok := blockKinds[k]
		if !ok {
			return nil, invalid(fmt.Sprintf("cannot block %q", k), "block takes images, fonts, media and ads")
		}
		assets = append(assets, t)
	}
	data := map[string]any{}
	if len(assets) > 0 {
		info, err := b.Session().Router.BlockAssets(ctx, assets)
		if err != nil {
			return nil, err
		}
		data["rule"] = info
	}
	if ads {
		n, err := b.Session().Router.SetBlockedURLs(ctx, nil, true)
		if err != nil {
			return nil, err
		}
		data["blocked_patterns"] = n
	}
	return &tools.Result{OK: true, Changed: true, Data: data}, nil
}

func parseViewport(s string) (*session.Viewport, error) {
	w, h, ok := strings.Cut(strings.ToLower(strings.TrimSpace(s)), "x")
	wi, err1 := strconv.Atoi(w)
	hi, err2 := strconv.Atoi(h)
	if !ok || err1 != nil || err2 != nil || wi < 200 || hi < 200 || wi > 7680 || hi > 4320 {
		return nil, invalid(fmt.Sprintf("viewport %q is not a size such as 1280x800", s), `pass "viewport": "1280x800"`)
	}
	return &session.Viewport{Width: wi, Height: hi}, nil
}

// sessionLine describes a session in one line, including its window mode.
func sessionLine(s session.Info) string {
	line := fmt.Sprintf("%s %s · %s", s.Name, s.State, s.Engine)
	if s.Node != "" {
		line += " · node " + s.Node
	}
	if s.Profile != "" {
		line += " · profile " + s.Profile
	}
	line += " · " + modeName(s.Headless) + fmt.Sprintf(" · %d tabs", s.Tabs)
	if s.URL != "" {
		line += " · " + clip(s.URL, 200)
	}
	if s.Lease != nil {
		line += " · leased to " + s.Lease.Owner
	}
	if p := s.Paused; p != nil {
		line += fmt.Sprintf(" · paused by %s for %ds (%s", p.By, p.AgeS, p.Kind)
		if p.Private {
			line += ", page hidden"
		}
		line += ")"
	}
	if s.Input != "" {
		line += " · input " + s.Input
	}
	if s.Proxy != "" {
		line += " · proxy " + proxy.MaskURL(s.Proxy)
	}
	if id := s.Identity; id != nil {
		if id.Locale != "" || id.Timezone != "" {
			line += " · persona " + strings.Trim(id.Locale+" "+id.Timezone, " ")
		}
		if id.WorkerFailures > 0 {
			line += fmt.Sprintf(" · %d of %d worker identity overrides failed (%s)", id.WorkerFailures, id.WorkerOverrides, clip(id.WorkerError, 120))
		}
	}
	if len(s.ScriptedSites) > 0 {
		line += " · scripted sites " + clip(strings.Join(s.ScriptedSites, ", "), 200)
	}
	return line
}

func renderSessions(res session.ListResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d of %d sessions running\n", res.Running, res.Limit)
	for _, s := range res.Sessions {
		b.WriteString(sessionLine(s) + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// ---- profile ----

func (a *Agent) profile(ctx context.Context, c *tools.Call) (*tools.Result, error) {
	p, bad := decode[tools.ProfileParams](a, ctx, c)
	if bad != nil {
		return bad, nil
	}
	st := a.svc.Profiles()
	var (
		data any
		err  error
	)
	switch p.Action {
	case "list":
		var ps []profile.Info
		ps, err = st.List()
		if err == nil && a.router != nil {
			data, text, notes := a.remoteProfiles(ctx, CallerOf(ctx, c), ps)
			out, ferr := a.finish(ctx, c, &tools.Result{OK: true, Data: data, Text: text}, nil, nil)
			if out != nil {
				out.Notices = append(out.Notices, notes...)
			}
			return out, ferr
		}
		if err == nil {
			return a.finish(ctx, c, &tools.Result{OK: true, Data: map[string]any{"profiles": ps}, Text: renderProfiles(ps)}, nil, nil)
		}
	case "get":
		data, err = st.Get(p.Name)
	case "create":
		data, err = st.Create(p.Name, profile.CreateOptions{})
	case "clone":
		data, err = st.Clone(p.Name, p.To, profile.CloneOptions{CarryState: runtime.ProfileSiteState()})
	case "rename":
		data, err = st.Rename(p.Name, p.To)
	case "delete":
		data, err = st.Delete(p.Name, profile.DeleteOptions{Confirm: p.Confirm})
	default:
		err = invalid(fmt.Sprintf("unknown action %q", p.Action), "use list, get, create, clone, rename or delete")
	}
	if err != nil {
		return a.fail(ctx, c, err)
	}
	return a.finish(ctx, c, &tools.Result{OK: true, Changed: p.Action != "get", Data: data}, nil, nil)
}

func renderProfiles(ps []profile.Info) string {
	if len(ps) == 0 {
		return `no saved profiles; open(url=…, profile="name") creates one`
	}
	var b strings.Builder
	for _, p := range ps {
		line := p.Name + " · " + p.Engine
		if p.InUseBy != "" {
			line += " · in use by " + p.InUseBy
		}
		if !p.LastUsedAt.IsZero() {
			line += " · last used " + p.LastUsedAt.Format(time.DateOnly)
		}
		b.WriteString(line + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// ---- secret ----

// secretMeta is what an agent may know about a secret: never its value.
type secretMeta struct {
	Name       string     `json:"name"`
	Kind       string     `json:"kind"`
	Domains    []string   `json:"domains"`
	Sessions   []string   `json:"sessions,omitempty"`
	Note       string     `json:"note,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	Usable     bool       `json:"usable"`
}

func toSecretMeta(m vault.Meta) secretMeta {
	d := m.Domains
	if m.AnyDomain && len(d) == 0 {
		d = []string{"*"}
	}
	return secretMeta{Name: m.Name, Kind: string(m.Kind), Domains: d, Sessions: m.Sessions, Note: m.Note,
		LastUsedAt: m.LastUsedAt, Usable: m.Readable && !m.Stale}
}

func (a *Agent) secret(ctx context.Context, c *tools.Call) (*tools.Result, error) {
	p, bad := decode[tools.SecretParams](a, ctx, c)
	if bad != nil {
		return bad, nil
	}
	if a.svc.SecretsSource() == runtime.SourceOff {
		return a.fail(ctx, c, runtime.ErrSecretsOff())
	}
	src := a.svc.Secrets()
	addHint := "Ask the user to run `reya-browser secret add " + nameOr(p.Name) + " --domains " + domainsOr(p.Domains) +
		"` in a terminal; never ask for the value in chat."
	if a.svc.SecretsSource() == runtime.SourceHost {
		addHint = "Ask the user to hand " + nameOr(p.Name) + " over to this session for " + domainsOr(p.Domains) +
			"; never ask for the value in chat."
	}
	sess := c.Session
	var pre []session.Notice
	if sess == "" {
		if info, sn, err := a.svc.Manager().Get(ctx, CallerOf(ctx, c), ""); err == nil {
			sess, pre = info.Name, sn
		}
	}
	// Secrets granted to this agent reach each session it uses: list them before it holds one.
	var granted []vault.Meta
	if h := a.svc.HostSecrets(); h != nil {
		granted = h.Granted(CallerOf(ctx, c).Owner)
	}
	switch p.Action {
	case "list":
		ms := src.List(sess)
		for _, g := range granted {
			if !slices.ContainsFunc(ms, func(m vault.Meta) bool { return m.Name == g.Name }) {
				ms = append(ms, g)
			}
		}
		out := make([]secretMeta, 0, len(ms))
		var b strings.Builder
		for _, m := range ms {
			sm := toSecretMeta(m)
			out = append(out, sm)
			line := fmt.Sprintf("%s (%s) · %s", sm.Name, sm.Kind, strings.Join(sm.Domains, ","))
			if !sm.Usable {
				line += " · unusable; ask the user to add it again"
			}
			b.WriteString(line + "\n")
		}
		if len(out) == 0 {
			b.WriteString("no secrets are stored. " + addHint)
		}
		return a.finish(ctx, c, &tools.Result{OK: true, Data: map[string]any{"secrets": out},
			Text: strings.TrimRight(b.String(), "\n")}, pre, nil)
	case "describe":
		if p.Name == "" {
			return a.finish(ctx, c, nil, pre, tools.MissingParam("name", "describe"))
		}
		m, err := src.Describe(sess, p.Name)
		if err != nil {
			if i := slices.IndexFunc(granted, func(g vault.Meta) bool { return g.Name == p.Name }); i >= 0 {
				return a.finish(ctx, c, &tools.Result{OK: true, Data: toSecretMeta(granted[i])}, pre, nil)
			}
			if action.CodeOf(err) == vault.CodeUnknown {
				err = action.New(vault.CodeUnknown, "no secret named "+p.Name, addHint)
			}
			return a.finish(ctx, c, nil, pre, err)
		}
		return a.finish(ctx, c, &tools.Result{OK: true, Data: toSecretMeta(m)}, pre, nil)
	case "request":
		if p.Name == "" {
			return a.finish(ctx, c, nil, pre, tools.MissingParam("name", "request"))
		}
		if i := slices.IndexFunc(granted, func(g vault.Meta) bool { return g.Name == p.Name }); i >= 0 {
			return a.finish(ctx, c, &tools.Result{OK: true, Data: map[string]any{"status": "exists", "secret": toSecretMeta(granted[i])}}, pre, nil)
		}
		if m, err := src.Describe(sess, p.Name); err == nil && m.Readable && !m.Stale {
			return a.finish(ctx, c, &tools.Result{OK: true, Data: map[string]any{"status": "exists", "secret": toSecretMeta(m)}}, pre, nil)
		}
		return a.requestSecret(ctx, c, sess, pre, p)
	}
	return a.finish(ctx, c, nil, pre, invalid(fmt.Sprintf("unknown action %q", p.Action), "use list, describe or request"))
}

func nameOr(n string) string {
	if n == "" {
		return "NAME"
	}
	return n
}

func domainsOr(d []string) string {
	if len(d) == 0 {
		return "SITE"
	}
	return strings.Join(d, ",")
}
