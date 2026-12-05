package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Class is how a difference between two snapshots affects users of the old one.
type Class string

const (
	// Breaking: something a user may rely on was removed, renamed, narrowed or changed in type.
	Breaking Class = "breaking"
	// Additive: something new that old users can ignore.
	Additive Class = "additive"
	// Changed: a difference in an experimental or documentary part (descriptions, the event
	// types found in the code) that needs no acknowledgement.
	Changed Class = "changed"
)

// Change is one difference between two snapshots. ID is stable, so a breaking change can be
// acknowledged by listing it.
type Change struct {
	Class Class
	ID    string
	Text  string
}

type differ struct{ out []Change }

func (d *differ) add(c Class, id, format string, args ...any) {
	d.out = append(d.out, Change{Class: c, ID: id, Text: fmt.Sprintf(format, args...)})
}

// compare lists what changed from old to cur, breaking changes first.
func compare(old, cur *Surface) []Change {
	d := &differ{}
	if old.API != cur.API {
		d.add(Breaking, fmt.Sprintf("api:%d:changed", old.API), "the API version changed from %d to %d", old.API, cur.API)
	}
	if old.ClientHeader != cur.ClientHeader {
		d.add(Breaking, "client_header:changed", "the client header changed from %s to %s", old.ClientHeader, cur.ClientHeader)
	}
	d.tools(old.Tools, cur.Tools)
	d.envelope(old.Envelope, cur.Envelope)
	d.errorCodes(old.ErrorCodes, cur.ErrorCodes)
	d.events(old.Events, cur.Events)
	d.routes(old.Routes, cur.Routes)
	d.config(old.Config, cur.Config)
	d.env(old.Env, cur.Env)
	d.cli(old.CLI, cur.CLI)
	d.exitCodes(old.ToolExitCodes, cur.ToolExitCodes)
	order := map[Class]int{Breaking: 0, Additive: 1, Changed: 2}
	sort.SliceStable(d.out, func(i, j int) bool { return order[d.out[i].Class] < order[d.out[j].Class] })
	return d.out
}

// ---- tools and their arguments ----

// param is one flattened argument of a tool: name, name.member, name[].member or name{} (map
// values).
type param struct {
	types    []string
	enum     []string
	required bool
	min, max *float64
	minItems *int
	maxItems *int
	desc     string
}

func flatten(raw json.RawMessage) map[string]param {
	var n schemaNode
	_ = json.Unmarshal(raw, &n)
	out := map[string]param{}
	var walk func(n *schemaNode, prefix string)
	walk = func(n *schemaNode, prefix string) {
		for name, p := range n.Properties {
			key := prefix + name
			pr := param{types: sortedCopy(p.types()), required: slices.Contains(n.Required, name),
				min: p.Minimum, max: p.Maximum, minItems: p.MinItems, maxItems: p.MaxItems, desc: p.Description}
			for _, e := range p.Enum {
				pr.enum = append(pr.enum, fmt.Sprint(e))
			}
			sort.Strings(pr.enum)
			if p.Items != nil {
				pr.types = append(pr.types, itemsTypes("", p.Items)...)
				walk(p.Items, key+"[].")
			}
			if v := p.mapValues(); v != nil {
				pr.types = append(pr.types, itemsTypes("{}", v)...)
				walk(v, key+"{}.")
			}
			out[key] = pr
			walk(p, key+".")
		}
	}
	walk(&n, "")
	return out
}

// itemsTypes records the element types of an array (or the value types of a map) as
// "[]string" or "{}string", so a change in them counts as a type change.
func itemsTypes(mark string, n *schemaNode) []string {
	var out []string
	pre := "[]"
	if mark != "" {
		pre = mark
	}
	for _, t := range n.types() {
		out = append(out, pre+t)
	}
	sort.Strings(out)
	return out
}

