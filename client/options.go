// SPDX-License-Identifier: MIT

package client

import (
	"crypto/tls"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/otfabric/go-ocpp"
)

// Defaults of the client options.
const (
	DefaultHandshakeTimeout = 30 * time.Second
	DefaultResponseTimeout  = 30 * time.Second
	DefaultMaxQueuedCalls   = 64
	DefaultMaxMessageSize   = 64 << 10
	// DefaultMaxAfterResponse is the default of WithMaxAfterResponse.
	DefaultMaxAfterResponse = 64
)

// Option configures a Client.
type Option func(*options)

type options struct {
	versions           []ocpp.Version
	handlers           map[ocpp.Version]ocpp.Dispatcher
	username, password string
	basicAuth          bool
	tlsConfig          *tls.Config
	httpClient         *http.Client
	insecure           bool
	compression        bool
	reconnect          *Reconnect
	stateHandler       func(ocpp.State, error)
	logger             *slog.Logger
	metrics            ocpp.Metrics
	handshakeTimeout   time.Duration
	responseTimeout    time.Duration
	maxQueuedCalls     int
	maxMessageSize     int
	writeTimeout       time.Duration
	pingInterval       time.Duration
	maxBadMessages     int
	headers            [][2]string
	incomingRate       float64
	incomingBurst      int
	callInterceptor    ocpp.Interceptor
	handlerInterceptor ocpp.Interceptor
	frameObserver      ocpp.FrameObserver
	authorizer         ocpp.MessageAuthorizer
	authorizerSet      bool
	decisionObserver   ocpp.DecisionObserver
	maxAfterResponse   int
}

// WithVersions sets the OCPP versions the client offers, in order of
// preference. Without it the client offers the versions it has handlers
// for, newest first.
func WithVersions(v ...ocpp.Version) Option {
	return func(o *options) { o.versions = append([]ocpp.Version(nil), v...) }
}

// WithHandler sets the dispatcher for the CSMS's CALLs on connections of
// version v, typically built by a version package, e.g.
// ocpp201.ChargingStation(h). A CALL on a version without a dispatcher is
// answered with NotImplemented.
func WithHandler(v ocpp.Version, d ocpp.Dispatcher) Option {
	return func(o *options) {
		if o.handlers == nil {
			o.handlers = map[ocpp.Version]ocpp.Dispatcher{}
		}
		o.handlers[v] = d
	}
}

// WithBasicAuth sends HTTP Basic credentials in the opening handshake
// (security profiles 1 and 2). OCPP uses the station identity as the user
// name, which must not contain a colon (RFC 7617 §2). The password is never
// logged.
func WithBasicAuth(username, password string) Option {
	return func(o *options) { o.username, o.password, o.basicAuth = username, password, true }
}

// WithTLS sets the TLS configuration for wss:// URLs: the trust roots
// (RootCAs) and, for security profile 3, the client certificate
// (Certificates or GetClientCertificate). The configuration is cloned, and
// its MinVersion raised to TLS 1.2 if it is lower.
func WithTLS(cfg *tls.Config) Option {
	return func(o *options) { o.tlsConfig = cfg }
}

// WithHTTPClient sets the HTTP client used for the opening handshake, for
// proxies or custom transports. It cannot be combined with WithTLS: configure
// TLS on the client's transport instead. The client uses a copy of c that
// also refuses a redirect from wss:// to ws://; c's CheckRedirect applies to
// the other redirects, and c itself is not changed. The handshake timeout
// and Connect's ctx bound a handshake that stalls after its response only
// when c's Transport is an *http.Transport (or nil); another RoundTripper
// must bound its own connections.
func WithHTTPClient(c *http.Client) Option {
	return func(o *options) { o.httpClient = c }
}

// WithInsecureTransport allows ws:// URLs: OCPP without TLS. Credentials
// and messages then cross the network in clear text (security profile 1).
// Use it only on closed networks and in tests.
func WithInsecureTransport() Option {
	return func(o *options) { o.insecure = true }
}

// WithCompression offers WebSocket compression (RFC 7692 permessage-deflate)
// in the handshake. OCPP 2.x makes it optional for a charging station and
// recommends it, to reduce mobile data; a CSMS must support it. The message
// size limit applies after decompression.
func WithCompression() Option { return func(o *options) { o.compression = true } }

// Reconnect configures automatic reconnection, with the back-off that OCPP
// 2.x Part 4 §5.4 requires of a charging station, configured by the device
// model variables of OCPPCommCtrlr that its fields are named after. The
// delay before reconnection attempt n (1, 2, …) is
//
//	WaitMinimum · 2^min(n-1, RepeatTimes) + a random value in [0, RandomRange]
//
// OCPP 1.6 defines no such variables; the same algorithm is used.
type Reconnect struct {
	WaitMinimum time.Duration // RetryBackOffWaitMinimum; must be positive
	RandomRange time.Duration // RetryBackOffRandomRange; zero: no randomness
	RepeatTimes int           // RetryBackOffRepeatTimes; zero: the delay never doubles
}

