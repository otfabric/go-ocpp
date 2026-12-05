// SPDX-License-Identifier: MIT

package ocpp

import (
	"context"
	"time"
)

// State is the state of a client's connection.
type State uint8

// The client states.
const (
	Disconnected State = iota // not connected, and not trying to (yet)
	Connecting                // dialling or waiting to redial
	Connected                 // the WebSocket is open
	Closed                    // Close was called; final
)

// String returns the state's name.
func (s State) String() string {
	switch s {
	case Disconnected:
		return "Disconnected"
	case Connecting:
		return "Connecting"
	case Connected:
		return "Connected"
	case Closed:
		return "Closed"
	default:
		return "State(" + itoa(uint8(s)) + ")"
	}
}

// Direction says whether a frame or call was sent or received.
type Direction uint8

// The directions.
const (
	Outgoing Direction = iota + 1
	Incoming
)

// String returns "outgoing" or "incoming".
func (d Direction) String() string {
	switch d {
	case Outgoing:
		return "outgoing"
	case Incoming:
		return "incoming"
	default:
		return "Direction(" + itoa(uint8(d)) + ")"
	}
}

// ConnInfo identifies a connection in callbacks.
//
// How each field was established: StationID is the identity the station
// claims, the last path segment of the URL. On the server it is checked
// against a credential only as far as the configured Authenticator checks
// it (server.BasicAuth binds it to the Basic user name and password,
// server.CertificateAuth to the CommonName of a verified client
// certificate); with server.WithoutAuthentication it stays claimed. On the
// client it is the client's own identity. RemoteAddr is a network address.
// SessionID is the library's.
type ConnInfo struct {
	StationID string
	Version   Version // zero before the handshake completes
	Role      Role    // the local role
	// SessionID is random and unique per connection, on both ends: the key
	// that joins the facts of one connection (its decisions, its calls and
	// its end). A client gets a new one for each connection it opens. It is
	// empty before the handshake completes (OnConnectFailed,
	// OnReconnectAttempt, a decision about a connection). It is never a
	// good metric label: it has one value per connection.
	SessionID string
	// Compression is true when the handshake negotiated permessage-deflate
	// (RFC 7692); false before the handshake completes.
	Compression bool
	// RemoteAddr is, on the server, the network address of the station's
	// HTTP request (http.Request.RemoteAddr: a proxy's address when the
	// station connects through one), also for a refused connection. It is
	// empty on the client.
	RemoteAddr string
}

// CallInfo describes one CALL, for interceptors.
type CallInfo struct {
	ConnInfo
	Action    string
	MessageID string
	Direction Direction // Outgoing: a call this end sends; Incoming: one it handles
}

// Interceptor wraps an outgoing call (client and server option
// WithCallInterceptor) or the handling of an incoming one
// (WithHandlerInterceptor). It must call next exactly once, with ctx or a
// context derived from it, and return its error or an error of its own.
// This is where tracing spans start and end. An interceptor is not a
// decision point: to refuse messages, use WithMessageAuthorizer, which runs
// before the interceptors. (A handler interceptor that returns without
// calling next answers with its error as a handler would, and a call
// interceptor that does so sends nothing; neither is reported as a
// decision.)
//
// A handler interceptor runs on the connection's dispatcher goroutine,
// around the handler of an incoming CALL or SEND. When it does not return
// normally it is recovered like a handler: logged with its stack, reported
// to Metrics.OnCallHandled as ErrHandlerPanic, a CALL is answered with
// InternalError, and the connection goes on. A call interceptor runs on
// the goroutine that calls Call or Send, and is not recovered: what it
// raises reaches that caller.
type Interceptor func(ctx context.Context, info CallInfo, next func(context.Context) error) error

// FrameObserver sees every OCPP-J frame sent or received, as raw JSON. It
// is called with a copy of the frame, which it owns, on a goroutine of the
// client or server that delivers the ordinary observations from a bounded
// queue, in order, one at a time: never on a connection's goroutines, so one that is
// slow or blocks holds up no connection. What does not fit the queue is
// dropped and counted (the client's and server's Stats), and the next
// delivery logs how many, at Warn. One that panics is recovered and
// logged; one that calls runtime.Goexit ends only the delivering
// goroutine, and another goes on.
type FrameObserver func(info ConnInfo, dir Direction, frame []byte)

