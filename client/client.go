// SPDX-License-Identifier: MIT

// Package client is the Charging Station role of OCPP (OCPP 1.6: Charge
// Point): it connects to a CSMS, sends CALLs to it and answers the CALLs the
// CSMS sends.
package client

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"net/http"
	"net/url"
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

// Client is a charging station's connection to its CSMS. It is safe for
// concurrent use, and implements ocpp.Peer, so that the call functions of
// the version packages accept it.
type Client struct {
	url    string
	id     string
	o      options
	log    *slog.Logger
	header http.Header
	// draining is set by Shutdown: new calls fail with ErrClosed.
	draining bool
	http     *http.Client

	mu sync.Mutex
	// state and version are written under mu and read without it, so that
	// the state handler may read them while another goroutine holds mu.
	state   atomic.Uint32 // ocpp.State
	version atomic.Uint32 // ocpp.Version
	// stateErr is the error of the last state change; changed is closed
	// and replaced on every state change, for Connect to wait on.
	stateErr error
	changed  chan struct{}
	// lastErr is what Err returns: stateErr, or ocpp.ErrClosed once
	// closed. It is written under mu and read without it, like state.
	lastErr atomic.Pointer[error]
	ep      *engine.Endpoint
	closed  bool
	closeCh chan struct{}
	// doneCh is closed once the client is closed and its goroutines have
	// returned (Done), by the last of them: Close (closeReturned), the
	// supervisor (superRunning) and the dispatchers of the connections
	// (liveEndpoints), all guarded by mu (maybeDoneLocked).
	doneCh        chan struct{}
	doneClosed    bool
	closeReturned bool
	superRunning  bool
	liveEndpoints int
	// dialing is set while the supervisor dials: Close does not wait for a
	// dial, whose transport and TLS callbacks are the application's.
	dialing bool

	// obs delivers the observations off the goroutines that make them;
	// stateMetrics is the application's Metrics, recovered, for OnConnect
	// and OnDisconnect, which are reported in order with the state changes.
	obs          *obsq.Queue
	stateMetrics ocpp.Metrics
	// after and decisions bound the AfterResponse functions and the
	// decisions of the message authorizer on incoming messages.
	after, decisions *engine.Limit
	// The counts of Stats (Stats documents each); stateDropped and
	// stateAbandoned are guarded by mu.
	decisionTimeouts, decisionsAbandoned, handlersAbandoned, sendsDropped atomic.Uint64
	stateDropped, stateAbandoned                                          uint64
	// redial is the back-off a redial loop finishes with after
	// SetReconnect(nil); nil until then.
	redial    *Reconnect
	superDone chan struct{} // closed when the supervisor has exited; nil if none

	// The state changes and connection facts not yet reported to the
	// application (the state handler, Metrics.OnConnect and OnDisconnect,
	// the "connected" log line), in the order they happened. They are
	// recorded under mu and reported after it is released, never with mu
	// held, by one goroutine at a time: the one that holds the delivery
	// token (delivering). Whoever records a change and finds no delivery
	// running takes the token and reports; a change recorded while one
	// runs, a change the state handler makes included, is only appended,
	// and the running delivery reports it after what precedes it.
	events     []event
	delivering bool
	// inReport is set while the holder of the token reports an event:
	// application code runs (Close counts it, stateAbandoned).
	inReport bool
	// reporting is set while a Connect reports Connecting before it dials:
	// a Connect that finds it fails at once with ErrBusy instead of
	// waiting for a dial that may wait for the state handler that called
	// it.
	reporting bool
}

// maxDecisions bounds the decisions of the message authorizer about
// incoming messages that run at once, abandoned ones (past the response
// timeout) included: a message beyond it is refused at once.
const maxDecisions = 16

// maxUndelivered bounds the events waiting to be reported while the state
// handler or a connection metric does not return: a Connect that would add
// to a full queue fails with ErrBusy; an event recorded by the supervisor
// or Close drops the oldest one waiting, which is counted
// (Stats.StateChangesDropped). Nothing of the library waits for the state
// handler.
const maxUndelivered = 16

// eventKind says what an event reports.
type eventKind uint8

const (
	eventState      eventKind = iota // the state handler
	eventConnect                     // Metrics.OnConnect and the "connected" log line
	eventDisconnect                  // Metrics.OnDisconnect
)

// event is one recorded fact, owned by the queue: plain values only.
type event struct {
	kind  eventKind
	state ocpp.State
	err   error
	info  ocpp.ConnInfo
}

