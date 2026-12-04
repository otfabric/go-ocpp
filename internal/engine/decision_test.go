// SPDX-License-Identifier: MIT

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/internal/transport"
	"github.com/otfabric/go-ocpp/ocppj"
)

// decisions records what a decision observer gets.
type decisions struct {
	mu  sync.Mutex
	all []ocpp.Decision
}

func (d *decisions) observe(x ocpp.Decision) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.all = append(d.all, x)
}

func (d *decisions) get() []ocpp.Decision {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]ocpp.Decision(nil), d.all...)
}

func (d *decisions) wait(t *testing.T, n int) []ocpp.Decision {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := d.get(); len(got) >= n {
			return got
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("%d decisions observed, want %d", len(d.get()), n)
	return nil
}

// handled records the OnCallHandled reports.
type handled struct {
	ocpp.NopMetrics
	mu   sync.Mutex
	errs []error
}

func (h *handled) OnCallHandled(_ ocpp.ConnInfo, _ string, _ time.Duration, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.errs = append(h.errs, err)
}

func (h *handled) get() []error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]error(nil), h.errs...)
}

// countingDispatcher counts the handler calls, CALLs and SENDs.
type countingDispatcher struct{ calls, sends atomic.Int32 }

func (c *countingDispatcher) Dispatch(ctx context.Context, p ocpp.Peer, action string, payload json.RawMessage) (json.RawMessage, error) {
	c.calls.Add(1)
	return json.RawMessage(`{"payload":` + string(payload) + `}`), nil
}

func (c *countingDispatcher) DispatchSend(context.Context, ocpp.Peer, string, json.RawMessage) error {
	c.sends.Add(1)
	return nil
}

// An incoming CALL the authorizer refuses is answered as the specification
// says, with the code the authorizer chose or SecurityError, and its error
// text stays local; its handler does not run. The decision is reported
// with the connection's and the message's key, before the answer.
func TestAuthorizerRefusesIncomingCall(t *testing.T) {
	checkNoLeak(t)
	d := &countingDispatcher{}
	obs := &decisions{}
	m := &handled{}
	refusal := errors.New("secret local reason")
	e, r := rawPeer(t, ocpp.V201, d, func(c *Config) {
		c.Metrics = m
		c.DecisionObserver = obs.observe
		c.Authorizer = ocpp.MessageAuthorizerFunc(func(ctx context.Context, req ocpp.MessageRequest) error {
			if req.Action == "Reset" {
				return ocpp.NewCallError(ocpp.NotSupported, "not here")
			}
			if req.Action == "Heartbeat" {
				return nil
			}
			return refusal
		})
	})
	writeRaw(t, r, `[2,"m1","UnlockConnector",{"evseId":1,"connectorId":1}]`)
	f := readFrame(t, r, ocpp.V201)
	if f.Type != ocppj.CallError || f.ID != "m1" || f.ErrorCode != ocpp.SecurityError || f.Description != "" {
		t.Fatalf("refused CALL answered %+v, want SecurityError without description", f)
	}
	writeRaw(t, r, `[2,"m2","Reset",{"type":"Immediate"}]`)
	if f := readFrame(t, r, ocpp.V201); f.ErrorCode != ocpp.NotSupported || f.Description != "not here" {
		t.Fatalf("refused with a CallError: %+v", f)
	}
	writeRaw(t, r, `[2,"m3","Heartbeat",{}]`)
	if f := readFrame(t, r, ocpp.V201); f.Type != ocppj.CallResult {
		t.Fatalf("allowed CALL answered %+v", f)
	}
	if n := d.calls.Load(); n != 1 {
		t.Fatalf("%d handler calls, want 1 (the allowed one)", n)
	}
	got := obs.wait(t, 3)
	want := []struct {
		id      string
		outcome ocpp.DecisionOutcome
	}{{"m1", ocpp.DecisionRefused}, {"m2", ocpp.DecisionRefused}, {"m3", ocpp.DecisionAllowed}}
	for i, w := range want {
		x := got[i]
		if x.Info.MessageID != w.id || x.Outcome != w.outcome || x.Info.Direction != ocpp.Incoming || x.Info.SessionID != e.Info().SessionID || x.Send {
			t.Errorf("decision %d = %+v, want %s %v incoming on session %q", i, x, w.id, w.outcome, e.Info().SessionID)
		}
	}
	if !errors.Is(got[0].Err, refusal) || got[2].Err != nil {
		t.Errorf("decision errors %v, %v", got[0].Err, got[2].Err)
	}
	errs := m.get()
	if len(errs) != 3 || !errors.Is(errs[0], ocpp.ErrNotAuthorized) || !errors.Is(errs[0], refusal) || errs[2] != nil {
		t.Errorf("OnCallHandled errors %v", errs)
	}
}

