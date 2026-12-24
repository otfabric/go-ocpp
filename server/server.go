// SPDX-License-Identifier: MIT

// Package server is the CSMS role of OCPP (OCPP 1.6: Central System): it
// accepts charging stations' connections, answers their CALLs and sends
// CALLs to them.
//
// A Server is an http.Handler: mount it in an application's http.Server or
// mux under any path, or let it listen with ListenAndServe. The station
// identity is the last path segment of the URL.
package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/internal/engine"
	"github.com/otfabric/go-ocpp/internal/hooks"
	"github.com/otfabric/go-ocpp/internal/obsq"
	"github.com/otfabric/go-ocpp/internal/transport"
	"github.com/otfabric/go-ocpp/ocppj"
)

// ErrReplaced is the Err of a session closed because the station connected
// again (ReplaceExisting). It wraps ocpp.ErrClosed.
var ErrReplaced = fmt.Errorf("%w: replaced by a new connection of the station", ocpp.ErrClosed)

// The reasons for which the server refuses a connection, wrapped in the
// error that Metrics.OnConnectFailed gets (errors.Is). The checks run in
// the order of ServeHTTP: identity, Origin, authentication, subprotocol,
// shutdown, an identity already connected, the station limit, the
// WebSocket handshake. A refusal for a reason after ErrNotAuthenticated is
// a connection the authenticator allowed.
var (
	// ErrInvalidIdentity: the URL does not end with a station identity
	// (HTTP 404), or, on an OCPP 2.x connection, the identity is not an
	// identifierString of at most 48 characters without ":" (HTTP 400).
	ErrInvalidIdentity = errors.New("ocpp: invalid station identity")
	// ErrOriginRefused: a browser's Origin names another host and
	// WithOriginPatterns does not allow it (HTTP 403).
	ErrOriginRefused = errors.New("ocpp: origin not allowed")
	// ErrNotAuthenticated: the Authenticator refused (HTTP 404 for
	// ErrUnknownStation, the code of a *StatusError, else 401), or did not
	// return normally (HTTP 500; the error wraps ocpp.ErrHandlerPanic too).
	// The Authenticator's own error is wrapped next to it.
	ErrNotAuthenticated = errors.New("ocpp: authentication refused")
	// ErrAlreadyConnected: RejectNew, and the identity has a session or a
	// connection being admitted (HTTP 409).
	ErrAlreadyConnected = errors.New("ocpp: station already connected")
	// ErrStationLimit: WithMaxStations sessions exist, or WithMaxStations
	// stations wait for the Authenticator (HTTP 503), or the request's
	// source holds its share (WithMaxStationsPerSource; HTTP 503). It is
	// also the error reported for a connection that Serve, ListenAndServe
	// or ServeWith closed at accept, past the budget of connections that
	// wait for their request or past its source's share.
	ErrStationLimit = errors.New("ocpp: station limit reached")
)

// Server is a CSMS endpoint for any number of charging stations. It is safe
// for concurrent use.
type Server struct {
	o   options
	log *slog.Logger

	mu        sync.Mutex
	sessions  map[string]*Session
	admitting int            // connections past the checks, not yet registered
	inFlight  map[string]int // the same, by identity
	// deciding counts the requests whose Authenticator has not returned. A
	// unit is taken before the Authenticator runs and released when it
	// returns, also by panic or runtime.Goexit; at WithMaxStations a
	// request is refused with HTTP 503 before the Authenticator is asked.
	deciding int
	// heldBy counts, by source (sourceOf), the requests in ServeHTTP, the
	// Authenticator's calls that outlive their request, and the sessions, from the start of the admission until the session is
	// released (its application code has returned, also after it ended
	// or was replaced). At the share (WithMaxStationsPerSource) a request
	// is refused with HTTP 503 before the Authenticator is asked.
	heldBy    map[string]int
	closing   bool
	listeners []*http.Server
	// active counts the ServeHTTP goroutines in the library's part of their
	// work (admission, and the wait for a session's connection to close),
	// which Shutdown waits for; not while they run onConnect or
	// onDisconnect (inHandler).
	active int
	// lingering counts the sessions that have ended (or were replaced)
	// whose application code still runs: a handler on their dispatcher, or
	// onConnect or onDisconnect on their ServeHTTP. They count against
	// WithMaxStations until it returns.
	lingering int
	// inHandler holds the sessions whose call of onConnect or onDisconnect
	// runs, which Shutdown waits for, and handlersAbandoned counts the
	// calls it stopped waiting for (Stats.SessionHandlersAbandoned).
	inHandler         map[*Session]struct{}
	handlersAbandoned uint64
	// connsAbandoned counts the sessions whose connection had not closed
	// when Shutdown or Close stopped waiting for it, each session once.
	connsAbandoned uint64
	// closeCtx ends when Shutdown or Close begins: the Authenticator's
	// decisions then end (authenticate), and with them the requests'
	// wait for them.
	closeCtx    context.Context
	closeCancel context.CancelFunc

	// obs delivers the observations (Metrics, the frame and decision
	// observers, the log records) off the goroutines that make them.
	obs *obsq.Queue
	// after and decisions bound the AfterResponse functions and the
	// decisions of the message authorizer on incoming messages.
	after, decisions *engine.Limit
	// The counts of Stats that the engine, the TLS handshakes and the
	// Authenticator's requests keep (Stats documents each).
	decisionTimeouts, decisionsAbandoned, dispatchAbandoned, sendsDropped atomic.Uint64
	authAbandoned, sourceRefused                                          atomic.Uint64
	// accept is kept by the acceptors of Serve, ListenAndServe and
	// ServeWith.
	accept acceptCounts
}