// DefaultReconnect returns reconnection settings for when the CSMS has not
// configured any: 5 s, plus up to 10 s at random, doubled up to 5 times
// (at most 160 s plus the random part). The specifications give no
// defaults; these are an implementation choice.
func DefaultReconnect() Reconnect {
	return Reconnect{WaitMinimum: 5 * time.Second, RandomRange: 10 * time.Second, RepeatTimes: 5}
}

// WithReconnect makes the client redial after an open connection is lost
// (OCPP 2.x Part 4 §5.4: a station SHALL reconnect), with the back-off r;
// DefaultReconnect() when the CSMS has configured none. It redials
// until Close. Nothing is resent: requests that were pending fail with
// ErrConnectionLost, and the application decides what to send again.
func WithReconnect(r Reconnect) Option {
	return func(o *options) { o.reconnect = &r }
}

func (r Reconnect) check() error {
	if r.WaitMinimum <= 0 || r.RandomRange < 0 || r.RepeatTimes < 0 {
		return fmt.Errorf("%w: reconnect: WaitMinimum must be positive, RandomRange and RepeatTimes not negative", ocpp.ErrInvalidOption)
	}
	return nil
}

// WithStateHandler sets a function called on every state change, with the
// error that caused it, if any. It is told of a change after the change is
// made and the client's lock is released, in the order of the changes, one
// call at a time. The goroutine that made the change calls it (the one that
// calls Connect or Close) unless a call is already running, whose goroutine
// then calls it next; the changes of the client's supervisor (a lost
// connection, a redial) are reported from a goroutine of the library.
// Connect reports Connecting before it dials. Metrics.OnConnect and
// OnDisconnect, and the "connected" log line, are reported the same way, in
// order with the state changes. Close reports Closed from a goroutine of
// the library and does not wait for it; a call still running then is
// counted (Stats.StateHandlersAbandoned).
//
// State and Err are the client's current values, which may be later than
// the change being reported: the arguments are that change. The handler may
// call the client: Call and Send (ocpp.ErrNotConnected unless connected),
// SetReconnect, Connect and Close. A Connect from it while a Connect
// reports Connecting fails at once with an error wrapping ocpp.ErrBusy,
// since that Connect dials only once the handler returns. Close does not
// wait for a call running on another goroutine, and neither does Done.
//
// While the handler does not return, the changes not yet reported wait. At
// most 16 wait: beyond that, Connect fails at once with an error wrapping
// ocpp.ErrBusy, and a change the supervisor or Close makes drops the
// oldest waiting, logged at Warn and counted (Stats.StateChangesDropped):
// the supervisor records a lost connection, and redials, whatever the
// handler does. One that panics is recovered and logged
// with its stack. One that calls runtime.Goexit ends only the goroutine it
// runs on: the next changes are reported from a goroutine of the library,
// and a Connect whose goroutine it ended while reporting Connecting is
// reported as failed, with an error wrapping ocpp.ErrConnectFailed and
// ocpp.ErrHandlerPanic.
func WithStateHandler(f func(state ocpp.State, err error)) Option {
	return func(o *options) { o.stateHandler = f }
}

// WithLogger sets the logger. Without it nothing is logged. Its handler is
// called from the bounded queue of observations (WithMetrics), never on the
// goroutines of the connection or of the supervisor.
func WithLogger(l *slog.Logger) Option { return func(o *options) { o.logger = l } }

// WithMetrics sets the metrics callbacks. OnConnect and OnDisconnect are
// reported in order with the state changes (WithStateHandler); the others
// are called on a goroutine of the client from a bounded queue of
// observations, never on the goroutines of the connection or of the
// supervisor that redials, so one that is slow holds up neither: what does
// not fit the queue is dropped and counted (Stats.ObservationsDropped), and
// the next delivery logs how many. A callback that panics is recovered and
// logged with its stack (ocpp.Metrics).
func WithMetrics(m ocpp.Metrics) Option { return func(o *options) { o.metrics = m } }

// WithHandshakeTimeout bounds the dial, TLS and WebSocket handshakes.
func WithHandshakeTimeout(d time.Duration) Option {
	return func(o *options) { o.handshakeTimeout = d }
}

// WithResponseTimeout sets how long a CALL waits for its response.
func WithResponseTimeout(d time.Duration) Option {
	return func(o *options) { o.responseTimeout = d }
}

// WithMaxQueuedCalls sets how many calls may wait for the outgoing slot
// before Call fails with ErrBusy.
func WithMaxQueuedCalls(n int) Option { return func(o *options) { o.maxQueuedCalls = n } }

// WithMaxMessageSize sets the largest message accepted, in bytes. A larger
// one closes the connection.
func WithMaxMessageSize(n int) Option { return func(o *options) { o.maxMessageSize = n } }

// WithWriteTimeout bounds writing one message. A CSMS that stops reading
// makes the write fail, and the connection is closed as lost. Default
// 10 s.
func WithWriteTimeout(d time.Duration) Option { return func(o *options) { o.writeTimeout = d } }

