// SPDX-License-Identifier: MIT

package server

import (
	"crypto/tls"
	"log/slog"
	"time"

	"github.com/otfabric/go-ocpp"
)

// Defaults of the server options.
const (
	DefaultMaxStations      = 10000
	DefaultHandshakeTimeout = 10 * time.Second
	DefaultResponseTimeout  = 30 * time.Second
	DefaultMaxQueuedCalls   = 64
	DefaultMaxMessageSize   = 64 << 10
)

// ReplacePolicy decides what happens when a station connects with an
// identity that already has a session.
type ReplacePolicy uint8

const (
	// ReplaceExisting closes the existing session and accepts the new
	// connection. Authentication runs first, so only a client that passes
	// it can replace a session. This is the default: stations commonly
	// reconnect before the CSMS notices that the old TCP connection died.
	ReplaceExisting ReplacePolicy = iota
	// RejectNew refuses the new connection with HTTP 409 while a session
	// for the identity exists.
	RejectNew
)

// Option configures a Server.
type Option func(*options)

type options struct {
	handlers           map[ocpp.Version]ocpp.Dispatcher
	auth               Authenticator
	noAuth             bool
	onConnect          func(*Session)
	onDisconnect       func(*Session, error)
	maxStations        int
	replace            ReplacePolicy
	tlsConfig          *tls.Config
	logger             *slog.Logger
	metrics            ocpp.Metrics
	handshakeTimeout   time.Duration
	responseTimeout    time.Duration
	maxQueuedCalls     int
	maxMessageSize     int
	writeTimeout       time.Duration
	pingInterval       time.Duration
	maxBadMessages     int
	originPatterns     []string
	incomingRate       float64
	incomingBurst      int
	callInterceptor    ocpp.Interceptor
	handlerInterceptor ocpp.Interceptor
	frameObserver      ocpp.FrameObserver
	authorizer         ocpp.MessageAuthorizer
	authorizerSet      bool
	decisionObserver   ocpp.DecisionObserver
}

// WithHandler sets the dispatcher for stations' CALLs on connections of
// version v, typically built by a version package, e.g.
// ocpp16.CentralSystem(h). The server accepts exactly the versions it has
// dispatchers for.
func WithHandler(v ocpp.Version, d ocpp.Dispatcher) Option {
	return func(o *options) {
		if o.handlers == nil {
			o.handlers = map[ocpp.Version]ocpp.Dispatcher{}
		}
		o.handlers[v] = d
	}
}

// WithAuthenticator sets the authenticator, which decides about every
// connection before the WebSocket upgrade. A server needs one, or
// WithoutAuthentication. A nil Authenticator, or a nil AuthenticatorFunc,
// makes New fail.
func WithAuthenticator(a Authenticator) Option { return func(o *options) { o.auth = a } }

// WithoutAuthentication accepts every station identity without
// credentials. It exists for tests and closed networks, and is named so
// that it cannot be chosen by accident.
func WithoutAuthentication() Option { return func(o *options) { o.noAuth = true } }

// WithSessionHandler sets functions called when a session starts and when
// it ends (with nil after a local Close or Shutdown, ErrReplaced when a new
// connection of the station replaced it, or the cause). onConnect runs
// after the connection is registered, while the station may already be
// sending; onDisconnect runs after the session is removed. Either may be
// nil. They must not block for long. Both run on the goroutine of the HTTP
// request that carried the station's handshake. An onConnect that does not
// return normally is recovered and logged with its stack, and the session
// goes on; onDisconnect is not recovered by the server: the HTTP server
// that runs the request does that, when the session is already removed.
func WithSessionHandler(onConnect func(*Session), onDisconnect func(*Session, error)) Option {
	return func(o *options) { o.onConnect, o.onDisconnect = onConnect, onDisconnect }
}

// WithMaxStations limits the number of simultaneous sessions, and the
// number of stations whose Authenticator has not yet returned, an eighth of
// them (at least one) per source: an IPv4 address, or an IPv6 /64, of the
// request's RemoteAddr (behind a reverse proxy, the proxy's). Further
// connections are refused with HTTP 503 (ErrStationLimit). When the server
// listens itself with WithTLS (ListenAndServe, Serve) it also limits the
// TLS handshakes in progress, an eighth of them (at least one) per source;
// see Serve.
func WithMaxStations(n int) Option { return func(o *options) { o.maxStations = n } }

// WithReplacePolicy sets the policy for a second connection with the same
// identity. The default is ReplaceExisting.
func WithReplacePolicy(p ReplacePolicy) Option { return func(o *options) { o.replace = p } }

// WithTLS makes ListenAndServe and Serve use TLS (security profiles 2 and
// 3; for profile 3 set ClientAuth and ClientCAs). They run the TLS
// handshakes themselves, counted and with a deadline (see Serve), so the
// callbacks of cfg (GetCertificate, VerifyPeerCertificate, ...) run within
// that bound. MinVersion is raised to TLS 1.2 if it is lower.
//
// WithTLS has no effect when the Server is mounted in an http.Server of
// the application: the TLS handshake is then the application's, and
// neither this server's budget nor its deadline applies to it or to the
// callbacks of the application's tls.Config.
func WithTLS(cfg *tls.Config) Option { return func(o *options) { o.tlsConfig = cfg } }

