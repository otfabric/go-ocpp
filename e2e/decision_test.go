// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/client"
	"github.com/otfabric/go-ocpp/ocpp16"
	"github.com/otfabric/go-ocpp/ocpp201"
	"github.com/otfabric/go-ocpp/ocpp21"
	"github.com/otfabric/go-ocpp/server"
)

// The decision points (SEC-R02 of otfabric/engineering policy 1.7) and the
// facts about them (OBS-R02), end to end: this module's client against
// this module's server.

// observed records decisions and connection facts.
type observed struct {
	ocpp.NopMetrics
	mu         sync.Mutex
	decisions  []ocpp.Decision
	failed     []error
	failedInfo []ocpp.ConnInfo
	connects   []ocpp.ConnInfo
	disconnect []ocpp.ConnInfo
	handled    []error
}

func (o *observed) decide(d ocpp.Decision) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.decisions = append(o.decisions, d)
}

func (o *observed) OnConnect(info ocpp.ConnInfo) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.connects = append(o.connects, info)
}

func (o *observed) OnConnectFailed(info ocpp.ConnInfo, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.failed = append(o.failed, err)
	o.failedInfo = append(o.failedInfo, info)
}

func (o *observed) OnDisconnect(info ocpp.ConnInfo, _ error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.disconnect = append(o.disconnect, info)
}

func (o *observed) OnCallHandled(_ ocpp.ConnInfo, _ string, _ time.Duration, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.handled = append(o.handled, err)
}

func (o *observed) snapshot() observed {
	o.mu.Lock()
	defer o.mu.Unlock()
	return observed{
		decisions: append([]ocpp.Decision(nil), o.decisions...), failed: append([]error(nil), o.failed...),
		failedInfo: append([]ocpp.ConnInfo(nil), o.failedInfo...), connects: append([]ocpp.ConnInfo(nil), o.connects...),
		disconnect: append([]ocpp.ConnInfo(nil), o.disconnect...), handled: append([]error(nil), o.handled...),
	}
}

func connectErr(c *client.Client, d time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return c.Connect(ctx)
}

// An Authenticator that panics or calls runtime.Goexit refuses the
// station: nothing is registered, the refusal is reported with a typed
// reason and the request's address, and the decision as failed.
func TestAuthenticatorDoesNotReturnNormally(t *testing.T) {
	for _, goexit := range []bool{false, true} {
		name := "panic"
		if goexit {
			name = "Goexit"
		}
		t.Run(name, func(t *testing.T) {
			noLeak(t)
			obs := &observed{}
			srv, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithMetrics(obs),
				server.WithDecisionObserver(obs.decide),
				server.WithAuthenticator(server.AuthenticatorFunc(func(context.Context, server.ConnectRequest) error {
					if goexit {
						runtime.Goexit()
					}
					panic("authenticator panics")
				})))
			c := station(t, base+"CS1", client.WithInsecureTransport(), client.WithVersions(ocpp.V201))
			err := connectErr(c, 5*time.Second)
			if err == nil {
				t.Fatal("admitted")
			}
			var he *client.HandshakeError
			if !goexit && (!errors.As(err, &he) || he.StatusCode != http.StatusInternalServerError) {
				t.Fatalf("Connect: %v, want HTTP 500", err)
			}
			eventually(t, "the refusal reported", func() bool { return len(obs.snapshot().failed) == 1 })
			got := obs.snapshot()
			if err := got.failed[0]; !errors.Is(err, server.ErrNotAuthenticated) || !errors.Is(err, ocpp.ErrHandlerPanic) {
				t.Fatalf("OnConnectFailed error %v", err)
			}
			if info := got.failedInfo[0]; info.StationID != "CS1" || !strings.HasPrefix(info.RemoteAddr, "127.0.0.1:") || info.SessionID != "" {
				t.Fatalf("OnConnectFailed info %+v", info)
			}
			if len(got.decisions) != 1 || got.decisions[0].Outcome != ocpp.DecisionFailed || got.decisions[0].Info.RemoteAddr == "" {
				t.Fatalf("decisions %+v", got.decisions)
			}
			if n := len(srv.Stations()); n != 0 || len(got.connects) != 0 {
				t.Fatalf("%d sessions, %d connects", n, len(got.connects))
			}
		})
	}
}

