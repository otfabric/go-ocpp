// SPDX-License-Identifier: MIT

package e2e

// The client's state handler and connection metrics are application code:
// they are told of a change after the client's lock is released, in order,
// one at a time (policy 1.8, rows C1-C5, C10 and C11 of TESTING.md). Every
// wait is for an event, under a bound that only a defect reaches.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/client"
	"github.com/otfabric/go-ocpp/server"
)

// bound is how long a call that must not wait for application code may
// take; only a deadlock reaches it.
const bound = 10 * time.Second

// within runs f on a goroutine and fails the test unless it returns within
// bound.
func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(bound):
		t.Fatalf("%s did not return within %v", what, bound)
	}
}

// states records a client's state changes and signals each one, so that a
// test waits for a sequence without polling.
type states struct {
	mu   sync.Mutex
	list []string
	ch   chan struct{} // closed and replaced on every change
}

func newStates() *states { return &states{ch: make(chan struct{})} }

func (l *states) handler(s ocpp.State, _ error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.list = append(l.list, s.String())
	close(l.ch)
	l.ch = make(chan struct{})
}

func (l *states) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return "[" + strings.Join(l.list, " ") + "]"
}

// wait waits until the states reported are want, and fails the test when
// they become anything else that is not a prefix of it.
func (l *states) wait(t *testing.T, want string) {
	t.Helper()
	timeout := time.After(bound)
	for {
		l.mu.Lock()
		got, ch := "["+strings.Join(l.list, " ")+"]", l.ch
		l.mu.Unlock()
		if got == want {
			return
		}
		if !strings.HasPrefix(strings.TrimSuffix(want, "]"), strings.TrimSuffix(got, "]")) {
			t.Fatalf("states %s, want %s", got, want)
		}
		select {
		case <-ch:
		case <-timeout:
			t.Fatalf("states %s, want %s", got, want)
		}
	}
}

// sessionsOf returns a server option that passes each session that starts
// to the channel it returns.
func sessionsOf() (server.Option, <-chan *server.Session) {
	ch := make(chan *server.Session, 16)
	return server.WithSessionHandler(func(s *server.Session) { ch <- s }, nil), ch
}

// nextSession waits for the next session to start.
func nextSession(t *testing.T, ch <-chan *server.Session) *server.Session {
	t.Helper()
	select {
	case s := <-ch:
		return s
	case <-time.After(bound):
		t.Fatal("no session started")
		return nil
	}
}

// callResults is what each call a state handler makes returned, per state.
type callResults struct {
	mu sync.Mutex
	m  map[string]error
}

func (r *callResults) set(key string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.m[key]; !ok {
		r.m[key] = err
	}
}

func (r *callResults) get(t *testing.T, key string) error {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	err, ok := r.m[key]
	if !ok {
		t.Fatalf("%s: not called", key)
	}
	return err
}

