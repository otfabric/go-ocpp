// SPDX-License-Identifier: MIT

// Package obsq delivers the observations an application configures (Metrics,
// a FrameObserver, a DecisionObserver, the Logger) off the goroutines that
// observe them: a connection's reader, writer, pinger and dispatcher, the
// goroutines that accept and refuse connections, the client's supervisor.
// Those post an observation to a bounded queue and go on; goroutines of
// the library deliver it, and the application code runs there only. An
// observation that does not fit is dropped and counted, and the next
// delivery announces the gap (Queue.OnDrop). A callback that blocks holds
// the delivering goroutine only: the queue fills, and what follows is
// dropped and counted, never waited for (otfabric/engineering
// concurrency.md, "Observational": bounded asynchronous delivery).
//
// Security facts (a station's authentication refused, a decision of a
// decision point, a message refused) are kept apart from the rest
// (otfabric/engineering OBS-R03, security-event admission capacity). They
// go to a lane of their own, delivered in order by a goroutine of its own,
// so that a callback that blocks on an ordinary observation does not hold
// them up; they may take the last Reserved places of the queue, which
// nothing else takes, so that a flood of other observations does not crowd
// them out; and their losses are counted apart (SecurityDropped). The
// reports of a refusal made before the station is authenticated are
// counted, not queued, once those of one source and kind fill Share places
// (Coalesced): one source cannot fill the queue with them, and the
// delivering goroutine announces how many it did not queue (OnCoalesce).
//
// The delivering goroutine of a lane exists only while there is something
// to deliver: it starts with the first observation posted to the empty
// lane and ends once the lane is empty. Nothing is allocated, and no goroutine
// started, for an observation that is not configured: the wrappers return
// nil, or ocpp.NopMetrics{}, for what is unset.
package obsq

