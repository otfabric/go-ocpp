// SPDX-License-Identifier: MIT

package server

import (
	"crypto/tls"
	"log/slog"
	"net"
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
	// DefaultMaxAfterResponse is the default of WithMaxAfterResponse.
	DefaultMaxAfterResponse = 1024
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
	share              int
	keepAlive          net.KeepAliveConfig
	keepAliveSet       bool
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
	maxAfterResponse   int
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
// sending; onDisconnect runs after the connection has closed and the
// session is removed. Either may be nil. Both run on the goroutine of the
// HTTP request that carried the station's handshake, onDisconnect after
// onConnect has returned. Neither holds up the server: the session is
// removed, and its end observed, when its connection closes, whether or
// not onConnect has returned. Shutdown waits for both within its context
// and the response timeout, and counts a call it stops waiting for
// (Stats.SessionHandlersAbandoned). A
// session whose onConnect or onDisconnect still runs after it has ended
// still counts against WithMaxStations (Stats.Lingering). An onConnect or
// onDisconnect that does not return normally is recovered and logged with
// its stack; after onConnect the session goes on.
func WithSessionHandler(onConnect func(*Session), onDisconnect func(*Session, error)) Option {
	return func(o *options) { o.onConnect, o.onDisconnect = onConnect, onDisconnect }
}

// WithMaxStations limits the number of simultaneous sessions, and the
// number of stations whose Authenticator has not yet returned
// (DefaultMaxStations when n is zero or negative). Further connections are
// refused with HTTP 503 (ErrStationLimit). A session that has ended while
// its application code still runs (a handler, onConnect, onDisconnect)
// counts until that code returns (Stats.Lingering). It also limits the
// message authorizer's decisions in progress on incoming messages, an
// eighth of them (at least one) per station; a message over that limit is
// refused at once, like one whose decision timed out
// (ocpp.DecisionTimedOut, Stats.DecisionsRefused). When the server
// listens itself (ListenAndServe, Serve, ServeWith) it also limits the
// connections whose request has not reached the handler, TLS handshakes
// included; see Serve. One source has at most its share of all of these:
// see WithMaxStationsPerSource.
func WithMaxStations(n int) Option { return func(o *options) { o.maxStations = n } }

// WithMaxStationsPerSource limits what one source may hold at once to n:
// its requests in ServeHTTP (waiting for the Authenticator included), the
// Authenticator's calls that outlive their request until they return, and
// its sessions, also a session that has ended or was replaced while its
// application code still runs (Stats.Lingering), and, when the server
// listens itself (ListenAndServe, Serve, ServeWith), its connections from
// accept until they are closed, whatever they are doing. A source is the
// IPv4 address of the request's RemoteAddr (an IPv4-mapped IPv6 address
// is its IPv4 address), or its IPv6 /64; every RemoteAddr that is not an
// IP address is one source, shared by all of them. Behind a reverse proxy
// the source is the proxy's. Past the share a request is refused with
// HTTP 503 before the Authenticator is asked, and a connection is closed
// at accept (ErrStationLimit). Authenticated stations have no other share:
// a connection that replaces a session (ReplaceExisting) counts against
// its own source, and the session it replaces against the replaced one's
// until it is released: its connection is closed at once, and within
// ReplacedDrain, and its place is given back then, or, while application
// code of it still runs, when that returns.
//
// Zero means the default: one with one or two stations, and with three or
// more max(2, WithMaxStations/8), always below the total. With a share of
// one, a station that reconnects from the address of its open session is
// admitted once its previous connection is noticed closed (within
// DeadPeerBound on the server's own TCP listener, or sooner with
// WithPingInterval). n must be below WithMaxStations when that is above
// one (a total of one allows a share of one), and not negative, or New
// returns ocpp.ErrInvalidOption: no value lets one source take every
// place. Sites with more stations behind one address (an OCPP 2.0.1 Local
// Controller, a NAT) need a larger share.
func WithMaxStationsPerSource(n int) Option { return func(o *options) { o.share = n } }

// WithReplacePolicy sets the policy for a second connection with the same
// identity. The default is ReplaceExisting.
func WithReplacePolicy(p ReplacePolicy) Option { return func(o *options) { o.replace = p } }

// WithTLS makes ListenAndServe, Serve and ServeWith use TLS (security
// profiles 2 and 3; for profile 3 set ClientAuth and ClientCAs). They run
// the TLS handshakes themselves, counted and with a deadline (see Serve),
// so the callbacks of cfg (GetCertificate, VerifyPeerCertificate, ...) run
// within that bound. MinVersion is raised to TLS 1.2 if it is lower.
//
// WithTLS has no effect when the Server is mounted in an http.Server of
// the application that serves its listener itself: the TLS handshake is
// then the application's, and neither this server's budget nor its
// deadline applies to it or to the callbacks of the application's
// tls.Config. ServeWith serves the application's http.Server with them.
func WithTLS(cfg *tls.Config) Option { return func(o *options) { o.tlsConfig = cfg } }

// WithLogger sets the logger. Without it nothing is logged.
func WithLogger(l *slog.Logger) Option { return func(o *options) { o.logger = l } }

// WithMetrics sets the metrics callbacks. A callback that panics is
// recovered and logged with its stack (ocpp.Metrics).
func WithMetrics(m ocpp.Metrics) Option { return func(o *options) { o.metrics = m } }

// WithHandshakeTimeout bounds the TLS handshake and reading the HTTP
// request headers together, from the connection's accept, when the server
// listens itself (ListenAndServe, Serve, ServeWith), and the context of the
// Authenticator and the request's wait for it, and the closing handshake
// with a station that offered no supported subprotocol, whoever listens
// (DefaultHandshakeTimeout when d is zero or negative: no value makes the
// wait unbounded). A connection that does not become a session is closed
// within it.
func WithHandshakeTimeout(d time.Duration) Option {
	return func(o *options) { o.handshakeTimeout = d }
}

// WithResponseTimeout sets how long a CALL to a station waits for its
// response (DefaultResponseTimeout when d is zero or negative: no value
// disables it). It also bounds the drain of Shutdown, the wait of Shutdown
// for the session handlers, and a decision of the message authorizer.
func WithResponseTimeout(d time.Duration) Option {
	return func(o *options) { o.responseTimeout = d }
}

// WithMaxQueuedCalls sets how many calls to one station may wait for the
// outgoing slot before Call fails with ErrBusy.
func WithMaxQueuedCalls(n int) Option { return func(o *options) { o.maxQueuedCalls = n } }

// WithMaxMessageSize sets the largest message accepted, in bytes. A larger
// one closes the connection.
func WithMaxMessageSize(n int) Option { return func(o *options) { o.maxMessageSize = n } }

// WithWriteTimeout bounds writing one message to a station, and waiting
// for the pong of a ping (WithPingInterval). A station that stops reading
// makes the write fail, and its connection is closed as lost. Default 10 s
// (zero or negative); New refuses a value above DeadPeerBound
// (ocpp.ErrInvalidOption).
func WithWriteTimeout(d time.Duration) Option { return func(o *options) { o.writeTimeout = d } }

// WithMaxAfterResponse limits the functions registered with
// ocpp.AfterResponse that run at once, over all stations, to n, and an
// eighth of them (at least one) per station. A function over the limit is
// not run: AfterResponse returns false, and Stats.AfterResponseRefused
// counts it. Default DefaultMaxAfterResponse.
func WithMaxAfterResponse(n int) Option { return func(o *options) { o.maxAfterResponse = n } }

// WithPingInterval makes the server send a WebSocket ping to every station
// every d, and treat a connection as lost when the pong does not arrive
// within d or the write timeout (WithWriteTimeout), whichever is shorter. Stations usually ping (WebSocketPingInterval); a CSMS that
// pings too notices half-open connections from its side. Zero (the
// default) sends no pings.
//
// A pong is read only while the connection is read. Reading waits while
// the queue of a station's incoming CALLs and SENDs is full (16 messages,
// behind a handler that is slower than the station sends, as a burst of
// OCPP 2.1 SENDs can be, or behind WithIncomingRateLimit), unless a CALL
// of the server awaits its answer: a ping sent while reading waits is not
// counted, and the next one goes out d later. A connection that is half
// open is then noticed once reading goes on.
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
// once the bounded incoming queue (16 messages) is full, reading from the
// connection waits too, and with it the pongs (see WithPingInterval). While
// a CALL of the server awaits its answer, reading goes on, so that the
// answer is received, and the messages read are queued beyond that, up to
// 256 messages or 16 times the message size limit. Past that, while the
// answer is awaited, a SEND of the station is dropped, logged at Warn and
// counted (Stats.SendsDropped), and a CALL closes the connection with
// status 1008 (policy violation). Zero (the default) sets no limit. perSecond must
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

// WithFrameObserver sees every frame sent and received. It is called on a
// goroutine of the server, with a copy of the frame, never on the
// connection's, so one that is slow holds up no connection: what does not
// fit the bounded queue of observations is dropped and counted
// (Stats.ObservationsDropped). One that panics is recovered and logged
// (ocpp.FrameObserver).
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
// (ocpp.Decision, ocpp.DecisionObserver). It is called on a goroutine of
// the server from the bounded queue of observations, like WithMetrics and
// WithFrameObserver; one that panics is recovered and logged.
func WithDecisionObserver(f ocpp.DecisionObserver) Option {
	return func(o *options) { o.decisionObserver = f }
}
