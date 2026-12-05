// SPDX-License-Identifier: MIT

package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/internal/transport"
)

// heldHijack holds the WebSocket upgrade of a request until release is
// closed, so that a test can act between the admission checks and the
// end of the handshake.
type heldHijack struct {
	http.ResponseWriter
	entered chan struct{}
	release chan struct{}
}

func (h heldHijack) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	close(h.entered)
	<-h.release
	return h.ResponseWriter.(http.Hijacker).Hijack()
}

// A station whose handshake completes after Shutdown has begun is closed
// with 1001 and never registered: onConnect and OnDisconnect are not
// called, and Shutdown returns.
func TestHandshakeCompletedDuringShutdown(t *testing.T) {
	var connects, disconnects atomic.Int64
	m := &countMetrics{disconnects: &disconnects}
	echo := ocpp.DispatcherFunc(func(context.Context, ocpp.Peer, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	})
	srv, err := New(WithHandler(ocpp.V16, echo), WithoutAuthentication(), WithMetrics(m),
		WithSessionHandler(func(*Session) { connects.Add(1) }, nil))
	if err != nil {
		t.Fatal(err)
	}
	h := heldHijack{entered: make(chan struct{}), release: make(chan struct{})}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ResponseWriter = w
		srv.ServeHTTP(h, r)
	}))
	defer ts.Close()

	type dialed struct {
		conn transport.Conn
		err  error
	}
	dial := make(chan dialed, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, _, err := transport.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/ocpp/CS1", transport.DialOptions{Subprotocols: []string{"ocpp1.6"}})
		dial <- dialed{c, err}
	}()
	select {
	case <-h.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the handshake did not reach the upgrade")
	}
	shut := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		shut <- srv.Shutdown(ctx)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		srv.mu.Lock()
		closing := srv.closing
		srv.mu.Unlock()
		if closing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Shutdown did not begin")
		}
		time.Sleep(time.Millisecond)
	}
	close(h.release)

	d := <-dial
	if d.err != nil {
		t.Fatalf("Dial: %v", d.err)
	}
	defer func() { _ = d.conn.Close(transport.StatusNormal, "") }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, rerr := d.conn.ReadMessage(ctx)
	var ce *transport.CloseError
	if !errors.As(rerr, &ce) || ce.Code != transport.StatusGoingAway {
		t.Errorf("the station read %v, want a close with 1001", rerr)
	}
	select {
	case err := <-shut:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown did not return")
	}
	if n := connects.Load(); n != 0 {
		t.Errorf("onConnect ran %d times for a station closed by Shutdown before it was registered", n)
	}
	if n := disconnects.Load(); n != 0 {
		t.Errorf("OnDisconnect observed %d times for a station never connected", n)
	}
	if st := srv.Stats(); st.Sessions != 0 || st.Lingering != 0 {
		t.Errorf("Stats after Shutdown: %+v", st)
	}
}

type countMetrics struct {
	ocpp.NopMetrics
	disconnects *atomic.Int64
}

func (m *countMetrics) OnDisconnect(ocpp.ConnInfo, error) { m.disconnects.Add(1) }