// New returns a client for the CSMS endpoint url. The station identity is
// the last path segment of url (ws[s]://host/path/<identity>). New does not
// connect; call Connect.
func New(rawURL string, opts ...Option) (*Client, error) {
	o := options{}
	for _, opt := range opts {
		opt(&o)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("%w: url: %w", ocpp.ErrInvalidOption, err)
	}
	switch u.Scheme {
	case "wss":
	case "ws":
		if !o.insecure {
			return nil, fmt.Errorf("%w: ws:// sends everything in clear text; use wss:// or WithInsecureTransport", ocpp.ErrInvalidOption)
		}
	default:
		return nil, fmt.Errorf("%w: url scheme must be ws or wss", ocpp.ErrInvalidOption)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: credentials in the url; use WithBasicAuth", ocpp.ErrInvalidOption)
	}
	id, err := identity(u)
	if err != nil {
		return nil, err
	}
	if len(o.versions) == 0 {
		for _, v := range []ocpp.Version{ocpp.V21, ocpp.V201, ocpp.V16} {
			if o.handlers[v] != nil {
				o.versions = append(o.versions, v)
			}
		}
	}
	if len(o.versions) == 0 {
		return nil, fmt.Errorf("%w: no OCPP version: use WithVersions or WithHandler", ocpp.ErrInvalidOption)
	}
	seen := map[ocpp.Version]bool{}
	for _, v := range o.versions {
		if !v.Valid() || seen[v] {
			return nil, fmt.Errorf("%w: version %v invalid or repeated", ocpp.ErrInvalidOption, v)
		}
		seen[v] = true
	}
	for v := range o.handlers {
		if !seen[v] {
			return nil, fmt.Errorf("%w: handler for %v, which is not offered", ocpp.ErrInvalidOption, v)
		}
	}
	if o.tlsConfig != nil && o.httpClient != nil {
		return nil, fmt.Errorf("%w: WithTLS and WithHTTPClient together", ocpp.ErrInvalidOption)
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
	if o.authorizerSet {
		if f, ok := o.authorizer.(ocpp.MessageAuthorizerFunc); o.authorizer == nil || (ok && f == nil) {
			return nil, fmt.Errorf("%w: WithMessageAuthorizer with a nil authorizer", ocpp.ErrInvalidOption)
		}
	}
	if r := o.reconnect; r != nil {
		if err := r.check(); err != nil {
			return nil, err
		}
	}
	if o.maxAfterResponse <= 0 {
		o.maxAfterResponse = DefaultMaxAfterResponse
	}
	// Every observation (Metrics but OnConnect and OnDisconnect, the frame
	// and decision observers, the log records) is delivered by goroutines
	// of the library from a bounded queue, the security facts on a lane of
	// their own (obsq, OBS-R03): neither the
	// connection's goroutines nor the supervisor wait for application code
	// to observe; what does not fit is dropped and counted, and the next
	// delivery says so.
	q := obsq.New()
	var appLog *slog.Logger // the application's own, for the delivering goroutine
	log := slog.New(slog.DiscardHandler)
	if o.logger != nil {
		appLog = o.logger.With("component", "ocpp.client", "station_id", id)
		log = obsq.Logger(q, o.logger)
	}
	log = log.With("component", "ocpp.client")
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
	o.logger = log // the engine's entries carry the component too
	// OnConnect and OnDisconnect are reported in order with the state
	// changes, by the delivery of the state changes; a panic is recovered
	// where it is called (internal/hooks).
	stateMetrics := hooks.Metrics(o.metrics, log)
	o.metrics = obsq.Metrics(q, o.metrics)
	o.frameObserver = obsq.FrameObserver(q, o.frameObserver)
	o.decisionObserver = obsq.DecisionObserver(q, o.decisionObserver)
	if d, ok := o.handlers[ocpp.V21]; ok {
		hooks.CheckSendDispatcher(d, log)
	}
	c := &Client{url: rawURL, id: id, o: o, log: log.With("station_id", id), header: http.Header{},
		closeCh: make(chan struct{}), changed: make(chan struct{}), doneCh: make(chan struct{}),
		obs: q, stateMetrics: stateMetrics, after: engine.NewLimit(o.maxAfterResponse, o.maxAfterResponse),
		decisions: engine.NewLimit(maxDecisions, maxDecisions)}
	for _, h := range o.headers {
		if err := checkHeader(h[0], h[1]); err != nil {
			return nil, err
		}
		c.header.Add(h[0], h[1])
	}
	if o.basicAuth && o.username != id {
		// 2.x Part 2 A00, 1.6 Security Whitepaper: the user name is the
		// identity; a CSMS refuses any other.
		return nil, fmt.Errorf("%w: the Basic authentication user name %q is not the station identity %q", ocpp.ErrInvalidOption, o.username, id)
	}
	if o.basicAuth && strings.Contains(o.username, ":") {
		// RFC 7617 §2: the CSMS would split the user-id at the colon.
		return nil, fmt.Errorf("%w: a Basic authentication user name must not contain a colon", ocpp.ErrInvalidOption)
	}
	if o.basicAuth {
		c.header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(o.username+":"+o.password)))
	}
	switch {
	case o.httpClient != nil:
		c.http = c.noDowngrade(o.httpClient)
	case o.tlsConfig != nil:
		cfg := o.tlsConfig.Clone()
		if cfg.MinVersion < tls.VersionTLS12 {
			cfg.MinVersion = tls.VersionTLS12
		}
		c.http = c.noDowngrade(&http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: cfg, ForceAttemptHTTP2: false}})
	default:
		c.http = c.noDowngrade(http.DefaultClient)
	}
	return c, nil
}

