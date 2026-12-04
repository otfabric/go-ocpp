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
// The delivering goroutine exists only while there is something to
// deliver: it starts with the first observation posted to an empty queue
// and ends once the queue is empty. Nothing is allocated, and no goroutine
// started, for an observation that is not configured: the wrappers return
// nil, or ocpp.NopMetrics{}, for what is unset.
package obsq

import (
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
)

// Bounds of a Queue.
const (
	// MaxItems is the most observations a queue holds.
	MaxItems = 1024
	// MaxBytes bounds the size of the observations a queue holds, frames
	// and log records copied for delivery included.
	MaxBytes = 4 << 20
)

// itemSize is the size counted for an observation without a payload.
const itemSize = 64

// Queue is a bounded queue of observations and the goroutine that delivers
// them. The zero value is not usable; use New.
type Queue struct {
	mu          sync.Mutex
	items       []item
	bytes       int
	running     bool
	unannounced uint64

	dropped   atomic.Uint64
	delivered atomic.Uint64

	// OnDrop, when set, is called on the delivering goroutine, before the
	// next observation, with the number dropped since the last call.
	OnDrop func(n uint64)
	// OnPanic, when set, is called on the delivering goroutine when the
	// callback named what panicked, with the value and the stack.
	OnPanic func(what string, v any, stack []byte)
}

type item struct {
	what string
	size int
	fn   func()
}

// New returns an empty Queue.
func New() *Queue { return &Queue{} }

// Post queues fn, the delivery of one observation of the callback named
// what, whose payload is size bytes. It never waits: when the queue is full
// fn is dropped and counted, and Post reports false.
func (q *Queue) Post(what string, size int, fn func()) bool {
	size += itemSize
	q.mu.Lock()
	if len(q.items) >= MaxItems || q.bytes+size > MaxBytes {
		q.unannounced++
		q.mu.Unlock()
		q.dropped.Add(1)
		return false
	}
	q.items = append(q.items, item{what: what, size: size, fn: fn})
	q.bytes += size
	start := !q.running
	q.running = true
	q.mu.Unlock()
	if start {
		go q.work()
	}
	return true
}

// Dropped returns how many observations have been dropped.
func (q *Queue) Dropped() uint64 { return q.dropped.Load() }

// Delivered returns how many observations have been delivered.
func (q *Queue) Delivered() uint64 { return q.delivered.Load() }

// Idle reports whether nothing is queued or being delivered.
func (q *Queue) Idle() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return !q.running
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
		if len(q.items) == 0 {
			q.running = false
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
		q.mu.Unlock()
		q.run(it.what, it.fn)
		q.delivered.Add(1)
	}
}

// run calls fn and recovers a panic.
func (q *Queue) run(what string, fn func()) {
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