// WithPingInterval makes the client send a WebSocket ping every d, and
// treat the connection as lost when the pong does not arrive within d: a
// half-open connection is then noticed without waiting for a CALL to time
// out. OCPP 2.x configures it with the WebSocketPingInterval variable of
// OCPPCommCtrlr, OCPP 1.6 with the WebSocketPingInterval configuration
// key; the application passes the value in. Zero (the default) sends no
// pings.
//
// A pong is read only while the connection is read. Reading waits while
// the queue of incoming CALLs and SENDs is full (16 messages, behind a
// handler that is slower than the CSMS sends, or behind
// WithIncomingRateLimit), unless a CALL of the client awaits its answer: a
// ping sent while reading waits is not counted, and the next one goes out d
// later. A connection that is half open is then noticed once reading goes
// on.
func WithPingInterval(d time.Duration) Option { return func(o *options) { o.pingInterval = d } }

// WithMaxBadMessages closes the connection with status 1008 once n
// malformed frames have been received on it. Each is still answered or
// dropped as the version requires. Zero (the default) sets no limit.
func WithMaxBadMessages(n int) Option { return func(o *options) { o.maxBadMessages = n } }

// WithHeader adds a header to the WebSocket handshake request, for a CSMS
// or a proxy in front of it that expects one (a tenant or an API key, say).
// It may be given more than once. Authorization (use WithBasicAuth), Host,
// Connection, Upgrade and the Sec-WebSocket-* headers are set by the
// client and refused here.
func WithHeader(name, value string) Option {
	return func(o *options) { o.headers = append(o.headers, [2]string{name, value}) }
}

// WithIncomingRateLimit dispatches at most perSecond of the CSMS's incoming
// CALLs and SENDs a second, in bursts of up to burst. Messages over the
// rate wait: none is refused, since OCPP has no error for "too many";
// once the bounded incoming queue (16 messages) is full, reading from the
// connection waits too, and with it the pongs (see WithPingInterval). While
// a CALL of the client awaits its answer, reading goes on, so that the
// answer is received, and the messages read are queued beyond that, up to
// 256 messages or 16 times the message size limit. Past that, while the
// answer is awaited, a SEND of the CSMS is dropped, logged at Warn and
// counted (Stats.SendsDropped), and a CALL closes the connection with
// status 1008 (policy violation). Zero (the default) sets no limit. perSecond must
// be a finite number and not negative, or New returns ErrInvalidOption; a
// rate may be as low as one message in many hours.
func WithIncomingRateLimit(perSecond float64, burst int) Option {
	return func(o *options) { o.incomingRate, o.incomingBurst = perSecond, burst }
}

// WithCallInterceptor wraps every outgoing CALL.
func WithCallInterceptor(i ocpp.Interceptor) Option {
	return func(o *options) { o.callInterceptor = i }
}

// WithHandlerInterceptor wraps the handling of every incoming CALL.
func WithHandlerInterceptor(i ocpp.Interceptor) Option {
	return func(o *options) { o.handlerInterceptor = i }
}

// WithFrameObserver sees every frame sent and received, with a copy of
// it, from the bounded queue of observations (WithMetrics). One that panics
// is recovered and logged (ocpp.FrameObserver).
func WithFrameObserver(f ocpp.FrameObserver) Option {
	return func(o *options) { o.frameObserver = f }
}

// WithMessageAuthorizer sets the decision point for messages: it is asked
// about every CALL and SEND the CSMS sends, before its handler, and every
// CALL and SEND the client sends, before it is sent (ocpp.MessageAuthorizer
// says what it is given, what it holds and how it refuses). A station uses
// it to refuse, in one place, what its CSMS may not ask of it, and what its
// own components may not send. The CSMS is the one at the URL the client
// dialled: with wss:// its certificate was verified by the client's TLS
// configuration; with ws:// nothing about it is verified. Without it every
// message goes on as the protocol says. A nil MessageAuthorizer, or a nil
// MessageAuthorizerFunc, makes New fail.
func WithMessageAuthorizer(a ocpp.MessageAuthorizer) Option {
	return func(o *options) { o.authorizer, o.authorizerSet = a, true }
}

// WithDecisionObserver sets the function that receives every decision of
// the message authorizer (ocpp.Decision, ocpp.DecisionObserver). It is
// called from the bounded queue of observations (WithMetrics); one that
// panics is recovered and logged.
func WithDecisionObserver(f ocpp.DecisionObserver) Option {
	return func(o *options) { o.decisionObserver = f }
}

// WithMaxAfterResponse limits the functions registered with
// ocpp.AfterResponse that run at once to n. A function over the limit is
// not run: AfterResponse returns false, and Stats.AfterResponseRefused
// counts it. Default DefaultMaxAfterResponse.
func WithMaxAfterResponse(n int) Option { return func(o *options) { o.maxAfterResponse = n } }