// A refused incoming SEND is dropped: nothing is sent back, its handler
// does not run, and OnCallHandled says why.
func TestAuthorizerRefusesIncomingSend(t *testing.T) {
	checkNoLeak(t)
	d := &countingDispatcher{}
	obs := &decisions{}
	m := &handled{}
	_, r := rawPeer(t, ocpp.V21, d, func(c *Config) {
		c.Metrics = m
		c.DecisionObserver = obs.observe
		c.Authorizer = ocpp.MessageAuthorizerFunc(func(context.Context, ocpp.MessageRequest) error { return errors.New("no") })
	})
	writeRaw(t, r, `[6,"s1","NotifyPeriodicEventStream",{"id":1,"pending":0,"basetime":"2026-01-01T00:00:00Z","data":[]}]`)
	got := obs.wait(t, 1)
	if !got[0].Send || got[0].Outcome != ocpp.DecisionRefused || got[0].Info.Action != "NotifyPeriodicEventStream" {
		t.Fatalf("decision %+v", got[0])
	}
	expectNone(t, r, 50*time.Millisecond)
	if d.sends.Load() != 0 {
		t.Fatal("a refused SEND reached its handler")
	}
	eventuallyTrue(t, "OnCallHandled", func() bool { return len(m.get()) == 1 })
	if err := m.get()[0]; !errors.Is(err, ocpp.ErrNotAuthorized) {
		t.Fatalf("OnCallHandled error %v", err)
	}
}

