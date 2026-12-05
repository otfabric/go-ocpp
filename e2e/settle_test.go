// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"net"
	"net/http"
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
	dropped := c.Stats().ObservationsDropped
	<-c.Done()
	made := dials.Load() - 1
	close(m.gate)
	eventually(t, "the blocked callback to return", func() bool { return m.n.Load() == 1 })
	// Each attempt queued its report and, refused, a connect failure: all
	// but the report being delivered when Close began were dropped.
	if int64(dropped) < made-1 {
		t.Fatalf("%d observations dropped, %d attempts made", dropped, made)
	}
	if d := c.Stats().ObservationsDropped; d != dropped {
		t.Fatalf("%d observations dropped after Close returned, %d when it returned", d, dropped)
	}
}
