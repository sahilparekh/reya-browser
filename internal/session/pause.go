package session

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Pausing hands a session to a person without touching its page.
//
// A paused session refuses every driving call (navigation, input, tab changes, configuration,
// credential reads) from agents with SESSION_PAUSED, which says who paused it, why, and what to
// do. Reads (snapshot, read, screenshot, tab and network lists, events) still work, unless the
// pause is private or the manager is set to refuse reads while paused; an operator (a Human
// caller) is never refused. Pausing and resuming send nothing to the browser: the page keeps
// running as it is, and only what agents may do changes.
//
// A driving call that is running when a pause starts is cancelled: its context ends with a
// cause that makes it fail with SESSION_PAUSED, and Pause returns only once it has returned
// (bounded by CmdWait), so nothing of ours acts on the page after a pause began. A pause that
// starts from inside a driving call (a wall the call itself found) cancels that call the same
// way without waiting: the call ends the step it is in, and nothing after it runs. A private
// pause also stops the agents' reads that run.
//
// Who may resume: the operator resumes any pause; an agent resumes only a pause it started
// itself. An operator pausing a session an agent paused takes the pause over.
//
// A person who takes control of a pause in the dashboard's live view holds it (HoldPause): from
// then until the pause ends, only the operator resumes it, the agent that started it cannot
// resume it, cancel it or close the session under the person, and the pause may become private.
// The pause stays the same pause (same id, same kind), so whoever waits on it sees it end the
// usual way.

// PauseBy says who paused a session.
type PauseBy string

// Who pauses.
const (
	PauseByAgent    PauseBy = "agent"
	PauseByOperator PauseBy = "operator"
	// PauseByAuto: the service paused the session by itself (a wall that needs a person).
	PauseByAuto PauseBy = "auto"
)

// Kinds of pause.
const (
	PauseManual   = "manual"
	PauseLogin    = "login"
	PauseWall     = "wall"
	PauseTakeover = "takeover"
)

// What a person does with a pause they took control of in the live view (PauseInfo.Person).
const (
	// PersonInControl: a person is in control of the session in the live view.
	PersonInControl = "in_control"
	// PersonAway: a person took control in the live view and let go without ending the pause;
	// nobody is in control. Only the operator resumes it.
	PersonAway = "away"
)

// maxReason bounds a pause's reason.
const maxReason = 300

// PauseRequest asks for a pause.
type PauseRequest struct {
	// By is who pauses. An agent caller may only pause as PauseByAgent.
	By PauseBy
	// Kind is manual (default), login, wall or takeover.
	Kind string
	// Reason tells the person what to do and agents why they wait.
	Reason string
	// Private refuses reads by agents too while paused.
	Private bool
	// Owner, for a service pause (By auto), is the agent it is held for: a sign-in that agent
	// started. Only the sign-in's own flow ends it (EndLogin), or the operator.
	Owner string
	// LoginPage, for a sign-in pause, is the page the sign-in settled on (to join it later).
	LoginPage string
	// Leave says the pause starts from inside the driving call that runs (a wall it found): that
	// call ends its current step, and every later step of it is refused with SESSION_PAUSED.
	// Pause then does not wait for it, which would never end.
	Leave bool
}

// PauseInfo describes a session's pause.
type PauseInfo struct {
	ID     string  `json:"id"`
	By     PauseBy `json:"by"`
	Kind   string  `json:"kind"`
	Reason string  `json:"reason,omitempty"`
	// Owner is the agent that started an agent pause; only it (or the operator) resumes it.
	Owner   string `json:"owner,omitempty"`
	Private bool   `json:"private,omitempty"`
	// Person is set once a person took control of the pause in the dashboard's live view:
	// PersonInControl while they hold it, PersonAway once they let go of it (nobody is in
	// control). Either way only the operator resumes it.
	Person string    `json:"person,omitempty"`
	Since  time.Time `json:"since"`
	// AgeS is how long the session has been paused.
	AgeS int `json:"age_s"`
}

