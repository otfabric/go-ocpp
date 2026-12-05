// SPDX-License-Identifier: MIT

package after

import (
	"context"
	"testing"
)

func TestList(t *testing.T) {
	if Add(context.Background(), func() {}) {
		t.Fatal("added to a context without a List")
	}
	ctx, l := With(context.Background(), nil)
	if Add(ctx, nil) {
		t.Fatal("added nil")
	}
	for range 2 {
		if !Add(ctx, func() {}) {
			t.Fatal("refused")
		}
	}
	if fs := l.Take(); len(fs) != 2 {
		t.Fatalf("took %d", len(fs))
	}
	if Add(ctx, func() {}) {
		t.Fatal("added after Take")
	}
	if fs := l.Take(); len(fs) != 0 {
		t.Fatalf("took %d again", len(fs))
	}
}

type units struct{ free, released int }

func (u *units) Acquire() bool {
	if u.free == 0 {
		return false
	}
	u.free--
	return true
}

func (u *units) Release() { u.free++; u.released++ }

func TestListBudget(t *testing.T) {
	u := &units{free: 1}
	ctx, l := With(context.Background(), u)
	if !Add(ctx, func() {}) {
		t.Fatal("refused within the budget")
	}
	if Add(ctx, func() {}) {
		t.Fatal("added beyond the budget")
	}
	if fs := l.Take(); len(fs) != 1 {
		t.Fatalf("took %d", len(fs))
	}
	l.Release()
	if u.free != 1 || u.released != 1 {
		t.Fatalf("free %d, released %d", u.free, u.released)
	}
	var none List
	none.Release() // without a budget
}
