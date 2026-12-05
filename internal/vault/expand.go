package vault

import (
	"context"
	"time"
)

// Expander resolves <secret>/<totp> placeholders in text typed into a page. The
// action layer calls it with the frame chain of the target element, right before
// typing, and types the returned segments in order.
type Expander interface {
	Expand(ctx context.Context, req ExpandRequest) ([]Segment, error)
}

// ExpandRequest is one text to expand for one target.
type ExpandRequest struct {
	Use
	Text string
}

// Segment is one piece of expanded text: a literal, or a secret value to insert.
// Secret segments must be typed atomically and never logged; call WipeSegments when
// done.
type Segment struct {
	Literal string // literal text (Secret == nil)
	Secret  *Plain // the value to type, or nil
	Name    string // secret name for secret segments
	Field   string // "username" / "password" for basic_auth parts
	TOTP    bool   // a generated one-time code
}

// IsSecret reports whether the segment carries a secret value.
func (s Segment) IsSecret() bool { return s.Secret != nil }

// WipeSegments wipes every secret segment.
func WipeSegments(segs []Segment) {
	for i := range segs {
		segs[i].Secret.Wipe()
	}
}

// TOTPFunc turns a TOTP seed (an otpauth:// URL) into the current code for now. Open
// installs GenerateTOTP; SetTOTP replaces it (tests use it for fixed codes).
type TOTPFunc func(seed *Plain, now time.Time) (*Plain, error)

// SetTOTP replaces the code generator used for <totp> placeholders; nil turns them off.
func (v *Vault) SetTOTP(fn TOTPFunc) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.totp = fn
}

var _ Expander = (*Vault)(nil)

// Expand implements Expander. All placeholders are checked before any value is
// decrypted; if one is refused, no segment is returned (so nothing, not even the
// literal parts, gets typed) and one refusal row is audited. On success one use row
// per placeholder is audited. The TOTP generator runs without the vault lock held,
// so it may call back into the vault.
func (v *Vault) Expand(ctx context.Context, req ExpandRequest) ([]Segment, error) {
	parts, err := ParsePlaceholders(req.Text)
	if err != nil {
		return nil, err
	}
	if len(parts) == 1 && parts[0].Kind == PartLiteral {
		return []Segment{{Literal: parts[0].Text}}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if v.readOnly {
		return nil, newErr(CodeReadOnly, "secrets are used only by the process that owns the vault")
	}
	// partUse is the use a placeholder is checked and audited as.
	partUse := func(p Part) Use {
		u := req.Use
		if p.Kind == PartTOTP {
			u.Action = ActionTOTP
		}
		return u
	}

	v.maybeRefresh()
	segs, recs, seeds, totp, err := v.expandLocked(parts, partUse)
	if err != nil {
		return nil, err
	}

	// Outside the lock: turn TOTP seeds into codes.
	var failed = -1
	var failErr error
	for i, seed := range seeds {
		if seed == nil {
			continue
		}
		if failed < 0 {
			code, err := totp(seed, v.now())
			if err != nil {
				failed, failErr = i, refuse(CodeCorrupt, parts[i].Name+" does not hold a usable TOTP seed")
			} else {
				segs[i] = Segment{Secret: code, Name: parts[i].Name, TOTP: true}
			}
		}
		seed.Wipe()
	}

	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.closed {
		WipeSegments(segs)
		return nil, errClosed
	}
	if failed >= 0 {
		WipeSegments(segs)
		v.auditUseLocked(parts[failed].Name, recs[failed], partUse(parts[failed]), failErr)
		return nil, failErr
	}
	now := v.now().UTC()
	for i, p := range parts {
		if p.Kind == PartLiteral {
			continue
		}
		if err := v.auditUseLocked(p.Name, recs[i], partUse(p), nil); err != nil {
			WipeSegments(segs)
			return nil, err
		}
		v.usage.record(recs[i].name, now)
	}
	return segs, nil
}

// expandLocked checks every placeholder and decrypts the values, under the read
// lock. TOTP seeds are returned for the caller to turn into codes without the lock.
// On error everything is wiped and the refusal audited.
func (v *Vault) expandLocked(parts []Part, partUse func(Part) Use) (segs []Segment, recs []*record, seeds []*Plain, totp TOTPFunc, err error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.closed {
		return nil, nil, nil, nil, errClosed
	}
	recs = make([]*record, len(parts))
	for i, p := range parts {
		if p.Kind == PartLiteral {
			continue
		}
		u := partUse(p)
		r, err := v.authorizeLocked(p.Name, u, p.Field)
		if err == nil {
			err = checkPartKind(p, r)
		}
		if err == nil && p.Kind == PartTOTP && v.totp == nil {
			err = newErr(CodePlaceholderInvalid, "<totp> placeholders are turned off for this vault")
		}
		if err != nil {
			v.auditUseLocked(p.Name, r, u, err)
			return nil, nil, nil, nil, err
		}
		recs[i] = r
	}

	segs = make([]Segment, len(parts))
	seeds = make([]*Plain, len(parts))
	fail := func(i int, err error) ([]Segment, []*record, []*Plain, TOTPFunc, error) {
		WipeSegments(segs)
		for _, s := range seeds {
			s.Wipe()
		}
		v.auditUseLocked(parts[i].Name, recs[i], partUse(parts[i]), err)
		return nil, nil, nil, nil, err
	}
	for i, p := range parts {
		if p.Kind == PartLiteral {
			segs[i] = Segment{Literal: p.Text}
			continue
		}
		plain, err := v.openLocked(recs[i])
		if err != nil {
			return fail(i, err)
		}
		switch {
		case p.Kind == PartTOTP:
			seeds[i] = plain
		case p.Field != "":
			user, pass, err := plain.BasicAuth()
			plain.Wipe()
			if err != nil {
				return fail(i, err)
			}
			if p.Field == "username" {
				pass.Wipe()
				segs[i] = Segment{Secret: user, Name: p.Name, Field: p.Field}
			} else {
				user.Wipe()
				segs[i] = Segment{Secret: pass, Name: p.Name, Field: p.Field}
			}
		default:
			segs[i] = Segment{Secret: plain, Name: p.Name}
		}
	}
	return segs, recs, seeds, v.totp, nil
}

// checkPartKind enforces which placeholder form fits which kind.
func checkPartKind(p Part, r *record) error {
	switch p.Kind {
	case PartTOTP:
		if r.kind != KindTOTPSeed {
			return refuse(CodeKindMismatch, "<totp> needs a totp_seed secret; "+r.name+" is "+string(r.kind))
		}
	case PartSecret:
		switch {
		case r.kind == KindTOTPSeed:
			return refuse(CodeKindMismatch, r.name+" is a TOTP seed; use <totp>"+r.name+"</totp>")
		case r.kind == KindBasicAuth && p.Field == "":
			return refuse(CodeKindMismatch, r.name+" is a basic_auth secret; use .username or .password")
		case r.kind != KindBasicAuth && p.Field != "":
			return refuse(CodeKindMismatch, ".username and .password only apply to basic_auth secrets")
		}
	}
	return nil
}