func eventuallyTrue(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// What the authorizer gets is a copy: changing it changes nothing the
// endpoint executes, incoming or outgoing.
func TestAuthorizerRequestIsACopy(t *testing.T) {
	checkNoLeak(t)
	var seen ocpp.MessageRequest
	_, r := rawPeer(t, ocpp.V201, ocpp.DispatcherFunc(echo), func(c *Config) {
		c.Authorizer = ocpp.MessageAuthorizerFunc(func(_ context.Context, req ocpp.MessageRequest) error {
			seen = req
			for i := range req.Payload {
				req.Payload[i] = ' '
			}
			return nil
		})
	})
	writeRaw(t, r, `[2,"m1","Heartbeat",{"a":1}]`)
	f := readFrame(t, r, ocpp.V201)
	if !strings.Contains(string(f.Payload), `"echo":{"a":1}`) {
		t.Fatalf("handler got a payload the authorizer changed: %s", f.Payload)
	}
	if seen.Peer == nil || seen.Action != "Heartbeat" || seen.MessageID != "m1" {
		t.Fatalf("request %+v", seen)
	}
}

// An authorizer that panics or calls runtime.Goexit refuses: the CALL is
// answered with InternalError, the decision is reported as failed, and the
// connection goes on: the next CALL is decided and handled. The same holds
// for a handler, a handler interceptor and a SEND handler that call
// runtime.Goexit, which no recover sees.
func TestDispatcherGoexitAndPanic(t *testing.T) {
	for _, tt := range []struct {
		name string
		mod  func(c *Config, first *atomic.Bool)
		send bool
	}{
		{"authorizer panics", func(c *Config, first *atomic.Bool) {
			c.Authorizer = ocpp.MessageAuthorizerFunc(func(context.Context, ocpp.MessageRequest) error {
				if first.CompareAndSwap(true, false) {
					panic("authorizer panics")
				}
				return nil
			})
		}, false},
		{"authorizer Goexit", func(c *Config, first *atomic.Bool) {
			c.Authorizer = ocpp.MessageAuthorizerFunc(func(context.Context, ocpp.MessageRequest) error {
				if first.CompareAndSwap(true, false) {
					runtime.Goexit()
				}
				return nil
			})
		}, false},
		{"handler Goexit", func(c *Config, first *atomic.Bool) {
			c.Dispatcher = ocpp.DispatcherFunc(func(ctx context.Context, p ocpp.Peer, action string, payload json.RawMessage) (json.RawMessage, error) {
				if first.CompareAndSwap(true, false) {
					runtime.Goexit()
				}
				return json.RawMessage(`{}`), nil
			})
		}, false},
		{"interceptor Goexit", func(c *Config, first *atomic.Bool) {
			c.HandlerInterceptor = func(ctx context.Context, info ocpp.CallInfo, next func(context.Context) error) error {
				if first.CompareAndSwap(true, false) {
					runtime.Goexit()
				}
				return next(ctx)
			}
		}, false},
		{"SEND handler Goexit", func(c *Config, first *atomic.Bool) {
			c.Dispatcher = &goexitSender{first: first}
		}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checkNoLeak(t)
			first := &atomic.Bool{}
			first.Store(true)
			obs := &decisions{}
			m := &handled{}
			e, r := rawPeer(t, ocpp.V21, &countingDispatcher{}, func(c *Config) {
				c.Metrics = m
				c.DecisionObserver = obs.observe
				tt.mod(c, first)
			})
			if tt.send {
				writeRaw(t, r, `[6,"s1","NotifyPeriodicEventStream",{}]`)
				eventuallyTrue(t, "the SEND reported", func() bool { return len(m.get()) == 1 })
			} else {
				writeRaw(t, r, `[2,"m1","Heartbeat",{}]`)
				if f := readFrame(t, r, ocpp.V21); f.Type != ocppj.CallError || f.ErrorCode != ocpp.InternalError || f.ID != "m1" {
					t.Fatalf("first CALL answered %+v, want InternalError", f)
				}
			}
			if err := m.get()[0]; !errors.Is(err, ocpp.ErrHandlerPanic) {
				t.Fatalf("OnCallHandled error %v, want ErrHandlerPanic", err)
			}
			writeRaw(t, r, `[2,"m2","Heartbeat",{}]`)
			if f := readFrame(t, r, ocpp.V21); f.Type != ocppj.CallResult || f.ID != "m2" {
				t.Fatalf("second CALL answered %+v: the dispatcher did not go on", f)
			}
			// The answer is written before the dispatcher marks itself idle.
			eventuallyTrue(t, "the dispatcher idle", e.Idle)
			if e.Err() != nil || e.HandlerRunning() {
				t.Fatalf("after: err %v, handler running %v", e.Err(), e.HandlerRunning())
			}
			if strings.HasPrefix(tt.name, "authorizer") {
				got := obs.wait(t, 2)
				if got[0].Outcome != ocpp.DecisionFailed || !errors.Is(got[0].Err, ocpp.ErrHandlerPanic) || got[1].Outcome != ocpp.DecisionAllowed {
					t.Fatalf("decisions %+v", got)
				}
			}
		})
	}
}

type goexitSender struct {
	countingDispatcher
	first *atomic.Bool
}

func (g *goexitSender) DispatchSend(context.Context, ocpp.Peer, string, json.RawMessage) error {
	if g.first.CompareAndSwap(true, false) {
		runtime.Goexit()
	}
	return nil
}

// A decision that allows after the connection ended refuses: the handler
// does not run, and the decision is reported as ended. That holds for a
// decision still pending when the connection is closed from elsewhere, and
// for an authorizer that closes the connection itself and then allows.
func TestAuthorizerLateDecision(t *testing.T) {
	for _, self := range []bool{false, true} {
		name := "closed from elsewhere"
		if self {
			name = "authorizer closes"
		}
		t.Run(name, func(t *testing.T) {
			checkNoLeak(t)
			d := &countingDispatcher{}
			obs := &decisions{}
			entered := make(chan struct{})
			var e *Endpoint
			e, r := rawPeer(t, ocpp.V201, d, func(c *Config) {
				c.DecisionObserver = obs.observe
				c.Authorizer = ocpp.MessageAuthorizerFunc(func(ctx context.Context, req ocpp.MessageRequest) error {
					if self {
						_ = e.Close()
						return nil
					}
					close(entered)
					<-ctx.Done()
					return nil
				})
			})
			writeRaw(t, r, `[2,"m1","Reset",{"type":"Immediate"}]`)
			if !self {
				<-entered
				_ = e.Close()
			}
			got := obs.wait(t, 1)
			if got[0].Outcome != ocpp.DecisionEnded || !errors.Is(got[0].Err, ocpp.ErrDecisionEnded) {
				t.Fatalf("decision %+v, want ended", got[0])
			}
			<-e.Done()
			if n := d.calls.Load(); n != 0 {
				t.Fatalf("the handler ran %d times after a late decision", n)
			}
		})
	}
}