import (
	"context"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

// Bounds of a Queue.
const (
	// MaxItems is the most observations a queue holds.
	MaxItems = 1024
	// MaxBytes bounds the size of the observations a queue holds, frames
	// and log records copied for delivery included.
	MaxBytes = 4 << 20
	// CloseBound is the most a client's Close and a server's Shutdown wait
	// for the observations queued before them to be delivered (Settle).
	CloseBound = 500 * time.Millisecond
	// Reserved is how many of the MaxItems places only security facts
	// (Security) may take, and ReservedBytes how many of the MaxBytes.
	Reserved      = 32
	ReservedBytes = Reserved * 4096
	// Share is how many places the refusal reports of one source and kind
	// (Refusal) may hold; past it they are counted, not queued.
	Share = max(1, MaxItems/8)
)

// Class says which part of a queue an observation may take (PostAs). The
// zero Class is an ordinary observation.
type Class struct {
	security bool
	key      Key
}

// Key is the source and kind of the refusal reports a Class of Refusal
// counts together.
type Key struct {
	Source, Kind string
}

// Security is the Class of a security fact: it may take the reserved
// places as well.
func Security() Class { return Class{security: true} }

// Refusal is the Class of the report of a refusal made before the station
// is authenticated, from source for the reason kind: the reports of one
// Key hold at most Share places.
func Refusal(source, kind string) Class { return Class{key: Key{Source: source, Kind: kind}} }

// itemSize is the size counted for an observation without a payload.
const itemSize = 64

// Queue is a bounded queue of observations and the goroutines that deliver
// them: one lane for ordinary observations and one for security facts,
// each delivered in order by a goroutine of its own, so that a callback
// that blocks on one lane holds up nothing on the other. The zero value is
// not usable; use New.
type Queue struct {
	mu    sync.Mutex
	lanes [2]lane // ordinary, security
	bytes int     // of both lanes

	// shares counts the queued observations of each Key, and coalesced
	// those of each Key that were not queued since; announce holds the
	// counts to announce (OnCoalesce), of the keys none of whose reports
	// is queued any more. Refusal reports are ordinary observations.
	shares    map[Key]int
	coalesced map[Key]uint64
	announce  []coalescedReports

	dropped         atomic.Uint64
	securityDropped atomic.Uint64
	delivered       atomic.Uint64
	abandoned       atomic.Uint64
	notQueued       atomic.Uint64
	seq             atomic.Uint64 // numbers the callbacks run

	// OnDrop, when set, is called on the delivering goroutine of a lane,
	// before its next observation, with the number of that lane dropped
	// since the last call, and whether they were security facts.
	OnDrop func(n uint64, security bool)
	// OnCoalesce, when set, is called on the delivering goroutine of the
	// ordinary lane, before the next observation, with the number of
	// refusal reports of k that were counted and not queued, once none of
	// k is queued any more.
	OnCoalesce func(k Key, n uint64)
	// OnPanic, when set, is called on the delivering goroutine when the
	// callback named what panicked, with the value and the stack.
	OnPanic func(what string, v any, stack []byte)
}

// lane is the part of a Queue one goroutine delivers. Its fields but
// current and lastAbandon are guarded by Queue.mu.
type lane struct {
	security    bool
	items       []item
	running     bool
	idle        chan struct{} // closed when the delivering goroutine ends
	unannounced uint64
	current     atomic.Uint64 // the number of the callback that runs; 0 when none
	lastAbandon atomic.Uint64 // the number of the callback last counted as abandoned
}

type item struct {
	what string
	size int
	fn   func()
	key  Key
}

type coalescedReports struct {
	key Key
	n   uint64
}

// New returns an empty Queue.
func New() *Queue {
	q := &Queue{}
	q.lanes[1].security = true
	return q
}

// Post queues fn, the delivery of one observation of the callback named
// what, whose payload is size bytes, as an ordinary observation. It never
// waits: when the queue is full fn is dropped and counted, and Post
// reports false.
func (q *Queue) Post(what string, size int, fn func()) bool {
	return q.PostAs(Class{}, what, size, fn)
}

// PostAs is Post for an observation of class c. An ordinary observation
// (the zero Class) and a refusal report fit while fewer than MaxItems -
// Reserved places and MaxBytes - ReservedBytes bytes are taken, in both
// lanes together; a security fact while fewer than MaxItems and MaxBytes
// are, and goes to the security lane. A refusal report whose Key already
// holds Share places is counted (Coalesced), not queued, and PostAs
// reports false.
func (q *Queue) PostAs(c Class, what string, size int, fn func()) bool {
	size += itemSize
	maxItems, maxBytes := MaxItems-Reserved, MaxBytes-ReservedBytes
	l := &q.lanes[0]
	if c.security {
		maxItems, maxBytes = MaxItems, MaxBytes
		l = &q.lanes[1]
	}
	keyed := c.key != (Key{})
	q.mu.Lock()
	if keyed && q.shares[c.key] >= Share {
		if q.coalesced == nil {
			q.coalesced = map[Key]uint64{}
		}
		q.coalesced[c.key]++
		q.mu.Unlock()
		q.notQueued.Add(1)
		return false
	}
	if len(q.lanes[0].items)+len(q.lanes[1].items) >= maxItems || q.bytes+size > maxBytes {
		l.unannounced++
		q.mu.Unlock()
		q.dropped.Add(1)
		if c.security {
			q.securityDropped.Add(1)
		}
		return false
	}
	l.items = append(l.items, item{what: what, size: size, fn: fn, key: c.key})
	q.bytes += size
	if keyed {
		if q.shares == nil {
			q.shares = map[Key]int{}
		}
		q.shares[c.key]++
	}
	start := !l.running
	if start {
		l.running = true
		l.idle = make(chan struct{})
	}
	q.mu.Unlock()
	if start {
		go q.work(l)
	}
	return true
}

// Dropped returns how many observations have been dropped, security facts
// included.
func (q *Queue) Dropped() uint64 { return q.dropped.Load() }

// SecurityDropped returns how many of the dropped observations were
// security facts.
func (q *Queue) SecurityDropped() uint64 { return q.securityDropped.Load() }

// Abandoned returns how many callbacks Settle has stopped waiting for while
// they ran, each callback once.
func (q *Queue) Abandoned() uint64 { return q.abandoned.Load() }

// Coalesced returns how many refusal reports were counted and not queued
// because their Key held Share places.
func (q *Queue) Coalesced() uint64 { return q.notQueued.Load() }

// Delivered returns how many observations have been delivered.
func (q *Queue) Delivered() uint64 { return q.delivered.Load() }

// Idle reports whether nothing is queued or being delivered.
func (q *Queue) Idle() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return !q.lanes[0].running && !q.lanes[1].running
}

