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
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/internal/engine"
	"github.com/otfabric/go-ocpp/internal/hooks"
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
	// stations wait for the Authenticator (HTTP 503).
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
	// deciding counts the requests whose Authenticator has not returned,
	// and decidingBy the same by source (sourceOf). A unit of each is taken
	// before the Authenticator runs and released when it returns, also by
	// panic or runtime.Goexit; at WithMaxStations, or at a source's share
	// of it, a request is refused with HTTP 503 before the Authenticator
	// is asked.
	deciding   int
	decidingBy map[string]int
	closing    bool
	listeners  []*http.Server
	active     sync.WaitGroup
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
	if o.handshakeTimeout <= 0 {
		o.handshakeTimeout = DefaultHandshakeTimeout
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
	log := o.logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	log = log.With("component", "ocpp.server")
	o.logger = log // the engine's entries carry the component too
	// Observations that panic are recovered where they are called: they
	// cannot change what the server does next (internal/hooks).
	o.metrics = hooks.Metrics(o.metrics, log)
	o.frameObserver = hooks.FrameObserver(o.frameObserver, log)
	o.decisionObserver = hooks.DecisionObserver(o.decisionObserver, log)
	if d, ok := o.handlers[ocpp.V21]; ok {
		hooks.CheckSendDispatcher(d, log)
	}
	return &Server{o: o, log: log, sessions: map[string]*Session{}, inFlight: map[string]int{}, decidingBy: map[string]int{}}, nil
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
// §3.1.2; 2.x Part 4 §3.2).
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	info := ocpp.ConnInfo{Role: ocpp.CSMS, RemoteAddr: r.RemoteAddr}
	id, ok := stationID(r.URL)
	if !ok {
		s.refuse(w, s.log.With("remote", r.RemoteAddr), info, http.StatusNotFound, "the URL must end with the station identity",
			fmt.Errorf("%w: the URL does not end with a station identity", ErrInvalidIdentity))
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
			fmt.Errorf("%w: station identity %q is not an OCPP 2.x identity", ErrInvalidIdentity, id))
		return
	}
	// The Origin check of the upgrade, done before the authenticator runs,
	// so that a cross-origin browser request never reaches it.
	if err := transport.CheckOrigin(r, s.o.originPatterns); err != nil {
		s.refuse(w, log, info, http.StatusForbidden, http.StatusText(http.StatusForbidden), fmt.Errorf("%w: %w", ErrOriginRefused, err))
		return
	}
	if s.o.auth != nil {
		if !s.reserveDecision(w, log, info) {
			return
		}
		outcome, err := s.authenticate(w, r, id, info, log)
		switch {
		case outcome == ocpp.DecisionFailed:
			return // refused by authenticate
		case outcome == ocpp.DecisionEnded:
			s.refuse(w, log, info, http.StatusServiceUnavailable, http.StatusText(http.StatusServiceUnavailable), err)
			return
		case errors.Is(err, ErrUnknownStation):
			// OCPP-J 1.6 §3.1.2, 2.x Part 4 §3.2: an identity the CSMS
			// does not recognise SHOULD get 404.
			s.refuse(w, log, info, http.StatusNotFound, "unknown station", fmt.Errorf("%w: %w", ErrNotAuthenticated, err))
			return
		case errors.As(err, new(*StatusError)) && statusOf(err) != http.StatusUnauthorized:
			code := statusOf(err)
			s.refuse(w, log, info, code, http.StatusText(code), fmt.Errorf("%w: %w", ErrNotAuthenticated, err))
			return
		case err != nil:
			w.Header().Set("WWW-Authenticate", `Basic realm="OCPP", charset="UTF-8"`)
			s.refuse(w, log, info, http.StatusUnauthorized, "unauthorized", fmt.Errorf("%w: %w", ErrNotAuthenticated, err))
			return
		}
	}
	if !supported {
		err := fmt.Errorf("%w: offered %q", ocpp.ErrUnsupportedVersion, r.Header.Values("Sec-WebSocket-Protocol"))
		s.o.metrics.OnConnectFailed(info, err)
		log.Warn("connection refused", "error", err)
		if conn, aerr := transport.Accept(w, r, transport.AcceptOptions{}); aerr == nil {
			_ = conn.Close(transport.StatusPolicy, "no supported OCPP subprotocol")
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
		s.refuse(w, log, info, http.StatusServiceUnavailable, "shutting down", ocpp.ErrClosed)
		return
	case existing && s.o.replace == RejectNew:
		s.mu.Unlock()
		s.refuse(w, log, info, http.StatusConflict, "station already connected", ErrAlreadyConnected)
		return
	case !existing && len(s.sessions)+s.admitting >= s.o.maxStations:
		s.mu.Unlock()
		s.refuse(w, log, info, http.StatusServiceUnavailable, "too many stations", ErrStationLimit)
		return
	}
	s.admitting++
	s.inFlight[id]++
	s.active.Add(1)
	s.mu.Unlock()
	defer s.active.Done()

	// A CSMS SHALL support RFC 7692 compression (2.0.1 Part 4 §3.3, 2.1
	// §3.4); it is used when the station offers it.
	conn, err := transport.Accept(w, r, transport.AcceptOptions{Subprotocol: v.Subprotocol(), ReadLimit: int64(s.o.maxMessageSize), Compression: true,
		OriginPatterns: s.o.originPatterns})
	if err != nil {
		s.mu.Lock()
		s.admitted(id)
		s.mu.Unlock()
		s.o.metrics.OnConnectFailed(info, err)
		log.Warn("WebSocket handshake failed", "error", err)
		return
	}

	sess := &Session{srv: s, id: id, version: v, remote: r.RemoteAddr, sessionID: engine.NewUUID(), connectedAt: time.Now(), tls: r.TLS,
		compression: conn.Compression()}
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
	})

	s.mu.Lock()
	s.admitted(id)
	if s.closing {
		s.mu.Unlock()
		sess.ep.CloseWith(ocpp.ErrClosed, transport.StatusGoingAway, "shutting down")
		<-sess.ep.Done()
		return
	}
	old := s.sessions[id]
	s.sessions[id] = sess
	s.mu.Unlock()
	sess.ep.Start()
	// From here the session is registered. Its removal and the report of
	// its end are deferred, so that application code on this goroutine that
	// does not return normally (an onConnect that calls runtime.Goexit)
	// cannot leave it registered after it has ended.
	defer s.ended(sess, info, log)
	if old != nil {
		log.Info("session replaced", "old_session_id", old.sessionID)
		old.ep.CloseWith(ErrReplaced, transport.StatusPolicy, "replaced by a new connection")
	}

	s.o.metrics.OnConnect(info)
	log.Info("station connected", "ocpp_version", v.String(), "session_id", sess.sessionID)
	if s.o.onConnect != nil {
		s.connected(log, sess)
	}
}