// C2, C3: a state handler calls Send, Call, SetReconnect and Connect on
// every state, through a Connect, a lost connection and its redial, and
// Close; every call returns its documented result and none deadlocks. Up
// to v0.6.0 the handler ran with the client's lock held, and the first
// Send or SetReconnect deadlocked the client, Close included.
func TestStateHandlerCallsTheClient(t *testing.T) {
	noLeak(t)
	started, sessions := sessionsOf()
	_, base := csms(t, nil, server.WithHandler(ocpp.V21, &counter{}), server.WithoutAuthentication(), started)
	var c *client.Client
	res := &callResults{m: map[string]error{}}
	seen := make(chan ocpp.State, 64)
	var round atomic.Int32 // 0: the first connection, 1: the redial
	handler := func(s ocpp.State, _ error) {
		key := s.String()
		if round.Load() > 0 {
			key += " again"
		}
		ctx, cancel := context.WithTimeout(context.Background(), bound)
		defer cancel()
		res.set(key+": Send", c.Send(ctx, "NotifyPeriodicEventStream", json.RawMessage(sendPayload)))
		res.set(key+": Call", c.Call(ctx, "Heartbeat", json.RawMessage(`{}`), nil))
		res.set(key+": SetReconnect", c.SetReconnect(&client.Reconnect{WaitMinimum: time.Millisecond}))
		res.set(key+": Connect", c.Connect(ctx))
		seen <- s
	}
	c = station(t, base+"REENTER", client.WithInsecureTransport(), client.WithVersions(ocpp.V21), client.WithStateHandler(handler),
		client.WithReconnect(client.Reconnect{WaitMinimum: time.Millisecond}))
	within(t, "Connect", func() { connect(t, c) })
	want := func(s ocpp.State) {
		t.Helper()
		select {
		case got := <-seen:
			if got != s {
				t.Fatalf("state %s reported, want %s", got, s)
			}
		case <-time.After(bound):
			t.Fatalf("state %s not reported", s)
		}
	}
	want(ocpp.Connecting)
	want(ocpp.Connected)

	// The CSMS ends the session; the client redials by itself.
	round.Store(1)
	if err := nextSession(t, sessions).Close(); err != nil {
		t.Fatal(err)
	}
	want(ocpp.Disconnected)
	want(ocpp.Connecting)
	want(ocpp.Connected)
	within(t, "Close", func() { _ = c.Close() })
	want(ocpp.Closed)
	ended(t, c)

	for key, check := range map[string]func(error) bool{
		// Connect reports Connecting before it dials: nothing is connected,
		// and a Connect from its report fails at once instead of waiting
		// for a dial that waits for the report.
		"Connecting: Send":         isErr(ocpp.ErrNotConnected),
		"Connecting: Call":         isErr(ocpp.ErrNotConnected),
		"Connecting: SetReconnect": isErr(nil),
		"Connecting: Connect":      func(err error) bool { return errors.Is(err, ocpp.ErrBusy) && errors.Is(err, ocpp.ErrConnectFailed) },
		"Connected: Send":          isErr(nil),
		"Connected: Call":          isErr(nil),
		"Connected: SetReconnect":  isErr(nil),
		"Connected: Connect":       isErr(nil),
		// The lost connection is reported once the redial has begun: a
		// Connect from it waits for that redial.
		"Disconnected again: Send":         isErr(ocpp.ErrNotConnected),
		"Disconnected again: Call":         isErr(ocpp.ErrNotConnected),
		"Disconnected again: SetReconnect": isErr(nil),
		"Disconnected again: Connect":      isErr(nil),
		"Connecting again: SetReconnect":   isErr(nil),
		"Connecting again: Connect":        isErr(nil),
		"Connected again: Send":            isErr(nil),
		"Connected again: Call":            isErr(nil),
		"Connected again: Connect":         isErr(nil),
		"Closed again: Send":               isErr(ocpp.ErrClosed),
		"Closed again: Call":               isErr(ocpp.ErrClosed),
		"Closed again: SetReconnect":       isErr(nil),
		"Closed again: Connect":            isErr(ocpp.ErrClosed),
	} {
		if err := res.get(t, key); !check(err) {
			t.Errorf("%s: %v", key, err)
		}
	}
}

func isErr(target error) func(error) bool {
	return func(err error) bool {
		if target == nil {
			return err == nil
		}
		return errors.Is(err, target)
	}
}

// C4: a state handler that calls Close, on the goroutine of Connect (the
// first Connected) and on a goroutine of the library (Connected after a
// redial): Close returns, Connect returns, and Closed is reported after the
// change the handler was told of.
func TestStateHandlerCallsClose(t *testing.T) {
	for _, redial := range []bool{false, true} {
		name := "from Connect"
		if redial {
			name = "after a redial"
		}
		t.Run(name, func(t *testing.T) {
			noLeak(t)
			started, sessions := sessionsOf()
			_, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(), started)
			var c *client.Client
			log := newStates()
			var connected atomic.Int32
			closed := make(chan error, 1)
			handler := func(s ocpp.State, err error) {
				log.handler(s, err)
				if s == ocpp.Connected {
					if n := connected.Add(1); !redial || n == 2 {
						closed <- c.Close()
					}
				}
			}
			c = station(t, base+"CLOSER", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithStateHandler(handler),
				client.WithReconnect(client.Reconnect{WaitMinimum: time.Millisecond}))
			var err error
			within(t, "Connect", func() { err = c.Connect(context.Background()) })
			if err != nil {
				t.Fatalf("Connect: %v", err)
			}
			if redial {
				if err := nextSession(t, sessions).Close(); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case err := <-closed:
				if err != nil {
					t.Fatalf("Close from the state handler: %v", err)
				}
			case <-time.After(bound):
				t.Fatal("Close from the state handler did not return")
			}
			select {
			case <-c.Done():
			case <-time.After(bound):
				t.Fatal("Done not closed")
			}
			if redial {
				log.wait(t, "[Connecting Connected Disconnected Connecting Connected Closed]")
			} else {
				log.wait(t, "[Connecting Connected Closed]")
			}
		})
	}
}