// maxRedirects is the redirect limit of an http.Client without
// CheckRedirect.
const maxRedirects = 10

// noDowngrade returns a copy of hc that refuses a redirect from https
// (wss) to http (ws): following it would put the station on a clear-text
// connection, its Basic credentials included, without WithInsecureTransport.
// The handshake then fails with a *HandshakeError carrying the redirect's
// status. On a redirect that leaves the host of the URL (to a host that is
// neither it nor a subdomain of it), the WithHeader headers are removed, as
// net/http removes Authorization. hc's own redirect policy applies to the
// redirects it lets through; hc itself is not changed.
func (c *Client) noDowngrade(hc *http.Client) *http.Client {
	cp := *hc
	prev := hc.CheckRedirect
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
			c.log.Warn("refused a redirect from wss to ws", "location", req.URL.Redacted())
			return http.ErrUseLastResponse
		}
		// net/http copies the headers of the first request to each
		// redirect, so the check covers every hop so far: once the chain
		// has left the host, the headers stay removed.
		origin := via[0].URL.Hostname()
		left := !isDomainOrSubdomain(req.URL.Hostname(), origin)
		for _, r := range via[1:] {
			left = left || !isDomainOrSubdomain(r.URL.Hostname(), origin)
		}
		if left {
			for _, h := range c.o.headers {
				req.Header.Del(h[0])
			}
		}
		if prev != nil {
			return prev(req, via)
		}
		if len(via) >= maxRedirects {
			return fmt.Errorf("stopped after %d redirects", maxRedirects)
		}
		return nil
	}
	return &cp
}

// isDomainOrSubdomain reports whether sub is parent or a subdomain of it,
// ignoring case, as net/http decides whether to keep Authorization on a
// redirect. An IPv6 address is only equal to itself.
func isDomainOrSubdomain(sub, parent string) bool {
	sub, parent = strings.ToLower(sub), strings.ToLower(parent)
	if sub == parent {
		return true
	}
	if strings.ContainsAny(sub, ":%") {
		return false
	}
	return strings.HasSuffix(sub, "."+parent)
}

func identity(u *url.URL) (string, error) {
	p := u.EscapedPath()
	seg := p[strings.LastIndex(p, "/")+1:]
	id, err := url.PathUnescape(seg)
	if err != nil || id == "" {
		return "", fmt.Errorf("%w: the url must end with the station identity", ocpp.ErrInvalidOption)
	}
	return id, nil
}

// ID returns the station identity.
func (c *Client) ID() string { return c.id }

// Role returns ocpp.ChargingStation. The call functions of the version
// packages use it to refuse an action the CSMS sends.
func (c *Client) Role() ocpp.Role { return ocpp.ChargingStation }

// Version returns the version negotiated on the current connection, or the
// last one; zero before the first connection.
func (c *Client) Version() ocpp.Version {
	return ocpp.Version(c.version.Load() & 0xFF) // only uint8 values are stored
}

// State returns the connection state.
func (c *Client) State() ocpp.State {
	return ocpp.State(c.state.Load() & 0xFF) // only uint8 values are stored
}

// Done returns a channel that is closed when the client has ended: Close
// or Shutdown has closed it, and the connection's reader, writer, pinger
// and dispatcher have returned, the dispatcher with the handler it runs,
// and the supervisor that redials, with the dial it runs. It is closed
// when the call of Close that closes returns, or later, by the last of
// those to return: no goroutine of the library waits for them. Functions
// registered with ocpp.AfterResponse are not waited for, and neither is a
// state handler, a connection metric or another observation
// (WithStateHandler, WithMetrics). A lost connection does not close it:
// the client can connect again, by itself with WithReconnect, as soon as
// the connection's reader, writer and pinger have returned, whether or not
// a handler still runs on its dispatcher (Stats.HandlersAbandoned); State
// and Err say how it stands.
func (c *Client) Done() <-chan struct{} { return c.doneCh }

// Err returns the error of the client's last state change, as
// WithStateHandler is given it, except in state Closed: from the moment
// Close sets that state, Err returns ocpp.ErrClosed, and so it does once
// Done is closed. It is nil before the first Connect and while the client
// connects or is connected. While the client is Disconnected, it says why:
// an error wrapping ocpp.ErrConnectionLost after a lost connection (with
// an *ocpp.CloseError when the CSMS sent a close frame), or the error of
// the Connect that failed, wrapping ocpp.ErrConnectFailed. Err does not
// take the client's lock, so the state handler may call it; there it is the
// current error, which may be that of a later change than the one being
// reported.
func (c *Client) Err() error {
	if p := c.lastErr.Load(); p != nil {
		return *p
	}
	return nil
}

