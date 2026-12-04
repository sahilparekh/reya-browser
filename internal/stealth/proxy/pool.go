package proxy

import (
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"strings"
	"sync"
	"time"
)

// Strategy picks a pool member for a session.
type Strategy string

// Pool strategies.
const (
	// StrategySticky maps a session key to the same member every time, so a
	// profile keeps its exit IP across runs. Health does not move it; use
	// Next to fail over explicitly.
	StrategySticky Strategy = "sticky"
	// StrategyRoundRobin hands out healthy members in turn.
	StrategyRoundRobin Strategy = "round_robin"
	// StrategyRandom hands out a random healthy member.
	StrategyRandom Strategy = "random"
)

// Pool defaults.
const (
	DefaultFailureThreshold = 3
	DefaultCooldown         = 60 * time.Second
)

// ErrNoHealthyUpstream means every pool member is cooling down.
var ErrNoHealthyUpstream = errors.New("proxy: no healthy upstream in pool")

// PoolOptions configures a Pool.
type PoolOptions struct {
	Strategy Strategy // default sticky
	// StickyTemplate rewrites the username for providers that pin the exit
	// IP by session, e.g. "user-session-{sticky}" or "{user}-session-{sticky}".
	// {user} is the member's configured username, {sticky} the session key.
	StickyTemplate string
	// FailureThreshold consecutive upstream failures mark a member unhealthy.
	FailureThreshold int
	// Cooldown keeps an unhealthy member out of selection for this long.
	Cooldown time.Duration
	// OnUnhealthy is called (outside the pool's lock) when a member crosses
	// the threshold. member is the masked upstream.
	OnUnhealthy func(pool, member string, err error)
	// Now is the clock; tests replace it.
	Now func() time.Time
}

// MemberStatus is a snapshot of one member's health.
type MemberStatus struct {
	Upstream            string // masked
	Healthy             bool
	ConsecutiveFailures int
	CoolingUntil        time.Time
	LastError           string
	Latency             time.Duration // from the last health check
	ExitIP              string        // from the last health check, if the probe returned one
	CheckedAt           time.Time
}

type member struct {
	up        *Upstream
	failures  int
	coolUntil time.Time
	lastErr   string
	latency   time.Duration
	exitIP    string
	checkedAt time.Time
}

// Pool is a named set of upstreams with selection and health accounting.
// It is safe for concurrent use.
type Pool struct {
	name    string
	opts    PoolOptions
	mu      sync.Mutex
	members []*member
	rr      int
}

// NewPool builds a pool. Members are used as given (their credentials stay
// inside them); the slice order is the rotation order.
func NewPool(name string, members []*Upstream, opts PoolOptions) (*Pool, error) {
	if len(members) == 0 {
		return nil, fmt.Errorf("proxy: pool %q has no members", name)
	}
	switch opts.Strategy {
	case "":
		opts.Strategy = StrategySticky
	case StrategySticky, StrategyRoundRobin, StrategyRandom:
	default:
		return nil, fmt.Errorf("proxy: pool %q: unknown strategy %q", name, opts.Strategy)
	}
	if opts.StickyTemplate != "" && !strings.Contains(opts.StickyTemplate, "{sticky}") {
		return nil, fmt.Errorf("proxy: pool %q: sticky template must contain {sticky}", name)
	}
	if opts.FailureThreshold <= 0 {
		opts.FailureThreshold = DefaultFailureThreshold
	}
	if opts.Cooldown <= 0 {
		opts.Cooldown = DefaultCooldown
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	p := &Pool{name: name, opts: opts}
	for i, u := range members {
		if u == nil {
			return nil, fmt.Errorf("proxy: pool %q: member %d is nil", name, i)
		}
		p.members = append(p.members, &member{up: u.root()})
	}
	return p, nil
}

// Name is the pool's name.
func (p *Pool) Name() string { return p.name }

// Len is the number of members.
func (p *Pool) Len() int { return len(p.members) }

func validStickyKey(k string) error {
	if len(k) > 128 {
		return errors.New("proxy: sticky key longer than 128 bytes")
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return errors.New("proxy: sticky key may only contain letters, digits, '-' and '_'")
		}
	}
	return nil
}