// C4: a state handler that calls Close while Connect reports Connecting,
// on Connect's goroutine: Close returns, Connect fails with ErrClosed
// without dialling, and Closed is reported after Connecting.
func TestStateHandlerClosesWhileConnecting(t *testing.T) {
	noLeak(t)
	var dials atomic.Int32
	auth := server.AuthenticatorFunc(func(context.Context, server.ConnectRequest) error {
		dials.Add(1)
		return nil
	})
	_, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithAuthenticator(auth))
	var c *client.Client
	log := newStates()
	closed := make(chan error, 1)
	handler := func(s ocpp.State, err error) {
		log.handler(s, err)
		if s == ocpp.Connecting {
			closed <- c.Close()
		}
	}
	c = station(t, base+"EARLY", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithStateHandler(handler))
	var err error
	within(t, "Connect", func() { err = c.Connect(context.Background()) })
	if !errors.Is(err, ocpp.ErrClosed) {
		t.Fatalf("Connect: %v, want ErrClosed", err)
	}
	if err := <-closed; err != nil {
		t.Fatalf("Close from the state handler: %v", err)
	}
	log.wait(t, "[Connecting Closed]")
	if n := dials.Load(); n != 0 {
		t.Fatalf("%d dials after Close", n)
	}
}

// C5: while a state handler on a goroutine of the library does not return,
// the supervisor still records every lost connection and redials: it never
// waits for the handler. Past 16 changes waiting to be reported, the oldest
// is dropped for the newest and counted (Stats.StateChangesDropped); once
// the handler returns, it is told the latest changes. Close does not wait
// for the handler either, and counts it (Stats.StateHandlersAbandoned).
func TestStateHandlerSupervisorBacklog(t *testing.T) {
	for _, release := range []bool{true, false} {
		name := "until Close"
		if release {
			name = "until the handler returns"
		}
		t.Run(name, func(t *testing.T) {
			noLeak(t)
			started, sessions := sessionsOf()
			_, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(), started)
			gate := make(chan struct{})
			blocked := make(chan struct{})
			var once sync.Once
			var mu sync.Mutex
			var after []ocpp.State
			handler := func(s ocpp.State, _ error) {
				held := false
				if s == ocpp.Disconnected {
					once.Do(func() {
						held = true
						close(blocked)
						<-gate
					})
				}
				select {
				case <-gate:
					if !held {
						mu.Lock()
						after = append(after, s)
						mu.Unlock()
					}
				default:
				}
			}
			defer func() {
				select {
				case <-gate:
				default:
					close(gate)
				}
			}()
			c := station(t, base+"SUPERVISED", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithStateHandler(handler),
				client.WithReconnect(client.Reconnect{WaitMinimum: time.Millisecond}))
			var err error
			within(t, "Connect", func() { err = c.Connect(context.Background()) })
			if err != nil {
				t.Fatalf("Connect: %v", err)
			}
			cur := nextSession(t, sessions)
			// Each loss records Disconnected, Connecting and Connected: 24
			// losses are far past the 16 changes that wait.
			for i := range 24 {
				if err := cur.Close(); err != nil {
					t.Fatal(err)
				}
				select {
				case cur = <-sessions:
				case <-time.After(bound):
					t.Fatalf("loss %d while the state handler blocks: not redialled within %v (State %v)", i+1, bound, c.State())
				}
			}
			select {
			case <-blocked:
			default:
				t.Fatal("the handler was not held")
			}
			if n := c.Stats().StateChangesDropped; n == 0 {
				t.Fatal("no state change dropped past the backlog")
			}
			if release {
				close(gate)
				eventually(t, "the latest state reported", func() bool {
					mu.Lock()
					defer mu.Unlock()
					return len(after) > 0 && after[len(after)-1] == ocpp.Connected
				})
				within(t, "Close", func() { _ = c.Close() })
				return
			}
			within(t, "Close", func() { _ = c.Close() })
			if n := c.Stats().StateHandlersAbandoned; n != 1 {
				t.Fatalf("StateHandlersAbandoned %d after Close with the state handler running, want 1", n)
			}
		})
	}
}

// goroutinesIn reports how many goroutines have fn in their stack.
func goroutinesIn(fn string) int {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	n := 0
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, fn) {
			n++
		}
	}
	return n
}

