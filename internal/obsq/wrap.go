// SPDX-License-Identifier: MIT

package obsq

import (
	"bytes"
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-ocpp"
)

// Metrics returns m delivered through q, or ocpp.NopMetrics{} when m is nil
// or does nothing.
func Metrics(q *Queue, m ocpp.Metrics) ocpp.Metrics {
	switch m.(type) {
	case nil, ocpp.NopMetrics, *ocpp.NopMetrics:
		return ocpp.NopMetrics{}
	case queuedMetrics:
		return m
	}
	return queuedMetrics{q: q, m: m}
}

type queuedMetrics struct {
	q *Queue
	m ocpp.Metrics
}

func (s queuedMetrics) OnConnect(info ocpp.ConnInfo) {
	s.q.Post("Metrics.OnConnect", 0, func() { s.m.OnConnect(info) })
}

func (s queuedMetrics) OnConnectFailed(info ocpp.ConnInfo, err error) {
	s.q.Post("Metrics.OnConnectFailed", 0, func() { s.m.OnConnectFailed(info, err) })
}

// ConnectFailed reports a refused or failed connection to m's
// OnConnectFailed as an observation of class c, when m is one that
// Metrics returned; otherwise it calls m.
func ConnectFailed(m ocpp.Metrics, c Class, info ocpp.ConnInfo, err error) {
	s, ok := m.(queuedMetrics)
	if !ok {
		m.OnConnectFailed(info, err)
		return
	}
	s.q.PostAs(c, "Metrics.OnConnectFailed", 0, func() { s.m.OnConnectFailed(info, err) })
}

func (s queuedMetrics) OnDisconnect(info ocpp.ConnInfo, err error) {
	s.q.Post("Metrics.OnDisconnect", 0, func() { s.m.OnDisconnect(info, err) })
}

func (s queuedMetrics) OnReconnectAttempt(info ocpp.ConnInfo, attempt int) {
	s.q.Post("Metrics.OnReconnectAttempt", 0, func() { s.m.OnReconnectAttempt(info, attempt) })
}

func (s queuedMetrics) OnCallDone(info ocpp.ConnInfo, action string, d time.Duration, err error) {
	s.q.Post("Metrics.OnCallDone", 0, func() { s.m.OnCallDone(info, action, d, err) })
}

func (s queuedMetrics) OnCallHandled(info ocpp.ConnInfo, action string, d time.Duration, err error) {
	s.q.Post("Metrics.OnCallHandled", 0, func() { s.m.OnCallHandled(info, action, d, err) })
}

func (s queuedMetrics) OnProtocolError(info ocpp.ConnInfo, err error) {
	s.q.Post("Metrics.OnProtocolError", 0, func() { s.m.OnProtocolError(info, err) })
}

// FrameObserver returns f delivered through q with a copy of each frame, or
// nil.
func FrameObserver(q *Queue, f ocpp.FrameObserver) ocpp.FrameObserver {
	if f == nil {
		return nil
	}
	return func(info ocpp.ConnInfo, dir ocpp.Direction, frame []byte) {
		b := bytes.Clone(frame)
		q.Post("frame observer", len(b), func() { f(info, dir, b) })
	}
}

// DecisionObserver returns f delivered through q, or nil. Decisions are
// security facts (Security).
func DecisionObserver(q *Queue, f ocpp.DecisionObserver) ocpp.DecisionObserver {
	if f == nil {
		return nil
	}
	return func(d ocpp.Decision) {
		q.PostAs(Security(), "decision observer", 0, func() { f(d) })
	}
}

type classKey struct{}

// WithClass returns ctx carrying c, for a record logged with it through a
// Logger: the record is posted as an observation of class c.
func WithClass(ctx context.Context, c Class) context.Context {
	return context.WithValue(ctx, classKey{}, c)
}

func classOf(ctx context.Context) Class {
	c, _ := ctx.Value(classKey{}).(Class)
	return c
}

// Logger returns l with its handler delivered through q, or nil for a nil l.
// Every method of the application's handler (Enabled, WithAttrs, WithGroup,
// Handle) and the LogValue, String and Error methods of what is logged run
// on the delivering goroutine. Enabled is answered from what the handler
// last said for that level on the delivering goroutine, at most a second
// ago; before that, and for levels other than the four of slog, it is true,
// and the handler decides when the record is delivered.
func Logger(q *Queue, l *slog.Logger) *slog.Logger {
	if l == nil {
		return nil
	}
	if _, ok := l.Handler().(*handler); ok {
		return l
	}
	return slog.New(&handler{q: q, root: &root{base: l.Handler()}})
}

// enabledFor is how long an answer of the application's Enabled is used.
const enabledFor = time.Second

// root is what the handlers derived from one application handler share.
type root struct {
	base slog.Handler
	// levels holds, for Debug, Info, Warn and Error, the last answer of
	// Enabled and when it was given (unixNano<<1 | enabled), zero for none.
	levels [4]atomic.Int64
}

func levelIndex(l slog.Level) (int, bool) {
	switch l {
	case slog.LevelDebug:
		return 0, true
	case slog.LevelInfo:
		return 1, true
	case slog.LevelWarn:
		return 2, true
	case slog.LevelError:
		return 3, true
	}
	return 0, false
}

func (r *root) enabled(l slog.Level) bool {
	i, ok := levelIndex(l)
	if !ok {
		return true
	}
	v := r.levels[i].Load()
	if v == 0 || time.Since(time.Unix(0, v>>1)) > enabledFor {
		return true
	}
	return v&1 == 1
}

func (r *root) store(l slog.Level, on bool) {
	if i, ok := levelIndex(l); ok {
		v := time.Now().UnixNano() << 1
		if on {
			v |= 1
		}
		r.levels[i].Store(v)
	}
}

type op struct {
	attrs []slog.Attr
	group string
}

type handler struct {
	q    *Queue
	root *root
	ops  []op
	// derived is the application's handler with ops applied, built on the
	// delivering goroutine the first time it is needed.
	derived atomic.Pointer[slog.Handler]
}

func (h *handler) Enabled(_ context.Context, l slog.Level) bool { return h.root.enabled(l) }

func (h *handler) Handle(ctx context.Context, r slog.Record) error {
	r = r.Clone()
	size := len(r.Message) + 32*r.NumAttrs()
	c := classOf(ctx)
	ctx = context.WithoutCancel(ctx)
	h.q.PostAs(c, "logger", size, func() {
		d := h.handler()
		on := d.Enabled(ctx, r.Level)
		h.root.store(r.Level, on)
		if on {
			_ = d.Handle(ctx, r)
		}
	})
	return nil
}

func (h *handler) handler() slog.Handler {
	if p := h.derived.Load(); p != nil {
		return *p
	}
	d := h.root.base
	for _, o := range h.ops {
		if o.group != "" {
			d = d.WithGroup(o.group)
		} else {
			d = d.WithAttrs(o.attrs)
		}
	}
	h.derived.Store(&d)
	return d
}

func (h *handler) with(o op) *handler {
	ops := make([]op, len(h.ops), len(h.ops)+1)
	copy(ops, h.ops)
	return &handler{q: h.q, root: h.root, ops: append(ops, o)}
}

func (h *handler) WithAttrs(as []slog.Attr) slog.Handler {
	if len(as) == 0 {
		return h
	}
	return h.with(op{attrs: append([]slog.Attr(nil), as...)})
}

func (h *handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return h.with(op{group: name})
}