// New returns a Server.
func New(opts ...Option) (*Server, error) {
	o := options{}
	for _, opt := range opts {
		opt(&o)
	}
	if len(o.handlers) == 0 {
		return nil, fmt.Errorf("%w: no OCPP version: use WithHandler", ocpp.ErrInvalidOption)
	}
	for v, d := range o.handlers {
		if !v.Valid() || d == nil {
			return nil, fmt.Errorf("%w: invalid version or nil dispatcher", ocpp.ErrInvalidOption)
		}
	}
	if f, ok := o.auth.(AuthenticatorFunc); ok && f == nil {
		return nil, fmt.Errorf("%w: a nil AuthenticatorFunc", ocpp.ErrInvalidOption)
	}
	if o.authorizerSet {
		if f, ok := o.authorizer.(ocpp.MessageAuthorizerFunc); o.authorizer == nil || (ok && f == nil) {
			return nil, fmt.Errorf("%w: WithMessageAuthorizer with a nil authorizer", ocpp.ErrInvalidOption)
		}
	}
	if o.auth == nil && !o.noAuth {
		return nil, fmt.Errorf("%w: no authenticator: use WithAuthenticator, or WithoutAuthentication on closed networks", ocpp.ErrInvalidOption)
	}
	if o.auth != nil && o.noAuth {
		return nil, fmt.Errorf("%w: WithAuthenticator and WithoutAuthentication together", ocpp.ErrInvalidOption)
	}
	if o.replace != ReplaceExisting && o.replace != RejectNew {
		return nil, fmt.Errorf("%w: unknown replace policy", ocpp.ErrInvalidOption)
	}
	if o.maxStations <= 0 {
		o.maxStations = DefaultMaxStations
	}
	switch n := o.share; {
	case n < 0:
		return nil, fmt.Errorf("%w: WithMaxStationsPerSource(%d) is negative", ocpp.ErrInvalidOption, n)
	case n == 0:
		o.share = defaultShare(o.maxStations)
	case n > 1 && n >= o.maxStations:
		// A source must not be able to take every place; with a total of
		// one, its one place is the whole.
		return nil, fmt.Errorf("%w: WithMaxStationsPerSource(%d) is not below WithMaxStations (%d)", ocpp.ErrInvalidOption, n, o.maxStations)
	}
	if o.handshakeTimeout <= 0 {
		o.handshakeTimeout = DefaultHandshakeTimeout
	}
	ka, err := keepAliveOption(&o)
	if err != nil {
		return nil, err
	}
	o.keepAlive = ka
	if o.writeTimeout <= 0 {
		o.writeTimeout = engine.DefaultWriteTimeout
	}
	if o.writeTimeout > DeadPeerBound {
		return nil, fmt.Errorf("%w: WithWriteTimeout(%s) is above DeadPeerBound (%s)", ocpp.ErrInvalidOption, o.writeTimeout, DeadPeerBound)
	}
	if o.responseTimeout <= 0 {
		o.responseTimeout = DefaultResponseTimeout
	}
	if o.maxQueuedCalls <= 0 {
		o.maxQueuedCalls = DefaultMaxQueuedCalls
	}
	if o.maxMessageSize <= 0 {
		o.maxMessageSize = DefaultMaxMessageSize
	}
	if o.pingInterval < 0 || o.maxBadMessages < 0 || o.incomingRate < 0 || o.incomingBurst < 0 {
		return nil, fmt.Errorf("%w: ping interval, bad message limit and rate limit must not be negative", ocpp.ErrInvalidOption)
	}
	if math.IsNaN(o.incomingRate) || math.IsInf(o.incomingRate, 0) {
		return nil, fmt.Errorf("%w: the incoming rate limit must be a finite number", ocpp.ErrInvalidOption)
	}
	if o.maxAfterResponse <= 0 {
		o.maxAfterResponse = DefaultMaxAfterResponse
	}
	// Every observation (the Metrics, the frame and decision observers,
	// the log records) is delivered by goroutines of the library from a
	// bounded queue, the security facts on a lane of their own (obsq,
	// OBS-R03): no goroutine of a connection, of the admission or of
	// the accept loop waits for application code to observe, and one that
	// blocks holds up only that delivery; what does not fit is dropped and
	// counted (Stats.ObservationsDropped), and the next delivery says so.
	q := obsq.New()
	var appLog *slog.Logger // the application's own, for the delivering goroutine
	log := slog.New(slog.DiscardHandler)
	if o.logger != nil {
		appLog = o.logger.With("component", "ocpp.server")
		log = obsq.Logger(q, o.logger)
	}
	log = log.With("component", "ocpp.server")
	q.OnDrop = func(n uint64, security bool) {
		if appLog != nil {
			appLog.Warn("observations dropped: an observation callback or the log handler is slower than what is observed", "count", n,
				"security", security)
		}
	}
	q.OnPanic = func(what string, v any, stack []byte) {
		if appLog != nil {
			appLog.Error("observation callback panicked; recovered", "callback", what, "panic", obsq.PanicText(v), "stack", string(stack))
		}
	}
	q.OnCoalesce = func(k obsq.Key, n uint64) {
		if appLog != nil {
			appLog.Warn("connection refusals not reported one by one: too many from one source", "source", k.Source, "reason", k.Kind, "count", n)
		}
	}
	o.logger = log // the engine's entries carry the component too
	o.metrics = obsq.Metrics(q, o.metrics)
	o.frameObserver = obsq.FrameObserver(q, o.frameObserver)
	o.decisionObserver = obsq.DecisionObserver(q, o.decisionObserver)
	if d, ok := o.handlers[ocpp.V21]; ok {
		hooks.CheckSendDispatcher(d, log)
	}
	closeCtx, closeCancel := context.WithCancel(context.Background())
	return &Server{o: o, log: log, sessions: map[string]*Session{}, inFlight: map[string]int{}, heldBy: map[string]int{}, inHandler: map[*Session]struct{}{},
		obs: q, after: engine.NewLimit(o.maxAfterResponse, shareOf(o.maxAfterResponse)), decisions: engine.NewLimit(o.maxStations, shareOf(o.maxStations)),
		closeCtx: closeCtx, closeCancel: closeCancel}, nil
}

// Versions returns the versions the server accepts, newest first.
func (s *Server) Versions() []ocpp.Version {
	var vs []ocpp.Version
	for _, v := range []ocpp.Version{ocpp.V21, ocpp.V201, ocpp.V16} {
		if s.o.handlers[v] != nil {
			vs = append(vs, v)
		}
	}
	return vs
}

// Station returns the session of the station with the given identity. The
// session is registered just after the WebSocket handshake completes, so a
// station's Connect can return a moment before Station finds it: to act on a
// new session, use the onConnect function of WithSessionHandler.
func (s *Server) Station(id string) (*Session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[id]
	return sess, ok
}