// pauseState is a session's open pause. s.mu guards it.
type pauseState struct {
	info    PauseInfo
	release func() // ends the HoldPaused hold
	// expired is set once the pause outlived MaxPause (see expirePauses).
	expired bool
	// loginPage is where a sign-in pause's page settled; abandonable is set once the sign-in's
	// agent was told it timed out (it may then give up on it).
	loginPage   string
	abandonable bool
}

// readCall is an agent's read that runs; bypass is the pause it waits on, if any.
type readCall struct {
	cancel context.CancelCauseFunc
	bypass string
}

// privateLocked reports whether the session's pause hides the page from agents. s.mu is held.
func (s *Session) privateLocked() bool {
	return s.pause != nil && (s.pause.info.Private || s.m.o.PausesPrivate)
}

// PrivatelyPaused reports whether the session is under a pause that hides the page from agents.
// It takes no lock: event transformers and capture hooks call it, sometimes while s.mu is held.
func (s *Session) PrivatelyPaused() bool { return s.private.Load() }

// stopReadsLocked cancels the agents' reads that run, except the pause's own waiter. s.mu is held.
func (s *Session) stopReadsLocked() {
	if !s.privateLocked() {
		return
	}
	for rc := range s.reads {
		if rc.bypass != s.pause.info.ID {
			rc.cancel(errStoppedByPause)
		}
	}
}

// errStoppedByPause is the cancellation cause of a driving call a pause stopped.
var errStoppedByPause = errors.New("session: the driving call was stopped by a pause")

type pauseBypassKey struct{}

type pauseBypass struct {
	id    string
	drive bool
}

// AllowWhilePaused marks ctx as the waiter of one pause (a login that watches the page while a
// person signs in): its reads go through even while that pause refuses agent reads.
func AllowWhilePaused(ctx context.Context, pauseID string) context.Context {
	return context.WithValue(ctx, pauseBypassKey{}, pauseBypass{id: pauseID})
}

// AllowClearWhilePaused marks ctx as the call that clears the page of a sign-in being given up,
// before its pause ends: its driving calls go through that one pause.
func AllowClearWhilePaused(ctx context.Context, pauseID string) context.Context {
	return context.WithValue(ctx, pauseBypassKey{}, pauseBypass{id: pauseID, drive: true})
}

func bypassFor(ctx context.Context) string {
	b, _ := ctx.Value(pauseBypassKey{}).(pauseBypass)
	return b.id
}

func driveBypassFor(ctx context.Context) string {
	if b, _ := ctx.Value(pauseBypassKey{}).(pauseBypass); b.drive {
		return b.id
	}
	return ""
}

// StoppedByPause returns SESSION_PAUSED when ctx is a driving call's context that a pause
// cancelled, and nil otherwise. Layers that turn a cancelled step into a result use it to say
// why the call stopped; Session.Do then replaces it with the pause's details.
func StoppedByPause(ctx context.Context) error {
	if errors.Is(context.Cause(ctx), errStoppedByPause) {
		return action.New(CodePaused, "the call was stopped because the session was paused for a person",
			`Wait until it is resumed (human action="wait"), then take a fresh snapshot.`)
	}
	return nil
}

// stoppedErr is SESSION_PAUSED for a driving call that a pause stopped.
func (s *Session) stoppedErr(c Caller) error {
	now := s.m.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pause == nil {
		return action.New(CodePaused, fmt.Sprintf("the call was stopped because session %q was paused for a person (it has been resumed since)", s.label()),
			"Take a fresh snapshot before acting: the person may have changed the page.")
	}
	err := pausedErr(s.label(), s.pauseInfoLocked(now), c, false)
	var ae *action.Error
	if errors.As(err, &ae) {
		ae.Message = "the call was stopped part way: " + ae.Message
	}
	return err
}

func newPauseID() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	var b [6]byte
	_, _ = rand.Read(b[:])
	out := []byte("p_")
	for _, c := range b {
		out = append(out, alphabet[int(c)%len(alphabet)])
	}
	return string(out)
}

