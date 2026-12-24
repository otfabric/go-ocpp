// SPDX-License-Identifier: MIT

package e2e

// The server's Authenticator runs within a budget (WithMaxStations) and a
// deadline (WithHandshakeTimeout): rows C1 and C5 of TESTING.md. Every wait
// is for an event, under a bound that only a defect reaches.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/client"
	"github.com/otfabric/go-ocpp/server"
)

// pipeCSMS serves a Server on a pipeListener until the test ends.
func pipeCSMS(t *testing.T, opts ...server.Option) *pipeListener {
	t.Helper()
	_, ln := pipeServer(t, opts...)
	return ln
}

// pipeServer is pipeCSMS that returns the server too.
func pipeServer(t *testing.T, opts ...server.Option) (*server.Server, *pipeListener) {
	t.Helper()
	srv, err := server.New(opts...)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ln := newPipeListener()
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
		if err := <-served; !errors.Is(err, ocpp.ErrClosed) {
			t.Errorf("Serve: %v", err)
		}
	})
	return srv, ln
}

// client returns an HTTP client whose connections reach l from ip.
func (l *pipeListener) client(ip string) *http.Client {
	return &http.Client{Transport: &http.Transport{DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			station, csms := net.Pipe()
			select {
			case l.conns <- fromConn{Conn: csms, remote: &net.TCPAddr{IP: net.ParseIP(ip), Port: 40000}}:
				return station, nil
			case <-l.done:
			case <-ctx.Done():
			}
			_, _ = station.Close(), csms.Close()
			return nil, net.ErrClosed
		}}}
}

// admissionBound is how long a refusal that must not wait for the
// Authenticator may take; only a defect reaches it.
const admissionBound = 10 * time.Second

// C5: while WithMaxStations requests wait for the Authenticator, the next
// one is refused with HTTP 503 at once, without asking it; an Authenticator
// that does not return when its context ends keeps its unit until it
// returns. A session
// admitted before keeps working, and once the Authenticator returns the
// next request is asked again.
func TestAuthenticatorBudget(t *testing.T) {
	noLeak(t)
	const limit = 3
	gate := make(chan struct{})
	entered := make(chan string, 16)
	var asked atomic.Int32
	obs := &observed{}
	auth := server.AuthenticatorFunc(func(ctx context.Context, r server.ConnectRequest) error {
		asked.Add(1)
		if r.StationID == "FIRST" || r.StationID == "AFTER" {
			return nil
		}
		<-ctx.Done() // the handshake timeout
		entered <- r.StationID
		<-gate // its unit stays taken until it returns
		return nil
	})
	// Each station from its own source: the budget, not one source's
	// share of it, is what refuses.
	ln := pipeCSMS(t, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithAuthenticator(auth),
		server.WithMaxStations(limit), server.WithHandshakeTimeout(200*time.Millisecond), server.WithMetrics(obs))
	from := func(id, ip string, opts ...client.Option) *client.Client {
		return station(t, "ws://csms/ocpp/"+id, append(opts, client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithHTTPClient(ln.client(ip)))...)
	}
	first := from("FIRST", "10.0.7.1")
	connect(t, first)

	waiting := make(chan error, limit)
	for i, id := range []string{"W1", "W2", "W3"} {
		c := from(id, fmt.Sprint("10.0.7.", 11+i), client.WithHandshakeTimeout(admissionBound))
		go func() { waiting <- connectErr(c, admissionBound) }()
	}
	for range limit {
		select {
		case <-entered:
		case <-time.After(admissionBound):
			t.Fatal("an authentication did not reach its deadline")
		}
	}

	// The budget is taken, past the deadline of each unit: refused at once,
	// the Authenticator not asked.
	n := asked.Load()
	next := from("NEXT", "10.0.7.14", client.WithHandshakeTimeout(admissionBound))
	start := time.Now()
	var he *client.HandshakeError
	if err := connectErr(next, admissionBound); !errors.As(err, &he) || he.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("Connect with the budget taken: %v, want HTTP 503", err)
	}
	if d := time.Since(start); d >= admissionBound {
		t.Fatalf("the refusal took %v", d)
	}
	if asked.Load() != n {
		t.Fatal("the Authenticator was asked with its budget taken")
	}
	// Only NEXT is over the limit. The refusals of W1-W3 at their deadline
	// are reported on their own goroutines and may come after it, so the
	// order is not asserted: exactly one ErrStationLimit is.
	eventually(t, "OnConnectFailed with ErrStationLimit", func() bool {
		n := 0
		for _, err := range obs.snapshot().failed {
			if errors.Is(err, server.ErrStationLimit) {
				n++
			}
		}
		return n == 1
	})

	// The admitted session is served meanwhile.
	ctx, cancel := context.WithTimeout(context.Background(), admissionBound)
	defer cancel()
	if err := first.Call(ctx, "Heartbeat", nil, nil); err != nil {
		t.Fatalf("Call on the admitted session: %v", err)
	}

	// Each decision returns after its deadline: it is late and refused
	// with HTTP 503, and the units are returned.
	close(gate)
	for range limit {
		if err := <-waiting; !errors.As(err, &he) || he.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("Connect of a late decision: %v, want HTTP 503", err)
		}
	}
	// Another source than FIRST's, whose share (one) its session holds.
	after := from("AFTER", "10.0.7.2")
	connect(t, after)
}