func (d *differ) tools(old, cur []Tool) {
	byName := func(ts []Tool) map[string]Tool {
		m := map[string]Tool{}
		for _, t := range ts {
			m[t.Name] = t
		}
		return m
	}
	o, c := byName(old), byName(cur)
	for _, name := range keys(o) {
		ot := o[name]
		ct, ok := c[name]
		if !ok {
			d.add(Breaking, "tool:"+name+":removed", "tool %s was removed", name)
			continue
		}
		if ot.Description != ct.Description || ot.Title != ct.Title {
			d.add(Changed, "tool:"+name+":description", "tool %s: its title or description changed", name)
		}
		// Removing a read-only or idempotent hint makes calls clients repeated unsafe to repeat.
		if (ot.Annotations.ReadOnly && !ct.Annotations.ReadOnly) || (ot.Annotations.Idempotent && !ct.Annotations.Idempotent) {
			d.add(Breaking, "tool:"+name+":hints", "tool %s lost its read-only or idempotent hint", name)
		} else if ot.Annotations != ct.Annotations {
			d.add(Additive, "tool:"+name+":hints", "tool %s: its hints changed", name)
		}
		if ot.CLICommand && !ct.CLICommand {
			d.add(Breaking, "tool:"+name+":cli:removed", "tool %s no longer has a command-line form", name)
		} else if !ot.CLICommand && ct.CLICommand {
			d.add(Additive, "tool:"+name+":cli:added", "tool %s has a command-line form now", name)
		}
		for _, a := range ot.Aliases {
			if !slices.Contains(ct.Aliases, a) {
				d.add(Breaking, "tool:"+name+":alias:"+a+":removed", "tool %s: command-line alias %s was removed", name, a)
			}
		}
		if !slices.Equal(ot.Positionals, ct.Positionals) {
			if len(ct.Positionals) < len(ot.Positionals) || !slices.Equal(ct.Positionals[:len(ot.Positionals)], ot.Positionals) {
				d.add(Breaking, "tool:"+name+":positionals", "tool %s: its positional arguments changed from %v to %v", name, ot.Positionals, ct.Positionals)
			} else {
				d.add(Additive, "tool:"+name+":positionals", "tool %s: positional arguments %v were added", name, ct.Positionals[len(ot.Positionals):])
			}
		}
		d.params(name, flatten(ot.InputSchema), flatten(ct.InputSchema))
	}
	for _, name := range keys(c) {
		if _, ok := o[name]; !ok {
			d.add(Additive, "tool:"+name+":added", "tool %s was added", name)
		}
	}
}