// A decision that allows after the event that ends it refuses: the
// station's request ended (it gave up), or Shutdown began. Nothing is
// registered, onConnect is not called, and the decision is reported as
// ended.
func TestAuthenticatorLateDecision(t *testing.T) {
	t.Run("station left", func(t *testing.T) {
		noLeak(t)
		obs := &observed{}
		var onConnect atomic.Int32
		returned := make(chan struct{})
		srv, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithMetrics(obs),
			server.WithDecisionObserver(obs.decide),
			server.WithSessionHandler(func(*server.Session) { onConnect.Add(1) }, nil),
			server.WithAuthenticator(server.AuthenticatorFunc(func(ctx context.Context, _ server.ConnectRequest) error {
				defer close(returned)
				<-ctx.Done()
				return nil
			})))
		c := station(t, base+"CS1", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithHandshakeTimeout(200*time.Millisecond))
		if err := connectErr(c, 5*time.Second); err == nil {
			t.Fatal("admitted")
		}
		<-returned
		eventually(t, "the decision reported", func() bool { return len(obs.snapshot().decisions) == 1 })
		got := obs.snapshot()
		if d := got.decisions[0]; d.Outcome != ocpp.DecisionEnded || !errors.Is(d.Err, ocpp.ErrDecisionEnded) {
			t.Fatalf("decision %+v", d)
		}
		eventually(t, "the refusal reported", func() bool { return len(obs.snapshot().failed) == 1 })
		if err := obs.snapshot().failed[0]; !errors.Is(err, ocpp.ErrDecisionEnded) {
			t.Fatalf("OnConnectFailed error %v", err)
		}
		if onConnect.Load() != 0 || len(srv.Stations()) != 0 || len(obs.snapshot().connects) != 0 {
			t.Fatal("a station that left during its authentication was admitted")
		}
	})
	t.Run("Shutdown", func(t *testing.T) {
		noLeak(t)
		obs := &observed{}
		entered, release := make(chan struct{}), make(chan struct{})
		srv, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithMetrics(obs),
			server.WithDecisionObserver(obs.decide),
			server.WithAuthenticator(server.AuthenticatorFunc(func(ctx context.Context, _ server.ConnectRequest) error {
				close(entered)
				<-release
				return nil
			})))
		c := station(t, base+"CS1", client.WithInsecureTransport(), client.WithVersions(ocpp.V201))
		errc := make(chan error, 1)
		go func() { errc <- connectErr(c, 5*time.Second) }()
		<-entered
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		_ = srv.Shutdown(ctx)
		cancel()
		close(release)
		var he *client.HandshakeError
		if err := <-errc; !errors.As(err, &he) || he.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("Connect: %v, want HTTP 503", err)
		}
		// Observed from the delivery goroutine: wait for both.
		eventually(t, "the decision and the refusal reported", func() bool {
			got := obs.snapshot()
			return len(got.decisions) == 1 && len(got.failed) == 1
		})
		got := obs.snapshot()
		if got.decisions[0].Outcome != ocpp.DecisionEnded {
			t.Fatalf("decisions %+v", got.decisions)
		}
		if !errors.Is(got.failed[0], ocpp.ErrDecisionEnded) || !errors.Is(got.failed[0], ocpp.ErrClosed) {
			t.Fatalf("OnConnectFailed error %v", got.failed[0])
		}
	})
}