// ended waits for the end of the registered session sess, removes it, and
// reports its end.
func (s *Server) ended(sess *Session, info ocpp.ConnInfo, log *slog.Logger) {
	<-sess.ep.Done()

	s.mu.Lock()
	if s.sessions[sess.id] == sess {
		delete(s.sessions, sess.id)
	}
	s.mu.Unlock()
	cause := sess.ep.Err()
	// A local Close or Shutdown is reported as nil; a replacement is not
	// the application's doing, so it is reported as ErrReplaced.
	var reported error
	if !errors.Is(cause, ocpp.ErrClosed) || errors.Is(cause, ErrReplaced) {
		reported = cause
	}
	s.o.metrics.OnDisconnect(info, reported)
	log.Info("station disconnected", "session_id", sess.sessionID, "cause", cause)
	if s.o.onDisconnect != nil {
		s.o.onDisconnect(sess, reported)
	}
}

// authenticate asks the Authenticator about the station's request and
// reports the decision. It returns how the decision ended, and the error
// that refuses: the Authenticator's (DecisionRefused), or one wrapping
// ocpp.ErrDecisionEnded when it allowed after its context ended (the
// request's, or WithHandshakeTimeout after it started) or Shutdown began
// (DecisionEnded). An Authenticator that does not return normally
// (DecisionFailed) is refused here, with HTTP 500: a panic is recovered;
// after runtime.Goexit the refusal is deferred code of this goroutine,
// which then ends, and the HTTP server closes the connection. The unit of
// reserveDecision is released when the Authenticator returns, however it
// returns.
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request, id string, info ocpp.ConnInfo, log *slog.Logger) (outcome ocpp.DecisionOutcome, err error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), s.o.handshakeTimeout)
	defer cancel()
	user, pass, hasBasic := r.BasicAuth()
	req := ConnectRequest{
		StationID: id, Username: user, Password: Secret(pass), HasBasicAuth: hasBasic,
		TLS: r.TLS, RemoteAddr: r.RemoteAddr, Request: r,
	}
	returned := false
	defer func() {
		s.releaseDecision(r.RemoteAddr)
		if p := recover(); p != nil {
			log.Error("authenticator did not return normally; refused", "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
			outcome, err = ocpp.DecisionFailed, fmt.Errorf("%w: %v", ocpp.ErrHandlerPanic, p)
		} else if !returned {
			log.Error("authenticator did not return normally (runtime.Goexit); refused")
			outcome, err = ocpp.DecisionFailed, fmt.Errorf("%w: runtime.Goexit", ocpp.ErrHandlerPanic)
		}
		if o := s.o.decisionObserver; o != nil {
			o(ocpp.Decision{Info: ocpp.CallInfo{ConnInfo: info}, Outcome: outcome, Err: err, Duration: time.Since(start)})
		}
		if outcome == ocpp.DecisionFailed {
			s.refuse(w, log, info, http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError),
				fmt.Errorf("%w: %w", ErrNotAuthenticated, err))
		}
	}()
	err = s.o.auth.Authenticate(ctx, req)
	returned = true
	// The handshake timeout passed while the authenticator ran: whatever it
	// returned, the decision came too late (HTTP 503).
	late := ctx.Err() != nil && r.Context().Err() == nil
	switch {
	case late:
		return ocpp.DecisionEnded, fmt.Errorf("%w: no decision within the handshake timeout: %w", ocpp.ErrDecisionEnded, ctx.Err())
	case err != nil:
		return ocpp.DecisionRefused, err
	case r.Context().Err() != nil:
		// The station's request ended (it left, or the HTTP server closed
		// its connection) while the authenticator ran.
		return ocpp.DecisionEnded, fmt.Errorf("%w: %w", ocpp.ErrDecisionEnded, r.Context().Err())
	case s.isClosing():
		return ocpp.DecisionEnded, fmt.Errorf("%w: %w", ocpp.ErrDecisionEnded, ocpp.ErrClosed)
	}
	return ocpp.DecisionAllowed, nil
}