// Stations returns the current sessions, ordered by identity.
func (s *Server) Stations() []*Session {
	s.mu.Lock()
	out := make([]*Session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		out = append(out, sess)
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

// ServeHTTP accepts one station's WebSocket connection and serves it until
// it ends. Before the upgrade it authenticates and applies the limits; a
// refusal is an HTTP error response, reported to Metrics.OnConnectFailed
// with an error that says why (ErrInvalidIdentity, ErrOriginRefused,
// ErrNotAuthenticated, ErrAlreadyConnected, ErrStationLimit, and others
// below). A station that offers no supported subprotocol gets a completed
// handshake without one, and the connection is closed at once (OCPP-J 1.6
// §3.1.2; 2.x Part 4 §3.2), within WithHandshakeTimeout.
//
// Nothing more is read of a request that is refused: the connection is
// closed once the refusal is written, also when the station announced a
// request body it does not send.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	upgraded := false
	defer func() {
		if !upgraded {
			answered(w)
		}
	}()
	info := ocpp.ConnInfo{Role: ocpp.CSMS, RemoteAddr: r.RemoteAddr}
	id, ok := stationID(r.URL)
	if !ok {
		s.refuse(w, s.log.With("remote", r.RemoteAddr), info, http.StatusNotFound, "the URL must end with the station identity",
			fmt.Errorf("%w: the URL does not end with a station identity", ErrInvalidIdentity), early(info, "identity"))
		return
	}
	log := s.log.With("station_id", id, "remote", r.RemoteAddr)
	info.StationID = id

	v, supported := s.selectVersion(r.Header)
	info.Version = v
	if supported && v != ocpp.V16 && !validIdentity(id) {
		// 2.x Part 4 §3.1.1: an identifierString without ":", at most 48
		// characters. What the CSMS does with another is not specified;
		// refusing it is an implementation choice (ARCHITECTURE.md).
		s.refuse(w, log, info, http.StatusBadRequest, "invalid station identity",
			fmt.Errorf("%w: station identity %q is not an OCPP 2.x identity", ErrInvalidIdentity, id), early(info, "identity"))
		return
	}
	// The Origin check of the upgrade, done before the authenticator runs,
	// so that a cross-origin browser request never reaches it.
	if err := transport.CheckOrigin(r, s.o.originPatterns); err != nil {
		s.refuse(w, log, info, http.StatusForbidden, http.StatusText(http.StatusForbidden), fmt.Errorf("%w: %w", ErrOriginRefused, err),
			early(info, "origin"))
		return
	}
	// From here the request counts against its source's share until it
	// ends without a session, its session is released, or, when it stopped
	// waiting for the Authenticator first, the Authenticator returns.
	src := sourceOf(r.RemoteAddr)
	if !s.holdSource(w, log, info, src) {
		return
	}
	held := true
	defer func() {
		if held {
			s.mu.Lock()
			s.releaseSourceLocked(src)
			s.mu.Unlock()
		}
	}()
	if s.o.auth != nil {
		if !s.reserveDecision(w, log, info) {
			return
		}
		res, running := s.authenticate(r, id, src, info, log)
		held = !running
		if res.outcome != ocpp.DecisionAllowed {
			if res.basic {
				w.Header().Set("WWW-Authenticate", `Basic realm="OCPP", charset="UTF-8"`)
			}
			s.refuse(w, log, info, res.status, res.msg, res.refusal, obsq.Security())
			return
		}
	}
	if !supported {
		err := fmt.Errorf("%w: offered %q", ocpp.ErrUnsupportedVersion, r.Header.Values("Sec-WebSocket-Protocol"))
		s.o.metrics.OnConnectFailed(info, err)
		log.Warn("connection refused", "error", err)
		if conn, aerr := transport.Accept(w, r, transport.AcceptOptions{}); aerr == nil {
			upgraded = true
			s.unsupported(conn)
		}
		return
	}

	s.mu.Lock()
	// A connection of the identity that is past the checks but not yet
	// registered counts as connected: otherwise two connections racing in
	// would both pass RejectNew, and the second would replace the first.
	existing := s.sessions[id] != nil || s.inFlight[id] > 0
	switch {
	case s.closing:
		s.mu.Unlock()
		s.refuse(w, log, info, http.StatusServiceUnavailable, "shutting down", ocpp.ErrClosed, obsq.Class{})
		return
	case existing && s.o.replace == RejectNew:
		s.mu.Unlock()
		s.refuse(w, log, info, http.StatusConflict, "station already connected", ErrAlreadyConnected, obsq.Class{})
		return
	case len(s.sessions)+s.admitting+s.lingering >= s.o.maxStations+replaces(existing):
		// A replacement takes the place of the session it replaces, which
		// lingers until its connection has closed; the sessions it left
		// lingering before count.
		s.mu.Unlock()
		s.refuse(w, log, info, http.StatusServiceUnavailable, "too many stations", ErrStationLimit, obsq.Class{})
		return
	}
	s.admitting++
	s.inFlight[id]++
	s.active++
	s.mu.Unlock()
	inActive := true
	defer func() {
		if inActive {
			s.leave()
		}
	}()

	// A CSMS SHALL support RFC 7692 compression (2.0.1 Part 4 §3.3, 2.1
	// §3.4); it is used when the station offers it.
	conn, err := transport.Accept(w, r, transport.AcceptOptions{Subprotocol: v.Subprotocol(), ReadLimit: int64(s.o.maxMessageSize), Compression: true,
		OriginPatterns: s.o.originPatterns})
	upgraded = err == nil
	if err != nil {
		s.mu.Lock()
		s.admitted(id)
		s.mu.Unlock()
		s.o.metrics.OnConnectFailed(info, err)
		log.Warn("WebSocket handshake failed", "error", err)
		return
	}

	// The session holds the source's place until it is released, a
	// replacement too: the session it replaces keeps its own source's.
	sess := &Session{srv: s, id: id, version: v, remote: r.RemoteAddr, sessionID: engine.NewUUID(), connectedAt: time.Now(), tls: r.TLS,
		compression: conn.Compression(), holds: 2, src: src}
	held = false
	info.SessionID = sess.sessionID
	info.Compression = sess.compression
	sess.ep = engine.New(conn, engine.Config{
		Info:               info,
		Peer:               sess,
		Dispatcher:         s.o.handlers[v],
		ResponseTimeout:    s.o.responseTimeout,
		MaxQueuedCalls:     s.o.maxQueuedCalls,
		Limits:             ocppj.Limits{MaxFrameSize: s.o.maxMessageSize},
		WriteTimeout:       s.o.writeTimeout,
		PingInterval:       s.o.pingInterval,
		PongTimeout:        min(s.o.pingInterval, s.o.writeTimeout),
		MaxBadMessages:     s.o.maxBadMessages,
		IncomingRate:       s.o.incomingRate,
		IncomingBurst:      s.o.incomingBurst,
		Logger:             s.o.logger,
		Metrics:            s.o.metrics,
		CallInterceptor:    s.o.callInterceptor,
		HandlerInterceptor: s.o.handlerInterceptor,
		FrameObserver:      s.o.frameObserver,
		Authorizer:         s.o.authorizer,
		DecisionObserver:   s.o.decisionObserver,
		DecisionBudget:     s.decisions.For(id),
		DecisionTimeouts:   &s.decisionTimeouts,
		DecisionsAbandoned: &s.decisionsAbandoned,
		SecurityContext:    obsq.WithClass(context.Background(), obsq.Security()),
		HandlersAbandoned:  &s.dispatchAbandoned,
		SendsDropped:       &s.sendsDropped,
		AfterBudget:        s.after.For(id),
		// Library code only, on the goroutine of the connection that
		// returned last: the session is removed, and its end observed, when
		// its connection has closed, whatever application code still runs
		// (a handler on its dispatcher, onConnect on this goroutine).
		OnIOEnd: func() { s.closed(sess, info, log) },
		OnDone:  func() { s.release(sess) },
	})

	s.mu.Lock()
	s.admitted(id)
	if s.closing {
		s.mu.Unlock()
		sess.ep.CloseWith(ocpp.ErrClosed, transport.StatusGoingAway, "shutting down")
		<-sess.ep.IODone()
		s.release(sess)
		return
	}
	old := s.sessions[id]
	s.sessions[id] = sess
	sess.registered = true
	if old != nil {
		s.lingerLocked(old)
	}
	s.mu.Unlock()
	sess.ep.Start()
	// From here the session is registered. The report of its end to
	// onDisconnect is deferred, so that application code on this goroutine
	// that does not return normally (an onConnect that calls
	// runtime.Goexit) cannot keep it from being reported. Its removal does
	// not wait for this goroutine (closed).
	defer func() {
		if !inActive {
			s.enter()
			inActive = true
		}
		<-sess.ep.IODone() // bounded: Close and the closing handshake
		if s.o.onDisconnect != nil {
			s.leaveFor(sess)
			inActive = false
			s.disconnected(log, sess, sess.reported()) // and releases sess
		} else {
			s.leave()
			inActive = false
			s.release(sess)
		}
	}()
	if old != nil {
		log.Info("session replaced", "old_session_id", old.sessionID)
		// Closed at once; the closing handshake is cut short at
		// ReplacedDrain, whatever the station does.
		old.ep.CloseWithin(ErrReplaced, transport.StatusPolicy, "replaced by a new connection", ReplacedDrain)
	}

	s.o.metrics.OnConnect(info)
	log.Info("station connected", "ocpp_version", v.String(), "session_id", sess.sessionID)
	if s.o.onConnect != nil {
		// Shutdown waits for onConnect within its bound, not as part of
		// the library's work (active): it may call Shutdown.
		s.leaveFor(sess)
		inActive = false
		s.connected(log, sess, &inActive)
	}
}

// answered ends the reading of a request that was answered without an
// upgrade: its refusal asks for the connection to be closed (Connection:
// close), and net/http would first read up to 256 KiB of the body the
// station announced, without a deadline.
func answered(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now())
}

