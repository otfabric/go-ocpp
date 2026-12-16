// SPDX-License-Identifier: MIT

package obsq

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-ocpp"
)

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// Post never waits: with the delivering goroutine blocked, what does not
// fit is dropped and counted, and the next delivery announces the gap
// before it delivers.
func TestPostDropsAndAnnounces(t *testing.T) {
	q := New()
	var mu sync.Mutex
	var seen []string
	note := func(s string) { mu.Lock(); seen = append(seen, s); mu.Unlock() }
	q.OnDrop = func(n uint64, _ bool) { note("dropped") }
	release := make(chan struct{})
	entered := make(chan struct{})
	if !q.Post("block", 0, func() { close(entered); <-release }) {
		t.Fatal("first Post refused")
	}
	<-entered
	for i := range MaxItems - Reserved {
		if !q.Post("fill", 0, func() {}) {
			t.Fatalf("Post %d refused below MaxItems - Reserved", i)
		}
	}
	start := time.Now()
	if q.Post("over", 0, func() { note("over") }) {
		t.Fatal("Post beyond MaxItems - Reserved accepted")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Post waited %v", d)
	}
	if q.Dropped() != 1 {
		t.Fatalf("Dropped %d, want 1", q.Dropped())
	}
	if q.Idle() {
		t.Fatal("Idle while delivering")
	}
	close(release)
	eventually(t, "the queue to drain", q.Idle)
	if got := q.Delivered(); got != MaxItems-Reserved+1 {
		t.Fatalf("Delivered %d, want %d", got, MaxItems-Reserved+1)
	}
	// A gap is announced before the next observation.
	q.Post("after", 0, func() { note("after") })
	eventually(t, "the next delivery", func() bool { mu.Lock(); defer mu.Unlock(); return len(seen) == 2 })
	if strings.Join(seen, ",") != "dropped,after" {
		t.Fatalf("seen %v", seen)
	}
}

// The queue is bounded in bytes as well.
func TestPostBoundedInBytes(t *testing.T) {
	q := New()
	release := make(chan struct{})
	entered := make(chan struct{})
	q.Post("block", 0, func() { close(entered); <-release })
	<-entered
	// The security lane delivers on its own: held too, or it takes the
	// first security fact (and its bytes) before the second is posted.
	securityEntered := make(chan struct{})
	q.PostAs(Security(), "block", 0, func() { close(securityEntered); <-release })
	<-securityEntered
	if !q.Post("big", MaxBytes-ReservedBytes-2*itemSize, func() {}) {
		t.Fatal("Post within MaxBytes - ReservedBytes refused")
	}
	if q.Post("over", itemSize, func() {}) {
		t.Fatal("Post beyond MaxBytes - ReservedBytes accepted")
	}
	if !q.PostAs(Security(), "security", ReservedBytes, func() {}) {
		t.Fatal("a security fact within MaxBytes refused")
	}
	if q.PostAs(Security(), "security", 0, func() {}) {
		t.Fatal("a security fact beyond MaxBytes accepted")
	}
	close(release)
	eventually(t, "the queue to drain", q.Idle)
}

// A gap without OnDrop is forgotten once the queue is empty.
func TestDropWithoutOnDrop(t *testing.T) {
	q := New()
	release := make(chan struct{})
	entered := make(chan struct{})
	q.Post("block", 0, func() { close(entered); <-release })
	<-entered
	for range MaxItems - Reserved + 1 {
		q.Post("fill", 0, func() {})
	}
	close(release)
	eventually(t, "the queue to drain", q.Idle)
	if q.Dropped() != 1 {
		t.Fatalf("Dropped %d", q.Dropped())
	}
}

