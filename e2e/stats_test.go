// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/client"
	"github.com/otfabric/go-ocpp/server"
)

// An authorizer that does not decide within the response timeout refuses
// the message: the CALL is answered with a CALLERROR, the decision is
// reported as timed out, and Stats counts it. While its abandoned decision
// still runs it holds the station's share of the decisions: the next
// message is refused at once without asking.
func TestAuthorizerDeadlineRefuses(t *testing.T) {
	g := newGate(t)
	var asked atomic.Int64
	a := ocpp.MessageAuthorizerFunc(func(ctx context.Context, r ocpp.MessageRequest) error {
		if r.Direction == ocpp.Incoming {
			asked.Add(1)
			g.block() // ignores ctx
		}
		return nil
	})
	outcomes := make(chan ocpp.DecisionOutcome, 8)
	srv, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
		server.WithMessageAuthorizer(a), server.WithResponseTimeout(200*time.Millisecond), server.WithMaxStations(8),
		server.WithDecisionObserver(func(d ocpp.Decision) {
			if d.Info.Action != "" {
				outcomes <- d.Outcome
			}
		}))
	t.Cleanup(g.open) // before the server shuts down
	c := station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16), client.WithResponseTimeout(5*time.Second))
	connect(t, c)
	start := time.Now()
	var ce *ocpp.CallError
	if err := c.Call(context.Background(), "Heartbeat", nil, nil); !errors.As(err, &ce) {
		t.Fatalf("Call: %v, want a CALLERROR", err)
	}
	if d := time.Since(start); d > isoBound {
		t.Fatalf("refused after %v", d)
	}
	if o := <-outcomes; o != ocpp.DecisionTimedOut {
		t.Fatalf("outcome %v, want timed out", o)
	}
	if st := srv.Stats(); st.DecisionsTimedOut != 1 || st.DecisionsRunning != 1 {
		t.Fatalf("Stats %+v", st)
	}
	// The share of one station (WithMaxStations 8: one) is taken.
	start = time.Now()
	if err := c.Call(context.Background(), "Heartbeat", nil, nil); !errors.As(err, &ce) {
		t.Fatalf("Call: %v, want a CALLERROR", err)
	}
	if d := time.Since(start); d > 150*time.Millisecond {
		t.Fatalf("refused after %v, want at once", d)
	}
	if o := <-outcomes; o != ocpp.DecisionTimedOut {
		t.Fatalf("outcome %v, want timed out", o)
	}
	if n := asked.Load(); n != 1 {
		t.Fatalf("the authorizer was asked %d times", n)
	}
	if st := srv.Stats(); st.DecisionsRefused != 1 {
		t.Fatalf("Stats %+v", st)
	}
	if ocpp.DecisionTimedOut.String() != "timed out" {
		t.Fatalf("String %q", ocpp.DecisionTimedOut.String())
	}
}

// The same on the client: the CSMS's CALL is refused when the authorizer
// does not decide in time, and the client counts it.
func TestClientAuthorizerDeadlineRefuses(t *testing.T) {
	g := newGate(t)
	a := ocpp.MessageAuthorizerFunc(func(ctx context.Context, r ocpp.MessageRequest) error {
		if r.Direction == ocpp.Incoming {
			g.block()
		}
		return nil
	})
	srv, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication())
	t.Cleanup(g.open) // before the server shuts down
	c := station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16), client.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)),
		client.WithMessageAuthorizer(a), client.WithResponseTimeout(200*time.Millisecond))
	connect(t, c)
	sess := waitStation(t, srv, "S1")
	var ce *ocpp.CallError
	if err := sess.Call(context.Background(), "Reset", nil, nil); !errors.As(err, &ce) {
		t.Fatalf("Call: %v, want a CALLERROR", err)
	}
	if st := c.Stats(); st.DecisionsTimedOut != 1 || st.DecisionsRunning != 1 {
		t.Fatalf("Stats %+v", st)
	}
	for range 16 {
		_ = sess.Call(context.Background(), "Reset", nil, nil)
	}
	if st := c.Stats(); st.DecisionsRunning > 16 || st.DecisionsRefused == 0 {
		t.Fatalf("Stats %+v", st)
	}
}

