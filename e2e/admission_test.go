// SPDX-License-Identifier: MIT

package e2e

// The server's Authenticator runs within a budget (WithMaxStations) and a
// deadline (WithHandshakeTimeout): rows C1 and C5 of TESTING.md. Every wait
// is for an event, under a bound that only a defect reaches.

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/client"
	"github.com/otfabric/go-ocpp/server"
)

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
	_, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithAuthenticator(auth),
		server.WithMaxStations(limit), server.WithHandshakeTimeout(200*time.Millisecond), server.WithMetrics(obs))
	first := station(t, base+"FIRST", client.WithInsecureTransport(), client.WithVersions(ocpp.V201))
	connect(t, first)

	waiting := make(chan error, limit)
	for _, id := range []string{"W1", "W2", "W3"} {
		c := station(t, base+id, client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithHandshakeTimeout(admissionBound))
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
	next := station(t, base+"NEXT", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithHandshakeTimeout(admissionBound))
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
	failed := obs.snapshot().failed
	if len(failed) == 0 || !errors.Is(failed[len(failed)-1], server.ErrStationLimit) {
		t.Fatalf("OnConnectFailed %v, want ErrStationLimit", failed)
	}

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
	after := station(t, base+"AFTER", client.WithInsecureTransport(), client.WithVersions(ocpp.V201))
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
