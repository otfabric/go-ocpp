// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/client"
	"github.com/otfabric/go-ocpp/server"
)

// isoBound bounds what must not wait for application code.
const isoBound = 2 * time.Second

// returnsWithin fails the test when f does not return within isoBound.
func returnsWithin(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { f(); close(done) }()
	select {
	case <-done:
	case <-time.After(isoBound):
		t.Fatalf("%s did not return within %s", what, isoBound)
	}
}

// answerNextCall reads the next frame from c, a CALL, and answers it.
func answerNextCall(t *testing.T, c *websocket.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*isoBound)
	defer cancel()
	_, data, err := c.Read(ctx)
	if err != nil {
		return
	}
	var f []json.RawMessage
	if json.Unmarshal(data, &f) != nil || len(f) < 2 {
		return
	}
	_ = c.Write(ctx, websocket.MessageText, fmt.Appendf(nil, `[3,%s,{}]`, f[1]))
}

// gate blocks every call made through it until released, and tells the
// test of the first.
type gate struct {
	in      chan struct{}
	release chan struct{}
	once    sync.Once
}

// newGate returns a closed gate; the test opens it at its end
// (t.Cleanup(g.open), registered after the server's own cleanup, so that
// it runs first) or before.
func newGate(t *testing.T) *gate {
	t.Helper()
	return &gate{in: make(chan struct{}, 1), release: make(chan struct{})}
}

// open releases what the gate holds; it may be called more than once.
func (g *gate) open() { g.once.Do(func() { close(g.release) }) }

func (g *gate) block() {
	select {
	case g.in <- struct{}{}:
	default:
	}
	<-g.release
}

// gatedHandler is an slog.Handler whose Handle blocks at Warn and above.
type gatedHandler struct{ g *gate }

func (h gatedHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h gatedHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn {
		h.g.block()
	}
	return nil
}
func (h gatedHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h gatedHandler) WithGroup(string) slog.Handler      { return h }

// gatedWriter blocks a write that contains block until released.
type gatedWriter struct {
	block string
	g     *gate
}

func (w *gatedWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.block) {
		w.g.block()
	}
	return len(p), nil
}

// A frame observer that blocks on a station's frame holds up neither Close
// of that session nor the server.
func TestFrameObserverDoesNotHoldSessionClose(t *testing.T) {
	g := newGate(t)
	srv, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
		server.WithFrameObserver(func(_ ocpp.ConnInfo, dir ocpp.Direction, _ []byte) {
			if dir == ocpp.Incoming {
				g.block()
			}
		}))
	t.Cleanup(g.open) // before the server shuts down
	c := station(t, base+"S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16))
	connect(t, c)
	go func() { _ = c.Call(context.Background(), "Heartbeat", nil, nil) }()
	<-g.in
	sess := waitStation(t, srv, "S1")
	returnsWithin(t, "Session.Close", func() { _ = sess.Close() })
}

// A Metrics.OnProtocolError that blocks, called for a frame of the station,
// does not delay the response to the server's own CALL to that station.
func TestProtocolErrorMetricDoesNotDelayResponses(t *testing.T) {
	g := newGate(t)
	srv, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
		server.WithMetrics(protocolErrorGate{g: g}), server.WithResponseTimeout(isoBound))
	t.Cleanup(g.open) // before the server shuts down
	a := rawStation(t, base, "A", "ocpp1.6", false)
	sess := waitStation(t, srv, "A")
	ctx, cancel := context.WithTimeout(context.Background(), isoBound)
	defer cancel()
	if err := a.Write(ctx, websocket.MessageText, []byte(`[3,"nobody",{}]`)); err != nil {
		t.Fatal(err)
	}
	<-g.in
	go answerNextCall(t, a)
	if err := sess.Call(context.Background(), "Reset", nil, nil); err != nil {
		t.Fatalf("Call: %v, want the response the station sent at once", err)
	}
}

type protocolErrorGate struct {
	ocpp.NopMetrics
	g *gate
}

func (m protocolErrorGate) OnProtocolError(ocpp.ConnInfo, error) { m.g.block() }

// A log handler that blocks on the record of a malformed frame does not
// delay the response to the server's own CALL to that station.
func TestReaderLogDoesNotDelayResponses(t *testing.T) {
	g := newGate(t)
	srv, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
		server.WithLogger(slog.New(gatedHandler{g: g})), server.WithResponseTimeout(isoBound))
	t.Cleanup(g.open) // before the server shuts down
	a := rawStation(t, base, "A", "ocpp1.6", false)
	sess := waitStation(t, srv, "A")
	ctx, cancel := context.WithTimeout(context.Background(), isoBound)
	defer cancel()
	if err := a.Write(ctx, websocket.MessageText, []byte(`[4,"x"`)); err != nil {
		t.Fatal(err)
	}
	<-g.in
	go answerNextCall(t, a)
	if err := sess.Call(context.Background(), "Reset", nil, nil); err != nil {
		t.Fatalf("Call: %v, want the response the station sent at once", err)
	}
}