// cleanReason trims a reason to one short paragraph.
func cleanReason(s string) string {
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)), " ")
	if r := []rune(s); len(r) > maxReason {
		s = string(r[:maxReason]) + "…"
	}
	return s
}

// Paused returns the session's pause, if it is paused.
func (s *Session) Paused() (PauseInfo, bool) {
	now := s.m.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pause == nil {
		return PauseInfo{}, false
	}
	return s.pauseInfoLocked(now), true
}

func (s *Session) pauseInfoLocked(now time.Time) PauseInfo {
	i := s.pause.info
	i.AgeS = int(max(now.Sub(i.Since), 0) / time.Second)
	return i
}

// PauseChanged returns a channel that is closed at the next pause or resume of the session.
func (s *Session) PauseChanged() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pauseCh == nil {
		s.pauseCh = make(chan struct{})
	}
	return s.pauseCh
}

// OnPrivate registers fn, called with the new state whenever the session's pause starts or
// stops hiding the page from agents. It runs synchronously at that change, with the session's
// lock held, before anyone can see the new state: fn must be quick and must not call into the
// session. It returns a function that removes fn.
func (s *Session) OnPrivate(fn func(private bool)) (remove func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.privHooks == nil {
		s.privHooks = map[*func(bool)]struct{}{}
	}
	k := &fn
	s.privHooks[k] = struct{}{}
	return func() {
		s.mu.Lock()
		delete(s.privHooks, k)
		s.mu.Unlock()
	}
}

// setPrivateLocked sets private and calls the OnPrivate hooks when it changes. s.mu is held.
func (s *Session) setPrivateLocked(v bool) {
	if s.private.Swap(v) == v {
		return
	}
	for fn := range s.privHooks {
		(*fn)(v)
	}
}

// pauseChangedLocked wakes the waiters of PauseChanged. s.mu is held.
func (s *Session) pauseChangedLocked() {
	s.setPrivateLocked(s.privateLocked())
	if s.pauseCh != nil {
		close(s.pauseCh)
		s.pauseCh = nil
	}
}

// pauseRefusalLocked returns SESSION_PAUSED when the session is paused and the caller may not
// make a call of this access now. s.mu is held.
func (s *Session) pauseRefusalLocked(ctx context.Context, c Caller, access Access, now time.Time) error {
	p := s.pause
	if p == nil || c.Human {
		return nil
	}
	if driveBypassFor(ctx) == p.info.ID {
		return nil
	}
	if access == Read {
		if bypassFor(ctx) == p.info.ID {
			return nil
		}
		if !s.privateLocked() {
			return nil
		}
	}
	return pausedErr(s.label(), s.pauseInfoLocked(now), c, access == Read)
}

// pauserName names who paused, for messages.
func pauserName(by PauseBy) string {
	switch by {
	case PauseByOperator:
		return "the operator"
	case PauseByAuto:
		return "the service"
	}
	return "an agent"
}

// pausedErr is SESSION_PAUSED for a call refused by pause p.
func pausedErr(label string, p PauseInfo, c Caller, read bool) error {
	who := pauserName(p.By)
	if p.By == PauseByAgent && p.Owner == c.Owner {
		who = "you"
	}
	what := ""
	switch p.Kind {
	case PauseLogin:
		what = " for a sign-in"
	case PauseWall:
		what = " because the page needs a person (a bot check or CAPTCHA)"
	case PauseTakeover:
		what = " while a person uses the browser window"
	}
	switch p.Person {
	case PersonInControl:
		what += ", and a person is working in it from the dashboard's live view"
	case PersonAway:
		what += ", and a person took it over from the dashboard's live view (nobody is in control now)"
	}
	msg := fmt.Sprintf("session %q was paused by %s%s %s ago", label, who, what, roundDur(time.Duration(p.AgeS)*time.Second))
	if p.Reason != "" {
		msg += ": " + p.Reason
	}
	msg += "; nothing that drives or changes the page is accepted until it is resumed"
	var hint string
	switch {
	case p.Person != "" && p.Owner == c.Owner:
		hint = `A person has taken it over: only they or the operator can resume it now. Call human(action="wait") to block until it is resumed.`
	case p.By == PauseByAgent && p.Owner == c.Owner:
		hint = `Resume it with human(action="resume") once the person is done.`
	case p.Kind == PauseLogin && p.Owner == c.Owner:
		hint = `It is your sign-in: call login again to keep waiting, or human(action="cancel") to give it up.`
	case read:
		hint = `This pause also hides the page from agents. Wait for the session.resumed event, or call human(action="wait") to block until then.`
	default:
		hint = `Wait for the session.resumed event (events tool), or call human(action="wait") to block until then; only the operator can resume it. ` +
			`Reads still work: snapshot, read, screenshot, tabs list, network list, events.`
	}
	return action.New(CodePaused, msg, hint)
}