// A callback that panics is recovered and reported; one whose report
// panics too does not end the delivery; the next observation is delivered.
func TestPanicRecovered(t *testing.T) {
	q := New()
	var what atomic.Value
	q.OnPanic = func(w string, v any, stack []byte) {
		what.Store(w + ":" + PanicText(v))
		if len(stack) == 0 {
			t.Error("no stack")
		}
		panic("the report panics too")
	}
	var after atomic.Bool
	q.Post("cb", 0, func() { panic("boom") })
	q.Post("next", 0, func() { after.Store(true) })
	eventually(t, "the next delivery", after.Load)
	if what.Load() != "cb:boom" {
		t.Fatalf("reported %v", what.Load())
	}
	// Without OnPanic the panic is only recovered.
	q.OnPanic = nil
	after.Store(false)
	q.Post("cb", 0, func() { panic("boom") })
	q.Post("next", 0, func() { after.Store(true) })
	eventually(t, "the next delivery", after.Load)
}

// A callback that calls runtime.Goexit ends only its goroutine: another
// goes on with the rest, in order.
func TestGoexitContinues(t *testing.T) {
	q := New()
	var after atomic.Bool
	q.Post("cb", 0, func() { runtime.Goexit() })
	q.Post("next", 0, func() { after.Store(true) })
	eventually(t, "the next delivery", after.Load)
	eventually(t, "the queue to drain", q.Idle)
}

type countMetrics struct {
	n atomic.Int64
}

func (m *countMetrics) OnConnect(ocpp.ConnInfo)                                   { m.n.Add(1) }
func (m *countMetrics) OnConnectFailed(ocpp.ConnInfo, error)                      { m.n.Add(1) }
func (m *countMetrics) OnDisconnect(ocpp.ConnInfo, error)                         { m.n.Add(1) }
func (m *countMetrics) OnReconnectAttempt(ocpp.ConnInfo, int)                     { m.n.Add(1) }
func (m *countMetrics) OnCallDone(ocpp.ConnInfo, string, time.Duration, error)    { m.n.Add(1) }
func (m *countMetrics) OnCallHandled(ocpp.ConnInfo, string, time.Duration, error) { m.n.Add(1) }
func (m *countMetrics) OnProtocolError(ocpp.ConnInfo, error)                      { m.n.Add(1) }

func TestMetrics(t *testing.T) {
	q := New()
	for _, m := range []ocpp.Metrics{nil, ocpp.NopMetrics{}, &ocpp.NopMetrics{}} {
		if _, ok := Metrics(q, m).(ocpp.NopMetrics); !ok {
			t.Fatalf("Metrics(%T) is not NopMetrics", m)
		}
	}
	c := &countMetrics{}
	m := Metrics(q, c)
	if Metrics(q, m) != m {
		t.Fatal("wrapped twice")
	}
	var info ocpp.ConnInfo
	m.OnConnect(info)
	m.OnConnectFailed(info, nil)
	m.OnDisconnect(info, nil)
	m.OnReconnectAttempt(info, 1)
	m.OnCallDone(info, "a", 0, nil)
	m.OnCallHandled(info, "a", 0, nil)
	m.OnProtocolError(info, nil)
	eventually(t, "every callback", func() bool { return c.n.Load() == 7 })
}

// The frame observer gets a copy: the caller may reuse its buffer.
func TestFrameObserverCopies(t *testing.T) {
	q := New()
	if FrameObserver(q, nil) != nil {
		t.Fatal("nil observer wrapped")
	}
	got := make(chan []byte, 1)
	release := make(chan struct{})
	f := FrameObserver(q, func(_ ocpp.ConnInfo, _ ocpp.Direction, b []byte) { <-release; got <- b })
	buf := []byte("frame")
	f(ocpp.ConnInfo{}, ocpp.Incoming, buf)
	copy(buf, "xxxxx")
	close(release)
	if b := <-got; string(b) != "frame" {
		t.Fatalf("observed %q", b)
	}
}

func TestDecisionObserver(t *testing.T) {
	q := New()
	if DecisionObserver(q, nil) != nil {
		t.Fatal("nil observer wrapped")
	}
	got := make(chan ocpp.DecisionOutcome, 1)
	DecisionObserver(q, func(d ocpp.Decision) { got <- d.Outcome })(ocpp.Decision{Outcome: ocpp.DecisionRefused})
	if o := <-got; o != ocpp.DecisionRefused {
		t.Fatalf("outcome %v", o)
	}
}