// A frame observer that blocks only on station A's frames does not stall
// station B or a new station.
func TestObserverBlockedForOneStationOnly(t *testing.T) {
	g := newGate(t)
	_, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
		server.WithFrameObserver(func(info ocpp.ConnInfo, dir ocpp.Direction, _ []byte) {
			if info.StationID == "A" && dir == ocpp.Incoming {
				g.block()
			}
		}))
	t.Cleanup(g.open) // before the server shuts down
	sa := station(t, base+"A", client.WithInsecureTransport(), client.WithVersions(ocpp.V16), client.WithResponseTimeout(time.Second))
	sb := station(t, base+"B", client.WithInsecureTransport(), client.WithVersions(ocpp.V16), client.WithResponseTimeout(time.Second))
	connect(t, sa)
	connect(t, sb)
	go func() { _ = sa.Call(context.Background(), "Heartbeat", nil, nil) }()
	<-g.in
	if err := sb.Call(context.Background(), "Heartbeat", nil, nil); err != nil {
		t.Fatalf("station B while A's observer blocks: %v", err)
	}
	sc := station(t, base+"C", client.WithInsecureTransport(), client.WithVersions(ocpp.V16), client.WithResponseTimeout(time.Second))
	connect(t, sc)
	if err := sc.Call(context.Background(), "Heartbeat", nil, nil); err != nil {
		t.Fatalf("a new station while A's observer blocks: %v", err)
	}
}

// One frame observer for the server feeds a bounded sink whose consumer
// is stuck. Station A's traffic alone fills it; station B's calls are
// answered all the same.
func TestSharedSinkFilledByOneStationStallsAnother(t *testing.T) {
	sink := make(chan []byte, 8)
	release := make(chan struct{})
	_, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
		server.WithFrameObserver(func(_ ocpp.ConnInfo, _ ocpp.Direction, f []byte) {
			select {
			case sink <- f:
			case <-release:
			}
		}))
	t.Cleanup(func() { close(release) })
	sa := station(t, base+"A", client.WithInsecureTransport(), client.WithVersions(ocpp.V16), client.WithResponseTimeout(time.Second))
	sb := station(t, base+"B", client.WithInsecureTransport(), client.WithVersions(ocpp.V16), client.WithResponseTimeout(time.Second))
	connect(t, sa)
	connect(t, sb)
	for range 4 { // 4 CALLs: 8 frames observed on the server
		if err := sa.Call(context.Background(), "Heartbeat", nil, nil); err != nil {
			t.Fatalf("A: %v", err)
		}
	}
	if err := sb.Call(context.Background(), "Heartbeat", nil, nil); err != nil {
		t.Fatalf("station B after A filled the shared observer sink: %v", err)
	}
}

// One slog.TextHandler for the server, whose writer blocks on the record
// of station A's malformed frame. Station B's calls are answered, a new
// station C connects and its onConnect runs, and B's end is reported.
func TestSharedSlogHandlerBlockedByOneStation(t *testing.T) {
	g := newGate(t)
	w := &gatedWriter{block: "malformed", g: g}
	connected := make(chan string, 4)
	disconnected := make(chan string, 4)
	_, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
		server.WithLogger(slog.New(slog.NewTextHandler(w, nil))),
		server.WithSessionHandler(func(s *server.Session) { connected <- s.ID() }, func(s *server.Session, _ error) { disconnected <- s.ID() }))
	t.Cleanup(g.open) // before the server shuts down
	sb := station(t, base+"B", client.WithInsecureTransport(), client.WithVersions(ocpp.V16))
	connect(t, sb)
	<-connected
	a := rawStation(t, base, "A", "ocpp1.6", false)
	<-connected
	ctx, cancel := context.WithTimeout(context.Background(), isoBound)
	defer cancel()
	if err := a.Write(ctx, websocket.MessageText, []byte(`[3,"x"`)); err != nil {
		t.Fatal(err)
	}
	<-g.in // the record of A's malformed frame blocks in the shared handler
	if err := sb.Call(context.Background(), "Heartbeat", nil, nil); err != nil {
		t.Fatalf("B's call: %v", err)
	}
	sc := station(t, base+"C", client.WithInsecureTransport(), client.WithVersions(ocpp.V16))
	connect(t, sc)
	select {
	case <-connected:
	case <-time.After(isoBound):
		t.Error("station C's onConnect did not run while A's log record blocks the shared handler")
	}
	_ = sb.Close()
	select {
	case <-disconnected:
	case <-time.After(isoBound):
		t.Error("station B's end was not reported while A's log record blocks the shared handler")
	}
}

