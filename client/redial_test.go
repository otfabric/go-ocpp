// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/internal/transport"
)

// closeOnAttempt closes the client when a reconnection attempt is
// reported, and returns once the client is closed: the supervisor then goes
// on with the client closed before it dials.
type closeOnAttempt struct {
	ocpp.NopMetrics
	c      *Client
	closed chan error
}

func (m *closeOnAttempt) OnReconnectAttempt(ocpp.ConnInfo, int) {
	go func() { m.closed <- m.c.Close() }()
	for {
		m.c.mu.Lock()
		closed := m.c.closed
		m.c.mu.Unlock()
		if closed {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

// A client closed after its backoff has run out but before it redials does
// not dial again, and its Close returns.
func TestClosedBeforeRedialDoesNotDial(t *testing.T) {
	var accepts atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accepts.Add(1)
		conn, err := transport.Accept(w, r, transport.AcceptOptions{Subprotocol: "ocpp1.6"})
		if err != nil {
			return
		}
		_ = conn.Close(transport.StatusGoingAway, "bye") // the connection ends at once
	}))
	defer ts.Close()
	c, err := New("ws"+strings.TrimPrefix(ts.URL, "http")+"/ocpp/CS1", WithVersions(ocpp.V16),
		WithInsecureTransport(), WithReconnect(Reconnect{WaitMinimum: time.Millisecond}))
	if err != nil {
		t.Fatal(err)
	}
	m := &closeOnAttempt{c: c, closed: make(chan error, 1)}
	c.o.metrics = m // synchronous on the supervisor, for this test only
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	select {
	case err := <-m.closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return")
	}
	select {
	case <-c.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("Done was not closed")
	}
	if n := accepts.Load(); n != 1 {
		t.Fatalf("%d connections, want 1: the client dialed after it was closed", n)
	}
}