// Pause pauses a session for a person (see the package comment on pausing). ref names the
// session (an agent's current one when empty). An agent may pause only a session it may drive.
// A session that is paused already keeps its pause, which the operator takes over when it was
// an agent's or the service's; created reports whether this call started the pause.
func (m *Manager) Pause(ctx context.Context, c Caller, ref string, req PauseRequest) (info PauseInfo, created bool, err error) {
	if err := c.validate(); err != nil {
		return PauseInfo{}, false, err
	}
	switch {
	case req.By == "":
		req.By = PauseByAgent
		if c.Human {
			req.By = PauseByOperator
		}
	case req.By == PauseByOperator && !c.Human:
		return PauseInfo{}, false, action.New(CodeConfigInvalid, "only the operator pauses as the operator", "")
	}
	if req.Kind == "" {
		req.Kind = PauseManual
	}
	req.Reason = cleanReason(req.Reason)
	s, err := m.find(c, ref)
	if err != nil {
		return PauseInfo{}, false, err
	}
	if err := s.waitReady(ctx); err != nil {
		return PauseInfo{}, false, err
	}
	release := s.Hold(HoldPaused)
	now := m.now()
	s.mu.Lock()
	switch s.state {
	case StateClosing, StateClosed, StateStarting:
		s.mu.Unlock()
		release()
		return PauseInfo{}, false, closedErr(s.label())
	}
	if req.By == PauseByAgent {
		if s.pause != nil {
			// The session is paused already: the agent joins that pause and waits like everyone.
			info := s.pauseInfoLocked(now)
			s.mu.Unlock()
			release()
			return info, false, nil
		}
		// Pausing is a change to the session: it follows the lease rules of a driving call.
		if _, err := s.checkLeaseLocked(c, Drive, now, 0); err != nil {
			s.mu.Unlock()
			release()
			return PauseInfo{}, false, err
		}
	}
	if p := s.pause; p != nil {
		takeOver := req.By == PauseByOperator && p.info.By != PauseByOperator
		if takeOver {
			p.info.By, p.info.Owner, p.info.Kind = PauseByOperator, "", req.Kind
			if req.Reason != "" {
				p.info.Reason = req.Reason
			}
		}
		if req.Private && c.Human {
			p.info.Private = true
			s.setPrivateLocked(true)
		}
		s.stopReadsLocked()
		info := s.pauseInfoLocked(now)
		s.mu.Unlock()
		release()
		if takeOver {
			m.announcePause(s, info, true)
			s.stopDriving(ctx, m.o.CmdWait, req.Leave)
		}
		return info, false, nil
	}
	info = PauseInfo{ID: newPauseID(), By: req.By, Kind: req.Kind, Reason: req.Reason,
		Private: req.Private && (c.Human || req.By == PauseByAuto), Since: now}
	switch req.By {
	case PauseByAgent:
		info.Owner = c.Owner
	case PauseByAuto:
		info.Owner = req.Owner
	}
	s.pause = &pauseState{info: info, release: release, loginPage: req.LoginPage}
	s.pauseChangedLocked()
	s.stopReadsLocked()
	s.mu.Unlock()
	m.announcePause(s, info, false)
	s.stopDriving(ctx, m.o.CmdWait, req.Leave)
	return info, true, nil
}