// unsupported closes conn, of a station that offered no supported
// subprotocol, with 1008. Its closing handshake ends at
// WithHandshakeTimeout, or at once at Shutdown or Close, which wait for
// it.
func (s *Server) unsupported(conn transport.Conn) {
	s.enter()
	defer s.leave()
	ctx, cancel := context.WithTimeout(s.closeCtx, s.o.handshakeTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, conn.Abort)
	defer stop()
	_ = conn.Close(transport.StatusPolicy, "no supported OCPP subprotocol")
}

// replaces is the place a connection that replaces a session of its
// identity takes over from it.
func replaces(existing bool) int {
	if existing {
		return 1
	}
	return 0
}

// enter and leave count a ServeHTTP goroutine in, and out of, the part of
// its work that Shutdown waits for.
func (s *Server) enter() {
	s.mu.Lock()
	s.active++
	s.mu.Unlock()
}

func (s *Server) leave() {
	s.mu.Lock()
	s.active--
	s.mu.Unlock()
}

// leaveFor is leave before a call of a session handler for sess, which it
// counts as running in the same step, so that Shutdown, which waits for
// both, sees the goroutine in one of the two.
func (s *Server) leaveFor(sess *Session) {
	s.mu.Lock()
	s.active--
	s.inHandler[sess] = struct{}{}
	sess.abandoned = false
	s.mu.Unlock()
}

// disconnected reports the end of sess to onDisconnect, and then, when the
// call has returned (also by panic or runtime.Goexit), releases the hold
// of the call on sess with its removal from inHandler, so that a Shutdown
// that sees no call running sees no lingering for it either.
//
// One that does not return normally is logged, like onConnect: a panic is
// recovered here, not left to the HTTP server that runs the request.
func (s *Server) disconnected(log *slog.Logger, sess *Session, cause error) {
	returned := false
	defer func() {
		s.mu.Lock()
		delete(s.inHandler, sess)
		s.releaseLocked(sess)
		s.mu.Unlock()
		if r := recover(); r != nil {
			log.Error("session handler panic", "session_id", sess.sessionID, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
		} else if !returned {
			log.Error("session handler did not return normally (runtime.Goexit)", "session_id", sess.sessionID)
		}
	}()
	s.o.onDisconnect(sess, cause)
	returned = true
}

// abandonHandlers counts the calls of the session handlers that still run
// as abandoned, each call once, and returns how many still run.
func (s *Server) abandonHandlers() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sess := range s.inHandler {
		if !sess.abandoned {
			sess.abandoned = true
			s.handlersAbandoned++
		}
	}
	return len(s.inHandler)
}

// await waits until done, called with s.mu held, reports true, or ctx ends.
func (s *Server) await(ctx context.Context, done func() bool) error {
	t := time.NewTicker(2 * time.Millisecond)
	defer t.Stop()
	for {
		s.mu.Lock()
		ok := done()
		s.mu.Unlock()
		if ok {
			return nil
		}
		select {
		case <-t.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// closed removes the session sess once its connection has closed and
// observes its end. It runs on the connection's last I/O goroutine, and
// calls no application code: the observations are queued.
func (s *Server) closed(sess *Session, info ocpp.ConnInfo, log *slog.Logger) {
	s.mu.Lock()
	if s.sessions[sess.id] == sess {
		delete(s.sessions, sess.id)
	}
	s.lingerLocked(sess)
	registered := sess.registered
	s.mu.Unlock()
	if !registered {
		return // closed by Shutdown before it was registered: not connected
	}
	cause := sess.ep.Err()
	s.o.metrics.OnDisconnect(info, sess.reported())
	log.Info("station disconnected", "session_id", sess.sessionID, "cause", cause)
}

// lingerLocked counts sess, which is no longer registered, against
// WithMaxStations for as long as its application code runs (release).
// s.mu is held.
func (s *Server) lingerLocked(sess *Session) {
	if sess.holds > 0 && !sess.lingering {
		sess.lingering = true
		s.lingering++
	}
}

// release ends one of the two holds of sess: its dispatcher has returned
// (with the handler it ran), or its ServeHTTP has (with onConnect and
// onDisconnect).
func (s *Server) release(sess *Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releaseLocked(sess)
}

// releaseLocked is release with s.mu held. The second gives back the
// session's place in its source's share.
func (s *Server) releaseLocked(sess *Session) {
	if sess.holds--; sess.holds == 0 {
		s.releaseSourceLocked(sess.src)
		if sess.lingering {
			sess.lingering = false
			s.lingering--
		}
	}
}

// holdSource takes a place of the share of src for the request, or
// refuses it with HTTP 503 at once when src already holds its share.
func (s *Server) holdSource(w http.ResponseWriter, log *slog.Logger, info ocpp.ConnInfo, src string) bool {
	s.mu.Lock()
	if n := s.heldBy[src]; n >= s.o.share {
		s.mu.Unlock()
		s.sourceRefused.Add(1)
		s.refuse(w, log, info, http.StatusServiceUnavailable, "too many stations",
			fmt.Errorf("%w: %d connections from %s", ErrStationLimit, n, src), early(info, "busy"))
		return false
	}
	s.heldBy[src]++
	s.mu.Unlock()
	return true
}

// releaseSourceLocked gives back a place of the share of src. s.mu is
// held.
func (s *Server) releaseSourceLocked(src string) {
	if s.heldBy[src]--; s.heldBy[src] <= 0 {
		delete(s.heldBy, src)
	}
}

// authResult is how a decision of the Authenticator ended, and how the
// station's request is answered when it refuses.
type authResult struct {
	outcome ocpp.DecisionOutcome
	err     error  // the decision's error, as the decision observer gets it
	status  int    // the HTTP status of the refusal
	msg     string // its text
	refusal error  // the refusal, as Metrics.OnConnectFailed gets it
	basic   bool   // the refusal asks for Basic credentials (401)
}

// pendingAuth is a decision of the Authenticator that the station's
// request waits for.
type pendingAuth struct {
	mu   sync.Mutex
	res  *authResult // set when the Authenticator has returned
	gone bool        // set when the request stopped waiting first
}

// authenticate asks the Authenticator about the station's request and
// reports the decision to the decision observer. It returns how the
// decision ended and, unless the station is allowed, how to refuse it, and
// whether the Authenticator still runs: runAuthenticator then gives back
// the request's place in the share of src, and the caller does not.
//
// The Authenticator runs on a goroutine of its own, holding the unit of
// reserveDecision, and its source's place (holdSource) once the request
// has stopped waiting, until it returns, however it returns. The request waits
// for it at most WithHandshakeTimeout, and not past the start of Shutdown
// or Close, or the end of the request: then the station is refused with
// HTTP 503 (DecisionTimedOut, or DecisionEnded) without waiting any more,
// and the call is counted as abandoned (Stats.AuthenticationsAbandoned);
// its decision, when it comes, is ignored and logged. An allow that
// arrives as the wait ends refuses as well: a decision that came too late
// never admits a station. An Authenticator that panics or calls
// runtime.Goexit refuses (DecisionFailed, HTTP 500); so does a refusal
// whose error panics or calls runtime.Goexit while the server reads it
// (errors.Is and errors.As, for its status).
func (s *Server) authenticate(r *http.Request, id, src string, info ocpp.ConnInfo, log *slog.Logger) (res authResult, running bool) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), s.o.handshakeTimeout)
	defer cancel()
	stop := context.AfterFunc(s.closeCtx, cancel)
	defer stop()
	user, pass, hasBasic := r.BasicAuth()
	req := ConnectRequest{
		StationID: id, Username: user, Password: Secret(pass), HasBasicAuth: hasBasic,
		TLS: r.TLS, RemoteAddr: r.RemoteAddr, Request: r,
	}
	p := &pendingAuth{}
	decided := make(chan struct{})
	go s.runAuthenticator(ctx, req, src, log, p, decided)
	select {
	case <-decided:
	case <-ctx.Done():
	}
	p.mu.Lock()
	got := p.res
	if got == nil {
		p.gone = true
	}
	p.mu.Unlock()
	switch {
	// closeCtx is read itself: the AfterFunc that cancels ctx when it ends
	// runs on a goroutine of its own, so ctx may not have ended yet when an
	// allow arrives after Shutdown or Close began.
	case got != nil && (got.outcome != ocpp.DecisionAllowed || (ctx.Err() == nil && s.closeCtx.Err() == nil)):
		res = *got
	default:
		if got == nil {
			s.authAbandoned.Add(1)
			log.Warn("authenticator did not decide in time; refused", "elapsed", time.Since(start))
		}
		res = s.notDecided(r)
	}
	if o := s.o.decisionObserver; o != nil {
		o(ocpp.Decision{Info: ocpp.CallInfo{ConnInfo: info}, Outcome: res.outcome, Err: res.err, Duration: time.Since(start)})
	}
	return res, got == nil
}