// Connect opens the connection and returns once it is open, or with an
// error wrapping ocpp.ErrConnectFailed. It does not retry: with
// WithReconnect, redialling starts only after an open connection is lost.
// Connect on a connected client does nothing. While another Connect, or a
// redial of WithReconnect, is in progress, Connect waits for it, until ctx
// ends: it returns nil once the connection is open, or the other Connect's
// error. Close ends a Connect in progress with ocpp.ErrClosed. Connect
// reports Connecting, and then the outcome, to the state handler on its own
// goroutine, unless the handler is already running (WithStateHandler).
// While another Connect reports Connecting, or while 16 state changes wait
// for a state handler that does not return, Connect fails at once with an
// error wrapping ocpp.ErrConnectFailed and ocpp.ErrBusy.
func (c *Client) Connect(ctx context.Context) error {
	c.mu.Lock()
	switch {
	case c.closed:
		c.mu.Unlock()
		return ocpp.ErrClosed
	case c.State() == ocpp.Connected:
		c.mu.Unlock()
		return nil
	case c.State() == ocpp.Connecting && c.reporting:
		c.mu.Unlock()
		return fmt.Errorf("%w: %w: another Connect is reporting the Connecting state", ocpp.ErrConnectFailed, ocpp.ErrBusy)
	case c.State() == ocpp.Connecting:
		return c.waitConnectingLocked(ctx)
	case len(c.events) >= maxUndelivered:
		n := len(c.events)
		c.mu.Unlock()
		return fmt.Errorf("%w: %w: %d state changes are not yet reported", ocpp.ErrConnectFailed, ocpp.ErrBusy, n)
	}
	c.setStateLocked(ocpp.Connecting, nil)
	c.reporting = true
	c.mu.Unlock()

	// Connecting is reported before the dial. A state handler that ends
	// this goroutine with runtime.Goexit ends the attempt: it is reported
	// as failed, so that no Connect waits for it.
	reported := false
	defer func() {
		if !reported {
			c.abandonAttempt()
		}
	}()
	c.flush()
	c.mu.Lock()
	c.reporting = false
	closed := c.closed
	c.mu.Unlock()
	reported = true
	if closed {
		return ocpp.ErrClosed
	}

	dctx, cancel := c.untilClosed(ctx)
	ep, v, err := c.dial(dctx)
	cancel()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		if ep != nil {
			go func() { _ = ep.Close() }()
		}
		return ocpp.ErrClosed
	}
	if err != nil {
		c.setStateLocked(ocpp.Disconnected, err)
		c.mu.Unlock()
		c.flush()
		return err
	}
	c.attachLocked(ep, v)
	done := make(chan struct{})
	c.superDone = done
	c.superRunning = true
	// The supervisor outlives Connect: it keeps the values of ctx but not
	// its cancellation or deadline.
	go c.supervise(context.WithoutCancel(ctx), ep, done)
	c.mu.Unlock()
	c.flush()
	return nil
}

// abandonAttempt ends a Connect whose goroutine a state handler ended with
// runtime.Goexit while it reported Connecting: the attempt is reported as
// failed, by a goroutine of the library.
func (c *Client) abandonAttempt() {
	c.mu.Lock()
	c.reporting = false
	if !c.closed && c.State() == ocpp.Connecting {
		c.setStateLocked(ocpp.Disconnected, fmt.Errorf("%w: %w: the state handler ended the goroutine of Connect", ocpp.ErrConnectFailed, ocpp.ErrHandlerPanic))
	}
	c.mu.Unlock()
	c.deliverAsync()
}

// waitConnectingLocked waits, with c.mu held and returning with it
// released, until the connection being opened opens or fails.
func (c *Client) waitConnectingLocked(ctx context.Context) error {
	for !c.closed && c.State() == ocpp.Connecting {
		ch := c.changed
		c.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ocpp.ErrConnectFailed, ctx.Err())
		}
		c.mu.Lock()
	}
	defer c.mu.Unlock()
	switch {
	case c.closed:
		return ocpp.ErrClosed
	case c.State() == ocpp.Connected:
		return nil
	default:
		// Disconnected: only a failed Connect leaves Connecting for it, and
		// it does so with its error, which wraps ocpp.ErrConnectFailed.
		return c.stateErr
	}
}