// reserveDecision takes one unit of the Authenticator's budget for the
// request, or refuses it with HTTP 503 at once: when the server is closing,
// when WithMaxStations requests already wait for the Authenticator, or when
// the request's source (sourceOf its RemoteAddr) already has its share of
// them (shareOf). authenticate releases the unit.
func (s *Server) reserveDecision(w http.ResponseWriter, log *slog.Logger, info ocpp.ConnInfo) bool {
	src := sourceOf(info.RemoteAddr)
	s.mu.Lock()
	switch {
	case s.closing:
		s.mu.Unlock()
		s.refuse(w, log, info, http.StatusServiceUnavailable, "shutting down", ocpp.ErrClosed)
		return false
	case s.deciding >= s.o.maxStations:
		n := s.deciding
		s.mu.Unlock()
		s.refuse(w, log, info, http.StatusServiceUnavailable, "too many stations",
			fmt.Errorf("%w: %d authentications in progress", ErrStationLimit, n))
		return false
	case s.decidingBy[src] >= shareOf(s.o.maxStations):
		n := s.decidingBy[src]
		s.mu.Unlock()
		s.refuse(w, log, info, http.StatusServiceUnavailable, "too many stations",
			fmt.Errorf("%w: %d authentications in progress from %s", ErrStationLimit, n, src))
		return false
	}
	s.deciding++
	s.decidingBy[src]++
	s.mu.Unlock()
	return true
}

// releaseDecision returns the unit reserveDecision took for a request from
// remoteAddr.
func (s *Server) releaseDecision(remoteAddr string) {
	src := sourceOf(remoteAddr)
	s.mu.Lock()
	s.deciding--
	if s.decidingBy[src]--; s.decidingBy[src] <= 0 {
		delete(s.decidingBy, src)
	}
	s.mu.Unlock()
}

func (s *Server) isClosing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closing
}