// notDecided is the refusal of a request whose wait for the Authenticator
// ended before an allow that counts: the request ended, Shutdown or Close
// began, or WithHandshakeTimeout passed.
func (s *Server) notDecided(r *http.Request) authResult {
	var err error
	outcome := ocpp.DecisionEnded
	switch {
	case r.Context().Err() != nil:
		// The station's request ended (it left, or the HTTP server closed
		// its connection).
		err = fmt.Errorf("%w: %w", ocpp.ErrDecisionEnded, r.Context().Err())
	case s.closeCtx.Err() != nil:
		err = fmt.Errorf("%w: %w", ocpp.ErrDecisionEnded, ocpp.ErrClosed)
	default:
		outcome = ocpp.DecisionTimedOut
		err = fmt.Errorf("%w: no decision of the Authenticator within the handshake timeout (%s): %w", ocpp.ErrTimeout, s.o.handshakeTimeout,
			context.DeadlineExceeded)
	}
	return authResult{outcome: outcome, err: err, status: http.StatusServiceUnavailable, msg: http.StatusText(http.StatusServiceUnavailable), refusal: err}
}

// runAuthenticator calls the Authenticator for req and records its
// decision in p, on a goroutine of its own. The unit of reserveDecision is
// released when it returns, however it returns, and so is the request's
// place in the share of src when the request no longer waits.
func (s *Server) runAuthenticator(ctx context.Context, req ConnectRequest, src string, log *slog.Logger, p *pendingAuth, decided chan struct{}) {
	var res authResult
	returned := false
	defer func() {
		if v := recover(); v != nil {
			log.Error("authenticator did not return normally; refused", "panic", fmt.Sprint(v), "stack", string(debug.Stack()))
			res = authFailed(fmt.Errorf("%w: %v", ocpp.ErrHandlerPanic, v))
		} else if !returned {
			log.Error("authenticator did not return normally (runtime.Goexit); refused")
			res = authFailed(fmt.Errorf("%w: runtime.Goexit", ocpp.ErrHandlerPanic))
		}
		s.releaseDecision()
		p.mu.Lock()
		p.res = &res
		gone := p.gone
		p.mu.Unlock()
		close(decided)
		if gone {
			s.mu.Lock()
			s.releaseSourceLocked(src)
			s.mu.Unlock()
			log.Warn("authenticator decided after the station was refused; ignored", "outcome", res.outcome.String())
		}
	}()
	res = authDecided(s.o.auth.Authenticate(ctx, req))
	returned = true
}

// authDecided is the result of a decision the Authenticator returned. It
// reads err, the Authenticator's, which runAuthenticator contains.
func authDecided(err error) authResult {
	switch {
	case err == nil:
		return authResult{outcome: ocpp.DecisionAllowed}
	case errors.Is(err, ErrUnknownStation):
		// OCPP-J 1.6 §3.1.2, 2.x Part 4 §3.2: an identity the CSMS does
		// not recognise SHOULD get 404.
		return authResult{outcome: ocpp.DecisionRefused, err: err, status: http.StatusNotFound, msg: "unknown station",
			refusal: fmt.Errorf("%w: %w", ErrNotAuthenticated, err)}
	case errors.As(err, new(*StatusError)) && statusOf(err) != http.StatusUnauthorized:
		code := statusOf(err)
		return authResult{outcome: ocpp.DecisionRefused, err: err, status: code, msg: http.StatusText(code),
			refusal: fmt.Errorf("%w: %w", ErrNotAuthenticated, err)}
	}
	return authResult{outcome: ocpp.DecisionRefused, err: err, status: http.StatusUnauthorized, msg: "unauthorized", basic: true,
		refusal: fmt.Errorf("%w: %w", ErrNotAuthenticated, err)}
}

// authFailed is the result of an Authenticator that did not return
// normally: refused with HTTP 500.
func authFailed(err error) authResult {
	return authResult{outcome: ocpp.DecisionFailed, err: err, status: http.StatusInternalServerError,
		msg: http.StatusText(http.StatusInternalServerError), refusal: fmt.Errorf("%w: %w", ErrNotAuthenticated, err)}
}