// C1, C11: a state handler that blocks, on a goroutine of the library,
// holds no lock of the client: Call and SetReconnect proceed, and Close
// returns. The goroutine left is the handler's, which the test holds; the
// supervisor and the connection's goroutines have ended. Once released, the
// handler is told of Closed, after the change it blocked in, and nothing
// is left.
func TestStateHandlerBlocks(t *testing.T) {
	noLeak(t)
	started, sessions := sessionsOf()
	_, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(), started)
	gate := make(chan struct{})
	blocked := make(chan struct{})
	log := newStates()
	var connected atomic.Int32
	handler := func(s ocpp.State, err error) {
		log.handler(s, err)
		if s == ocpp.Connected && connected.Add(1) == 2 {
			close(blocked)
			<-gate // the gated handler
		}
	}
	c := station(t, base+"BLOCK", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithStateHandler(handler),
		client.WithReconnect(client.Reconnect{WaitMinimum: time.Millisecond}))
	connect(t, c)
	if err := nextSession(t, sessions).Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-blocked:
	case <-time.After(bound):
		t.Fatal("the state handler was not told of the redial")
	}
	within(t, "Call while the state handler blocks", func() {
		ctx, cancel := context.WithTimeout(context.Background(), bound)
		defer cancel()
		if err := c.Call(ctx, "Heartbeat", json.RawMessage(`{}`), nil); err != nil {
			t.Errorf("Call: %v", err)
		}
	})
	within(t, "SetReconnect while the state handler blocks", func() { _ = c.SetReconnect(nil) })
	within(t, "Close while the state handler blocks", func() { _ = c.Close() })
	select {
	case <-c.Done():
	case <-time.After(bound):
		t.Fatal("Done not closed while the state handler blocks")
	}
	if c.State() != ocpp.Closed || c.Err() != ocpp.ErrClosed {
		t.Fatalf("after Close: %s, %v", c.State(), c.Err())
	}
	// Only the abandoned handler is left: no supervisor, no connection.
	if n := goroutinesIn("TestStateHandlerBlocks.func"); n != 1 {
		t.Fatalf("%d goroutines in the state handler, want 1", n)
	}
	for _, fn := range []string{"(*Client).supervise", "(*Endpoint).readLoop", "(*Endpoint).writeLoop", "(*Endpoint).runDispatcher"} {
		if n := goroutinesIn(fn); n != 0 {
			t.Fatalf("%d goroutines in %s after Close", n, fn)
		}
	}
	if got := log.String(); got != "[Connecting Connected Disconnected Connecting Connected]" {
		t.Fatalf("states while blocked %s", got)
	}
	close(gate)
	log.wait(t, "[Connecting Connected Disconnected Connecting Connected Closed]")
}

// C5: while the state handler does not return, the changes it is not yet
// told of are bounded: once they fill the queue, Connect fails at once
// with ErrBusy and dials nothing.
func TestStateHandlerBacklogIsBounded(t *testing.T) {
	noLeak(t)
	var dials atomic.Int32
	auth := server.AuthenticatorFunc(func(context.Context, server.ConnectRequest) error {
		dials.Add(1)
		return server.ErrUnauthorized
	})
	_, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithAuthenticator(auth))
	gate := make(chan struct{})
	blocked := make(chan struct{})
	var once sync.Once
	handler := func(s ocpp.State, err error) {
		if s == ocpp.Disconnected {
			once.Do(func() {
				close(blocked)
				<-gate
			})
		}
	}
	c := station(t, base+"BACKLOG", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithStateHandler(handler))
	first := make(chan error, 1)
	go func() { first <- c.Connect(context.Background()) }()
	select {
	case <-blocked:
	case <-time.After(bound):
		t.Fatal("the failed Connect was not reported")
	}
	var he *client.HandshakeError
	refused := 0
	for ; refused < 64; refused++ {
		var err error
		within(t, "Connect", func() { err = c.Connect(context.Background()) })
		if errors.Is(err, ocpp.ErrBusy) && errors.Is(err, ocpp.ErrConnectFailed) {
			break
		}
		if !errors.As(err, &he) || he.StatusCode != http.StatusUnauthorized {
			t.Fatalf("Connect %d: %v", refused, err)
		}
	}
	// Each refused Connect leaves two changes to report: Connecting and
	// Disconnected.
	if refused != 8 {
		t.Fatalf("%d Connects dialled before the backlog was full, want 8", refused)
	}
	n := dials.Load()
	if err := c.Connect(context.Background()); !errors.Is(err, ocpp.ErrBusy) {
		t.Fatalf("Connect with the backlog full: %v, want ErrBusy", err)
	}
	if dials.Load() != n {
		t.Fatal("a Connect refused for the backlog dialled")
	}
	close(gate)
	if err := <-first; !errors.As(err, &he) {
		t.Fatalf("the first Connect: %v", err)
	}
	within(t, "Close", func() { _ = c.Close() })
}