// announcePause publishes a pause and tells the lease's agent on its next call.
func (m *Manager) announcePause(s *Session, info PauseInfo, takenOver bool) {
	data := map[string]any{"name": s.name, "pause_id": info.ID, "by": string(info.By), "kind": info.Kind,
		"reason": info.Reason, "private": info.Private}
	if takenOver {
		data["taken_over"] = true
	}
	m.publish(s.id, EventPaused, data)
	s.mu.Lock()
	owner := ""
	if s.lease != nil {
		owner = s.lease.Owner
	}
	s.mu.Unlock()
	if owner != "" && !(info.By == PauseByAgent && info.Owner == owner) {
		text := fmt.Sprintf("session %q was paused by %s for a person", s.name, pauserName(info.By))
		if info.Reason != "" {
			text += ": " + info.Reason
		}
		text += `; driving calls are refused until it is resumed (wait for session.resumed, or human action=wait)`
		m.notify(owner, Notice{Type: EventPaused, Session: s.name, Text: text, Data: data})
	}
}

// stopDriving cancels the driving call running on the session, if any, and waits (at most d)
// until it has returned. From inside that call (inside) it only cancels: the call ends its
// current step and every later step or driving sub-action of it fails with SESSION_PAUSED.
func (s *Session) stopDriving(ctx context.Context, d time.Duration, inside bool) {
	s.mu.Lock()
	cancel := s.driveCancel
	s.mu.Unlock()
	if cancel != nil {
		cancel(errStoppedByPause)
	}
	if inside {
		return
	}
	if d <= 0 {
		d = DefaultCmdWait
	}
	wctx, stop := context.WithTimeout(context.WithoutCancel(ctx), d)
	defer stop()
	if err := s.lockCmd(wctx); err == nil {
		s.unlockCmd()
	}
}

// Resume ends a session's pause. The operator resumes any pause; an agent only one it started.
// ref names the session (an agent's current one when empty). It returns the pause that ended.
func (m *Manager) Resume(ctx context.Context, c Caller, ref string) (PauseInfo, error) {
	if err := c.validate(); err != nil {
		return PauseInfo{}, err
	}
	s, err := m.find(c, ref)
	if err != nil {
		return PauseInfo{}, err
	}
	return m.resume(s, c, "", false, "")
}

// Cancel ends a pause the way Resume does, saying the one who paused gave up on the person
// (session.resumed carries cancelled: true).
func (m *Manager) Cancel(ctx context.Context, c Caller, ref string) (PauseInfo, error) {
	if err := c.validate(); err != nil {
		return PauseInfo{}, err
	}
	s, err := m.find(c, ref)
	if err != nil {
		return PauseInfo{}, err
	}
	return m.resume(s, c, "", true, "")
}

// ResumePause ends one pause by id (a waiter whose pause is still the session's): nothing is
// resumed when the session was resumed and paused again meanwhile.
func (m *Manager) ResumePause(c Caller, s *Session, pauseID string) (PauseInfo, error) {
	return m.resume(s, c, pauseID, false, "")
}