// reserveDecision takes one unit of the Authenticator's budget for the
// request, or refuses it with HTTP 503 at once: when the server is closing,
// or when WithMaxStations requests already wait for the Authenticator. A
// source has no more of them than its share: the request holds its place
// already (holdSource), and a call that outlives it keeps that place.
// runAuthenticator releases the unit.
func (s *Server) reserveDecision(w http.ResponseWriter, log *slog.Logger, info ocpp.ConnInfo) bool {
	s.mu.Lock()
	switch {
	case s.closing:
		s.mu.Unlock()
		s.refuse(w, log, info, http.StatusServiceUnavailable, "shutting down", ocpp.ErrClosed, early(info, "closing"))
		return false
	case s.deciding >= s.o.maxStations:
		n := s.deciding
		s.mu.Unlock()
		s.refuse(w, log, info, http.StatusServiceUnavailable, "too many stations",
			fmt.Errorf("%w: %d authentications in progress", ErrStationLimit, n), early(info, "busy"))
		return false
	}
	s.deciding++
	s.mu.Unlock()
	return true
}

// releaseDecision returns the unit reserveDecision took.
func (s *Server) releaseDecision() {
	s.mu.Lock()
	s.deciding--
	s.mu.Unlock()
}

// connected runs the onConnect function of WithSessionHandler. One that
// does not return normally is logged, like a handler: a panic is recovered,
// and after runtime.Goexit the session goes on, with its end reported by
// the deferred code of ServeHTTP.
func (s *Server) connected(log *slog.Logger, sess *Session, inActive *bool) {
	returned := false
	defer func() {
		// The goroutine goes back to the library's work (the wait for the
		// connection to close) in the same step, so that Shutdown sees it
		// in one of the two.
		s.mu.Lock()
		delete(s.inHandler, sess)
		s.active++
		s.mu.Unlock()
		*inActive = true
		if r := recover(); r != nil {
			log.Error("session handler panic", "session_id", sess.sessionID, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
		} else if !returned {
			log.Error("session handler did not return normally (runtime.Goexit)", "session_id", sess.sessionID)
		}
	}()
	s.o.onConnect(sess)
	returned = true
}

// refuse answers a station's request with an HTTP error and reports it to
// Metrics.OnConnectFailed and the log, as observations of class c: a
// security fact (an authentication refused), the report of a refusal
// before the Authenticator (early), or an ordinary one.
func (s *Server) refuse(w http.ResponseWriter, log *slog.Logger, info ocpp.ConnInfo, status int, msg string, err error, c obsq.Class) {
	obsq.ConnectFailed(s.o.metrics, c, info, err)
	log.Log(obsq.WithClass(context.Background(), c), slog.LevelWarn, "connection refused", "status", status, "error", err)
	// A refused station has nothing more to ask on this connection: closing
	// it keeps a peer from holding idle connections with refused requests.
	w.Header().Set("Connection", "close")
	http.Error(w, msg, status)
}

// early is the class of the report of a refusal before the Authenticator,
// for the reason kind: such reports from one source (sourceOf) and kind
// hold at most obsq.Share places of the observation queue; past them they
// are counted, not queued (Stats.ObservationsCoalesced).
func early(info ocpp.ConnInfo, kind string) obsq.Class {
	return obsq.Refusal(sourceOf(info.RemoteAddr), kind)
}

// selectVersion picks the first subprotocol the station offers that the
// server has a handler for (SPECIFICATIONS.md T1).
func (s *Server) selectVersion(h http.Header) (ocpp.Version, bool) {
	for _, value := range h.Values("Sec-WebSocket-Protocol") {
		for token := range strings.SplitSeq(value, ",") {
			v, ok := ocpp.ParseSubprotocol(strings.TrimSpace(token))
			if ok && s.o.handlers[v] != nil {
				return v, true
			}
		}
	}
	return 0, false
}

func stationID(u *url.URL) (string, bool) {
	p := u.EscapedPath()
	id, err := url.PathUnescape(p[strings.LastIndex(p, "/")+1:])
	if err != nil || id == "" {
		return "", false
	}
	return id, true
}

// admitted ends the admission of a connection of id. s.mu is held.
func (s *Server) admitted(id string) {
	s.admitting--
	if s.inFlight[id]--; s.inFlight[id] <= 0 {
		delete(s.inFlight, id)
	}
}

// statusOf returns the status of a *StatusError in err, or 401 when its
// code is not a 4xx or 5xx status.
func statusOf(err error) int {
	var se *StatusError
	if errors.As(err, &se) && se.Code >= 400 && se.Code <= 599 {
		return se.Code
	}
	return http.StatusUnauthorized
}

// validIdentity reports whether id is a valid OCPP 2.x Charging Station
// identity: at most 48 characters of the identifierString set (Part 2),
// without ":" (Part 4 §3.1.1).
func validIdentity(id string) bool {
	if len(id) == 0 || len(id) > 48 {
		return false
	}
	for _, c := range []byte(id) {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case strings.IndexByte("*-_=+|@.", c) >= 0:
		default:
			return false
		}
	}
	return true
}

// ListenAndServe listens on addr and serves stations until Shutdown or
// Close, after which it returns ocpp.ErrClosed. With WithTLS it serves TLS.
func (s *Server) ListenAndServe(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return s.Serve(ln)
}

// Serve serves stations on ln until Shutdown or Close, after which it
// returns ocpp.ErrClosed. With WithTLS it serves TLS. It is ServeWith with
// an http.Server of the library, whose handler is s.
//
// Every connection is counted from accept until its request reaches the
// handler: WithMaxStations connections at a time, TLS handshakes included.
// One source (an IPv4 address, an IPv6 /64, or, shared by all of them,
// every connection whose remote address is not an IP address) has at most
// its share (WithMaxStationsPerSource) of connections open, whatever they
// are doing: in the TLS handshake, sending their request, waiting for the
// Authenticator, as a session, or as a session that has ended while its
// application code runs. A connection past either is closed at once,
// counted (Stats.ConnectionsRefused) and reported to Metrics.OnConnectFailed
// (ErrStationLimit). One deadline, WithHandshakeTimeout from accept, bounds
// the TLS handshake and the request headers together, however slowly
// their bytes arrive: a connection whose request has not reached the
// handler then is closed (Stats.ConnectionsTimedOut). A TLS handshake's
// context ends then, or at Shutdown or Close, and its connection is closed,
// also while a callback of the tls.Config (GetCertificate,
// VerifyPeerCertificate, ...) ignores the context; such a callback keeps
// its place until it returns.
//
// Every connection from a TCP listener gets the TCP keep-alive
// (DefaultKeepAliveIdle, DefaultKeepAliveInterval, DefaultKeepAliveCount,
// or WithTCPKeepAlive), below TLS, and on Linux a TCP_USER_TIMEOUT of the
// same bound, so that a station that stopped answering is noticed within
// DeadPeerBound. A listener whose connections are not TCP (*net.TCPConn,
// or a connection with its SetKeepAliveConfig method) relies on its own
// transport to notice them; its connections count against their source's
// share all the same.
func (s *Server) Serve(ln net.Listener) error {
	// The acceptor's deadline bounds the request headers; ReadHeaderTimeout
	// is only a backstop behind it. IdleTimeout: a connection that is not
	// upgraded (a request the WebSocket handshake refused) does not stay
	// open waiting for another.
	return s.ServeWith(&http.Server{ReadHeaderTimeout: 2 * s.o.handshakeTimeout, IdleTimeout: s.o.handshakeTimeout,
		ErrorLog: slog.NewLogLogger(s.log.Handler(), slog.LevelWarn)}, ln)
}