// An onConnect that calls runtime.Goexit is logged, and the session goes
// on; when it ends it is removed and its end reported, so that a station
// can connect again under RejectNew.
func TestSessionHandlerGoexit(t *testing.T) {
	noLeak(t)
	obs := &observed{}
	var first atomic.Bool
	first.Store(true)
	srv, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithMetrics(obs),
		server.WithoutAuthentication(), server.WithReplacePolicy(server.RejectNew),
		server.WithSessionHandler(func(*server.Session) {
			if first.CompareAndSwap(true, false) {
				runtime.Goexit()
			}
		}, nil))
	c := station(t, base+"CS1", client.WithInsecureTransport(), client.WithVersions(ocpp.V201))
	connect(t, c)
	if err := c.Call(context.Background(), "Heartbeat", nil, nil); err != nil {
		t.Fatalf("the session did not go on: %v", err)
	}
	_ = c.Close()
	eventually(t, "the session removed", func() bool { return len(srv.Stations()) == 0 })
	eventually(t, "its end reported", func() bool { return len(obs.snapshot().disconnect) == 1 })
	connect(t, station(t, base+"CS1", client.WithInsecureTransport(), client.WithVersions(ocpp.V201)))
}

// panicking implements every observation and panics in each.
type panicking struct{}

func (panicking) OnConnect(ocpp.ConnInfo)                                   { panic("OnConnect") }
func (panicking) OnConnectFailed(ocpp.ConnInfo, error)                      { panic("OnConnectFailed") }
func (panicking) OnDisconnect(ocpp.ConnInfo, error)                         { panic("OnDisconnect") }
func (panicking) OnReconnectAttempt(ocpp.ConnInfo, int)                     { panic("OnReconnectAttempt") }
func (panicking) OnCallDone(ocpp.ConnInfo, string, time.Duration, error)    { panic("OnCallDone") }
func (panicking) OnCallHandled(ocpp.ConnInfo, string, time.Duration, error) { panic("OnCallHandled") }
func (panicking) OnProtocolError(ocpp.ConnInfo, error)                      { panic("OnProtocolError") }
func (panicking) frames(ocpp.ConnInfo, ocpp.Direction, []byte)              { panic("frame observer") }
func (panicking) decide(ocpp.Decision)                                      { panic("decision observer") }

// An observation that panics cannot change an outcome: every connection
// is admitted, served, refused and ended as without it, no session stays
// registered after its connection ended, and the process goes on.
func TestObservationsThatPanic(t *testing.T) {
	noLeak(t)
	var p panicking
	allow := ocpp.MessageAuthorizerFunc(func(context.Context, ocpp.MessageRequest) error { return nil })
	srv, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)),
		server.WithMetrics(p), server.WithFrameObserver(p.frames), server.WithDecisionObserver(p.decide),
		server.WithMessageAuthorizer(allow), server.WithReplacePolicy(server.RejectNew),
		server.WithAuthenticator(server.BasicAuth(func(_ context.Context, id string) (string, bool) { return "secret", id == "CS1" })))
	opts := []client.Option{client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithBasicAuth("CS1", "secret"),
		client.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)),
		client.WithMetrics(p), client.WithFrameObserver(p.frames), client.WithDecisionObserver(p.decide),
		client.WithMessageAuthorizer(allow), client.WithStateHandler(func(ocpp.State, error) { panic("state handler") })}
	for range 2 {
		c := station(t, base+"CS1", opts...)
		connect(t, c)
		if err := c.Call(context.Background(), "Heartbeat", nil, nil); err != nil {
			t.Fatal(err)
		}
		sess := waitStation(t, srv, "CS1")
		if err := sess.Call(context.Background(), "Reset", map[string]string{"type": "Soft"}, nil); err != nil {
			t.Fatal(err)
		}
		_ = c.Close()
		eventually(t, "the session removed", func() bool { return len(srv.Stations()) == 0 })
	}
	refused := station(t, base+"CS2", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithBasicAuth("CS2", "x"))
	var he *client.HandshakeError
	if err := connectErr(refused, 5*time.Second); !errors.As(err, &he) || he.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown station: %v", err)
	}
}