// resume ends s's pause (only that one when only is set) for c. as, when set, is who ends it
// for the service (a sign-in's condition, max_pause), which skips the check of who may resume.
func (m *Manager) resume(s *Session, c Caller, only string, cancelled bool, as PauseBy) (PauseInfo, error) {
	now := m.now()
	s.mu.Lock()
	p := s.pause
	if p == nil || (only != "" && p.info.ID != only) {
		s.mu.Unlock()
		return PauseInfo{}, action.New(CodeNotPaused, fmt.Sprintf("session %q is not paused", s.label()),
			"Nothing to resume; carry on.")
	}
	info := s.pauseInfoLocked(now)
	if as == "" && !c.Human && !(info.By == PauseByAgent && info.Owner == c.Owner && info.Person == "") {
		err := pausedErr(s.label(), info, c, false)
		s.mu.Unlock()
		var ae *action.Error
		if errors.As(err, &ae) {
			ae.Message = fmt.Sprintf("only the operator can resume session %q: it was paused by %s", s.label(), pauserName(info.By))
			switch info.Person {
			case PersonInControl:
				ae.Message = fmt.Sprintf("only the operator can resume session %q: a person is working in it from the dashboard's live view", s.label())
			case PersonAway:
				ae.Message = fmt.Sprintf("only the operator can resume session %q: a person took it over in the dashboard's live view (nobody is in control now)", s.label())
			}
			ae.Hint = "Wait for the session.resumed event, or call human(action=\"wait\") to block until then."
		}
		return PauseInfo{}, err
	}
	s.pause = nil
	s.pauseChangedLocked()
	owner := ""
	if s.lease != nil {
		owner = s.lease.Owner
	}
	s.mu.Unlock()
	p.release()
	by := string(PauseByAgent)
	switch {
	case as != "":
		by = string(as)
	case c.Human:
		by = string(PauseByOperator)
	}
	data := map[string]any{"name": s.name, "pause_id": info.ID, "paused_by": string(info.By), "resumed_by": by,
		"kind": info.Kind, "paused_s": info.AgeS}
	if cancelled {
		data["cancelled"] = true
	}
	m.publish(s.id, EventResumed, data)
	if owner != "" && owner != c.Owner {
		m.notify(owner, Notice{Type: EventResumed, Session: s.name,
			Text: fmt.Sprintf("session %q was resumed after %s; take a fresh snapshot before acting, the person may have changed the page",
				s.name, roundDur(time.Duration(info.AgeS)*time.Second)), Data: data})
	}
	return info, nil
}

// endPauseLocked drops a closing session's pause without announcing it. s.mu is held.
func (s *Session) endPauseLocked() func() {
	p := s.pause
	if p == nil {
		return func() {}
	}
	s.pause = nil
	s.pauseChangedLocked()
	return p.release
}

// PauseOf returns the pause of a session by id or name.
func (m *Manager) PauseOf(ref string) (PauseInfo, bool) {
	s := m.lookup(ref)
	if s == nil {
		return PauseInfo{}, false
	}
	return s.Paused()
}

// Lookup returns a session by id or name, or nil. It takes the manager's lock: not for event
// transformers or code that holds a session's lock (see SessionByID).
func (m *Manager) Lookup(ref string) *Session { return m.lookup(ref) }

// SessionByID returns the registered session with this id, or nil. It takes no lock, so event
// transformers and capture hooks may call it whatever lock their caller holds.
func (m *Manager) SessionByID(id string) *Session {
	if v, ok := m.ids.Load(id); ok {
		return v.(*Session)
	}
	return nil
}

// PrivatelyPaused reports whether the session with this id is under a private pause. It takes
// no lock (see SessionByID).
func (m *Manager) PrivatelyPaused(id string) bool {
	s := m.SessionByID(id)
	return s != nil && s.PrivatelyPaused()
}

// closeRefusalLocked refuses an agent's close of a session that someone else paused: the person
// is using it. s.mu is held.
func (s *Session) closeRefusalLocked(c Caller, now time.Time) error {
	p := s.pause
	if p == nil || c.Human || (p.info.By == PauseByAgent && p.info.Owner == c.Owner && p.info.Person == "") {
		return nil
	}
	err := pausedErr(s.label(), s.pauseInfoLocked(now), c, false)
	var ae *action.Error
	if errors.As(err, &ae) {
		ae.Message += "; it is not closed under the person"
	}
	return err
}

// LoginPage returns where the sign-in of pause pauseID settled ("" when that is not the pause).
func (s *Session) LoginPage(pauseID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pause == nil || s.pause.info.ID != pauseID {
		return ""
	}
	return s.pause.loginPage
}