func (d *differ) params(tool string, old, cur map[string]param) {
	for _, k := range keys(old) {
		op := old[k]
		id := "tool:" + tool + ":arg:" + k
		cp, ok := cur[k]
		if !ok {
			d.add(Breaking, id+":removed", "tool %s: argument %s was removed", tool, k)
			continue
		}
		if !op.required && cp.required {
			d.add(Breaking, id+":required", "tool %s: argument %s became required", tool, k)
		} else if op.required && !cp.required {
			d.add(Additive, id+":optional", "tool %s: argument %s became optional", tool, k)
		}
		if lost := missing(op.types, cp.types); len(lost) > 0 {
			d.add(Breaking, id+":type", "tool %s: argument %s no longer takes %s", tool, k, strings.Join(lost, ", "))
		} else if gained := missing(cp.types, op.types); len(gained) > 0 {
			d.add(Additive, id+":type", "tool %s: argument %s also takes %s", tool, k, strings.Join(gained, ", "))
		}
		switch {
		case len(op.enum) == 0 && len(cp.enum) > 0:
			d.add(Breaking, id+":enum", "tool %s: argument %s is now limited to %v", tool, k, cp.enum)
		case len(op.enum) > 0 && len(cp.enum) == 0:
			d.add(Additive, id+":enum", "tool %s: argument %s takes any value now", tool, k)
		default:
			if lost := missing(op.enum, cp.enum); len(lost) > 0 {
				d.add(Breaking, id+":enum", "tool %s: argument %s no longer takes %s", tool, k, strings.Join(lost, ", "))
			}
			if gained := missing(cp.enum, op.enum); len(gained) > 0 {
				d.add(Additive, id+":enum:added", "tool %s: argument %s also takes %s", tool, k, strings.Join(gained, ", "))
			}
		}
		if narrowedF(op.min, cp.min, true) || narrowedF(op.max, cp.max, false) ||
			narrowedI(op.minItems, cp.minItems, true) || narrowedI(op.maxItems, cp.maxItems, false) {
			d.add(Breaking, id+":range", "tool %s: argument %s accepts a narrower range", tool, k)
		} else if !eqF(op.min, cp.min) || !eqF(op.max, cp.max) || !eqI(op.minItems, cp.minItems) || !eqI(op.maxItems, cp.maxItems) {
			d.add(Additive, id+":range", "tool %s: argument %s accepts a wider range", tool, k)
		}
		if op.desc != cp.desc {
			d.add(Changed, id+":description", "tool %s: the description of %s changed", tool, k)
		}
	}
	for _, k := range keys(cur) {
		if _, ok := old[k]; ok {
			continue
		}
		if cur[k].required && !parentNew(k, old) {
			d.add(Breaking, "tool:"+tool+":arg:"+k+":added-required", "tool %s: required argument %s was added", tool, k)
		} else {
			d.add(Additive, "tool:"+tool+":arg:"+k+":added", "tool %s: argument %s was added", tool, k)
		}
	}
}

// parentNew reports whether a nested argument's parent is itself new (a required member of a
// new optional object breaks nobody).
func parentNew(k string, old map[string]param) bool {
	i := strings.LastIndexAny(k, ".")
	if i < 0 {
		return false
	}
	parent := strings.TrimSuffix(strings.TrimSuffix(k[:i], "[]"), "{}")
	_, ok := old[parent]
	return !ok
}

// narrowedF reports whether a bound got tighter: a minimum that rose or appeared, a maximum
// that fell or appeared.
func narrowedF(old, cur *float64, isMin bool) bool {
	switch {
	case cur == nil:
		return false
	case old == nil:
		return true
	case isMin:
		return *cur > *old
	}
	return *cur < *old
}

func narrowedI(old, cur *int, isMin bool) bool {
	var o, c *float64
	if old != nil {
		v := float64(*old)
		o = &v
	}
	if cur != nil {
		v := float64(*cur)
		c = &v
	}
	return narrowedF(o, c, isMin)
}

func eqF(a, b *float64) bool { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }
func eqI(a, b *int) bool     { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }

// ---- the result envelope ----

func (d *differ) envelope(old, cur []Object) {
	fields := func(objs []Object) map[string]Field {
		m := map[string]Field{}
		for _, o := range objs {
			for _, f := range o.Fields {
				m[o.Name+"."+f.Name] = f
			}
		}
		return m
	}
	o, c := fields(old), fields(cur)
	for _, k := range keys(o) {
		of := o[k]
		cf, ok := c[k]
		switch {
		case !ok:
			d.add(Breaking, "result:"+k+":removed", "result field %s was removed", k)
		case of.Type != cf.Type:
			d.add(Breaking, "result:"+k+":type", "result field %s changed type from %s to %s", k, of.Type, cf.Type)
		case of.Required && !cf.Required:
			d.add(Breaking, "result:"+k+":optional", "result field %s is no longer always present", k)
		case of.Doc != cf.Doc:
			d.add(Changed, "result:"+k+":description", "result field %s: its description changed", k)
		}
	}
	for _, k := range keys(c) {
		if _, ok := o[k]; !ok {
			d.add(Additive, "result:"+k+":added", "result field %s was added", k)
		}
	}
}

// ---- error codes ----