// Each refusal of a connection says why with a sentinel, and carries the
// request's address. Each station comes from a source of its own, so that
// no source's share refuses it first.
func TestRefusalReasons(t *testing.T) {
	noLeak(t)
	obs := &observed{}
	ln := pipeCSMS(t, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithMetrics(obs),
		server.WithReplacePolicy(server.RejectNew), server.WithMaxStations(1),
		server.WithAuthenticator(server.BasicAuth(func(_ context.Context, id string) (string, bool) { return "secret", true })))
	const base = "ws://csms/ocpp/"
	sources := 0
	from := func(url string, opts ...client.Option) *client.Client {
		sources++
		return station(t, url, append(opts, client.WithHTTPClient(ln.client(fmt.Sprint("10.0.8.", sources))))...)
	}
	ok := []client.Option{client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithBasicAuth("CS1", "secret")}
	connect(t, from(base+"CS1", ok...))
	for _, tt := range []struct {
		url  string
		opts []client.Option
		hdr  [2]string
		want error
	}{
		{base + "CS1", ok, [2]string{}, server.ErrAlreadyConnected},
		{base + "CS2", []client.Option{client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithBasicAuth("CS2", "secret")}, [2]string{}, server.ErrStationLimit},
		{base + "CS3", []client.Option{client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithBasicAuth("CS3", "wrong")}, [2]string{}, server.ErrNotAuthenticated},
		{base + "a:b", []client.Option{client.WithInsecureTransport(), client.WithVersions(ocpp.V201)}, [2]string{}, server.ErrInvalidIdentity},
		{base + "CS4", []client.Option{client.WithInsecureTransport(), client.WithVersions(ocpp.V201)}, [2]string{"Origin", "https://evil.example"}, server.ErrOriginRefused},
	} {
		opts := tt.opts
		if tt.hdr[0] != "" {
			opts = append(append([]client.Option(nil), opts...), client.WithHeader(tt.hdr[0], tt.hdr[1]))
		}
		before := len(obs.snapshot().failed)
		if err := connectErr(from(tt.url, opts...), 5*time.Second); err == nil {
			t.Fatalf("%s admitted", tt.url)
		}
		eventually(t, "the refusal reported", func() bool { return len(obs.snapshot().failed) > before })
		got := obs.snapshot()
		if err := got.failed[before]; !errors.Is(err, tt.want) {
			t.Errorf("%s: OnConnectFailed error %v, want %v", tt.url, err, tt.want)
		}
		if got.failedInfo[before].RemoteAddr == "" {
			t.Errorf("%s: no RemoteAddr", tt.url)
		}
	}
	// No identity at all: refused before anything else, and reported.
	before := len(obs.snapshot().failed)
	resp, err := ln.client("10.0.8.99").Get(strings.Replace(base, "ws://", "http://", 1))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d", resp.StatusCode)
	}
	eventually(t, "the refusal reported", func() bool { return len(obs.snapshot().failed) > before })
	if err := obs.snapshot().failed[before]; !errors.Is(err, server.ErrInvalidIdentity) {
		t.Fatalf("OnConnectFailed error %v", err)
	}
}

// A decision point that is configured but cannot be used fails
// construction: a nil authorizer, or a nil function.
func TestNilDecisionPoints(t *testing.T) {
	h := server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo))
	for name, opts := range map[string][]server.Option{
		"nil AuthenticatorFunc":       {h, server.WithAuthenticator(server.AuthenticatorFunc(nil))},
		"nil MessageAuthorizer":       {h, server.WithoutAuthentication(), server.WithMessageAuthorizer(nil)},
		"nil MessageAuthorizerFunc":   {h, server.WithoutAuthentication(), server.WithMessageAuthorizer(ocpp.MessageAuthorizerFunc(nil))},
		"nil Authenticator, no other": {h, server.WithAuthenticator(nil)},
	} {
		if _, err := server.New(opts...); !errors.Is(err, ocpp.ErrInvalidOption) {
			t.Errorf("server %s: %v", name, err)
		}
	}
	for name, opt := range map[string]client.Option{
		"nil MessageAuthorizer":     client.WithMessageAuthorizer(nil),
		"nil MessageAuthorizerFunc": client.WithMessageAuthorizer(ocpp.MessageAuthorizerFunc(nil)),
	} {
		if _, err := client.New("ws://127.0.0.1/ocpp/CS1", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), opt); !errors.Is(err, ocpp.ErrInvalidOption) {
			t.Errorf("client %s: %v", name, err)
		}
	}
}

