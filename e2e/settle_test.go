// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/client"
	"github.com/otfabric/go-ocpp/server"
)

// attemptCounter counts the reports of reconnection attempts; with a gate
// each report waits for it.
type attemptCounter struct {
	ocpp.NopMetrics
	n    atomic.Int64
	gate chan struct{}
}

func (m *attemptCounter) OnReconnectAttempt(ocpp.ConnInfo, int) {
	if m.gate != nil {
		<-m.gate
	}
	m.n.Add(1)
}

// firstOnlyListener hands its first connection to the server and closes
// every later one at once.
type firstOnlyListener struct {
	net.Listener
	first atomic.Bool
	later atomic.Int64
}

func (l *firstOnlyListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.first.CompareAndSwap(false, true) {
			return c, nil
		}
		l.later.Add(1)
		_ = c.Close()
	}
}

// redialing returns a client that redials every millisecond, each attempt
// refused, once it has made at least three, and the count of its dials:
// the first connected, every later one is a reconnection attempt.
func redialing(t *testing.T, m *attemptCounter) (*client.Client, *atomic.Int64) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fl := &firstOnlyListener{Listener: ln}
	srv, err := server.New(server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	go func() { defer close(served); _ = srv.Serve(fl) }()
	t.Cleanup(func() { _ = srv.Close(); <-served })
	dials := new(atomic.Int64)
	var d net.Dialer
	tr := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		return d.DialContext(ctx, network, addr)
	}}
	t.Cleanup(tr.CloseIdleConnections)
	c := station(t, "ws://"+ln.Addr().String()+"/ocpp/CS1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16),
		client.WithReconnect(client.Reconnect{WaitMinimum: time.Millisecond}), client.WithMetrics(m),
		client.WithHTTPClient(&http.Client{Transport: tr}))
	connect(t, c)
	eventually(t, "the session", func() bool { return len(srv.Stations()) == 1 })
	for _, sess := range srv.Stations() {
		_ = sess.Close()
	}
	eventually(t, "three refused attempts", func() bool { return dials.Load() >= 4 })
	return c, dials
}

// Close makes no reconnection attempt after it returns, and has delivered
// the reports of those made before: each attempt is reported before it
// dials, so the reports are the dials after the first, or one more when
// Close came between a report and its dial.
func TestCloseDeliversQueuedObservations(t *testing.T) {
	noLeak(t)
	m := &attemptCounter{}
	c, dials := redialing(t, m)
	_ = c.Close()
	reported := m.n.Load()
	<-c.Done() // the supervisor has returned, with its last dial
	made := dials.Load() - 1
	if reported < made || reported > made+1 {
		t.Fatalf("%d attempts reported when Close returned, %d made", reported, made)
	}
	if n := m.n.Load(); n != reported {
		t.Fatalf("%d attempts reported after Close returned, %d when it returned", n, reported)
	}
	if d := c.Stats().ObservationsDropped; d != 0 {
		t.Fatalf("%d observations dropped", d)
	}
}

// A metrics callback that blocks holds Close at most its bound for the
// observations: what is still queued then is dropped and counted, and
// nothing queued before Close is delivered after it but the callback that
// was running.
func TestCloseDropsObservationsPastItsBound(t *testing.T) {
	noLeak(t)
	m := &attemptCounter{gate: make(chan struct{})}
	c, dials := redialing(t, m)
	start := time.Now()
	_ = c.Close()
	if d := time.Since(start); d > isoBound {
		t.Fatalf("Close took %v with a metrics callback blocked", d)
	}
	st := c.Stats()
	dropped := st.ObservationsDropped
	if st.ObservationsAbandoned != 1 {
		t.Fatalf("%d observation callbacks abandoned, want the blocked one", st.ObservationsAbandoned)
	}
	<-c.Done()
	made := dials.Load() - 1
	close(m.gate)
	eventually(t, "the blocked callback to return", func() bool { return m.n.Load() == 1 })
	// Each attempt queued its report and, refused, a connect failure: all
	// but the report being delivered when Close began were dropped.
	if int64(dropped) < made-1 {
		t.Fatalf("%d observations dropped, %d attempts made", dropped, made)
	}
	if st := c.Stats(); st.ObservationsDropped != dropped || st.ObservationsAbandoned != 1 {
		t.Fatalf("after Close returned: %d dropped, %d abandoned; when it returned: %d, 1", st.ObservationsDropped, st.ObservationsAbandoned, dropped)
	}
}

// The server's Close does not wait for the observations: what is queued
// when it returns is dropped and counted, a callback that runs is counted
// as abandoned, and nothing queued before Close is delivered after it. The
// observations of what follows (a refusal) are delivered.
func TestServerCloseDropsQueuedObservations(t *testing.T) {
	noLeak(t)
	gate := make(chan struct{})
	var frames atomic.Int64
	entered := make(chan struct{})
	var once sync.Once
	observe := func(ocpp.ConnInfo, ocpp.Direction, []byte) {
		if frames.Add(1) == 1 {
			once.Do(func() { close(entered) })
			<-gate
		}
	}
	refused := make(chan error, 1)
	m := &refusalMetrics{refused: refused}
	srv, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
		server.WithFrameObserver(observe), server.WithMetrics(m))
	t.Cleanup(func() { closeOnce(gate) })
	c := station(t, base+"CS1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16))
	connect(t, c)
	for range 3 { // six frames: the first blocks the delivery, the others queue
		if err := c.Call(context.Background(), "Heartbeat", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	<-entered
	before := srv.Stats()
	_ = srv.Close()
	st := srv.Stats()
	if st.ObservationsAbandoned != 1 {
		t.Fatalf("%d observation callbacks abandoned by Close, want the blocked one", st.ObservationsAbandoned)
	}
	if st.ObservationsDropped < before.ObservationsDropped+5 {
		t.Fatalf("%d observations dropped by Close, want the five queued frames at least", st.ObservationsDropped-before.ObservationsDropped)
	}
	closeOnce(gate)
	// A refusal after Close is observed after the frames queued before it:
	// once it is, none of them was delivered.
	late := station(t, base+"LATE", client.WithInsecureTransport(), client.WithVersions(ocpp.V16))
	if err := connectErr(late, 5*time.Second); err == nil {
		t.Fatal("a station admitted after Close")
	}
	select {
	case err := <-refused:
		if !errors.Is(err, ocpp.ErrClosed) {
			t.Fatalf("refusal after Close: %v, want ErrClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the refusal after Close was not observed")
	}
	if n := frames.Load(); n != 1 {
		t.Fatalf("%d frames observed, want only the one that was running at Close", n)
	}
}

type refusalMetrics struct {
	ocpp.NopMetrics
	refused chan error
}

func (m *refusalMetrics) OnConnectFailed(_ ocpp.ConnInfo, err error) {
	select {
	case m.refused <- err:
	default:
	}
}

func closeOnce(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}