// untilClosed returns a context derived from parent that Close cancels.
func (c *Client) untilClosed(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	go func() {
		select {
		case <-c.closeCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// attachLocked makes ep the client's connection. What it reports is
// recorded and reported once c.mu is released.
func (c *Client) attachLocked(ep *engine.Endpoint, v ocpp.Version) {
	c.ep = ep
	c.version.Store(uint32(v))
	ep.Start()
	c.recordLocked(event{kind: eventConnect, info: ep.Info()})
	c.setStateLocked(ocpp.Connected, nil)
}

func (c *Client) info(v ocpp.Version) ocpp.ConnInfo {
	return ocpp.ConnInfo{StationID: c.id, Version: v, Role: ocpp.ChargingStation}
}

// dial opens one connection and returns its endpoint, not yet started.
func (c *Client) dial(ctx context.Context) (*engine.Endpoint, ocpp.Version, error) {
	ctx, cancel := context.WithTimeout(ctx, c.o.handshakeTimeout)
	defer cancel()
	subprotocols := make([]string, len(c.o.versions))
	for i, v := range c.o.versions {
		subprotocols[i] = v.Subprotocol()
	}
	conn, resp, err := transport.Dial(ctx, c.url, transport.DialOptions{
		HTTPClient: c.http, Header: c.header, Subprotocols: subprotocols, ReadLimit: int64(c.o.maxMessageSize),
		Compression: c.o.compression,
	})
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			// A 101 whose upgrade is broken is no refusal: no status to report.
			err = fmt.Errorf("%w: %w: %w", ocpp.ErrConnectFailed, &HandshakeError{StatusCode: resp.StatusCode}, err)
		} else {
			err = fmt.Errorf("%w: %w", ocpp.ErrConnectFailed, err)
		}
		c.o.metrics.OnConnectFailed(c.info(0), err)
		c.log.Warn("connect failed", "error", err)
		return nil, 0, err
	}
	// coder/websocket refuses a subprotocol that was not offered, so what
	// remains to refuse is a CSMS that selected none.
	v, ok := ocpp.ParseSubprotocol(conn.Subprotocol())
	if !ok {
		_ = conn.Close(transport.StatusPolicy, "no OCPP subprotocol")
		err := fmt.Errorf("%w: %w: the CSMS selected subprotocol %q", ocpp.ErrConnectFailed, ocpp.ErrUnsupportedVersion, conn.Subprotocol())
		c.o.metrics.OnConnectFailed(c.info(0), err)
		c.log.Warn("connect failed", "error", err)
		return nil, 0, err
	}
	info := c.info(v)
	info.Compression = conn.Compression()
	// A key of its own for every connection, so that its facts can be
	// joined (ConnInfo.SessionID).
	info.SessionID = engine.NewUUID()
	ep := engine.New(conn, engine.Config{
		Info:               info,
		Peer:               c,
		Dispatcher:         c.o.handlers[v],
		ResponseTimeout:    c.o.responseTimeout,
		MaxQueuedCalls:     c.o.maxQueuedCalls,
		Limits:             ocppj.Limits{MaxFrameSize: c.o.maxMessageSize},
		WriteTimeout:       c.o.writeTimeout,
		PingInterval:       c.o.pingInterval,
		MaxBadMessages:     c.o.maxBadMessages,
		IncomingRate:       c.o.incomingRate,
		IncomingBurst:      c.o.incomingBurst,
		Logger:             c.o.logger,
		Metrics:            c.o.metrics,
		CallInterceptor:    c.o.callInterceptor,
		HandlerInterceptor: c.o.handlerInterceptor,
		FrameObserver:      c.o.frameObserver,
		Authorizer:         c.o.authorizer,
		DecisionObserver:   c.o.decisionObserver,
		DecisionBudget:     c.decisions.For(""),
		DecisionTimeouts:   &c.decisionTimeouts,
		DecisionsAbandoned: &c.decisionsAbandoned,
		SecurityContext:    obsq.WithClass(context.Background(), obsq.Security()),
		HandlersAbandoned:  &c.handlersAbandoned,
		SendsDropped:       &c.sendsDropped,
		AfterBudget:        c.after.For(""),
		OnDone:             c.endpointDone,
	})
	// Counted until its OnDone, attached or not: every endpoint dialed is
	// started, by attachLocked or by the Close that discards it.
	c.mu.Lock()
	c.liveEndpoints++
	c.mu.Unlock()
	return ep, v, nil
}

// supervise waits for the connection to end and, with WithReconnect,
// redials until a connection opens or the client is closed.
//
// No application code runs on it, and it waits for none: its observations
// are queued, the state changes are delivered from another goroutine
// (deliverAsync) and bounded by dropping the oldest (recordLocked), and the
// end of a connection is the end of its I/O, whatever its handler does.
// Close waits for it unless it dials (dialing).
func (c *Client) supervise(base context.Context, ep *engine.Endpoint, done chan struct{}) {
	defer func() {
		close(done)
		c.mu.Lock()
		c.superRunning = false
		c.maybeDoneLocked()
		c.mu.Unlock()
	}()
	for {
		// The end of the connection's I/O, not of its dispatcher: a handler
		// that still runs is not waited for. It is counted
		// (Stats.HandlersAbandoned) and keeps Done open (endpointDone); a
		// new connection has a dispatcher of its own.
		select {
		case <-ep.IODone():
		case <-c.closeCh:
			// Close has closed the connection.
			<-ep.IODone()
			return
		}
		cause := ep.Err()
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return
		}
		c.ep = nil
		c.recordLocked(event{kind: eventDisconnect, info: ep.Info(), err: cause})
		c.setStateLocked(ocpp.Disconnected, cause)
		if c.o.reconnect == nil {
			c.mu.Unlock()
			c.deliverAsync()
			return
		}
		c.setStateLocked(ocpp.Connecting, nil)
		c.mu.Unlock()
		c.deliverAsync()

		for attempt := 1; ; attempt++ {
			select {
			case <-time.After(c.backoff(attempt)):
			case <-c.closeCh:
				return
			}
			c.o.metrics.OnReconnectAttempt(c.info(0), attempt)
			c.mu.Lock()
			if c.closed {
				c.mu.Unlock()
				return
			}
			c.dialing = true
			c.mu.Unlock()
			ctx, cancel := c.untilClosed(base)
			next, v, err := c.dial(ctx)
			cancel()
			c.mu.Lock()
			c.dialing = false
			if c.closed {
				c.mu.Unlock()
				if next != nil {
					_ = next.Close() // never started: bounded by the closing handshake
				}
				return
			}
			if err == nil {
				c.attachLocked(next, v)
				ep = next
				c.mu.Unlock()
				c.deliverAsync()
				break
			}
			c.mu.Unlock()
		}
	}
}