// connected runs the onConnect function of WithSessionHandler. One that
// does not return normally is logged, like a handler: a panic is recovered,
// and after runtime.Goexit the session goes on, with its end reported by
// the deferred code of ServeHTTP.
func (s *Server) connected(log *slog.Logger, sess *Session) {
	returned := false
	defer func() {
		if r := recover(); r != nil {
			log.Error("session handler panic", "session_id", sess.sessionID, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
		} else if !returned {
			log.Error("session handler did not return normally (runtime.Goexit)", "session_id", sess.sessionID)
		}
	}()
	s.o.onConnect(sess)
	returned = true
}

func (s *Server) refuse(w http.ResponseWriter, log *slog.Logger, info ocpp.ConnInfo, status int, msg string, err error) {
	s.o.metrics.OnConnectFailed(info, err)
	log.Warn("connection refused", "status", status, "error", err)
	// A refused station has nothing more to ask on this connection: closing
	// it keeps a peer from holding idle connections with refused requests.
	w.Header().Set("Connection", "close")
	http.Error(w, msg, status)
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
// returns ocpp.ErrClosed. With WithTLS it serves TLS, and runs the TLS
// handshakes itself: WithMaxStations handshakes at a time, of which one
// source (an IPv4 address, or an IPv6 /64) has at most an eighth (at
// least one); a connection past either is closed at once and reported to
// Metrics.OnConnectFailed (ErrStationLimit). A handshake's context ends at
// WithHandshakeTimeout, or at Shutdown or Close, and its connection is
// closed then, also while a callback of the tls.Config (GetCertificate,
// VerifyPeerCertificate, ...) ignores the context; such a callback keeps
// its place until it returns.
func (s *Server) Serve(ln net.Listener) error {
	if s.o.tlsConfig != nil {
		cfg := s.o.tlsConfig.Clone()
		if cfg.MinVersion < tls.VersionTLS12 {
			cfg.MinVersion = tls.VersionTLS12
		}
		cfg.NextProtos = []string{"http/1.1"}
		ln = newTLSAcceptor(ln, cfg, s.o.handshakeTimeout, s.o.maxStations, s.log, s.o.metrics)
	}
	// IdleTimeout: a connection that is not upgraded (a request the
	// WebSocket handshake refused) does not stay open waiting for another.
	hs := &http.Server{Handler: s, ReadHeaderTimeout: s.o.handshakeTimeout, IdleTimeout: s.o.handshakeTimeout, ErrorLog: slog.NewLogLogger(s.log.Handler(), slog.LevelWarn)}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		_ = ln.Close()
		return ocpp.ErrClosed
	}
	s.listeners = append(s.listeners, hs)
	s.mu.Unlock()
	s.log.Info("listening", "addr", ln.Addr().String(), "tls", s.o.tlsConfig != nil)
	err := hs.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return ocpp.ErrClosed
	}
	return err
}

// Shutdown stops accepting connections and drains every session: new CALLs
// and SENDs to stations fail with ocpp.ErrClosed, CALLs from stations that
// have not started are no longer dispatched, and what is in flight (a CALL
// awaiting its answer, a handler that has started, a frame queued or being
// written) is finished, or ctx ends. It then closes every session with
// status 1001 (going away) and waits until they have ended or ctx ends.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closing = true
	listeners := s.listeners
	sessions := make([]*Session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		sessions = append(sessions, sess)
	}
	s.mu.Unlock()
	for _, hs := range listeners {
		_ = hs.Close()
	}
	_ = drain(ctx, sessions) // bounded by ctx; the sessions are closed either way
	for _, sess := range sessions {
		sess.ep.CloseWith(ocpp.ErrClosed, transport.StatusGoingAway, "shutting down")
	}
	done := make(chan struct{})
	go func() { s.active.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close is Shutdown without waiting: it stops accepting connections and
// starts closing every session with status 1001, and returns. The sessions
// end, and their goroutines return, when their closing handshakes have
// ended (within 10 s each); each session's Done says when, and Shutdown
// waits for all of them.
//
// Close is safe to call more than once and from multiple goroutines: every
// call returns nil.
func (s *Server) Close() error {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = s.Shutdown(ctx)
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
// answer, a handler that has started, a frame queued or being written) or ctx
// ends, and then closes it like Close. It returns ctx.Err()
// when ctx ended first; the session is closed either way. Called from a
// handler of this session, it waits for that handler and so until ctx ends:
// close from a handler with Close, or with Shutdown in ocpp.AfterResponse.
func (s *Session) Shutdown(ctx context.Context) error {
	err := drain(ctx, []*Session{s})
	_ = s.Close()
	return err
}

// drain starts draining every session and waits until each is idle or has
// ended, or ctx ends.
func drain(ctx context.Context, sessions []*Session) error {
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