// sinkMetrics sends every connection fact to one bounded sink, as an
// exporter does; the sink's consumer is stuck.
type sinkMetrics struct {
	ocpp.NopMetrics
	sink    chan string
	release chan struct{}
}

func (m *sinkMetrics) put(s string) {
	select {
	case m.sink <- s:
	case <-m.release:
	}
}

func (m *sinkMetrics) OnConnect(i ocpp.ConnInfo)             { m.put("connect " + i.StationID) }
func (m *sinkMetrics) OnDisconnect(i ocpp.ConnInfo, _ error) { m.put("disconnect " + i.StationID) }
func (m *sinkMetrics) OnCallHandled(i ocpp.ConnInfo, a string, _ time.Duration, _ error) {
	m.put("handled " + i.StationID + " " + a)
}

// With one Metrics and frame observer for the server feeding a sink that
// station A's traffic has filled, station B's end is still reported to
// onDisconnect, B is no longer registered, and B connects again.
func TestEndReportedWhileSharedSinkBlocked(t *testing.T) {
	m := &sinkMetrics{sink: make(chan string, 4), release: make(chan struct{})}
	disconnected := make(chan string, 4)
	srv, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
		server.WithReplacePolicy(server.RejectNew), server.WithMetrics(m),
		server.WithFrameObserver(func(i ocpp.ConnInfo, _ ocpp.Direction, _ []byte) { m.put("frame " + i.StationID) }),
		server.WithSessionHandler(nil, func(s *server.Session, _ error) { disconnected <- s.ID() }))
	t.Cleanup(func() { close(m.release) }) // before the server shuts down
	sb := station(t, base+"B", client.WithInsecureTransport(), client.WithVersions(ocpp.V16), client.WithResponseTimeout(time.Second))
	connect(t, sb)
	sa := station(t, base+"A", client.WithInsecureTransport(), client.WithVersions(ocpp.V16), client.WithResponseTimeout(time.Second))
	connect(t, sa)
	go func() { // A's traffic fills the sink
		for range 4 {
			_ = sa.Call(context.Background(), "Heartbeat", nil, nil)
		}
	}()
	eventually(t, "A's traffic to fill the sink", func() bool { return len(m.sink) == cap(m.sink) })
	_ = sb.Close()
	select {
	case id := <-disconnected:
		if id != "B" {
			t.Fatalf("onDisconnect for %s", id)
		}
	case <-time.After(isoBound):
		t.Fatal("station B's end was not reported while the shared sink is full")
	}
	if _, ok := srv.Station("B"); ok {
		t.Fatal("station B is still registered after its end was reported")
	}
	again := station(t, base+"B", client.WithInsecureTransport(), client.WithVersions(ocpp.V16), client.WithHandshakeTimeout(isoBound))
	if err := again.Connect(context.Background()); err != nil {
		t.Fatalf("station B connects again: %v", err)
	}
}

// blockedFailures blocks every OnConnectFailed, counting those blocked.
type blockedFailures struct {
	ocpp.NopMetrics
	release chan struct{}
	blocked atomic.Int64
}

func (m *blockedFailures) OnConnectFailed(ocpp.ConnInfo, error) {
	m.blocked.Add(1)
	<-m.release
}

// blockedBeyond waits until more than n reports block, or isoBound passes,
// and returns how many block.
func (m *blockedFailures) blockedBeyond(n int64) int64 {
	deadline := time.Now().Add(isoBound)
	for m.blocked.Load() <= n && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	return m.blocked.Load()
}

// Failed TLS handshakes from one source are reported without holding a
// goroutine each: with a Metrics that blocks, at most the delivery of
// observations waits.
func TestFailedHandshakeReportsBounded(t *testing.T) {
	p := newPKI(t)
	m := &blockedFailures{release: make(chan struct{})}
	_, ln, _ := serveTLS(t, newSlowCerts(t, p).config(), m, server.WithMaxStations(8), server.WithHandshakeTimeout(time.Hour))
	t.Cleanup(func() { close(m.release) })
	const n = 40
	for i := range n {
		c := ln.dial(t, "10.9.0.1")
		_ = c.Close() // no ClientHello: the handshake fails at once
		// The source's share of the handshakes is one: the next is admitted
		// once this one has ended, so wait (briefly) for its report.
		deadline := time.Now().Add(250 * time.Millisecond)
		for m.blocked.Load() <= int64(i) && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
	}
	if got := m.blocked.Load(); got > 8 {
		t.Fatalf("%d goroutines blocked reporting failed handshakes from one source; WithMaxStations 8", got)
	}
}

