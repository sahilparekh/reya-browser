package events

// Subscription is a live feed of matching events.
type Subscription interface {
	// C delivers events in seq order. It is closed when the subscription ends; Err then says why.
	C() <-chan Event
	// Err is nil while the subscription is live. Afterwards it is a CodeLagged error wrapping *LaggedError
	// when the consumer fell behind, or ErrClosed after Close or when the bus shut down.
	Err() error
	// Close ends the subscription. It is safe to call more than once and from any goroutine.
	Close()
	// Start is the head seq at the moment the subscription began: every event with a greater seq that
	// matches is delivered on C. To replay history first without gaps or duplicates, read with
	// ReadSince up to Start, then consume C.
	Start() uint64
}

type subscription struct {
	b     *Broker
	m     matcher
	ch    chan Event
	start uint64
	// guarded by b.mu
	err  error
	done bool
}

// Subscribe implements Bus. buf <= 0 means DefaultSubscriberBuffer. Delivery is a non-blocking send: when
// the channel is full the subscription ends with a CodeLagged error and the consumer should catch up with
// ReadSince from LaggedError.Next. Subscribing to a closed bus returns an already-ended subscription.
func (b *Broker) Subscribe(f Filter, buf int) Subscription {
	if buf <= 0 {
		buf = DefaultSubscriberBuffer
	}
	s := &subscription{b: b, m: b.compile(f), ch: make(chan Event, buf)}
	b.mu.Lock()
	defer b.mu.Unlock()
	s.start = b.seq
	if b.closed {
		s.endLocked(ErrClosed)
		return s
	}
	b.subs = append(b.subs, s)
	return s
}

func (s *subscription) C() <-chan Event { return s.ch }

func (s *subscription) Start() uint64 { return s.start }

func (s *subscription) Err() error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	return s.err
}

func (s *subscription) Close() {
	b := s.b
	b.mu.Lock()
	defer b.mu.Unlock()
	if s.done {
		return
	}
	for i, x := range b.subs {
		if x == s {
			last := len(b.subs) - 1
			b.subs[i] = b.subs[last]
			b.subs[last] = nil
			b.subs = b.subs[:last]
			break
		}
	}
	s.endLocked(ErrClosed)
}

func (s *subscription) endLocked(err error) {
	s.err = err
	s.done = true
	close(s.ch)
}

// fanOutLocked offers e to every matching subscriber without blocking and drops those whose channel is full.
func (b *Broker) fanOutLocked(e *Event) {
	if len(b.subs) == 0 {
		return
	}
	kept := b.subs[:0]
	for _, s := range b.subs {
		if s.m.match(e) && (!e.side || s.m.side) && !s.m.stale(e) {
			select {
			case s.ch <- *e:
			default:
				// Everything before e was delivered or filtered out, so the consumer resumes right before it.
				s.endLocked(lagged(e.Seq - 1))
				continue
			}
		}
		kept = append(kept, s)
	}
	clear(b.subs[len(kept):])
	b.subs = kept
}
