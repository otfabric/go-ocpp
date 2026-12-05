// SPDX-License-Identifier: MIT

// Package obsq delivers the observations an application configures (Metrics,
// a FrameObserver, a DecisionObserver, the Logger) off the goroutines that
// observe them: a connection's reader, writer, pinger and dispatcher, the
// goroutines that accept and refuse connections, the client's supervisor.
// Those post an observation to a bounded queue and go on; one goroutine of
// the library delivers the queue in order, and the application code runs
// there only. An observation that does not fit is dropped and counted, and
// the next delivery announces the gap (Queue.OnDrop). A callback that
// blocks holds the delivering goroutine only: the queue fills, and what
// follows is dropped and counted, never waited for (otfabric/engineering
// concurrency.md, "Observational": bounded asynchronous delivery).
//
// Two kinds of observation have a part of the queue of their own (PostAs).
// Security facts (a station's authentication refused, a decision of a
// decision point) may take the last Reserved places, which nothing else
// takes, so that a flood of other observations does not crowd them out.
// The reports of a refusal made before the station is authenticated are
// counted, not queued, once those of one source and kind fill Share
// places (Coalesced): one source cannot fill the queue with them, and the
// delivering goroutine announces how many it did not queue (OnCoalesce).
//
// The delivering goroutine exists only while there is something to
// deliver: it starts with the first observation posted to an empty queue
// and ends once the queue is empty. Nothing is allocated, and no goroutine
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

// Queue is a bounded queue of observations and the goroutine that delivers
// them. The zero value is not usable; use New.
type Queue struct {
	mu          sync.Mutex
	items       []item
	bytes       int
	running     bool
	idle        chan struct{} // closed when the delivering goroutine ends
	unannounced uint64

	// shares counts the queued observations of each Key, and coalesced
	// those of each Key that were not queued since; announce holds the
	// counts to announce (OnCoalesce), of the keys none of whose reports
	// is queued any more.
	shares    map[Key]int
	coalesced map[Key]uint64
	announce  []coalescedReports

	dropped     atomic.Uint64
	delivered   atomic.Uint64
	abandoned   atomic.Uint64
	notQueued   atomic.Uint64
	seq         atomic.Uint64 // numbers the callbacks run
	current     atomic.Uint64 // the number of the callback that runs; 0 when none
	lastAbandon atomic.Uint64 // the number of the callback last counted as abandoned

	// OnDrop, when set, is called on the delivering goroutine, before the
	// next observation, with the number dropped since the last call.
	OnDrop func(n uint64)
	// OnCoalesce, when set, is called on the delivering goroutine, before
	// the next observation, with the number of refusal reports of k that
	// were counted and not queued, once none of k is queued any more.
	OnCoalesce func(k Key, n uint64)
	// OnPanic, when set, is called on the delivering goroutine when the
	// callback named what panicked, with the value and the stack.
	OnPanic func(what string, v any, stack []byte)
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
func New() *Queue { return &Queue{} }

// Post queues fn, the delivery of one observation of the callback named
// what, whose payload is size bytes, as an ordinary observation. It never
// waits: when the queue is full fn is dropped and counted, and Post
// reports false.
func (q *Queue) Post(what string, size int, fn func()) bool {
	return q.PostAs(Class{}, what, size, fn)
}

// PostAs is Post for an observation of class c. An ordinary observation
// (the zero Class) and a refusal report fit while fewer than MaxItems -
// Reserved places and MaxBytes - ReservedBytes bytes are taken; a security
// fact while fewer than MaxItems and MaxBytes are. A refusal report whose
// Key already holds Share places is counted (Coalesced), not queued, and
// PostAs reports false.
func (q *Queue) PostAs(c Class, what string, size int, fn func()) bool {
	size += itemSize
	maxItems, maxBytes := MaxItems-Reserved, MaxBytes-ReservedBytes
	if c.security {
		maxItems, maxBytes = MaxItems, MaxBytes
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
	if len(q.items) >= maxItems || q.bytes+size > maxBytes {
		q.unannounced++
		q.mu.Unlock()
		q.dropped.Add(1)
		return false
	}
	q.items = append(q.items, item{what: what, size: size, fn: fn, key: c.key})
	q.bytes += size
	if keyed {
		if q.shares == nil {
			q.shares = map[Key]int{}
		}
		q.shares[c.key]++
	}
	start := !q.running
	if start {
		q.running = true
		q.idle = make(chan struct{})
	}
	q.mu.Unlock()
	if start {
		go q.work()
	}
	return true
}

// Dropped returns how many observations have been dropped.
func (q *Queue) Dropped() uint64 { return q.dropped.Load() }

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
	return !q.running
}

// Settle waits, at most bound, until everything queued has been delivered,
// and then drops what is still queued: it is counted as dropped (Dropped),
// and not announced, since nothing that follows may be delivered. A
// callback that is still running then is not waited for: it is counted as
// abandoned (Abandoned), once, however many calls of Settle find it
// running. Settle returns how many it dropped. Observations posted
// afterwards are delivered as before.
func (q *Queue) Settle(bound time.Duration) int {
	q.mu.Lock()
	if !q.running {
		q.mu.Unlock()
		return 0
	}
	idle := q.idle
	q.mu.Unlock()
	if bound > 0 {
		t := time.NewTimer(bound)
		defer t.Stop()
		select {
		case <-idle:
			return 0
		case <-t.C:
		}
	}
	if cur := q.current.Load(); cur != 0 && q.lastAbandon.Swap(cur) != cur {
		q.abandoned.Add(1)
	}
	q.mu.Lock()
	n := len(q.items)
	clear(q.items)
	q.items = q.items[:0]
	q.bytes = 0
	clear(q.shares)
	clear(q.coalesced)
	q.announce = nil
	q.mu.Unlock()
	q.dropped.Add(uint64(n))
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

// work delivers the queue until it is empty. A callback that calls
// runtime.Goexit ends this goroutine; a new one goes on with the rest.
func (q *Queue) work() {
	returned := false
	defer func() {
		if !returned {
			go q.work()
		}
	}()
	for {
		q.mu.Lock()
		if n := q.unannounced; n > 0 && q.OnDrop != nil {
			q.unannounced = 0
			q.mu.Unlock()
			q.run("drop report", func() { q.OnDrop(n) })
			continue
		}
		if len(q.announce) > 0 {
			a := q.announce[0]
			q.announce = q.announce[1:]
			q.mu.Unlock()
			if f := q.OnCoalesce; f != nil {
				q.run("coalesce report", func() { f(a.key, a.n) })
			}
			continue
		}
		if len(q.items) == 0 {
			q.running = false
			close(q.idle)
			q.items = nil
			q.unannounced = 0
			q.mu.Unlock()
			returned = true
			return
		}
		it := q.items[0]
		q.items[0] = item{}
		q.items = q.items[1:]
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
		q.run(it.what, it.fn)
		q.delivered.Add(1)
	}
}

// run calls fn and recovers a panic.
func (q *Queue) run(what string, fn func()) {
	q.current.Store(q.seq.Add(1))
	defer q.current.Store(0) // after the panic report, a callback too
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