func (d *differ) errorCodes(old, cur []ErrorCode) {
	by := func(cs []ErrorCode) map[string]ErrorCode {
		m := map[string]ErrorCode{}
		for _, c := range cs {
			m[c.Code] = c
		}
		return m
	}
	o, c := by(old), by(cur)
	for _, k := range keys(o) {
		cc, ok := c[k]
		switch {
		case !ok:
			d.add(Breaking, "error:"+k+":removed", "error code %s was removed", k)
		case o[k].Status != cc.Status:
			d.add(Breaking, "error:"+k+":status", "error code %s: its HTTP status changed from %d to %d", k, o[k].Status, cc.Status)
		case o[k].Meaning != cc.Meaning:
			d.add(Changed, "error:"+k+":description", "error code %s: its description changed", k)
		}
	}
	for _, k := range keys(c) {
		if _, ok := o[k]; !ok {
			d.add(Additive, "error:"+k+":added", "error code %s was added", k)
		}
	}
}

// ---- events ----

func (d *differ) events(old, cur Events) {
	d.set("event-envelope", "event field", old.Envelope, cur.Envelope, Breaking)
	d.set("webhook-event", "webhook event type", old.Webhook, cur.Webhook, Breaking)
	if !slices.Equal(old.WebhookDefault, cur.WebhookDefault) {
		d.add(Breaking, "webhook-default:changed", "the default webhook event set changed from %v to %v", old.WebhookDefault, cur.WebhookDefault)
	}
	if old.WebhookTest != cur.WebhookTest {
		d.add(Breaking, "webhook-test:changed", "the webhook test event type changed from %s to %s", old.WebhookTest, cur.WebhookTest)
	}
	// The other event types are experimental: reported, never breaking.
	d.set("event", "event type", old.InCode, cur.InCode, Changed)
}

// set compares two lists of names: a removal is of class removed, an addition is additive.
func (d *differ) set(kind, what string, old, cur []string, removed Class) {
	for _, v := range missing(old, cur) {
		d.add(removed, kind+":"+v+":removed", "%s %s was removed", what, v)
	}
	for _, v := range missing(cur, old) {
		d.add(Additive, kind+":"+v+":added", "%s %s was added", what, v)
	}
}

// ---- routes ----

func (d *differ) routes(old, cur []Route) {
	by := func(rs []Route) map[string]Route {
		m := map[string]Route{}
		for _, r := range rs {
			m[r.Pattern] = r
		}
		return m
	}
	o, c := by(old), by(cur)
	for _, p := range keys(o) {
		cr, ok := c[p]
		if !ok {
			d.add(Breaking, "route:"+p+":removed", "route %s was removed", p)
			continue
		}
		for _, m := range keys(o[p].Methods) {
			cc, ok := cr.Methods[m]
			switch {
			case !ok:
				d.add(Breaking, "route:"+m+" "+p+":removed", "route %s %s was removed", m, p)
			case cc != o[p].Methods[m]:
				d.add(Breaking, "route:"+m+" "+p+":credential", "route %s %s now takes the %s credential instead of %s", m, p, cc, o[p].Methods[m])
			}
		}
		for _, m := range keys(cr.Methods) {
			if _, ok := o[p].Methods[m]; !ok {
				d.add(Additive, "route:"+m+" "+p+":added", "route %s %s was added", m, p)
			}
		}
	}
	for _, p := range keys(c) {
		if _, ok := o[p]; !ok {
			d.add(Additive, "route:"+p+":added", "route %s was added", p)
		}
	}
}

// ---- configuration ----