// C10: a state handler or a connection metric that calls runtime.Goexit
// ends only the goroutine it runs on. On the goroutine of Connect it ends
// that Connect, which is reported as failed; on a goroutine of the library
// the next changes are reported from another one. The client goes on, and
// Close returns.
func TestStateHandlerGoexit(t *testing.T) {
	t.Run("Connecting, on Connect", func(t *testing.T) {
		noLeak(t)
		_, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication())
		var exits atomic.Int32
		log := newStates()
		handler := func(s ocpp.State, err error) {
			log.handler(s, err)
			if s == ocpp.Connecting && exits.Add(1) == 1 {
				runtime.Goexit()
			}
		}
		c := station(t, base+"EXIT1", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithStateHandler(handler))
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			_ = c.Connect(context.Background())
			t.Error("Connect returned after its goroutine ended")
		}()
		<-ended
		log.wait(t, "[Connecting Disconnected]")
		if err := c.Err(); !errors.Is(err, ocpp.ErrConnectFailed) || !errors.Is(err, ocpp.ErrHandlerPanic) {
			t.Fatalf("Err %v", err)
		}
		within(t, "Connect", func() { connect(t, c) })
		within(t, "Close", func() { _ = c.Close() })
		log.wait(t, "[Connecting Disconnected Connecting Connected Closed]")
	})
	t.Run("Connected, after a redial", func(t *testing.T) {
		noLeak(t)
		started, sessions := sessionsOf()
		_, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(), started)
		var connected atomic.Int32
		log := newStates()
		handler := func(s ocpp.State, err error) {
			log.handler(s, err)
			if s == ocpp.Connected && connected.Add(1) == 2 {
				runtime.Goexit()
			}
		}
		c := station(t, base+"EXIT2", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithStateHandler(handler),
			client.WithReconnect(client.Reconnect{WaitMinimum: time.Millisecond}))
		connect(t, c)
		if err := nextSession(t, sessions).Close(); err != nil {
			t.Fatal(err)
		}
		log.wait(t, "[Connecting Connected Disconnected Connecting Connected]")
		// The next loss is reported from the goroutine that took over.
		if err := nextSession(t, sessions).Close(); err != nil {
			t.Fatal(err)
		}
		log.wait(t, "[Connecting Connected Disconnected Connecting Connected Disconnected Connecting Connected]")
		within(t, "Close", func() { _ = c.Close() })
		log.wait(t, "[Connecting Connected Disconnected Connecting Connected Disconnected Connecting Connected Closed]")
	})
	t.Run("Metrics.OnConnect, on Connect", func(t *testing.T) {
		noLeak(t)
		_, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication())
		log := newStates()
		m := &exitOnConnect{}
		c := station(t, base+"EXIT3", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithStateHandler(log.handler), client.WithMetrics(m))
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			_ = c.Connect(context.Background())
		}()
		<-ended
		log.wait(t, "[Connecting Connected]")
		if c.State() != ocpp.Connected {
			t.Fatalf("state %s", c.State())
		}
		within(t, "Call", func() {
			if err := c.Call(context.Background(), "Heartbeat", json.RawMessage(`{}`), nil); err != nil {
				t.Errorf("Call: %v", err)
			}
		})
		within(t, "Close", func() { _ = c.Close() })
		log.wait(t, "[Connecting Connected Closed]")
		if m.disconnects.Load() != 1 {
			t.Fatalf("%d OnDisconnect, want 1", m.disconnects.Load())
		}
	})
}

// exitOnConnect calls runtime.Goexit in OnConnect, and counts OnDisconnect.
type exitOnConnect struct {
	ocpp.NopMetrics
	disconnects atomic.Int32
}

func (*exitOnConnect) OnConnect(ocpp.ConnInfo) { runtime.Goexit() }

func (m *exitOnConnect) OnDisconnect(ocpp.ConnInfo, error) { m.disconnects.Add(1) }