// ServeWith serves hs, an http.Server of the application, on ln, with the
// accounting and the TCP keep-alive of Serve: the connections it accepts
// are counted, from accept until their request reaches hs's handler,
// against WithMaxStations, and for as long as they are open against their
// source's share (WithMaxStationsPerSource), and one deadline,
// WithHandshakeTimeout from accept, bounds the TLS handshake (with
// WithTLS) and the request headers together. It is the way for an application with an http.Server of its
// own (its own routes, or a handler that checks a request before it
// passes it to s) to have these bounds: s mounted as a handler in an
// http.Server that serves a listener itself counts a connection only from
// ServeHTTP on.
//
// hs.Handler is the application's; nil means s. It may be a handler that
// passes some requests to s (a mux, a check of the path or the address):
// a connection counts against its source's share until it is closed,
// whichever handler answered it. With WithTLS the TLS handshake is run
// here, with the tls.Config of WithTLS; hs.TLSConfig is not used. ServeWith
// sets hs.ConnState to a function that follows the connections and then
// calls the hs.ConnState it had, if any; hs must not be serving yet.
//
// It returns ocpp.ErrClosed after Shutdown or Close, which close hs (as
// hs.Close does), and the connections ServeWith accepted whose request had
// not reached the handler (Stats.PendingConnectionsClosed). Otherwise it
// returns the error of hs.Serve.
func (s *Server) ServeWith(hs *http.Server, ln net.Listener) error {
	if hs == nil {
		return fmt.Errorf("%w: ServeWith with a nil http.Server", ocpp.ErrInvalidOption)
	}
	var cfg *tls.Config
	if s.o.tlsConfig != nil {
		cfg = s.o.tlsConfig.Clone()
		if cfg.MinVersion < tls.VersionTLS12 {
			cfg.MinVersion = tls.VersionTLS12
		}
		cfg.NextProtos = []string{"http/1.1"}
	}
	if hs.Handler == nil {
		hs.Handler = s
	}
	a := newAcceptor(ln, cfg, s)
	prev := hs.ConnState
	hs.ConnState = func(c net.Conn, st http.ConnState) {
		a.connState(c, st)
		if prev != nil {
			prev(c, st)
		}
	}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		_ = a.Close()
		return ocpp.ErrClosed
	}
	s.listeners = append(s.listeners, hs)
	s.mu.Unlock()
	s.log.Info("listening", "addr", ln.Addr().String(), "tls", cfg != nil)
	err := hs.Serve(a)
	if errors.Is(err, http.ErrServerClosed) {
		return ocpp.ErrClosed
	}
	return err
}

// Shutdown stops accepting connections and drains every session: new CALLs
// and SENDs to stations fail with ocpp.ErrClosed, CALLs from stations that
// have not started are no longer dispatched, and what is in flight (a CALL
// awaiting its answer, a handler that has started, a frame queued or being
// written) is finished, or ctx ends, or the response timeout passes, after
// which an answer would come too late. It then closes every session with
// status 1001 (going away) and waits until their connections have closed
// (within the bound of the closing handshake) or ctx ends; a session whose
// connection has not closed then is counted (Stats.ConnectionsAbandoned).
// The requests that wait for the Authenticator are refused with HTTP 503
// at once (Stats.AuthenticationsAbandoned counts the calls still running),
// and so are the TLS handshakes in progress (Stats.TLSHandshakesAbandoned).
//
// It then waits for the calls of the session handlers (onConnect and
// onDisconnect, WithSessionHandler) that run, the onDisconnect of the
// sessions it closed included, until they have returned or ctx ends or the
// response timeout passes (WithResponseTimeout; it is never unbounded).
// Each call still running then is counted as abandoned
// (Stats.SessionHandlersAbandoned), once, and runs on. The library cannot
// tell the call it runs in: called from a session handler, Shutdown waits
// for that call too, and so until ctx ends or the response timeout passes,
// and counts it; Close from a session handler does not wait for it.
//
// It does not wait for other application code: a handler that is still
// running when its session's connection has closed is counted
// (Stats.HandlersAbandoned, and Stats.Lingering while it runs), and no
// goroutine of the library waits for it.
// The observations (Metrics, the frame and decision observers, log
// records) queued before it returns are delivered before it returns,
// within what remains of ctx and at most 500 ms: what is still queued then
// is dropped and counted (Stats.ObservationsDropped), and a callback still
// running is not waited for (Stats.ObservationsAbandoned). The
// observations of what happens afterwards (a refusal, a session that ends
// later) are delivered as before.
//
// It returns nil when the connections have closed and no call of a
// session handler runs. Otherwise it returns an error that matches
// ocpp.ErrClosed and ctx's error, or context.DeadlineExceeded when the
// response timeout passed first; the server is closed either way.
func (s *Server) Shutdown(ctx context.Context) error { return s.shutdown(ctx, true) }

// shutdown is Shutdown, and with graceful false Close: no drain, a wait
// for the connections bounded by the closing handshake instead of ctx,
// and none for the session handlers or the observations.
func (s *Server) shutdown(ctx context.Context, graceful bool) error {
	s.mu.Lock()
	s.closing = true
	listeners := s.listeners
	sessions := make([]*Session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		sessions = append(sessions, sess)
	}
	s.mu.Unlock()
	s.closeCancel()
	for _, hs := range listeners {
		_ = hs.Close()
	}
	if graceful {
		_ = drain(ctx, s.o.responseTimeout, sessions) // bounded; the sessions are closed either way
	}
	for _, sess := range sessions {
		sess.ep.CloseWith(ocpp.ErrClosed, transport.StatusGoingAway, "shutting down")
	}
	wctx := ctx
	if !graceful {
		// The connections close within the bound of their closing
		// handshakes; the margin is for the goroutines to return.
		var cancel context.CancelFunc
		wctx, cancel = context.WithTimeout(context.Background(), transport.CloseTimeout()+time.Second)
		defer cancel()
	}
	err := s.await(wctx, func() bool { return s.active == 0 })
	if err != nil {
		s.abandonConnections()
	}
	switch {
	case !graceful:
		s.abandonHandlers()
	case err == nil:
		hctx, cancel := context.WithTimeout(ctx, s.o.responseTimeout)
		// A call that returns as the wait ends is not abandoned.
		if werr := s.await(hctx, func() bool { return s.active == 0 && len(s.inHandler) == 0 }); werr != nil && s.abandonHandlers() > 0 {
			err = werr
		}
		cancel()
	default:
		s.abandonHandlers()
	}
	if graceful {
		s.obs.Settle(obsq.BoundBy(ctx))
	} else {
		s.obs.Settle(0)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ocpp.ErrClosed, err)
	}
	return nil
}