// levelHandler records what it handles, enabled from min up, and how often
// it was derived.
type levelHandler struct {
	mu      *sync.Mutex
	buf     *bytes.Buffer
	min     slog.Level
	derived *atomic.Int64
	inner   slog.Handler
}

func newLevelHandler(min slog.Level) *levelHandler {
	b := &bytes.Buffer{}
	return &levelHandler{mu: &sync.Mutex{}, buf: b, min: min, derived: &atomic.Int64{},
		inner: slog.NewTextHandler(b, &slog.HandlerOptions{Level: slog.LevelDebug - 8,
			ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
				if a.Key == slog.TimeKey {
					return slog.Attr{}
				}
				return a
			}})}
}

func (h *levelHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.min }
func (h *levelHandler) Handle(ctx context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.inner.Handle(ctx, r)
}
func (h *levelHandler) WithAttrs(as []slog.Attr) slog.Handler {
	h.derived.Add(1)
	c := *h
	c.inner = h.inner.WithAttrs(as)
	return &c
}
func (h *levelHandler) WithGroup(n string) slog.Handler {
	h.derived.Add(1)
	c := *h
	c.inner = h.inner.WithGroup(n)
	return &c
}
func (h *levelHandler) String() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.buf.String()
}

func TestLogger(t *testing.T) {
	q := New()
	if Logger(q, nil) != nil {
		t.Fatal("nil logger wrapped")
	}
	h := newLevelHandler(slog.LevelInfo)
	l := Logger(q, slog.New(h))
	if Logger(q, l) != l {
		t.Fatal("wrapped twice")
	}
	if l.Handler().WithAttrs(nil) != l.Handler() || l.Handler().WithGroup("") != l.Handler() {
		t.Fatal("an empty WithAttrs or WithGroup derived a handler")
	}
	d := l.With("component", "x").WithGroup("g")
	d.Info("one", "k", 1)
	d.Info("two", "k", 2)
	d.Debug("hidden")
	d.Log(context.Background(), slog.LevelInfo+1, "odd level")
	eventually(t, "the records", q.Idle)
	want := "level=INFO msg=one component=x g.k=1\nlevel=INFO msg=two component=x g.k=2\nlevel=INFO+1 msg=\"odd level\" component=x\n"
	if got := h.String(); got != want {
		t.Fatalf("logged\n%s\nwant\n%s", got, want)
	}
	if n := h.derived.Load(); n != 2 {
		t.Fatalf("derived %d times, want 2 (once per op, cached)", n)
	}
	// Enabled is answered from the last answer of the handler for the level.
	if !l.Enabled(context.Background(), slog.LevelInfo) {
		t.Fatal("Info disabled")
	}
	if l.Enabled(context.Background(), slog.LevelDebug) {
		t.Fatal("Debug enabled after the handler refused it")
	}
	if !l.Enabled(context.Background(), slog.LevelWarn) {
		t.Fatal("Warn disabled before the handler was asked")
	}
	if !l.Enabled(context.Background(), slog.LevelError) {
		t.Fatal("Error disabled before the handler was asked")
	}
	if !l.Enabled(context.Background(), slog.LevelError+4) {
		t.Fatal("a level other than slog's four disabled")
	}
	// An answer older than enabledFor is not used.
	h.root(t, l).levels[0].Store(time.Now().Add(-2*enabledFor).UnixNano() << 1)
	if !l.Enabled(context.Background(), slog.LevelDebug) {
		t.Fatal("a stale answer used")
	}
}

// root returns the root of the queued handler of l.
func (*levelHandler) root(t *testing.T, l *slog.Logger) *root {
	t.Helper()
	qh, ok := l.Handler().(*handler)
	if !ok {
		t.Fatalf("handler %T", l.Handler())
	}
	return qh.root
}