// A drain does not end a decision: the CALL counts as started, and the
// endpoint is not idle until it has been answered.
func TestAuthorizerPendingDuringDrain(t *testing.T) {
	checkNoLeak(t)
	entered, release := make(chan struct{}), make(chan struct{})
	e, r := rawPeer(t, ocpp.V201, ocpp.DispatcherFunc(echo), func(c *Config) {
		c.Authorizer = ocpp.MessageAuthorizerFunc(func(ctx context.Context, req ocpp.MessageRequest) error {
			close(entered)
			<-release
			return nil
		})
	})
	writeRaw(t, r, `[2,"m1","Heartbeat",{}]`)
	<-entered
	e.Drain()
	if e.Idle() {
		t.Fatal("idle while a decision is pending")
	}
	close(release)
	if f := readFrame(t, r, ocpp.V201); f.Type != ocppj.CallResult {
		t.Fatalf("answered %+v", f)
	}
	eventuallyTrue(t, "idle", e.Idle)
}

// An outgoing CALL or SEND the authorizer refuses is not sent: Call and
// Send return an error wrapping ErrNotAuthorized and the authorizer's
// error. A panicking authorizer refuses too. An allowed one is sent as the
// caller gave it, whatever the authorizer did to its copy.
func TestAuthorizerOutgoing(t *testing.T) {
	checkNoLeak(t)
	obs := &decisions{}
	refusal := errors.New("not from here")
	e, r := rawPeer(t, ocpp.V21, nil, func(c *Config) {
		c.DecisionObserver = obs.observe
		c.Authorizer = ocpp.MessageAuthorizerFunc(func(_ context.Context, req ocpp.MessageRequest) error {
			if req.Direction != ocpp.Outgoing {
				t.Errorf("direction %v", req.Direction)
			}
			for i := range req.Payload {
				req.Payload[i] = ' '
			}
			switch req.Action {
			case "Reset":
				return refusal
			case "Panic":
				panic("authorizer panics")
			}
			return nil
		})
	})
	ctx := context.Background()
	if err := e.Call(ctx, "Reset", json.RawMessage(`{"type":"Immediate"}`), nil); !errors.Is(err, ocpp.ErrNotAuthorized) || !errors.Is(err, refusal) {
		t.Fatalf("refused Call: %v", err)
	}
	if err := e.Send(ctx, "Reset", map[string]int{"a": 1}); !errors.Is(err, ocpp.ErrNotAuthorized) {
		t.Fatalf("refused Send: %v", err)
	}
	if err := e.Call(ctx, "Panic", nil, nil); !errors.Is(err, ocpp.ErrNotAuthorized) || !errors.Is(err, ocpp.ErrHandlerPanic) {
		t.Fatalf("Call with a panicking authorizer: %v", err)
	}
	expectNone(t, r, 50*time.Millisecond)
	if err := e.Send(ctx, "NotifyPeriodicEventStream", json.RawMessage(`{"id":1}`)); err != nil {
		t.Fatal(err)
	}
	if f := readFrame(t, r, ocpp.V21); f.Type != ocppj.Send || string(f.Payload) != `{"id":1}` {
		t.Fatalf("sent %+v", f)
	}
	got := obs.wait(t, 4)
	outcomes := []ocpp.DecisionOutcome{ocpp.DecisionRefused, ocpp.DecisionRefused, ocpp.DecisionFailed, ocpp.DecisionAllowed}
	for i, o := range outcomes {
		if got[i].Outcome != o || got[i].Info.Direction != ocpp.Outgoing || got[i].Info.MessageID == "" {
			t.Errorf("decision %d = %+v, want %v", i, got[i], o)
		}
	}
	if !got[1].Send || got[0].Send {
		t.Errorf("Send flags %v %v", got[0].Send, got[1].Send)
	}
}