// backoff returns the delay before reconnection attempt n (OCPP 2.x Part 4
// §5.4; see Reconnect). The doubling saturates instead of overflowing.
func (c *Client) backoff(attempt int) time.Duration {
	c.mu.Lock()
	rp := c.o.reconnect
	if rp == nil {
		rp = c.redial // SetReconnect(nil) during the redial loop
	}
	r := *rp
	c.mu.Unlock()
	d := r.WaitMinimum
	for i := 1; i < attempt && i <= r.RepeatTimes && d < math.MaxInt64/2; i++ {
		d *= 2
	}
	if j := jitter(r.RandomRange); j > math.MaxInt64-d {
		d = math.MaxInt64 // saturate: a wrapped sum would reconnect at once
	} else {
		d += j
	}
	return d
}

// jitter returns a uniformly random duration in [0, max], from crypto/rand
// so that stations sharing a seed (or a math/rand default) do not reconnect
// in lockstep.
func jitter(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	bound := new(big.Int).Add(big.NewInt(int64(max)), big.NewInt(1))
	// crypto/rand.Reader never fails (Go 1.24+: it crashes the program
	// instead), so rand.Int cannot either.
	n, _ := rand.Int(rand.Reader, bound)
	return time.Duration(n.Int64())
}

// SetReconnect changes the reconnection back-off from the next attempt on:
// for a CSMS that sets the RetryBackOff variables of OCPPCommCtrlr (2.x)
// while the station runs. Nil stops reconnecting after the next loss; a
// reconnect already waiting finishes with the settings it had.
func (c *Client) SetReconnect(r *Reconnect) error {
	if r != nil {
		if err := r.check(); err != nil {
			return err
		}
		cp := *r
		r = &cp
	}
	c.mu.Lock()
	if r == nil && c.o.reconnect != nil {
		c.redial = c.o.reconnect
	}
	c.o.reconnect = r
	c.mu.Unlock()
	return nil
}

// setStateLocked records a state change, to be reported to the state
// handler after c.mu is released. Every caller changes the state: the
// transitions are Disconnected → Connecting → Connected → Disconnected (→
// Connecting …), and any → Closed once.
func (c *Client) setStateLocked(s ocpp.State, err error) {
	last := err
	if s == ocpp.Closed {
		last = ocpp.ErrClosed
	}
	c.lastErr.Store(&last) // before the state: who sees the state sees its error
	c.state.Store(uint32(s))
	c.stateErr = err
	close(c.changed)
	c.changed = make(chan struct{})
	c.recordLocked(event{kind: eventState, state: s, err: err})
}

// recordLocked appends ev to what is to be reported. The caller reports it
// after releasing c.mu, with flush or deliverAsync. When maxUndelivered
// events wait already (the state handler or a connection metric does not
// return), the oldest is dropped and counted: a state is a level, and the
// latest is what the handler needs.
func (c *Client) recordLocked(ev event) {
	if len(c.events) >= maxUndelivered {
		old := c.events[0]
		c.events[0] = event{}
		c.events = c.events[1:]
		c.stateDropped++
		c.log.Warn("state change not reported: the state handler or a connection metric is slower than the connection's state changes",
			"dropped", describe(old), "count", c.stateDropped)
	}
	c.events = append(c.events, ev)
}

// flush reports the recorded events on the calling goroutine, unless a
// delivery is already running: that one reports them, in order, after what
// it is reporting. c.mu must not be held.
func (c *Client) flush() {
	if c.takeToken() {
		c.deliver()
	}
}