// Settle returns at once for an idle queue, waits for the delivery of what
// is queued within its bound, and past it drops what is still queued,
// counted and not announced; the callback that runs is not waited for, and
// what is posted afterwards is delivered.
func TestSettle(t *testing.T) {
	q := New()
	var announced atomic.Int64
	q.OnDrop = func(uint64, bool) { announced.Add(1) }
	if n := q.Settle(time.Hour); n != 0 {
		t.Fatalf("Settle of an idle queue dropped %d", n)
	}

	var ran atomic.Int64
	for range 3 {
		q.Post("m", 0, func() { ran.Add(1) })
	}
	if n := q.Settle(time.Hour); n != 0 || ran.Load() != 3 || q.Abandoned() != 0 {
		t.Fatalf("Settle dropped %d, abandoned %d, %d of 3 delivered", n, q.Abandoned(), ran.Load())
	}

	entered, release := make(chan struct{}), make(chan struct{})
	q.Post("blocks", 0, func() { close(entered); <-release })
	<-entered
	for range 4 {
		q.Post("m", 0, func() { ran.Add(1) })
	}
	if n := q.Settle(time.Millisecond); n != 4 || q.Dropped() != 4 || q.Abandoned() != 1 {
		t.Fatalf("Settle past its bound dropped %d (counted %d), abandoned %d, want 4 and 1", n, q.Dropped(), q.Abandoned())
	}
	close(release)
	eventually(t, "the queue to be idle", q.Idle)
	q.Post("m", 0, func() { ran.Add(1) })
	eventually(t, "a later observation", func() bool { return ran.Load() == 4 })
	if announced.Load() != 0 {
		t.Fatal("the drop of Settle was announced")
	}

	// Without a bound, nothing is waited for.
	entered, release = make(chan struct{}), make(chan struct{})
	q.Post("blocks", 0, func() { close(entered); <-release })
	<-entered
	q.Post("m", 0, func() {})
	if n := q.Settle(0); n != 1 || q.Abandoned() != 2 {
		t.Fatalf("Settle(0) dropped %d, abandoned %d in all, want 1 and 2", n, q.Abandoned())
	}
	close(release)
	eventually(t, "the queue to be idle", q.Idle)
}