// Pick chooses a member for the session identified by key (stable across
// runs, e.g. a persona's sticky id) and applies the sticky template.
func (p *Pool) Pick(key string) (*Upstream, error) {
	if err := validStickyKey(key); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.opts.Now()
	var m *member
	switch p.opts.Strategy {
	case StrategySticky:
		h := fnv.New32a()
		_, _ = h.Write([]byte(key))
		m = p.members[int(h.Sum32()%uint32(len(p.members)))]
	case StrategyRoundRobin:
		for i := 0; i < len(p.members); i++ {
			c := p.members[(p.rr+i)%len(p.members)]
			if c.healthy(now) {
				m = c
				p.rr = (p.rr + i + 1) % len(p.members)
				break
			}
		}
	case StrategyRandom:
		var ok []*member
		for _, c := range p.members {
			if c.healthy(now) {
				ok = append(ok, c)
			}
		}
		if len(ok) > 0 {
			m = ok[rand.IntN(len(ok))]
		}
	}
	if m == nil {
		return nil, fmt.Errorf("%w %q", ErrNoHealthyUpstream, p.name)
	}
	return p.personalize(m.up, key)
}

// Next returns the first healthy member after current in pool order, for
// rotation or failover. A one-member pool returns that member again (the
// caller rotates by changing the key). Whether failing over is allowed at
// all is the caller's decision.
func (p *Pool) Next(key string, current *Upstream) (*Upstream, error) {
	if err := validStickyKey(key); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.opts.Now()
	start := -1
	if current != nil {
		start = p.index(current)
	}
	n := len(p.members)
	for i := 1; i <= n; i++ {
		c := p.members[(start+i+n)%n]
		if n > 1 && current != nil && c.up == current.root() {
			continue
		}
		if c.healthy(now) {
			return p.personalize(c.up, key)
		}
	}
	return nil, fmt.Errorf("%w %q", ErrNoHealthyUpstream, p.name)
}

func (p *Pool) index(u *Upstream) int {
	r := u.root()
	for i, m := range p.members {
		if m.up == r {
			return i
		}
	}
	return -1
}

func (p *Pool) personalize(u *Upstream, key string) (*Upstream, error) {
	if p.opts.StickyTemplate == "" || key == "" {
		return u, nil
	}
	name := strings.NewReplacer("{user}", u.user, "{sticky}", key).Replace(p.opts.StickyTemplate)
	return u.withUsername(name)
}

func (m *member) healthy(now time.Time) bool { return !now.Before(m.coolUntil) }

// Record feeds one upstream connection outcome into the member's health.
// Success resets the failure count. A target refusal says nothing about the
// upstream and is ignored. It reports whether the member just became
// unhealthy.
func (p *Pool) Record(u *Upstream, err error) bool {
	if u == nil || errors.Is(err, ErrTargetRefused) {
		return false
	}
	p.mu.Lock()
	i := p.index(u)
	if i < 0 {
		p.mu.Unlock()
		return false
	}
	m := p.members[i]
	if err == nil {
		m.failures, m.coolUntil, m.lastErr = 0, time.Time{}, ""
		p.mu.Unlock()
		return false
	}
	now := p.opts.Now()
	m.failures++
	m.lastErr = err.Error()
	became := m.failures >= p.opts.FailureThreshold && m.healthy(now)
	if became {
		m.coolUntil = now.Add(p.opts.Cooldown)
	}
	cb, masked := p.opts.OnUnhealthy, m.up.String()
	p.mu.Unlock()
	if became && cb != nil {
		cb(p.name, masked, err)
	}
	return became
}

// Observer adapts Record to Options.OnUpstreamResult.
func (p *Pool) Observer() func(*Upstream, error) {
	return func(u *Upstream, err error) { p.Record(u, err) }
}

// Healthy reports whether u's member is out of cool-down.
func (p *Pool) Healthy(u *Upstream) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := p.index(u)
	return i >= 0 && p.members[i].healthy(p.opts.Now())
}

// Status returns a snapshot of every member, in pool order.
func (p *Pool) Status() []MemberStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.opts.Now()
	out := make([]MemberStatus, len(p.members))
	for i, m := range p.members {
		out[i] = MemberStatus{
			Upstream:            m.up.String(),
			Healthy:             m.healthy(now),
			ConsecutiveFailures: m.failures,
			CoolingUntil:        m.coolUntil,
			LastError:           m.lastErr,
			Latency:             m.latency,
			ExitIP:              m.exitIP,
			CheckedAt:           m.checkedAt,
		}
	}
	return out
}

func (p *Pool) noteCheck(u *Upstream, r HealthResult) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i := p.index(u); i >= 0 {
		m := p.members[i]
		m.checkedAt = p.opts.Now()
		if r.OK {
			m.latency, m.exitIP = r.Latency, r.ExitIP
		}
	}
}