func (d *differ) config(old, cur []ConfigKey) {
	by := func(ks []ConfigKey) map[string]ConfigKey {
		m := map[string]ConfigKey{}
		for _, k := range ks {
			m[k.Key] = k
		}
		return m
	}
	o, c := by(old), by(cur)
	for _, k := range keys(o) {
		ck, ok := c[k]
		if !ok {
			d.add(Breaking, "config:"+k+":removed", "configuration key %s was removed", k)
			continue
		}
		if o[k].Type != ck.Type {
			d.add(Breaking, "config:"+k+":type", "configuration key %s changed type from %s to %s", k, o[k].Type, ck.Type)
		}
		if o[k].Default != ck.Default {
			d.add(Breaking, "config:"+k+":default", "configuration key %s: its default changed from %s to %s", k, o[k].Default, ck.Default)
		}
		for _, e := range missing(o[k].Env, ck.Env) {
			d.add(Breaking, "env:"+e+":removed", "environment variable %s (%s) was removed", e, k)
		}
		if o[k].Doc != ck.Doc {
			d.add(Changed, "config:"+k+":description", "configuration key %s: its description changed", k)
		}
	}
	for _, k := range keys(c) {
		if _, ok := o[k]; !ok {
			d.add(Additive, "config:"+k+":added", "configuration key %s was added", k)
		}
	}
}

func (d *differ) env(old, cur []EnvVar) {
	names := func(es []EnvVar) []string {
		var out []string
		for _, e := range es {
			out = append(out, e.Name)
		}
		return out
	}
	d.set("env", "environment variable", names(old), names(cur), Breaking)
}

// ---- the command line ----

func (d *differ) cli(old, cur []Command) {
	by := func(cs []Command) map[string]Command {
		m := map[string]Command{}
		for _, c := range cs {
			m[c.Command] = c
		}
		return m
	}
	o, c := by(old), by(cur)
	for _, k := range keys(o) {
		cc, ok := c[k]
		if !ok {
			d.add(Breaking, "cli:"+k+":removed", "command %q was removed", "reya-browser "+k)
			continue
		}
		for _, a := range missing(o[k].Aliases, cc.Aliases) {
			d.add(Breaking, "cli:"+k+":alias:"+a+":removed", "command %q: alias %s was removed", "reya-browser "+k, a)
		}
		for _, f := range missing(o[k].Flags, cc.Flags) {
			d.add(Breaking, "cli:"+k+":flag:"+f+":removed", "command %q: flag --%s was removed", "reya-browser "+k, f)
		}
		for _, f := range missing(cc.Flags, o[k].Flags) {
			d.add(Additive, "cli:"+k+":flag:"+f+":added", "command %q: flag --%s was added", "reya-browser "+k, f)
		}
		ol, cl := ints(o[k].ExitCodes), ints(cc.ExitCodes)
		for _, e := range missing(ol, cl) {
			d.add(Breaking, "cli:"+k+":exit:"+e+":removed", "command %q no longer lists exit code %s", "reya-browser "+k, e)
		}
		for _, e := range missing(cl, ol) {
			d.add(Additive, "cli:"+k+":exit:"+e+":added", "command %q lists a new exit code %s", "reya-browser "+k, e)
		}
	}
	for _, k := range keys(c) {
		if _, ok := o[k]; !ok {
			d.add(Additive, "cli:"+k+":added", "command %q was added", "reya-browser "+k)
		}
	}
}

func (d *differ) exitCodes(old, cur map[string]int) {
	for _, k := range keys(old) {
		if v, ok := cur[k]; !ok || v != old[k] {
			d.add(Breaking, "tool-exit:"+k+":changed", "tool commands: the exit code for %s changed from %d", k, old[k])
		}
	}
	for _, k := range keys(cur) {
		if _, ok := old[k]; !ok {
			d.add(Breaking, "tool-exit:"+k+":added", "tool commands: %s now exits %d instead of 1", k, cur[k])
		}
	}
}

// ---- helpers ----

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// missing lists the members of a that are not in b.
func missing(a, b []string) []string {
	var out []string
	for _, v := range a {
		if !slices.Contains(b, v) {
			out = append(out, v)
		}
	}
	return out
}

func ints(ns []int) []string {
	out := make([]string, len(ns))
	for i, n := range ns {
		out[i] = fmt.Sprint(n)
	}
	return out
}
