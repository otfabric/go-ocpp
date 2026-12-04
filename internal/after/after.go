// SPDX-License-Identifier: MIT

// Package after carries the functions a handler registers with
// ocpp.AfterResponse from the handler's context to the engine, which runs
// them once the handler's result is queued.
package after

import (
	"context"
	"sync"
)

type key struct{}

// Budget bounds the functions that run at once: Acquire takes a unit, or
// reports false when none is free; Release gives one back.
type Budget interface {
	Acquire() bool
	Release()
}

// List collects functions; it is safe for concurrent use.
type List struct {
	mu     sync.Mutex
	done   bool
	fs     []func()
	budget Budget
}

// With returns ctx carrying a new List. With a budget, every function
// added takes a unit of it, which the engine gives back when the function
// has returned (Release).
func With(ctx context.Context, b Budget) (context.Context, *List) {
	l := &List{budget: b}
	return context.WithValue(ctx, key{}, l), l
}

// Add appends f to the List of ctx. It reports false when ctx has none,
// when the List has already been taken, or when the budget has no unit
// free.
func Add(ctx context.Context, f func()) bool {
	l, _ := ctx.Value(key{}).(*List)
	if l == nil || f == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.done {
		return false
	}
	if l.budget != nil && !l.budget.Acquire() {
		return false
	}
	l.fs = append(l.fs, f)
	return true
}

// Take returns the functions added so far, and refuses later additions.
func (l *List) Take() []func() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.done = true
	fs := l.fs
	l.fs = nil
	return fs
}

// Release gives back the unit of one function taken, once it has returned.
func (l *List) Release() {
	if l.budget != nil {
		l.budget.Release()
	}
}