// What the endpoint answers itself (a malformed CALL, an unknown message
// type) and the responses to its own CALLs are not decisions: the
// authorizer is not asked.
func TestAuthorizerNotAskedForLibraryAnswers(t *testing.T) {
	checkNoLeak(t)
	var asked atomic.Int32
	_, r := rawPeer(t, ocpp.V201, ocpp.DispatcherFunc(echo), func(c *Config) {
		c.Authorizer = ocpp.MessageAuthorizerFunc(func(context.Context, ocpp.MessageRequest) error {
			asked.Add(1)
			return errors.New("refuse all")
		})
	})
	writeRaw(t, r, `[2,"m1","Heartbeat"]`)
	if f := readFrame(t, r, ocpp.V201); f.ErrorCode == ocpp.SecurityError {
		t.Fatalf("malformed CALL answered by the authorizer: %+v", f)
	}
	writeRaw(t, r, `[9,"m2"]`)
	writeRaw(t, r, `[3,"nobody","{}"]`)
	expectNone(t, r, 50*time.Millisecond)
	if n := asked.Load(); n != 0 {
		t.Fatalf("authorizer asked %d times", n)
	}
}

// A callback that calls runtime.Goexit on the reader or the writer (a
// frame observer) ends that goroutine: the connection is closed as lost,
// with an error wrapping ErrHandlerPanic, and not left open without it.
func TestIOGoroutineGoexit(t *testing.T) {
	for _, dir := range []ocpp.Direction{ocpp.Incoming, ocpp.Outgoing} {
		t.Run(dir.String(), func(t *testing.T) {
			checkNoLeak(t)
			a, b := transport.Pipe(ocpp.V201.Subprotocol())
			e := newEndpoint(a, ocpp.V201, ocpp.CSMS, ocpp.DispatcherFunc(echo), func(c *Config) {
				c.FrameObserver = func(_ ocpp.ConnInfo, d ocpp.Direction, _ []byte) {
					if d == dir {
						runtime.Goexit()
					}
				}
			})
			defer func() { _ = e.Close(); _ = b.Close(1000, "") }()
			go func() {
				for {
					if _, err := b.ReadMessage(context.Background()); err != nil {
						return
					}
				}
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = b.WriteMessage(ctx, []byte(`[2,"m1","Heartbeat",{}]`))
			select {
			case <-e.Done():
			case <-ctx.Done():
				t.Fatal("the connection stayed open")
			}
			if err := e.Err(); !errors.Is(err, ocpp.ErrConnectionLost) || !errors.Is(err, ocpp.ErrHandlerPanic) {
				t.Fatalf("Err = %v", err)
			}
		})
	}
}

// A function registered with ocpp.AfterResponse that calls runtime.Goexit
// ends its goroutine; the functions registered after it still run, in
// order, on a new one.
func TestAfterResponseGoexit(t *testing.T) {
	checkNoLeak(t)
	var mu sync.Mutex
	var ran []int
	done := make(chan struct{})
	_, r := rawPeer(t, ocpp.V201, ocpp.DispatcherFunc(func(ctx context.Context, p ocpp.Peer, action string, payload json.RawMessage) (json.RawMessage, error) {
		ocpp.AfterResponse(ctx, func() { mu.Lock(); ran = append(ran, 1); mu.Unlock() })
		ocpp.AfterResponse(ctx, func() { runtime.Goexit() })
		ocpp.AfterResponse(ctx, func() { mu.Lock(); ran = append(ran, 3); mu.Unlock() })
		ocpp.AfterResponse(ctx, func() { close(done) })
		return json.RawMessage(`{}`), nil
	}), nil)
	writeRaw(t, r, `[2,"m1","Heartbeat",{}]`)
	if f := readFrame(t, r, ocpp.V201); f.Type != ocppj.CallResult {
		t.Fatalf("answered %+v", f)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the functions after the one that called Goexit did not run")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ran) != 2 || ran[0] != 1 || ran[1] != 3 {
		t.Fatalf("ran %v, want [1 3]", ran)
	}
}