// abandonConnections counts the registered sessions, each once: their
// connection has not closed, since closed removes a session, under s.mu,
// before its IODone is closed.
func (s *Server) abandonConnections() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sess := range s.sessions {
		if !sess.ioAbandoned {
			sess.ioAbandoned = true
			s.connsAbandoned++
		}
	}
}

// Close is Shutdown without the drain: it stops accepting connections,
// closes every session with status 1001, refuses the requests that wait
// for the Authenticator, ends the TLS handshakes in progress and closes
// every other connection of ListenAndServe and Serve that is not a
// session, and
// returns once the sessions' connections have closed and their reader,
// writer and pinger have returned: within the bound of the closing
// handshake (10 s), after which a connection that has not closed is
// counted (Stats.ConnectionsAbandoned). Frames still queued are dropped.
// It does not wait for application code: a handler still running is
// counted (Stats.HandlersAbandoned); each call of onConnect or
// onDisconnect that runs when it returns is counted as abandoned
// (Stats.SessionHandlersAbandoned), the call Close is made from and the
// onDisconnect calls of the sessions it closed included. Each session's
// Done says when its dispatcher has returned too.
// Close does not wait for the observations either: those still queued
// when it returns are dropped and counted (Stats.ObservationsDropped), and
// a callback that runs is counted as abandoned
// (Stats.ObservationsAbandoned), once; those of what happens afterwards
// are delivered.
//
// Close is safe to call more than once and from multiple goroutines: every
// call returns nil.
func (s *Server) Close() error {
	_ = s.shutdown(context.Background(), false)
	return nil
}

// Session is one station's connection to the server. It implements
// ocpp.Peer, so that the call functions of the version packages accept it.
type Session struct {
	srv         *Server
	id          string
	version     ocpp.Version
	remote      string
	sessionID   string
	connectedAt time.Time
	tls         *tls.ConnectionState
	compression bool
	ep          *engine.Endpoint

	// registered, holds and lingering are guarded by srv.mu
	// (Server.closed, Server.release).
	registered bool
	holds      int
	lingering  bool
	// src is the source whose share the session holds until both holds
	// are released.
	src string
	// abandoned is set when a Shutdown or Close stopped waiting for the
	// call of a session handler that runs for this session
	// (Server.abandonHandlers), and cleared when the next starts;
	// ioAbandoned when one stopped waiting for its connection to close
	// (Server.abandonConnections).
	abandoned   bool
	ioAbandoned bool
}

// reported is the error the end of the session is reported with: nil after
// a local Close or Shutdown; a replacement is not the application's doing,
// so it is reported as ErrReplaced; otherwise the cause.
func (s *Session) reported() error {
	cause := s.ep.Err()
	if !errors.Is(cause, ocpp.ErrClosed) || errors.Is(cause, ErrReplaced) {
		return cause
	}
	return nil
}

// TLS returns the TLS state of the station's connection (its client
// certificate for security profile 3), or nil without TLS. Handlers reach
// it by asserting their ocpp.Peer to *server.Session.
func (s *Session) TLS() *tls.ConnectionState { return s.tls }

// Compression reports whether the station's connection negotiated
// permessage-deflate (RFC 7692). The CSMS accepts it whenever the station
// offers it.
func (s *Session) Compression() bool { return s.compression }

// ID returns the station identity.
func (s *Session) ID() string { return s.id }

// Role returns ocpp.CSMS, the role of this end of the session. The call
// functions of the version packages use it to refuse an action a station
// sends.
func (s *Session) Role() ocpp.Role { return ocpp.CSMS }

// Version returns the version negotiated for this connection.
func (s *Session) Version() ocpp.Version { return s.version }

// SessionID returns a random identifier of this connection, for logs.
func (s *Session) SessionID() string { return s.sessionID }

// RemoteAddr returns the station's network address.
func (s *Session) RemoteAddr() string { return s.remote }

// ConnectedAt returns when the connection was accepted.
func (s *Session) ConnectedAt() time.Time { return s.connectedAt }

// Call sends a CALL to the station and waits for its result (see
// ocpp.Caller).
func (s *Session) Call(ctx context.Context, action string, req, resp any) error {
	return s.ep.Call(ctx, action, req, resp)
}

// Send sends a SEND to the station (OCPP 2.1; see ocpp.Sender).
func (s *Session) Send(ctx context.Context, action string, req any) error {
	return s.ep.Send(ctx, action, req)
}

// Close closes the connection to the station at once: frames still queued or
// being written are dropped. Shutdown waits for them. Pending calls fail
// with ocpp.ErrClosed, and so does every Call and Send after it.
//
// Close is safe to call more than once and from multiple goroutines: every
// call returns nil, once the connection is closed and the session's reader,
// writer and pinger have returned, and its dispatcher too unless a handler
// is running: called from a handler, Close does not wait for that handler.
// It does not wait for functions registered with ocpp.AfterResponse, which
// may call it.
func (s *Session) Close() error { return s.ep.Close() }

// Shutdown drains the session (new CALLs and SENDs fail with
// ocpp.ErrClosed, CALLs from the station that have not started are no longer
// dispatched), waits until what is in flight is done (a CALL awaiting its
// answer, a handler that has started, a frame queued or being written), ctx
// ends or the response timeout passes, and then closes it like Close. It
// returns ctx.Err() when ctx ended first, and context.DeadlineExceeded when
// the response timeout passed; the session is closed either way. Called from
// a handler of this session, it waits for that handler and so until ctx
// ends or the response timeout passes: close from a handler with Close, or
// with Shutdown in ocpp.AfterResponse.
func (s *Session) Shutdown(ctx context.Context) error {
	err := drain(ctx, s.srv.o.responseTimeout, []*Session{s})
	_ = s.Close()
	return err
}

// drain starts draining every session and waits until each is idle or has
// ended, ctx ends, or bound passes (the response timeout: an answer to a
// CALL from a station would come too late after it).
func drain(ctx context.Context, bound time.Duration, sessions []*Session) error {
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	for _, s := range sessions {
		s.ep.Drain()
	}
	t := time.NewTicker(2 * time.Millisecond)
	defer t.Stop()
	for {
		busy := false
		for _, s := range sessions {
			if !s.ep.Idle() && s.ep.Err() == nil {
				busy = true
				break
			}
		}
		if !busy {
			return nil
		}
		select {
		case <-t.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Done is closed when the session has ended: the connection is closed, and
// the session's reader, writer, pinger and dispatcher have returned, the
// dispatcher with the handler it was running. Functions registered with
// ocpp.AfterResponse are not waited for: they may still run when Done is
// closed, and what they call on the session then fails.
func (s *Session) Done() <-chan struct{} { return s.ep.Done() }

// Err returns why the session ended: ocpp.ErrClosed after Close or
// Shutdown, ErrReplaced, or an error wrapping ocpp.ErrConnectionLost. It
// is nil while the session runs.
func (s *Session) Err() error { return s.ep.Err() }

var (
	_ ocpp.Peer   = (*Session)(nil)
	_ ocpp.Sender = (*Session)(nil)
)