// BoundBy is CloseBound, less when ctx ends sooner, nothing once it has
// ended.
func TestBoundBy(t *testing.T) {
	if d := BoundBy(context.Background()); d != CloseBound {
		t.Fatalf("BoundBy without a deadline = %v", d)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	if d := BoundBy(ctx); d != CloseBound {
		t.Fatalf("BoundBy with a later deadline = %v", d)
	}
	cancel()
	ctx, cancel = context.WithTimeout(context.Background(), CloseBound/2)
	defer cancel()
	if d := BoundBy(ctx); d <= 0 || d > CloseBound/2 {
		t.Fatalf("BoundBy with a sooner deadline = %v", d)
	}
	ended, end := context.WithCancel(context.Background())
	end()
	if d := BoundBy(ended); d != 0 {
		t.Fatalf("BoundBy of an ended context = %v", d)
	}
}

// Security facts have Reserved places that ordinary observations cannot
// take: with the rest of the queue full, a security fact is still queued
// and delivered, up to MaxItems; then it is dropped like any other.
func TestReservedForSecurityFacts(t *testing.T) {
	q := New()
	release := make(chan struct{})
	entered := make(chan struct{})
	q.Post("block", 0, func() { close(entered); <-release })
	<-entered
	for range MaxItems - Reserved {
		q.Post("fill", 0, func() {})
	}
	if q.Post("over", 0, func() {}) {
		t.Fatal("an ordinary observation took a reserved place")
	}
	if q.PostAs(Refusal("10.0.0.1", "identity"), "over", 0, func() {}) {
		t.Fatal("a refusal report took a reserved place")
	}
	// The security lane's consumer blocked as well, so that what is posted
	// stays queued.
	securityRelease, securityEntered := make(chan struct{}), make(chan struct{})
	if !q.PostAs(Security(), "security block", 0, func() { close(securityEntered); <-securityRelease }) {
		t.Fatal("a security fact refused with the reserved places free")
	}
	<-securityEntered
	var delivered atomic.Int64
	for i := range Reserved {
		if !q.PostAs(Security(), "security", 0, func() { delivered.Add(1) }) {
			t.Fatalf("security fact %d refused with %d reserved places", i, Reserved)
		}
	}
	if q.PostAs(Security(), "security", 0, func() {}) {
		t.Fatal("a security fact beyond MaxItems accepted")
	}
	if q.Dropped() != 3 {
		t.Fatalf("Dropped %d, want 3", q.Dropped())
	}
	close(release)
	close(securityRelease)
	eventually(t, "the queue to drain", q.Idle)
	if delivered.Load() != Reserved {
		t.Fatalf("%d of %d security facts delivered", delivered.Load(), Reserved)
	}
}

// The refusal reports of one source and kind hold at most Share places:
// past them they are counted, not queued, and announced with their key
// once none of that key is queued any more. Another key, and other
// observations, still fit.
func TestRefusalReportsCoalesced(t *testing.T) {
	q := New()
	var mu sync.Mutex
	var announced []string
	q.OnCoalesce = func(k Key, n uint64) {
		mu.Lock()
		announced = append(announced, fmt.Sprintf("%s/%s/%d", k.Source, k.Kind, n))
		mu.Unlock()
	}
	release := make(chan struct{})
	entered := make(chan struct{})
	q.Post("block", 0, func() { close(entered); <-release })
	<-entered
	flood := Refusal("10.0.0.1", "identity")
	for i := range Share {
		if !q.PostAs(flood, "refusal", 0, func() {}) {
			t.Fatalf("refusal report %d refused below Share", i)
		}
	}
	for range 10 {
		if q.PostAs(flood, "refusal", 0, func() {}) {
			t.Fatal("a refusal report past Share queued")
		}
	}
	if !q.PostAs(Refusal("10.0.0.2", "identity"), "refusal", 0, func() {}) {
		t.Fatal("another source's refusal report refused")
	}
	if !q.PostAs(Refusal("10.0.0.1", "origin"), "refusal", 0, func() {}) {
		t.Fatal("the same source's refusal report of another kind refused")
	}
	if !q.Post("other", 0, func() {}) {
		t.Fatal("an ordinary observation refused")
	}
	if q.Coalesced() != 10 || q.Dropped() != 0 {
		t.Fatalf("Coalesced %d, Dropped %d, want 10 and 0", q.Coalesced(), q.Dropped())
	}
	close(release)
	eventually(t, "the queue to drain", q.Idle)
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(announced, ",") != "10.0.0.1/identity/10" {
		t.Fatalf("announced %v", announced)
	}
	// The key's share is free again.
	if !q.PostAs(flood, "refusal", 0, func() {}) {
		t.Fatal("refusal report refused after the queue drained")
	}
	eventually(t, "the queue to drain", q.Idle)
}

// Without OnCoalesce the count is kept, and nothing is announced; Settle
// forgets the shares and the counts to announce.
func TestCoalesceWithoutOnCoalesceAndSettle(t *testing.T) {
	q := New()
	release := make(chan struct{})
	entered := make(chan struct{})
	q.Post("block", 0, func() { close(entered); <-release })
	<-entered
	k := Refusal("10.0.0.1", "tls")
	for range Share + 1 {
		q.PostAs(k, "refusal", 0, func() {})
	}
	if q.Settle(0) != Share || q.Coalesced() != 1 {
		t.Fatalf("Coalesced %d", q.Coalesced())
	}
	if !q.PostAs(k, "refusal", 0, func() {}) {
		t.Fatal("refusal report refused after Settle")
	}
	close(release)
	eventually(t, "the queue to drain", q.Idle)
	for range Share + 1 {
		q.PostAs(k, "refusal", 0, func() {})
	}
	eventually(t, "the queue to drain", q.Idle)
}

// A callback still running is counted as abandoned once, however many
// calls of Settle find it running.
func TestSettleCountsACallbackOnce(t *testing.T) {
	q := New()
	release := make(chan struct{})
	entered := make(chan struct{})
	q.Post("block", 0, func() { close(entered); <-release })
	<-entered
	for range 3 {
		q.Settle(0)
	}
	if n := q.Abandoned(); n != 1 {
		t.Fatalf("Abandoned %d after three Settles, want 1", n)
	}
	close(release)
	eventually(t, "the queue to be idle", q.Idle)
	entered, release = make(chan struct{}), make(chan struct{})
	q.Post("block", 0, func() { close(entered); <-release })
	<-entered
	q.Settle(0)
	q.Settle(0)
	if n := q.Abandoned(); n != 2 {
		t.Fatalf("Abandoned %d after another blocked callback, want 2", n)
	}
	close(release)
	eventually(t, "the queue to be idle", q.Idle)
}

// ConnectFailed posts in the class it is given, and calls Metrics that
// Metrics did not wrap directly.
func TestConnectFailed(t *testing.T) {
	q := New()
	m := &recordingMetrics{}
	wrapped := Metrics(q, m)
	ConnectFailed(wrapped, Security(), ocpp.ConnInfo{StationID: "A"}, errors.New("refused"))
	eventually(t, "the report", func() bool { return m.failed.Load() == 1 })
	direct := &recordingMetrics{}
	ConnectFailed(direct, Security(), ocpp.ConnInfo{}, errors.New("refused"))
	if direct.failed.Load() != 1 {
		t.Fatal("unwrapped Metrics not called")
	}
}

type recordingMetrics struct {
	ocpp.NopMetrics
	failed atomic.Int64
}

func (m *recordingMetrics) OnConnectFailed(ocpp.ConnInfo, error) { m.failed.Add(1) }

// A record logged with a context carrying a Class is posted in it.
func TestLoggerClass(t *testing.T) {
	q := New()
	var buf bytes.Buffer
	var mu sync.Mutex
	l := Logger(q, slog.New(slog.NewTextHandler(&lockedWriter{w: &buf, mu: &mu}, nil)))
	release := make(chan struct{})
	entered := make(chan struct{})
	q.Post("block", 0, func() { close(entered); <-release })
	<-entered
	for range MaxItems - Reserved {
		q.Post("fill", 0, func() {})
	}
	l.Info("ordinary")
	l.Log(WithClass(context.Background(), Security()), slog.LevelWarn, "security fact")
	close(release)
	eventually(t, "the queue to drain", q.Idle)
	mu.Lock()
	defer mu.Unlock()
	if out := buf.String(); strings.Contains(out, "ordinary") || !strings.Contains(out, "security fact") {
		t.Fatalf("log: %s", out)
	}
}

type lockedWriter struct {
	w  *bytes.Buffer
	mu *sync.Mutex
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// OBS-R03: with the ordinary consumer blocked and a flood of ordinary
// observations filling their part of the queue, security facts are still
// admitted and delivered, on a goroutine of their own. Their losses, when
// more of them wait than the queue holds, are counted apart, announced as
// security facts, and counted by Settle as well.
func TestSecurityFactsBesideBlockedOrdinaryConsumer(t *testing.T) {
	q := New()
	var mu sync.Mutex
	var drops []bool
	q.OnDrop = func(_ uint64, security bool) { mu.Lock(); drops = append(drops, security); mu.Unlock() }
	ordinary, releaseOrdinary := make(chan struct{}), make(chan struct{})
	q.Post("ordinary", 0, func() { close(ordinary); <-releaseOrdinary })
	<-ordinary
	for range 2 * MaxItems {
		q.Post("ordinary", 0, func() {})
	}
	if q.Dropped() == 0 || q.SecurityDropped() != 0 {
		t.Fatalf("after the flood: Dropped %d, SecurityDropped %d; want some and 0", q.Dropped(), q.SecurityDropped())
	}
	var delivered atomic.Int64
	for i := range Reserved {
		if !q.PostAs(Security(), "security", 0, func() { delivered.Add(1) }) {
			t.Fatalf("security fact %d not admitted while the ordinary consumer is blocked", i)
		}
	}
	eventually(t, "the security facts to be delivered while the ordinary consumer is blocked", func() bool {
		return delivered.Load() == Reserved
	})

	// The security consumer blocked too: past the reserved places the
	// security facts are dropped, and counted apart.
	security, releaseSecurity := make(chan struct{}), make(chan struct{})
	q.PostAs(Security(), "security", 0, func() { close(security); <-releaseSecurity })
	<-security
	for range Reserved + 1 {
		q.PostAs(Security(), "security", 0, func() {})
	}
	if n := q.SecurityDropped(); n != 1 {
		t.Fatalf("SecurityDropped %d, want 1", n)
	}
	close(releaseSecurity)
	eventually(t, "the security lane to deliver what it holds", func() bool { return q.Delivered() == 2*Reserved+1 })
	mu.Lock()
	if len(drops) != 1 || !drops[0] {
		t.Fatalf("drop announcements %v, want one of security facts", drops)
	}
	mu.Unlock()

	// Settle drops what both lanes hold, counting the security facts apart,
	// and each blocked callback as abandoned.
	security, releaseSecurity = make(chan struct{}), make(chan struct{})
	q.PostAs(Security(), "security", 0, func() { close(security); <-releaseSecurity })
	<-security
	q.PostAs(Security(), "security", 0, func() {})
	if n := q.Settle(0); n != MaxItems-Reserved+1 {
		t.Fatalf("Settle dropped %d, want %d", n, MaxItems-Reserved+1)
	}
	if q.SecurityDropped() != 2 || q.Abandoned() != 2 {
		t.Fatalf("after Settle: SecurityDropped %d, Abandoned %d; want 2 and 2", q.SecurityDropped(), q.Abandoned())
	}
	close(releaseSecurity)
	close(releaseOrdinary)
	eventually(t, "the queue to be idle", q.Idle)
}

// OBS-R03: the security lane keeps admission order. Security facts posted
// by several goroutines, between ordinary observations whose consumer is
// blocked, are delivered in the order they were admitted, also across a
// callback that panics and one that calls runtime.Goexit.
func TestSecurityFactsInAdmissionOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := New()
		q.OnPanic = func(string, any, []byte) {}
		ordinary, releaseOrdinary := make(chan struct{}), make(chan struct{})
		q.Post("ordinary", 0, func() { close(ordinary); <-releaseOrdinary })
		<-ordinary
		security, releaseSecurity := make(chan struct{}), make(chan struct{})
		q.PostAs(Security(), "first", 0, func() { close(security); <-releaseSecurity })
		<-security

		const posters, each = 4, 50
		var mu sync.Mutex // admission: one PostAs at a time, numbered
		admitted := 0
		var got []int
		var gotMu sync.Mutex
		deliver := func(n int) { gotMu.Lock(); got = append(got, n); gotMu.Unlock() }
		var wg sync.WaitGroup
		for range posters {
			wg.Go(func() {
				for range each {
					mu.Lock()
					n := admitted
					fn := func() { deliver(n) }
					switch n {
					case 10:
						fn = func() { deliver(n); panic("observer") }
					case 20:
						fn = func() { deliver(n); runtime.Goexit() }
					}
					if q.PostAs(Security(), "security", 0, fn) {
						admitted++
					} else {
						t.Errorf("security fact %d not admitted", n)
					}
					mu.Unlock()
					q.Post("ordinary", 0, func() {})
				}
			})
		}
		wg.Wait()
		close(releaseSecurity)
		synctest.Wait()
		gotMu.Lock()
		if len(got) != posters*each {
			t.Errorf("%d security facts delivered, want %d", len(got), posters*each)
		}
		for i, n := range got {
			if n != i {
				t.Errorf("security fact %d delivered as number %d: %v", n, i, got)
				break
			}
		}
		gotMu.Unlock()
		close(releaseOrdinary)
		synctest.Wait()
		if !q.Idle() {
			t.Fatal("queue not idle")
		}
	})
}