// Metrics receives events for metrics. An implementation must be safe for
// concurrent use: its callbacks may run at the same time on different
// goroutines. They are called on the goroutines of the client or server
// that deliver the observations from a bounded queue: the ordinary
// observations in the order they happened, one at a time, and the
// security facts among them (the server's OnConnectFailed for a station
// that reached the Authenticator) in the order they were queued, one at a
// time, by a goroutine of their own; the order between the two is not
// kept. Never on the goroutine where the event happens (a connection's reader, writer, pinger
// or dispatcher, the goroutine of a Call, Send or Close, the client's
// supervisor, the HTTP request of a station's handshake, the accept loop),
// so a callback that is slow or blocks holds up none of them. What does
// not fit the queue is dropped and counted (the client's and server's
// Stats), and the next delivery logs how many, at Warn. The exception is
// the client's OnConnect and OnDisconnect, which are reported like its
// state changes, without its lock and in order with them
// (client.WithStateHandler). A callback that panics is recovered and
// logged with its stack: a callback cannot change an outcome. One that
// calls runtime.Goexit ends only the goroutine it runs on, and another
// goes on with the next.
//
// Every callback gets the station identity in ConnInfo. Whether it becomes
// a metric label is the implementation's choice; labelling by station gives
// one series per station. The callbacks carry the connection
// (ConnInfo.SessionID) but not the message ID: they are for counts and
// durations. The facts of one message, keyed by its message ID, are its
// Decision (WithDecisionObserver) and the CallInfo the interceptors get.
//
// Embed NopMetrics so that an implementation keeps compiling when callbacks
// are added.
type Metrics interface {
	// OnConnect is called when a connection opens.
	OnConnect(info ConnInfo)
	// OnConnectFailed is called when a client's dial or a server's
	// handshake fails. On the client info.Version is zero; on the server it
	// is the version chosen from the station's offer once that is decided
	// (zero when the station offered none the server has a handler for),
	// and info.StationID and info.RemoteAddr are the station's claim and
	// address. The server's err wraps the sentinel of the step that refused
	// (server.ErrInvalidIdentity and the others).
	OnConnectFailed(info ConnInfo, err error)
	// OnDisconnect is called when an open connection ends; err is nil after
	// a local Close.
	OnDisconnect(info ConnInfo, err error)
	// OnReconnectAttempt is called before a client redials.
	OnReconnectAttempt(info ConnInfo, attempt int)
	// OnCallDone is called once for every CALL handed to a connection, when
	// it ends, with the error its Call returns: nil, a *CallError,
	// ErrTimeout, ErrBusy, the error of the caller's context, a connection
	// error, or, for a response that does not decode or fails validation,
	// an error wrapping ErrProtocol. d is the round trip time, from when
	// the CALL took the outgoing slot; for a CALL that ended before it had
	// the slot, the time it waited. A Call that fails before it reaches a
	// connection is not reported: on a client without a connection or
	// after its Close, once Shutdown has begun, for a wrong direction or
	// version, or with a request that cannot be marshalled. An outgoing
	// SEND (OCPP 2.1) is reported when it is queued.
	OnCallDone(info ConnInfo, action string, d time.Duration, err error)
	// OnCallHandled is called once for every incoming CALL that is
	// dispatched, when its answer is decided: after its handler returned
	// (or after a MessageAuthorizer refused it, with an error wrapping
	// ErrNotAuthorized, or when the handler or the authorizer did not
	// return normally, with ErrHandlerPanic), and before the answer is
	// queued and written: it does not say that the peer received it. d runs
	// from the start of the dispatch, the decision included. It is also
	// called for every incoming SEND (2.1) dispatched, once its handler
	// returned or it was refused.
	OnCallHandled(info ConnInfo, action string, d time.Duration, err error)
	// OnProtocolError is called for a frame that violates OCPP-J, and for a
	// response that matches no pending CALL (late or unknown).
	OnProtocolError(info ConnInfo, err error)
}

// NopMetrics implements Metrics and does nothing.
type NopMetrics struct{}

// OnConnect does nothing.
func (NopMetrics) OnConnect(ConnInfo) {}

// OnConnectFailed does nothing.
func (NopMetrics) OnConnectFailed(ConnInfo, error) {}

// OnDisconnect does nothing.
func (NopMetrics) OnDisconnect(ConnInfo, error) {}

// OnReconnectAttempt does nothing.
func (NopMetrics) OnReconnectAttempt(ConnInfo, int) {}

// OnCallDone does nothing.
func (NopMetrics) OnCallDone(ConnInfo, string, time.Duration, error) {}

// OnCallHandled does nothing.
func (NopMetrics) OnCallHandled(ConnInfo, string, time.Duration, error) {}

// OnProtocolError does nothing.
func (NopMetrics) OnProtocolError(ConnInfo, error) {}