// deliverAsync reports the recorded events on a goroutine of the library,
// unless a delivery is already running. The supervisor uses it, so that
// application code never runs on it.
func (c *Client) deliverAsync() {
	if c.takeToken() {
		go c.deliver()
	}
}

// takeToken takes the delivery token when events are waiting and nobody
// holds it.
func (c *Client) takeToken() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.delivering || len(c.events) == 0 {
		return false
	}
	c.delivering = true
	return true
}

// deliver reports the recorded events in order, one at a time, with c.mu
// released during each, until none is left; the caller holds the token. A
// panic is recovered where the callback is called. A callback that ends the
// goroutine with runtime.Goexit passes the token, with what is left, to a
// new goroutine of the library.
func (c *Client) deliver() {
	returned := false
	defer func() {
		if !returned {
			c.handOff()
		}
	}()
	for {
		c.mu.Lock()
		if len(c.events) == 0 {
			c.delivering = false
			c.mu.Unlock()
			returned = true
			return
		}
		ev := c.events[0]
		c.events[0] = event{}
		c.events = c.events[1:]
		c.inReport = true
		c.mu.Unlock()
		c.report(ev)
		c.mu.Lock()
		c.inReport = false
		c.mu.Unlock()
	}
}

// describe names what an event reports, for a log record.
func describe(ev event) string {
	switch ev.kind {
	case eventConnect:
		return "Metrics.OnConnect"
	case eventDisconnect:
		return "Metrics.OnDisconnect"
	default:
		return ev.state.String()
	}
}

// handOff passes the delivery token to a new goroutine after a callback
// ended the one that held it with runtime.Goexit.
func (c *Client) handOff() {
	go func() {
		hooks.Call(c.log, "logger", func() {
			c.log.Error("a state handler or connection metric called runtime.Goexit; the next state changes are reported from another goroutine")
		})
		c.deliver()
	}()
}

// report calls the application's code for one event.
func (c *Client) report(ev event) {
	switch ev.kind {
	case eventConnect:
		c.stateMetrics.OnConnect(ev.info)
		hooks.Call(c.log, "logger", func() { c.log.Info("connected", "ocpp_version", ev.info.Version.String()) })
	case eventDisconnect:
		c.stateMetrics.OnDisconnect(ev.info, ev.err)
	default:
		if h := c.o.stateHandler; h != nil {
			hooks.Call(c.log, "state handler", func() { h(ev.state, ev.err) })
		}
	}
}

// Call sends a CALL to the CSMS and waits for its result (see ocpp.Caller).
// While the client is not connected it fails at once with
// ocpp.ErrNotConnected; nothing is queued.
func (c *Client) Call(ctx context.Context, action string, req, resp any) error {
	c.mu.Lock()
	ep, closed := c.ep, c.closed || c.draining
	c.mu.Unlock()
	if closed {
		return ocpp.ErrClosed
	}
	if ep == nil {
		return ocpp.ErrNotConnected
	}
	return ep.Call(ctx, action, req, resp)
}

// Send sends a SEND to the CSMS (OCPP 2.1; see ocpp.Sender). It is never
// answered and does not wait for an outstanding CALL. While the client is
// not connected it fails at once with ocpp.ErrNotConnected.
func (c *Client) Send(ctx context.Context, action string, req any) error {
	c.mu.Lock()
	ep, closed := c.ep, c.closed || c.draining
	c.mu.Unlock()
	if closed {
		return ocpp.ErrClosed
	}
	if ep == nil {
		return ocpp.ErrNotConnected
	}
	return ep.Send(ctx, action, req)
}

// Close closes the connection and stops reconnecting. Pending calls fail
// with ocpp.ErrClosed, and so does every Connect, Call and Send after it.
//
// Close is safe to call more than once and from multiple goroutines. The
// call that closes returns once the connection is closed and its reader,
// writer and pinger have returned (within the bound of the closing
// handshake), and the supervisor that redials, unless it is dialing: a
// dial runs the application's transport and TLS callbacks, and is not
// waited for. It does not wait for application code: a handler that is
// running, and so the dispatcher that runs it (Close may be called from
// a handler), counted (Stats.HandlersAbandoned); functions registered
// with ocpp.AfterResponse; the state handler, counted
// (Stats.StateHandlersAbandoned). The observations (metrics callbacks, the frame and decision
// observers, log records) queued before it returns are delivered before it
// returns, within 500 ms: what is still queued then is dropped and counted
// (Stats().ObservationsDropped), and a callback still running is not
// waited for (Stats().ObservationsAbandoned). Every other call, during or
// after that one, returns nil at once and does nothing. Done is closed once everything has returned.
// Close reports Closed to the state handler from a goroutine of the
// library, after the changes before it, and does not wait for it.
func (c *Client) Close() error { return c.close(obsq.CloseBound) }

