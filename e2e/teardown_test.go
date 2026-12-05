// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/client"
	"github.com/otfabric/go-ocpp/server"
)

// reconnects fails the test unless c connects within isoBound.
func reconnects(t *testing.T, c *client.Client) {
	t.Helper()
	var err error
	deadline := time.Now().Add(isoBound)
	for time.Now().Before(deadline) {
		if err = c.Connect(context.Background()); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("reconnect after the station left: %v", err)
}

// A handler that ignores its context does not keep its ended session
// registered: under RejectNew the station connects again.
func TestBlockedHandlerDoesNotKeepSessionRegistered(t *testing.T) {
	g := newGate(t)
	d := ocpp.DispatcherFunc(func(ctx context.Context, p ocpp.Peer, action string, _ json.RawMessage) (json.RawMessage, error) {
		if action == "Slow" {
			g.block() // ignores ctx
		}
		return json.RawMessage(`{}`), nil
	})
	_, base := csms(t, nil, server.WithHandler(ocpp.V16, d), server.WithoutAuthentication(), server.WithReplacePolicy(server.RejectNew))
	t.Cleanup(g.open) // before the server shuts down
	a := station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16))
	connect(t, a)
	go func() { _ = a.Call(context.Background(), "Slow", nil, nil) }()
	<-g.in
	_ = a.Close() // the station leaves
	reconnects(t, station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16)))
}

// An onConnect that blocks does not keep its ended session registered.
func TestBlockedOnConnectDoesNotKeepSessionRegistered(t *testing.T) {
	g := newGate(t)
	var first atomic.Bool
	_, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
		server.WithReplacePolicy(server.RejectNew),
		server.WithSessionHandler(func(*server.Session) {
			if first.CompareAndSwap(false, true) {
				g.block()
			}
		}, nil))
	t.Cleanup(g.open) // before the server shuts down
	a := station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16))
	connect(t, a)
	<-g.in
	_ = a.Close()
	reconnects(t, station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16)))
}

// goroutineIDs returns the IDs of the running goroutines whose stack
// contains a function of the library's server or internal packages, and
// none of this package's tests.
func goroutineIDs() map[string]string {
	buf := make([]byte, 4<<20)
	buf = buf[:runtime.Stack(buf, true)]
	head := regexp.MustCompile(`^goroutine (\d+) `)
	ids := map[string]string{}
	for _, g := range strings.Split(string(buf), "\n\n") {
		m := head.FindStringSubmatch(g)
		if m == nil || strings.Contains(g, "e2e.") {
			continue
		}
		if strings.Contains(g, "otfabric/go-ocpp/server.") || strings.Contains(g, "otfabric/go-ocpp/internal/") {
			ids[m[1]] = g
		}
	}
	return ids
}

// After Shutdown returns at its bound with a handler that ignores its
// context, only that handler's goroutine remains: no goroutine of the
// library waits for it (C11).
func TestShutdownLeavesOnlyTheAbandonedHandler(t *testing.T) {
	before := goroutineIDs()
	g := newGate(t)
	d := ocpp.DispatcherFunc(func(ctx context.Context, p ocpp.Peer, action string, _ json.RawMessage) (json.RawMessage, error) {
		if action == "Slow" {
			g.block()
		}
		return json.RawMessage(`{}`), nil
	})
	srv, base := csms(t, nil, server.WithHandler(ocpp.V16, d), server.WithoutAuthentication())
	t.Cleanup(g.open) // before the server shuts down
	c := station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16))
	connect(t, c)
	go func() { _ = c.Call(context.Background(), "Slow", nil, nil) }()
	<-g.in
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_ = srv.Shutdown(ctx)
	var left []string
	deadline := time.Now().Add(isoBound)
	for {
		left = left[:0]
		for id, stack := range goroutineIDs() {
			if _, ok := before[id]; !ok {
				left = append(left, stack)
			}
		}
		if len(left) == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(left) > 0 {
		t.Fatalf("goroutines of the library left waiting after Shutdown:\n%s", strings.Join(left, "\n\n"))
	}
}

// Shutdown called from onDisconnect returns, and so does another Shutdown.
func TestShutdownFromOnDisconnectReturns(t *testing.T) {
	res := make(chan error, 2)
	var srv *server.Server
	srv, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
		server.WithSessionHandler(nil, func(*server.Session, error) {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 3*isoBound)
				defer cancel()
				res <- srv.Shutdown(ctx)
			}()
			res <- srv.Shutdown(context.Background())
		}))
	c := station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16))
	connect(t, c)
	_ = c.Close()
	for range 2 {
		select {
		case err := <-res:
			if err != nil {
				t.Fatalf("Shutdown: %v", err)
			}
		case <-time.After(3 * isoBound):
			t.Fatal("a Shutdown did not return")
		}
	}
}