// Settle waits, at most bound, until everything queued has been delivered,
// and then drops what is still queued: it is counted as dropped (Dropped,
// and SecurityDropped for security facts), and not announced, since
// nothing that follows may be delivered. A callback that is still running
// then is not waited for: it is counted as abandoned (Abandoned), once,
// however many calls of Settle find it running. Settle returns how many it
// dropped. Observations posted afterwards are delivered as before.
func (q *Queue) Settle(bound time.Duration) int {
	q.mu.Lock()
	var idle []chan struct{}
	for i := range q.lanes {
		if q.lanes[i].running {
			idle = append(idle, q.lanes[i].idle)
		}
	}
	q.mu.Unlock()
	if len(idle) == 0 {
		return 0
	}
	if bound > 0 {
		t := time.NewTimer(bound)
		defer t.Stop()
		waited := 0
	wait:
		for _, ch := range idle {
			select {
			case <-ch:
				waited++
			case <-t.C:
				break wait
			}
		}
		if waited == len(idle) {
			return 0
		}
	}
	n, security := 0, 0
	q.mu.Lock()
	for i := range q.lanes {
		l := &q.lanes[i]
		if cur := l.current.Load(); cur != 0 && l.lastAbandon.Swap(cur) != cur {
			q.abandoned.Add(1)
		}
		n += len(l.items)
		if l.security {
			security = len(l.items)
		}
		clear(l.items)
		l.items = l.items[:0]
	}
	q.bytes = 0
	clear(q.shares)
	clear(q.coalesced)
	q.announce = nil
	q.mu.Unlock()
	q.dropped.Add(uint64(n))
	q.securityDropped.Add(uint64(security))
	return n
}

// BoundBy returns how long Settle may wait within ctx: CloseBound, or
// what remains of ctx when that is less, and nothing once ctx has ended.
func BoundBy(ctx context.Context) time.Duration {
	if ctx.Err() != nil {
		return 0
	}
	if d, ok := ctx.Deadline(); ok {
		return min(CloseBound, time.Until(d))
	}
	return CloseBound
}

// work delivers the lane l until it is empty. A callback that calls
// runtime.Goexit ends this goroutine; a new one goes on with the rest.
func (q *Queue) work(l *lane) {
	returned := false
	defer func() {
		if !returned {
			go q.work(l)
		}
	}()
	for {
		q.mu.Lock()
		if n := l.unannounced; n > 0 && q.OnDrop != nil {
			l.unannounced = 0
			q.mu.Unlock()
			q.run(l, "drop report", func() { q.OnDrop(n, l.security) })
			continue
		}
		if !l.security && len(q.announce) > 0 {
			a := q.announce[0]
			q.announce = q.announce[1:]
			q.mu.Unlock()
			if f := q.OnCoalesce; f != nil {
				q.run(l, "coalesce report", func() { f(a.key, a.n) })
			}
			continue
		}
		if len(l.items) == 0 {
			l.running = false
			close(l.idle)
			l.items = nil
			l.unannounced = 0
			q.mu.Unlock()
			returned = true
			return
		}
		it := l.items[0]
		l.items[0] = item{}
		l.items = l.items[1:]
		q.bytes -= it.size
		if it.key != (Key{}) {
			if q.shares[it.key]--; q.shares[it.key] <= 0 {
				delete(q.shares, it.key)
				if n := q.coalesced[it.key]; n > 0 {
					delete(q.coalesced, it.key)
					q.announce = append(q.announce, coalescedReports{key: it.key, n: n})
				}
			}
		}
		q.mu.Unlock()
		q.run(l, it.what, it.fn)
		q.delivered.Add(1)
	}
}

// run calls fn on the goroutine of lane l and recovers a panic.
func (q *Queue) run(l *lane, what string, fn func()) {
	l.current.Store(q.seq.Add(1))
	defer l.current.Store(0) // after the panic report, a callback too
	defer func() {
		if r := recover(); r != nil && q.OnPanic != nil {
			stack := debug.Stack()
			func() {
				defer func() { _ = recover() }() // the report must not end the delivery
				q.OnPanic(what, r, stack)
			}()
		}
	}()
	fn()
}

// PanicText formats a recovered value for a log record.
func PanicText(v any) string { return fmt.Sprint(v) }