// close closes the client, waiting at most settle for the observations.
func (c *Client) close(settle time.Duration) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	close(c.closeCh)
	ep, done, dialing := c.ep, c.superDone, c.dialing
	c.ep = nil
	c.mu.Unlock()
	if ep != nil {
		_ = ep.Close()
	}
	if done != nil && !dialing {
		<-done
	}
	c.mu.Lock()
	if ep != nil && c.State() == ocpp.Connected {
		c.recordLocked(event{kind: eventDisconnect, info: ep.Info()})
	}
	if c.inReport {
		// The state handler or a connection metric runs; Closed is
		// reported after it, and nothing waits for it.
		c.stateAbandoned++
	}
	c.setStateLocked(ocpp.Closed, nil)
	c.closeReturned = true
	c.maybeDoneLocked()
	c.mu.Unlock()
	c.deliverAsync()
	c.obs.Settle(settle)
	return nil
}

// endpointDone is the OnDone of every connection: its dispatcher has
// returned, with the handler it ran.
func (c *Client) endpointDone() {
	c.mu.Lock()
	c.liveEndpoints--
	c.maybeDoneLocked()
	c.mu.Unlock()
}

// maybeDoneLocked closes Done when Close has returned and the supervisor
// and every connection's dispatcher too. c.mu is held.
func (c *Client) maybeDoneLocked() {
	if c.closeReturned && !c.superRunning && c.liveEndpoints == 0 && !c.doneClosed {
		c.doneClosed = true
		close(c.doneCh)
	}
}

// HandshakeError is the HTTP status with which the CSMS refused the
// WebSocket handshake. Connect's error wraps it next to
// ocpp.ErrConnectFailed, so that an application can decide how to go on:
// 401 wrong credentials, 404 unknown identity, 409 already connected, 503
// try later. A 101 whose upgrade headers are broken is not reported as one;
// a refused redirect from wss:// to ws:// is, with the redirect's status.
//
//	var he *client.HandshakeError
//	if errors.As(err, &he) && he.StatusCode == http.StatusUnauthorized { ... }
type HandshakeError struct {
	StatusCode int
}

// Error implements error.
func (e *HandshakeError) Error() string {
	return fmt.Sprintf("HTTP %d %s", e.StatusCode, http.StatusText(e.StatusCode))
}

// checkHeader refuses header names that are not HTTP tokens, values with
// control characters, and the headers the client sets itself.
func checkHeader(name, value string) error {
	if name == "" || strings.IndexFunc(name, func(r rune) bool {
		return r <= ' ' || r >= 0x7f || strings.ContainsRune(`"(),/:;<=>?@[\]{}`, r)
	}) >= 0 {
		return fmt.Errorf("%w: header name %q", ocpp.ErrInvalidOption, name)
	}
	if strings.ContainsAny(value, "\r\n\x00") {
		return fmt.Errorf("%w: header %s has a control character", ocpp.ErrInvalidOption, name)
	}
	switch c := http.CanonicalHeaderKey(name); {
	case c == "Authorization", c == "Host", c == "Connection", c == "Upgrade", strings.HasPrefix(c, "Sec-Websocket-"):
		return fmt.Errorf("%w: header %s is set by the client", ocpp.ErrInvalidOption, c)
	}
	return nil
}

// Shutdown stops new calls (they fail with ocpp.ErrClosed) and the dispatch
// of CALLs from the CSMS that have not started, waits until what is in
// flight is done (the calls already made have their answers, the handlers
// that have started have answered, and every queued frame, SENDs and
// answers included, is written), until ctx ends, or until the response
// timeout passes (WithResponseTimeout: an answer would come too late
// after it; the wait is never unbounded), and then closes like Close,
// delivering the observations within what remains of ctx and at most 500 ms.
// It returns ctx.Err() when ctx ended first, and context.DeadlineExceeded
// when the response timeout passed; the client is closed either way, and
// a handler still running then is counted (Stats.HandlersAbandoned).
// Called from a handler, it waits for that handler, and so until ctx ends
// or the response timeout passes: close from a handler with Close, or with
// Shutdown in ocpp.AfterResponse.
func (c *Client) Shutdown(ctx context.Context) error {
	c.mu.Lock()
	c.draining = true
	ep := c.ep
	c.mu.Unlock()
	var err error
	if ep != nil {
		ep.Drain()
		dctx, cancel := context.WithTimeout(ctx, c.o.responseTimeout)
		t := time.NewTicker(2 * time.Millisecond)
		for !ep.Idle() && ep.Err() == nil && err == nil {
			select {
			case <-t.C:
			case <-dctx.Done():
				err = dctx.Err()
			}
		}
		t.Stop()
		cancel()
	}
	_ = c.close(obsq.BoundBy(ctx))
	return err
}

var (
	_ ocpp.Peer   = (*Client)(nil)
	_ ocpp.Sender = (*Client)(nil)
)
