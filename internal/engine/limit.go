// SPDX-License-Identifier: MIT

package engine

import (
	"sync"
	"sync/atomic"
)

// Limit is a counted budget of execution owned by a Server or Client, so
// that it outlives a connection: at most max units are taken at once, of
// which one key (a station identity) has at most share. A unit stays taken
// while the application code it was taken for runs, also after the
// connection that took it has ended: an abandoned callback keeps its
// account.
type Limit struct {
	mu       sync.Mutex
	max      int
	share    int
	n        int
	by       map[string]int
	refused  atomic.Uint64
	acquired atomic.Uint64
}

// NewLimit returns a Limit of max units, share of them per key.
func NewLimit(max, share int) *Limit {
	return &Limit{max: max, share: share, by: map[string]int{}}
}

// For returns the Budget of key.
func (l *Limit) For(key string) Budget { return keyBudget{l: l, key: key} }

// Running returns the units taken.
func (l *Limit) Running() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.n
}

// Refused returns how many Acquires found no unit free.
func (l *Limit) Refused() uint64 { return l.refused.Load() }

// Acquired returns how many units have been taken in all: with Running,
// how many have been given back.
func (l *Limit) Acquired() uint64 { return l.acquired.Load() }

type keyBudget struct {
	l   *Limit
	key string
}

func (k keyBudget) Acquire() bool {
	l := k.l
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.n >= l.max || l.by[k.key] >= l.share {
		l.refused.Add(1)
		return false
	}
	l.n++
	l.by[k.key]++
	l.acquired.Add(1)
	return true
}

func (k keyBudget) Release() {
	l := k.l
	l.mu.Lock()
	defer l.mu.Unlock()
	l.n--
	if l.by[k.key]--; l.by[k.key] <= 0 {
		delete(l.by, k.key)
	}
}