// AfterResponse reports false over the budget, and Stats counts it.
func TestMaxAfterResponse(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var added, refused atomic.Int64
	d := ocpp.DispatcherFunc(func(ctx context.Context, p ocpp.Peer, action string, _ json.RawMessage) (json.RawMessage, error) {
		if ocpp.AfterResponse(ctx, func() { <-release }) {
			added.Add(1)
		} else {
			refused.Add(1)
		}
		return json.RawMessage(`{}`), nil
	})
	srv, base := csms(t, nil, server.WithHandler(ocpp.V16, d), server.WithoutAuthentication(), server.WithMaxAfterResponse(16))
	c := station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16), client.WithHandler(ocpp.V16, d),
		client.WithMaxAfterResponse(3))
	connect(t, c)
	for range 5 {
		if err := c.Call(context.Background(), "StatusNotification", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	// The server: 16, two per station.
	if st := srv.Stats(); st.AfterResponseRunning != 2 || st.AfterResponseRefused != 3 {
		t.Fatalf("server Stats %+v", st)
	}
	sess := waitStation(t, srv, "S1")
	for range 5 {
		if err := sess.Call(context.Background(), "Reset", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if st := c.Stats(); st.AfterResponseRunning != 3 || st.AfterResponseRefused != 2 {
		t.Fatalf("client Stats %+v", st)
	}
	if added.Load() != 5 || refused.Load() != 5 {
		t.Fatalf("added %d refused %d", added.Load(), refused.Load())
	}
}

// A session whose handler still runs after it ended is counted as
// lingering, against WithMaxStations, until the handler returns.
func TestLingeringSessionCounts(t *testing.T) {
	gate, in := make(chan struct{}), make(chan struct{}, 1)
	d := ocpp.DispatcherFunc(func(ctx context.Context, p ocpp.Peer, action string, _ json.RawMessage) (json.RawMessage, error) {
		if action == "Slow" {
			in <- struct{}{}
			<-gate
		}
		return json.RawMessage(`{}`), nil
	})
	srv, base := csms(t, nil, server.WithHandler(ocpp.V16, d), server.WithoutAuthentication(), server.WithMaxStations(1))
	a := station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16))
	connect(t, a)
	go func() { _ = a.Call(context.Background(), "Slow", nil, nil) }()
	<-in
	_ = a.Close()
	eventually(t, "the session to linger", func() bool { st := srv.Stats(); return st.Sessions == 0 && st.Lingering == 1 })
	b := station(t, base+"S2", client.WithInsecureTransport(), client.WithVersions(ocpp.V16))
	var he *client.HandshakeError
	if err := b.Connect(context.Background()); !errors.As(err, &he) || he.StatusCode != 503 {
		t.Fatalf("Connect with a lingering session at the limit: %v, want HTTP 503", err)
	}
	close(gate)
	eventually(t, "the session to stop lingering", func() bool { return srv.Stats().Lingering == 0 })
	connect(t, b)
}

// A replaced session whose handler still runs lingers too.
func TestReplacedSessionLingers(t *testing.T) {
	gate, in := make(chan struct{}), make(chan struct{}, 1)
	d := ocpp.DispatcherFunc(func(ctx context.Context, p ocpp.Peer, action string, _ json.RawMessage) (json.RawMessage, error) {
		if action == "Slow" {
			in <- struct{}{}
			<-gate
		}
		return json.RawMessage(`{}`), nil
	})
	srv, base := csms(t, nil, server.WithHandler(ocpp.V16, d), server.WithoutAuthentication())
	a := station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16))
	connect(t, a)
	go func() { _ = a.Call(context.Background(), "Slow", nil, nil) }()
	<-in
	b := station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16))
	connect(t, b)
	eventually(t, "the replaced session to linger", func() bool { st := srv.Stats(); return st.Sessions == 1 && st.Lingering == 1 })
	close(gate)
	eventually(t, "the session to stop lingering", func() bool { return srv.Stats().Lingering == 0 })
}