// C1: the Authenticator's context ends at WithHandshakeTimeout; an allow
// returned after it refuses with HTTP 503 and admits nothing.
func TestAuthenticatorDeadline(t *testing.T) {
	noLeak(t)
	const timeout = 200 * time.Millisecond
	type seen struct {
		deadline time.Time
		ok       bool
		started  time.Time
	}
	got := make(chan seen, 1)
	auth := server.AuthenticatorFunc(func(ctx context.Context, _ server.ConnectRequest) error {
		d, ok := ctx.Deadline()
		got <- seen{d, ok, time.Now()}
		<-ctx.Done()
		return nil // an allow after the deadline
	})
	srv, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithAuthenticator(auth),
		server.WithHandshakeTimeout(timeout))
	c := station(t, base+"LATE", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithHandshakeTimeout(admissionBound))
	errc := make(chan error, 1)
	go func() { errc <- connectErr(c, admissionBound) }()
	s := <-got
	if !s.ok || s.deadline.Sub(s.started) > timeout {
		t.Fatalf("the Authenticator's context has deadline %v (set %v), want at most %v after it started", s.deadline, s.ok, timeout)
	}
	var he *client.HandshakeError
	if err := <-errc; !errors.As(err, &he) || he.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("Connect: %v, want HTTP 503", err)
	}
	if len(srv.Stations()) != 0 {
		t.Fatal("a late decision admitted the station")
	}
}

// A station that connects after Shutdown began is refused with HTTP 503
// (ocpp.ErrClosed) before the Authenticator is asked: the application's own
// HTTP server may still pass requests to a server that is shutting down.
func TestAuthenticatorNotAskedAfterShutdown(t *testing.T) {
	noLeak(t)
	var asked atomic.Int32
	obs := &observed{}
	auth := server.AuthenticatorFunc(func(context.Context, server.ConnectRequest) error {
		asked.Add(1)
		return nil
	})
	srv, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithAuthenticator(auth), server.WithMetrics(obs))
	ctx, cancel := context.WithTimeout(context.Background(), admissionBound)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	c := station(t, base+"LATECOMER", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithHandshakeTimeout(admissionBound))
	var he *client.HandshakeError
	if err := connectErr(c, admissionBound); !errors.As(err, &he) || he.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("Connect after Shutdown: %v, want HTTP 503", err)
	}
	if n := asked.Load(); n != 0 {
		t.Fatalf("the Authenticator was asked %d times after Shutdown", n)
	}
	// Observations are delivered on the server's observation goroutine.
	eventually(t, "OnConnectFailed with ErrClosed", func() bool {
		failed := obs.snapshot().failed
		return len(failed) == 1 && errors.Is(failed[0], ocpp.ErrClosed)
	})
}
