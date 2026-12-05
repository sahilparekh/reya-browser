package events

import "encoding/json"

// TypeTransformError is published when a transformer panics. The offending event is dropped. The data holds
// only the dropped event's type and the transformer's index, never its payload or the panic value, since
// either may carry a secret the transformer was meant to remove.
const TypeTransformError = "events.transform_error"

// Transformer rewrites an event before it is stored or delivered. It returns the event to keep and
// keep=false to drop it. Transformers run synchronously inside Publish, in registration order, on the
// publisher's goroutine; they must be safe for concurrent use and should be fast. Publishers may hold
// their own locks while they publish, so a transformer must not take a lock a publisher may hold (or wait
// for anything that does): read shared state lock-free.
//
// This is where secret masking plugs in: because transformers run before storage and fan-out, data they
// remove never reaches a ring buffer, a subscriber or a reader. Seq and TS are assigned after all
// transformers have run, so changes to those fields are overwritten.
type Transformer func(e Event) (out Event, keep bool)

// AddTransformer appends t to the transformer chain. Register transformers at startup, before events flow:
// a Publish already in progress keeps using the chain it started with.
func (b *Broker) AddTransformer(t Transformer) {
	if t == nil {
		return
	}
	b.tmu.Lock()
	defer b.tmu.Unlock()
	var next []Transformer
	if cur := b.transformers.Load(); cur != nil {
		next = append(next, *cur...)
	}
	next = append(next, t)
	b.transformers.Store(&next)
}

// runTransformers applies the chain. ok=false means the event must not be stored. failed is the index of a
// transformer that panicked, or -1.
func (b *Broker) runTransformers(e Event) (out Event, ok bool, failed int) {
	chain := b.transformers.Load()
	if chain == nil {
		return e, true, -1
	}
	for i, t := range *chain {
		var keep, panicked bool
		e, keep, panicked = callTransformer(t, e)
		if panicked {
			return Event{}, false, i
		}
		if !keep {
			return Event{}, false, -1
		}
	}
	return e, true, -1
}

func callTransformer(t Transformer, e Event) (out Event, keep, panicked bool) {
	defer func() {
		if recover() != nil {
			out, keep, panicked = Event{}, false, true
		}
	}()
	out, keep = t(e)
	return out, keep, false
}

// transformErrorEvent describes a dropped event without any of its payload.
func transformErrorEvent(dropped Event, index int) Event {
	data, _ := json.Marshal(struct {
		Type        string `json:"type"`
		Transformer int    `json:"transformer"`
	}{dropped.Type, index})
	return Event{Session: dropped.Session, Tab: dropped.Tab, Type: TypeTransformError, Data: data}
}