type blockedReconnect struct {
	ocpp.NopMetrics
	g *gate
}

func (m blockedReconnect) OnReconnectAttempt(ocpp.ConnInfo, int) { m.g.block() }

// A Metrics callback of the client's redial does not hold Client.Close.
func TestReconnectMetricDoesNotHoldClientClose(t *testing.T) {
	g := newGate(t)
	srv, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication())
	t.Cleanup(g.open) // before the server shuts down
	c := station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16), client.WithMetrics(blockedReconnect{g: g}),
		client.WithReconnect(client.Reconnect{WaitMinimum: time.Millisecond}))
	connect(t, c)
	_ = waitStation(t, srv, "S1").Close() // the CSMS drops the station
	<-g.in
	returnsWithin(t, "Client.Close", func() { _ = c.Close() })
}

// A state handler that blocks on Closed does not hold Client.Close.
func TestStateHandlerDoesNotHoldClientClose(t *testing.T) {
	g := newGate(t)
	_, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication())
	t.Cleanup(g.open) // before the server shuts down
	c := station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16),
		client.WithStateHandler(func(s ocpp.State, _ error) {
			if s == ocpp.Closed {
				g.block()
			}
		}))
	connect(t, c)
	returnsWithin(t, "Client.Close", func() { _ = c.Close() })
	<-g.in // Closed is reported all the same
}

// blockingTransport delegates its first round trip and blocks every later
// one, ignoring the request's context.
type blockingTransport struct {
	n atomic.Int64
	g *gate
}

func (b *blockingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if b.n.Add(1) == 1 {
		return http.DefaultTransport.RoundTrip(r)
	}
	b.g.block()
	return nil, errors.New("released")
}

// Client.Close does not wait for a redial whose transport ignores its
// context.
func TestClientCloseDoesNotWaitForDial(t *testing.T) {
	tr := &blockingTransport{g: newGate(t)}
	srv, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication())
	t.Cleanup(tr.g.open) // before the server shuts down
	c := station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16),
		client.WithHTTPClient(&http.Client{Transport: tr}), client.WithReconnect(client.Reconnect{WaitMinimum: time.Millisecond}))
	connect(t, c)
	_ = waitStation(t, srv, "S1").Close()
	<-tr.g.in
	returnsWithin(t, "Client.Close", func() { _ = c.Close() })
}

// afterResponseFlood has station S1 send n CALLs, each of whose handlers
// registers an AfterResponse function that blocks, and returns how many
// of them run at once.
func afterResponseFlood(t *testing.T, n int, running *atomic.Int64, release <-chan struct{}) int64 {
	t.Helper()
	d := ocpp.DispatcherFunc(func(ctx context.Context, p ocpp.Peer, action string, _ json.RawMessage) (json.RawMessage, error) {
		ocpp.AfterResponse(ctx, func() { running.Add(1); <-release; running.Add(-1) })
		return json.RawMessage(`{}`), nil
	})
	_, base := csms(t, nil, server.WithHandler(ocpp.V16, d), server.WithoutAuthentication())
	c := station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16))
	connect(t, c)
	for range n {
		if err := c.Call(context.Background(), "StatusNotification", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(isoBound / 4)
	return running.Load()
}

// The AfterResponse functions of one station's CALLs are bounded on the
// server: an eighth of the server's budget per station.
func TestServerAfterResponseBounded(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var running atomic.Int64
	if got := afterResponseFlood(t, 300, &running, release); got > 1024/8 {
		t.Fatalf("%d AfterResponse functions of one station run at once", got)
	}
}

// The AfterResponse functions of the CSMS's CALLs are bounded on the
// client.
func TestClientAfterResponseBounded(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var running atomic.Int64
	d := ocpp.DispatcherFunc(func(ctx context.Context, p ocpp.Peer, action string, _ json.RawMessage) (json.RawMessage, error) {
		ocpp.AfterResponse(ctx, func() { running.Add(1); <-release; running.Add(-1) })
		return json.RawMessage(`{}`), nil
	})
	srv, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication())
	c := station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16), client.WithHandler(ocpp.V16, d))
	connect(t, c)
	sess := waitStation(t, srv, "S1")
	for range 200 {
		if err := sess.Call(context.Background(), "Reset", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(isoBound / 4)
	if got := running.Load(); got > 64 {
		t.Fatalf("%d AfterResponse functions run at once on the client", got)
	}
}

// The message authorizer decides incoming messages with a deadline.
func TestIncomingAuthorizerHasDeadline(t *testing.T) {
	got := make(chan bool, 1)
	a := ocpp.MessageAuthorizerFunc(func(ctx context.Context, r ocpp.MessageRequest) error {
		if r.Direction == ocpp.Incoming {
			_, ok := ctx.Deadline()
			select {
			case got <- ok:
			default:
			}
		}
		return nil
	})
	_, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
		server.WithMessageAuthorizer(a))
	c := station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16))
	connect(t, c)
	if err := c.Call(context.Background(), "Heartbeat", nil, nil); err != nil {
		t.Fatal(err)
	}
	if !<-got {
		t.Fatal("the incoming message authorizer's context has no deadline")
	}
}