type action struct {
	name string
	from ocpp.Role
	send bool
}

func actionsOf(v ocpp.Version) []action {
	var out []action
	switch v {
	case ocpp.V16:
		for _, a := range ocpp16.Actions {
			out = append(out, action{a.Name, a.From, false})
		}
	case ocpp.V201:
		for _, a := range ocpp201.Actions {
			out = append(out, action{a.Name, a.From, false})
		}
	case ocpp.V21:
		for _, a := range ocpp21.Actions {
			out = append(out, action{a.Name, a.From, a.Send})
		}
	}
	// An action that no version defines is decided too: the authorizer
	// sees what the peer sent, before the dispatcher.
	return append(out, action{"NoSuchAction", 0, false})
}

// counting counts what reaches the handlers.
type counting struct{ calls, sends atomic.Int32 }

func (c *counting) Dispatch(context.Context, ocpp.Peer, string, json.RawMessage) (json.RawMessage, error) {
	c.calls.Add(1)
	return json.RawMessage(`{}`), nil
}

func (c *counting) DispatchSend(context.Context, ocpp.Peer, string, json.RawMessage) error {
	c.sends.Add(1)
	return nil
}

// A message authorizer that refuses everything, on every version, in both
// roles and both directions, over every action of the version, the SENDs
// of 2.1 and an action no version defines: no message reaches a handler,
// every refused CALL is answered with SecurityError, and nothing refused
// is sent. Every decision is reported, keyed by the session and the
// message, and the session key is the one the connection's other facts
// carry.
func TestMessageAuthorizerRefuseAllSweep(t *testing.T) {
	for _, v := range ocpp.Versions() {
		t.Run(v.String(), func(t *testing.T) {
			noLeak(t)
			refuse := ocpp.MessageAuthorizerFunc(func(_ context.Context, r ocpp.MessageRequest) error {
				return errors.New("refused by the sweep")
			})
			incomingOnly := ocpp.MessageAuthorizerFunc(func(_ context.Context, r ocpp.MessageRequest) error {
				if r.Direction == ocpp.Incoming {
					return errors.New("refused by the sweep")
				}
				return nil
			})
			for _, tt := range []struct {
				name           string
				csms, cs       ocpp.MessageAuthorizer
				from           []ocpp.Role // the senders of the messages swept
				outgoingRefuse bool
			}{
				{"CSMS refuses incoming", incomingOnly, nil, []ocpp.Role{ocpp.ChargingStation}, false},
				{"station refuses incoming", nil, incomingOnly, []ocpp.Role{ocpp.CSMS}, false},
				{"both refuse outgoing", refuse, refuse, []ocpp.Role{ocpp.ChargingStation, ocpp.CSMS}, true},
			} {
				t.Run(tt.name, func(t *testing.T) {
					csmsObs, csObs := &observed{}, &observed{}
					csmsH, csH := &counting{}, &counting{}
					sopts := []server.Option{server.WithHandler(v, csmsH), server.WithoutAuthentication(),
						server.WithMetrics(csmsObs), server.WithDecisionObserver(csmsObs.decide)}
					if tt.csms != nil {
						sopts = append(sopts, server.WithMessageAuthorizer(tt.csms))
					}
					srv, base := csms(t, nil, sopts...)
					copts := []client.Option{client.WithInsecureTransport(), client.WithVersions(v), client.WithHandler(v, csH),
						client.WithMetrics(csObs), client.WithDecisionObserver(csObs.decide)}
					if tt.cs != nil {
						copts = append(copts, client.WithMessageAuthorizer(tt.cs))
					}
					c := station(t, base+"SWEEP", copts...)
					connect(t, c)
					sess := waitStation(t, srv, "SWEEP")
					// The server reports the session after it registers it:
					// wait for that, so that its decisions can be joined to it.
					eventually(t, "the session reported", func() bool {
						return len(csmsObs.snapshot().connects) == 1 && len(csObs.snapshot().connects) == 1
					})
					ctx := context.Background()
					sent := 0
					for _, a := range actionsOf(v) {
						for _, from := range tt.from {
							if a.from != 0 && a.from != from {
								continue
							}
							var p interface {
								Call(context.Context, string, any, any) error
								Send(context.Context, string, any) error
							} = c
							if from == ocpp.CSMS {
								p = sess
							}
							sent++
							var err error
							if a.send {
								err = p.Send(ctx, a.name, json.RawMessage(`{}`))
							} else {
								err = p.Call(ctx, a.name, json.RawMessage(`{}`), nil)
							}
							switch {
							case tt.outgoingRefuse:
								if !errors.Is(err, ocpp.ErrNotAuthorized) {
									t.Fatalf("%s from %v: %v, want ErrNotAuthorized", a.name, from, err)
								}
							case a.send:
								if err != nil {
									t.Fatalf("SEND %s: %v", a.name, err)
								}
							default:
								var ce *ocpp.CallError
								if !errors.As(err, &ce) || ce.Code != ocpp.SecurityError || ce.Description != "" {
									t.Fatalf("%s from %v: %v, want CALLERROR SecurityError", a.name, from, err)
								}
							}
						}
					}
					// Every message decided once, where it was refused; a
					// SEND is decided after Send returned, so wait.
					eventually(t, "every decision reported", func() bool {
						return len(csmsObs.snapshot().decisions)+len(csObs.snapshot().decisions) == sent
					})
					if n := csmsH.calls.Load() + csmsH.sends.Load() + csH.calls.Load() + csH.sends.Load(); n != 0 {
						t.Fatalf("%d messages reached a handler", n)
					}
					for _, o := range []*observed{csmsObs, csObs} {
						got := o.snapshot()
						for _, d := range got.decisions {
							if d.Outcome != ocpp.DecisionRefused || d.Info.MessageID == "" || d.Info.SessionID == "" {
								t.Fatalf("decision %+v", d)
							}
							if len(got.connects) != 1 || d.Info.SessionID != got.connects[0].SessionID {
								t.Fatalf("decision on session %q, connection %+v", d.Info.SessionID, got.connects)
							}
						}
					}
					_ = c.Close()
				})
			}
		})
	}
}

// A client gets a session key of its own for every connection: its facts
// can be joined per connection, across reconnects.
func TestClientSessionIDPerConnection(t *testing.T) {
	noLeak(t)
	obs := &observed{}
	srv, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithoutAuthentication())
	c := station(t, base+"CS1", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithMetrics(obs),
		client.WithReconnect(client.Reconnect{WaitMinimum: time.Millisecond}))
	connect(t, c)
	_ = waitStation(t, srv, "CS1").Close()
	eventually(t, "a second connection", func() bool { return len(obs.snapshot().connects) == 2 })
	got := obs.snapshot()
	a, b := got.connects[0].SessionID, got.connects[1].SessionID
	if a == "" || b == "" || a == b {
		t.Fatalf("session IDs %q and %q", a, b)
	}
	if len(got.disconnect) < 1 || got.disconnect[0].SessionID != a {
		t.Fatalf("disconnect %+v, want session %q", got.disconnect, a)
	}
}