// An observation callback that blocks makes the server drop and count
// what does not fit; once it returns, the gap is logged.
func TestObservationsDroppedAndAnnounced(t *testing.T) {
	release, in := make(chan struct{}), make(chan struct{}, 1)
	block := func(ocpp.ConnInfo, ocpp.Direction, []byte) {
		select {
		case in <- struct{}{}:
		default:
		}
		<-release
	}
	logs := &syncBuffer{}
	srv, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
		server.WithLogger(slog.New(slog.NewTextHandler(logs, nil))),
		server.WithFrameObserver(block))
	c := station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16), client.WithLogger(slog.New(slog.NewTextHandler(logs, nil))),
		client.WithFrameObserver(block))
	connect(t, c)
	for range 600 { // 1200 frames observed on each side: more than the queue holds
		if err := c.Call(context.Background(), "Heartbeat", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if srv.Stats().ObservationsDropped == 0 || c.Stats().ObservationsDropped == 0 {
		t.Fatalf("nothing dropped: server %+v, client %+v", srv.Stats(), c.Stats())
	}
	close(release)
	eventually(t, "the gap to be logged", func() bool { return strings.Count(logs.String(), "observations dropped") >= 2 })
}

// An observation callback that panics on the delivering goroutine is
// recovered and logged.
func TestObservationPanicLogged(t *testing.T) {
	logs := &syncBuffer{}
	_, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
		server.WithLogger(slog.New(slog.NewTextHandler(logs, nil))),
		server.WithDecisionObserver(func(ocpp.Decision) { panic("server observer") }),
		server.WithMessageAuthorizer(ocpp.MessageAuthorizerFunc(func(context.Context, ocpp.MessageRequest) error { return nil })))
	c := station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16), client.WithLogger(slog.New(slog.NewTextHandler(logs, nil))),
		client.WithDecisionObserver(func(ocpp.Decision) { panic("client observer") }),
		client.WithMessageAuthorizer(ocpp.MessageAuthorizerFunc(func(context.Context, ocpp.MessageRequest) error { return nil })))
	connect(t, c)
	if err := c.Call(context.Background(), "Heartbeat", nil, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "both panics to be logged", func() bool {
		out := logs.String()
		return strings.Contains(out, "server observer") && strings.Contains(out, "client observer")
	})
}

// Client.Done is closed only once a handler that ran when Close was
// called has returned, without a goroutine of the library waiting for it.
func TestClientDoneAfterAbandonedHandler(t *testing.T) {
	gate, in := make(chan struct{}), make(chan struct{}, 1)
	d := ocpp.DispatcherFunc(func(ctx context.Context, p ocpp.Peer, action string, _ json.RawMessage) (json.RawMessage, error) {
		in <- struct{}{}
		<-gate
		return json.RawMessage(`{}`), nil
	})
	srv, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication())
	c := station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16), client.WithHandler(ocpp.V16, d),
		client.WithReconnect(client.Reconnect{WaitMinimum: time.Hour}))
	connect(t, c)
	sess := waitStation(t, srv, "S1")
	go func() { _ = sess.Call(context.Background(), "Reset", nil, nil) }()
	<-in
	returnsWithin(t, "Client.Close", func() { _ = c.Close() })
	select {
	case <-c.Done():
		t.Fatal("Done closed while the handler runs")
	case <-time.After(50 * time.Millisecond):
	}
	close(gate)
	select {
	case <-c.Done():
	case <-time.After(isoBound):
		t.Fatal("Done not closed after the handler returned")
	}
}