// LoginTimedOut records that the agent of sign-in pause pauseID was told it timed out: from
// then on it may give the sign-in up (EndLogin with LoginAbandon).
func (s *Session) LoginTimedOut(pauseID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pause != nil && s.pause.info.ID == pauseID {
		s.pause.abandonable = true
	}
}

// LoginEnd says how a sign-in pause ends.
type LoginEnd int

// How a sign-in ends.
const (
	// LoginMet: the sign-in condition held.
	LoginMet LoginEnd = iota
	// LoginCancel: the agent gave the sign-in up (any time).
	LoginCancel
	// LoginAbandon: the agent gave the sign-in up after it timed out.
	LoginAbandon
)

// LoginPause returns the session's pause when it is a sign-in held for c (its agent).
func (s *Session) LoginPause(c Caller) (PauseInfo, bool) {
	p, ok := s.Paused()
	if !ok || p.Kind != PauseLogin || p.By != PauseByAuto || p.Owner == "" || p.Owner != c.Owner {
		return PauseInfo{}, false
	}
	return p, true
}

// EndLogin ends sign-in pause pauseID held for c. A sign-in is the service's: it ends when its
// condition holds, when its agent cancels it, or when its agent gives it up after LOGIN_TIMEOUT
// (clear, when set, runs first: the page is cleared before the agent sees it again; the pause
// stays when it fails). Anything else is refused like a resume would be.
func (m *Manager) EndLogin(c Caller, s *Session, pauseID string, how LoginEnd, clear func() error) (PauseInfo, error) {
	s.mu.Lock()
	p := s.pause
	ok := p != nil && p.info.ID == pauseID && p.info.Kind == PauseLogin && p.info.By == PauseByAuto && p.info.Owner == c.Owner
	if ok && how == LoginAbandon && !p.abandonable {
		ok = false
	}
	if ok && how != LoginMet && p.info.Person != "" {
		// A person took the sign-in over: its agent no longer gives it up under them.
		ok = false
	}
	s.mu.Unlock()
	if !ok {
		if p == nil || p.info.ID != pauseID {
			return PauseInfo{}, action.New(CodeNotPaused, fmt.Sprintf("session %q is not waiting for that sign-in", s.label()),
				"Nothing to end; carry on.")
		}
		return m.resume(s, c, pauseID, how != LoginMet, "")
	}
	if clear != nil {
		if err := clear(); err != nil {
			return PauseInfo{}, err
		}
	}
	return m.resume(s, c, pauseID, how != LoginMet, PauseByAuto)
}

// HoldPause records what a person does with pause pauseID of session ref ("" means whichever
// pause the session has) from the dashboard's live view: inControl when they take control of
// it, false when they let go of it without ending it. Once held, the pause stays held until it
// ends: only the operator resumes it, and the agent that started it can no longer resume it,
// cancel it or close the session. private makes the pause private (agents' reads are refused
// and the events captured meanwhile are kept from them); it stays private until the pause ends,
// since what the person typed is still on the page. It returns the pause as it is now.
func (m *Manager) HoldPause(ref, pauseID string, inControl, private bool) (PauseInfo, error) {
	s := m.lookup(ref)
	if s == nil {
		return PauseInfo{}, action.New(CodeNotFound, fmt.Sprintf("there is no session %q", ref), "List the sessions.")
	}
	now := m.now()
	s.mu.Lock()
	p := s.pause
	if p == nil || (pauseID != "" && p.info.ID != pauseID) {
		s.mu.Unlock()
		return PauseInfo{}, action.New(CodeNotPaused, fmt.Sprintf("session %q is not paused", s.label()),
			"Take it over again.")
	}
	want := PersonAway
	if inControl {
		want = PersonInControl
	}
	changed := false
	if p.info.Person != want {
		p.info.Person = want
		changed = true
	}
	if inControl && private && !p.info.Private {
		p.info.Private = true
		changed = true
	}
	if changed {
		s.pauseChangedLocked()
		s.stopReadsLocked()
	}
	info := s.pauseInfoLocked(now)
	s.mu.Unlock()
	return info, nil
}