// Refused HTTP requests are reported without holding their goroutine:
// with a Metrics that blocks, at most the delivery of observations waits.
func TestRefusalReportsBounded(t *testing.T) {
	m := &blockedFailures{release: make(chan struct{})}
	_, base := csms(t, nil, server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
		server.WithMaxStations(8), server.WithMetrics(m))
	t.Cleanup(func() { close(m.release) })
	host := strings.TrimSuffix(strings.TrimPrefix(base, "ws://"), "/ocpp/")
	const n = 40
	for range n {
		c, err := net.Dial("tcp", host)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		// No station identity: refused with 404.
		_, _ = fmt.Fprintf(c, "GET /ocpp/ HTTP/1.1\r\nHost: %s\r\n\r\n", host)
	}
	if got := m.blockedBeyond(8); got > 8 {
		t.Fatalf("%d request goroutines blocked reporting refusals; WithMaxStations 8", got)
	}
}

// tempErr is a temporary accept error, as EMFILE is to net/http.
type tempErr struct{}

func (tempErr) Error() string   { return "too many open files" }
func (tempErr) Timeout() bool   { return false }
func (tempErr) Temporary() bool { return true }

// flakyListener turns the connection it accepts while fail is set into a
// temporary accept error.
type flakyListener struct {
	net.Listener
	fail atomic.Bool
}

func (l *flakyListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil && l.fail.CompareAndSwap(true, false) {
		_ = c.Close()
		return nil, tempErr{}
	}
	return c, err
}

// serveFlaky serves srv on a flakyListener and returns it.
func serveFlaky(t *testing.T, srv *server.Server) *flakyListener {
	t.Helper()
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := &flakyListener{Listener: raw}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln
}

// A temporary accept error is logged off the accept loop: a log handler
// that blocks does not stop accepting.
func TestAcceptErrorLogDoesNotStopAccepting(t *testing.T) {
	g := newGate(t)
	srv, err := server.New(server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
		server.WithLogger(slog.New(gatedHandler{g: g})))
	if err != nil {
		t.Fatal(err)
	}
	ln := serveFlaky(t, srv)
	t.Cleanup(g.open) // before the server shuts down
	ln.fail.Store(true)
	if c, err := net.Dial("tcp", ln.Addr().String()); err == nil {
		_ = c.Close()
	}
	<-g.in
	c := station(t, "ws://"+ln.Addr().String()+"/S1", client.WithInsecureTransport(), client.WithVersions(ocpp.V16),
		client.WithHandshakeTimeout(isoBound))
	if err := c.Connect(context.Background()); err != nil {
		t.Fatalf("Connect while the accept error is being logged: %v", err)
	}
}

// One slog.TextHandler for the server, whose writer blocks on the record
// of station A's malformed frame: a temporary accept error, logged through
// the same handler, does not stop the server from accepting station C.
func TestOneStationsLogDoesNotStopAccepting(t *testing.T) {
	g := newGate(t)
	w := &gatedWriter{block: "malformed", g: g}
	srv, err := server.New(server.WithHandler(ocpp.V16, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication(),
		server.WithLogger(slog.New(slog.NewTextHandler(w, nil))))
	if err != nil {
		t.Fatal(err)
	}
	ln := serveFlaky(t, srv)
	t.Cleanup(g.open) // before the server shuts down
	a := rawStation(t, "ws://"+ln.Addr().String()+"/", "A", "ocpp1.6", false)
	ctx, cancel := context.WithTimeout(context.Background(), isoBound)
	defer cancel()
	if err := a.Write(ctx, websocket.MessageText, []byte(`[3,"x"`)); err != nil {
		t.Fatal(err)
	}
	<-g.in // the record of A's malformed frame blocks in the shared handler
	ln.fail.Store(true)
	if c, err := net.Dial("tcp", ln.Addr().String()); err == nil {
		_ = c.Close()
	}
	c := station(t, "ws://"+ln.Addr().String()+"/C", client.WithInsecureTransport(), client.WithVersions(ocpp.V16),
		client.WithHandshakeTimeout(isoBound))
	if err := c.Connect(context.Background()); err != nil {
		t.Fatalf("Connect while one station's log record blocks the shared handler: %v", err)
	}
}