// WithLogger sets the logger. Without it nothing is logged.
func WithLogger(l *slog.Logger) Option { return func(o *options) { o.logger = l } }

// WithMetrics sets the metrics callbacks. A callback that panics is
// recovered and logged with its stack (ocpp.Metrics).
func WithMetrics(m ocpp.Metrics) Option { return func(o *options) { o.metrics = m } }

// WithHandshakeTimeout bounds the TLS handshake and reading the HTTP
// request headers when the server listens itself (ListenAndServe, Serve),
// and the context of the Authenticator, whoever listens.
func WithHandshakeTimeout(d time.Duration) Option {
	return func(o *options) { o.handshakeTimeout = d }
}

// WithResponseTimeout sets how long a CALL to a station waits for its
// response.
func WithResponseTimeout(d time.Duration) Option {
	return func(o *options) { o.responseTimeout = d }
}

// WithMaxQueuedCalls sets how many calls to one station may wait for the
// outgoing slot before Call fails with ErrBusy.
func WithMaxQueuedCalls(n int) Option { return func(o *options) { o.maxQueuedCalls = n } }

// WithMaxMessageSize sets the largest message accepted, in bytes. A larger
// one closes the connection.
func WithMaxMessageSize(n int) Option { return func(o *options) { o.maxMessageSize = n } }

// WithWriteTimeout bounds writing one message to a station. A station
// that stops reading makes the write fail, and its connection is closed as
// lost. Default 10 s.
func WithWriteTimeout(d time.Duration) Option { return func(o *options) { o.writeTimeout = d } }

// WithPingInterval makes the server send a WebSocket ping to every station
// every d, and treat a connection as lost when the pong does not arrive
// within d. Stations usually ping (WebSocketPingInterval); a CSMS that
// pings too notices half-open connections from its side. Zero (the
// default) sends no pings.
//
// A pong is read only while the connection is read. Reading waits while
// the queue of a station's incoming CALLs and SENDs is full (16 messages,
// behind a handler that is slower than the station sends, as a burst of
// OCPP 2.1 SENDs can be, or behind WithIncomingRateLimit): a ping sent in
// that time is not counted, and the next one goes out d later. A
// connection that is half open is then noticed once reading goes on.
func WithPingInterval(d time.Duration) Option { return func(o *options) { o.pingInterval = d } }

// WithMaxBadMessages closes a station's connection with status 1008 once n
// malformed frames have been received on it. Each is still answered or
// dropped as the version requires. Zero (the default) sets no limit.
func WithMaxBadMessages(n int) Option { return func(o *options) { o.maxBadMessages = n } }

// WithOriginPatterns lets browsers on other origins connect, by host
// pattern (path.Match syntax, e.g. "*.example.com"). By default a request
// with an Origin header whose host differs from the request's is refused
// (cross-site WebSocket hijacking). Stations send no Origin header and are
// not affected.
func WithOriginPatterns(patterns ...string) Option {
	return func(o *options) { o.originPatterns = append(o.originPatterns, patterns...) }
}

// WithIncomingRateLimit dispatches at most perSecond of a station's incoming
// CALLs and SENDs a second, in bursts of up to burst. Messages over the
// rate wait: none is refused, since OCPP has no error for "too many";
// once the bounded incoming queue is full, reading from the connection
// waits too, and with it the answers to this end's own CALLs and the pongs
// (see WithPingInterval). Zero (the default) sets no limit. perSecond must
// be a finite number and not negative, or New returns ErrInvalidOption; a
// rate may be as low as one message in many hours.
func WithIncomingRateLimit(perSecond float64, burst int) Option {
	return func(o *options) { o.incomingRate, o.incomingBurst = perSecond, burst }
}

// WithCallInterceptor wraps every CALL sent to a station.
func WithCallInterceptor(i ocpp.Interceptor) Option {
	return func(o *options) { o.callInterceptor = i }
}

// WithHandlerInterceptor wraps the handling of every CALL from a station.
func WithHandlerInterceptor(i ocpp.Interceptor) Option {
	return func(o *options) { o.handlerInterceptor = i }
}

// WithFrameObserver sees every frame sent and received. One that panics is
// recovered and logged (ocpp.FrameObserver).
func WithFrameObserver(f ocpp.FrameObserver) Option {
	return func(o *options) { o.frameObserver = f }
}

// WithMessageAuthorizer sets the decision point for messages: it is asked
// about every CALL and SEND a station sends, before its handler, and every
// CALL and SEND the server sends, before it is sent (ocpp.MessageAuthorizer
// says what it is given, what it holds and how it refuses). Without it every
// message goes on as the protocol says. A nil MessageAuthorizer, or a nil
// MessageAuthorizerFunc, makes New fail.
func WithMessageAuthorizer(a ocpp.MessageAuthorizer) Option {
	return func(o *options) { o.authorizer, o.authorizerSet = a, true }
}

// WithDecisionObserver sets the function that receives every decision of
// the server's decision points: the Authenticator's about each connection
// it is asked about, and the message authorizer's about each message
// (ocpp.Decision, ocpp.DecisionObserver). It is called synchronously and
// must return at once; one that panics is recovered and logged.
func WithDecisionObserver(f ocpp.DecisionObserver) Option {
	return func(o *options) { o.decisionObserver = f }
}