// An authorizer blocked for station A stalls only A's messages; B's are
// decided and handled. A's message is never handled without a decision:
// when A's session ends while the decision is pending, a late allow
// refuses (DecisionEnded) and the handler does not run.
func TestAuthorizerStallIsPerStationAndFailsClosed(t *testing.T) {
	gate, in := make(chan struct{}), make(chan struct{}, 1)
	var handledA atomic.Int64
	outcomes := make(chan ocpp.DecisionOutcome, 16)
	a := ocpp.MessageAuthorizerFunc(func(ctx context.Context, r ocpp.MessageRequest) error {
		if r.Direction == ocpp.Incoming && r.Peer.ID() == "A" {
			in <- struct{}{}
			<-gate // ignores ctx
		}
		return nil // allow
	})
	d := ocpp.DispatcherFunc(func(ctx context.Context, p ocpp.Peer, action string, _ json.RawMessage) (json.RawMessage, error) {
		if p.ID() == "A" {
			handledA.Add(1)
		}
		return json.RawMessage(`{}`), nil
	})
	srv, base := csms(t, nil, server.WithHandler(ocpp.V16, d), server.WithoutAuthentication(), server.WithMessageAuthorizer(a),
		server.WithDecisionObserver(func(dc ocpp.Decision) {
			if dc.Info.StationID == "A" {
				outcomes <- dc.Outcome
			}
		}))
	sa := station(t, base+"A", client.WithInsecureTransport(), client.WithVersions(ocpp.V16), client.WithResponseTimeout(time.Second))
	sb := station(t, base+"B", client.WithInsecureTransport(), client.WithVersions(ocpp.V16))
	connect(t, sa)
	connect(t, sb)
	go func() { _ = sa.Call(context.Background(), "Heartbeat", nil, nil) }()
	<-in
	for range 5 {
		if err := sb.Call(context.Background(), "Heartbeat", nil, nil); err != nil {
			t.Fatalf("station B while A's authorizer blocks: %v", err)
		}
	}
	sess := waitStation(t, srv, "A")
	go func() { _ = sess.Close() }() // A's session ends while the decision is pending
	eventually(t, "A's session to begin closing", func() bool { return sess.Err() != nil })
	close(gate) // the authorizer now allows: too late
	select {
	case o := <-outcomes:
		if o != ocpp.DecisionEnded {
			t.Fatalf("A's decision: outcome %v, want ended (refused)", o)
		}
	case <-time.After(isoBound):
		t.Fatal("no decision reported for A")
	}
	<-sess.Done()
	if n := handledA.Load(); n != 0 {
		t.Fatalf("A's handler ran %d times without a valid decision", n)
	}
}

// Shutdown waits for the connections, not for onDisconnect: it returns
// while every onDisconnect is held, the sessions counted as lingering, and
// each onDisconnect still runs once, after which none lingers.
func TestShutdownReturnsBeforeOnDisconnect(t *testing.T) {
	noLeak(t)
	const stations = 3
	gate := make(chan struct{})
	var entered, ended atomic.Int64
	srv, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
		server.WithSessionHandler(nil, func(*server.Session, error) { entered.Add(1); <-gate; ended.Add(1) }))
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	})
	for i := range stations {
		id := fmt.Sprintf("SDH%d", i)
		connect(t, station(t, base+id, client.WithInsecureTransport(), client.WithVersions(ocpp.V201)))
		waitStation(t, srv, id)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown with every onDisconnect held: %v", err)
	}
	eventually(t, "every onDisconnect to start", func() bool { return entered.Load() == stations })
	if st := srv.Stats(); ended.Load() != 0 || st.Lingering != stations {
		t.Fatalf("after Shutdown: %d onDisconnect returned, %d lingering; want 0 and %d", ended.Load(), st.Lingering, stations)
	}
	close(gate)
	eventually(t, "no session to linger", func() bool { return srv.Stats().Lingering == 0 })
	if n := ended.Load(); n != stations {
		t.Fatalf("onDisconnect ran %d times, want %d", n, stations)
	}
}
