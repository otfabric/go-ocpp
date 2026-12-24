// SPDX-License-Identifier: MIT

// Package engine is the OCPP-J RPC endpoint that the client and the server
// share: one Endpoint per WebSocket connection, whichever side opened it
// (ARCHITECTURE.md, "The engine"; ADR 0004).
//
// An Endpoint runs three goroutines: a reader, which decodes frames and
// routes them; a writer, the only one that writes to the connection; and a
// dispatcher, which handles incoming CALLs one at a time; with PingInterval
// a fourth, the pinger. Done and Close wait for these (see each). Outgoing
// CALLs take a single slot, because OCPP-J allows one outstanding CALL per
// direction (SPECIFICATIONS.md T6); callers wait for it in a bounded queue.
//
// Application code runs on these goroutines: the message authorizer, the
// dispatcher's handlers and the handler interceptor on the dispatcher; and,
// on a goroutine of their own per handled CALL, the functions a handler
// registered with ocpp.AfterResponse. All of it is recovered where it is
// called when it does not return normally, logged with its stack, and the
// endpoint goes on. That includes runtime.Goexit, which recover does not
// see: deferred code answers the message, and a new dispatcher goroutine
// (or AfterResponse goroutine) takes over. The frame observer, the metrics
// callbacks and the decision observer also run on them; the owners
// (client, server) wrap them so that a panic is recovered (internal/hooks).
// A Goexit in one of them on the reader, the writer or the pinger closes the
// connection as lost: those goroutines cannot be replaced halfway through a
// frame.
package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/internal/transport"
	"github.com/otfabric/go-ocpp/ocppj"
)

// Defaults for Config fields left zero.
const (
	DefaultResponseTimeout = 30 * time.Second
	DefaultMaxQueuedCalls  = 64
	DefaultWriteTimeout    = 10 * time.Second
)

// Config configures an Endpoint.
type Config struct {
	// Info identifies the connection in logs, metrics and interceptors.
	// Info.Version is the negotiated version and must be valid.
	Info ocpp.ConnInfo
	// Peer is what handlers receive as the other end of the connection.
	Peer ocpp.Peer
	// Dispatcher handles incoming CALLs; nil answers every CALL with
	// NotImplemented.
	Dispatcher ocpp.Dispatcher
	// CanSend reports whether this end may send an action; nil allows all.
	CanSend func(action string) bool

	ResponseTimeout time.Duration
	MaxQueuedCalls  int
	WriteTimeout    time.Duration
	Limits          ocppj.Limits
	// PingInterval is the time between WebSocket pings; a pong must arrive
	// within it, or the connection is lost. A ping sent while the reader
	// waits for room in the incoming queue is not counted (pingLoop). Zero:
	// no pings.
	PingInterval time.Duration
	// PongTimeout bounds the wait for the pong of a ping; zero: the
	// PingInterval.
	PongTimeout time.Duration
	// MaxBadMessages closes the connection (status 1008) once that many
	// malformed frames have been received on it. Zero: no limit.
	MaxBadMessages int
	// IncomingRate limits how many incoming CALLs and SENDs are dispatched
	// per second, with bursts of IncomingBurst (at least 1). Messages over
	// the rate wait; none is refused. Zero: no limit.
	IncomingRate  float64
	IncomingBurst int

	Logger             *slog.Logger // nil: discard
	Metrics            ocpp.Metrics // nil: none
	CallInterceptor    ocpp.Interceptor
	HandlerInterceptor ocpp.Interceptor
	FrameObserver      ocpp.FrameObserver
	// Authorizer decides every incoming CALL and SEND before its handler,
	// and every outgoing one before it is sent (authorize.go). Nil: none.
	Authorizer ocpp.MessageAuthorizer
	// DecisionObserver gets every decision of Authorizer. Nil: none.
	DecisionObserver ocpp.DecisionObserver
	// SecurityContext is the context the log records of security facts
	// (a refused message) are logged with, so that the owner's logger can
	// tell them apart. Nil: context.Background().
	SecurityContext context.Context
	// DecisionBudget bounds the decisions of Authorizer on incoming CALLs
	// and SENDs that run at once, abandoned ones included (authorize.go).
	// Nil: no bound but the one decision per connection a dispatcher waits
	// for.
	DecisionBudget Budget
	// DecisionTimeouts, when set, counts the incoming messages refused
	// because the authorizer did not decide within ResponseTimeout, and
	// DecisionsAbandoned those refused because the connection ended while
	// the decision was pending (ocpp.DecisionEnded): the dispatcher stops
	// waiting for the authorizer, which runs on.
	DecisionTimeouts   *atomic.Uint64
	DecisionsAbandoned *atomic.Uint64
	// HandlersAbandoned, when set, counts the connections that ended while
	// application code ran on their dispatcher (a handler, the handler
	// interceptor, a method of the error a handler returned): Close does
	// not wait for it. The authorizer is not: the dispatcher stops waiting
	// for it when the connection ends (DecisionsAbandoned).
	HandlersAbandoned *atomic.Uint64
	// SendsDropped, when set, counts the incoming SENDs dropped because the
	// incoming queue was full while an outgoing CALL awaited its response
	// (enqueue).
	SendsDropped *atomic.Uint64
	// AfterBudget bounds the functions registered with ocpp.AfterResponse
	// that run at once, abandoned ones included. Nil: no bound.
	AfterBudget Budget
	// OnIOEnd, when set, is called once the reader, the writer and the
	// pinger have returned, and OnDone once the dispatcher has too, each on
	// the goroutine that returned last and before IODone or Done is closed.
	// They are the owner's, not the application's: they must not block.
	OnIOEnd, OnDone func()
	// NewMessageID returns a message ID of at most 36 characters, unique on
	// the connection. Nil: a random UUID.
	NewMessageID func() string
}

// Budget is a counted budget of execution: Acquire takes a unit, or reports
// false at once when none is free; Release gives one back. A unit stays
// taken while the application code it was taken for runs, also after the
// endpoint has ended.
type Budget interface {
	Acquire() bool
	Release()
}

// Bounds of the incoming queue.
const (
	// incomingQueue is how many incoming CALLs and SENDs wait for the
	// dispatcher before the reader stops reading (enqueue).
	incomingQueue = 16
	// maxOverflow is how many more the reader keeps while an outgoing CALL
	// awaits its response, so that it can read that response; past it, or
	// past maxOverflowFrames frames of the size limit, a CALL is over any
	// bound OCPP lets the peer reach and closes the connection (1008), and
	// a SEND is dropped and counted (enqueue).
	maxOverflow       = 256
	maxOverflowFrames = 16
	// defaultFrameSize stands for the size limit when there is none.
	defaultFrameSize = 1 << 20
)

// Endpoint is one OCPP-J RPC endpoint over one connection. It is safe for
// concurrent use.
type Endpoint struct {
	cfg  Config
	conn transport.Conn
	log  *slog.Logger

	ctx    context.Context // ends when the endpoint shuts down
	cancel context.CancelFunc

	slot    chan struct{} // holds a token while a CALL is outstanding
	waiting atomic.Int64  // callers waiting for the slot

	mu      sync.Mutex
	pending *pendingCall
	// awaiting is set while pending is (an outgoing CALL awaits its
	// response), for the reader; wake tells a reader that waits for room
	// in the incoming queue that a CALL now awaits its response.
	awaiting atomic.Bool
	wake     chan struct{}

	// unwritten counts the frames queued on results, calls and sends and not yet
	// written: a frame the writer has taken off its queue is still being written.
	unwritten atomic.Int64
	// handling counts the incoming CALLs and SENDs read and not yet handled:
	// queued, or in their handler. A CALL's answer is queued (unwritten) before
	// the CALL stops counting here.
	handling atomic.Int64
	// active counts the handlers that started before a drain, so that the
	// drain can tell whether one is running; draining refuses new outgoing
	// CALLs and SENDs and stops dispatching incoming CALLs that have not
	// started. Incoming SENDs dispatched while draining are not counted.
	active   atomic.Int64
	draining atomic.Bool

	results chan []byte  // CALLRESULT and CALLERROR frames to write
	calls   chan outCall // CALL frames to write
	sends   chan []byte  // SEND frames to write (2.1); they do not wait for the CALL slot

	// The incoming CALLs and SENDs to dispatch, in order, and the size of
	// their payloads (enqueue, next).
	inMu    sync.Mutex
	inQ     []ocppj.Frame
	inBytes int
	inReady chan struct{} // a frame was queued
	inRoom  chan struct{} // a frame was taken

	startOnce    sync.Once
	shutdownOnce sync.Once
	cause        error         // why the endpoint ended; set before ctx is cancelled
	ioDone       chan struct{} // closed when the reader, the writer and the pinger have exited
	done         chan struct{} // closed when the dispatcher has exited too (see Done)
	ioLive, live atomic.Int64  // goroutines of ioDone, and of done, not yet returned
	inHandler    atomic.Bool
	appRunning   atomic.Bool // application code runs on the dispatcher: a handler, the interceptor, a method of the handler's error
	// lateApp is closed when the dispatcher starts application code after
	// the endpoint ended (a SEND delivered after the end), so that Close
	// does not wait for it.
	lateApp     chan struct{}
	lateAppOnce sync.Once
	badMessages atomic.Int64
	// readerWaits is odd while the reader waits for room in the incoming
	// queue, and changes each time that wait starts or ends (enqueue).
	readerWaits atomic.Int64
	limiter     *limiter // nil without IncomingRate
}

type pendingCall struct {
	id, action string
	sent       time.Time
	info       ocpp.CallInfo
	ch         chan callResult // buffered: receives exactly one result
	timer      *time.Timer
	// taken is set, under mu, when the writer takes the CALL's frame off its
	// queue. A call that finishes before that is not written at all.
	taken bool
}

// outCall is a CALL frame queued for the writer, with the call it belongs to.
type outCall struct {
	data []byte
	p    *pendingCall
}

type callResult struct {
	payload json.RawMessage
	err     error
}

// New returns an Endpoint on conn. It does nothing until Start, so that the
// owner can make the endpoint reachable (for handlers that call back)
// before the first frame is read.
func New(conn transport.Conn, cfg Config) *Endpoint {
	if cfg.ResponseTimeout <= 0 {
		cfg.ResponseTimeout = DefaultResponseTimeout
	}
	if cfg.MaxQueuedCalls <= 0 {
		cfg.MaxQueuedCalls = DefaultMaxQueuedCalls
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = DefaultWriteTimeout
	}
	if cfg.PongTimeout <= 0 {
		cfg.PongTimeout = cfg.PingInterval
	}
	if cfg.Metrics == nil {
		cfg.Metrics = ocpp.NopMetrics{}
	}
	if cfg.NewMessageID == nil {
		cfg.NewMessageID = NewUUID
	}
	var lim *limiter
	if cfg.IncomingRate > 0 {
		lim = newLimiter(cfg.IncomingRate, cfg.IncomingBurst)
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	log = log.With("station_id", cfg.Info.StationID, "ocpp_version", cfg.Info.Version.String())
	if cfg.Info.SessionID != "" {
		log = log.With("session_id", cfg.Info.SessionID)
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := &Endpoint{
		limiter: lim,
		cfg:     cfg,
		conn:    conn,
		log:     log,
		ctx:     ctx,
		cancel:  cancel,
		slot:    make(chan struct{}, 1),
		wake:    make(chan struct{}, 1),
		results: make(chan []byte, 8),
		calls:   make(chan outCall, 1),
		sends:   make(chan []byte, 16),
		inReady: make(chan struct{}, 1),
		inRoom:  make(chan struct{}, 1),
		ioDone:  make(chan struct{}),
		done:    make(chan struct{}),
		lateApp: make(chan struct{}),
	}
	return e
}

// Start starts the endpoint's goroutines. Calling it again does nothing.
func (e *Endpoint) Start() {
	e.startOnce.Do(func() {
		// No goroutine waits for the others: the last of the I/O goroutines
		// to return closes ioDone, and the last of all closes done, so that
		// nothing of the library waits for a handler that does not return.
		nio := int64(2)
		if e.cfg.PingInterval > 0 {
			nio++
		}
		e.ioLive.Store(nio)
		e.live.Store(nio + 1)
		go func() { defer e.ioExit(); e.guarded("reader", e.readLoop) }()
		go func() { defer e.ioExit(); e.guarded("writer", e.writeLoop) }()
		if e.cfg.PingInterval > 0 {
			go func() { defer e.ioExit(); e.guarded("pinger", e.pingLoop) }()
		}
		go e.runDispatcher()
	})
}

// ioExit is the end of one of the I/O goroutines.
func (e *Endpoint) ioExit() {
	if e.ioLive.Add(-1) == 0 {
		if c := e.cfg.HandlersAbandoned; c != nil && e.appRunning.Load() {
			c.Add(1) // the connection has ended; nothing waits for the handler
		}
		if f := e.cfg.OnIOEnd; f != nil {
			f() // before ioDone: what waits for IODone sees its effect
		}
		close(e.ioDone)
	}
	e.exit()
}

// exit is the end of one of the endpoint's goroutines.
func (e *Endpoint) exit() {
	if e.live.Add(-1) == 0 {
		if f := e.cfg.OnDone; f != nil {
			f() // before done: what waits for Done sees its effect
		}
		close(e.done)
	}
}

// IODone is closed when the endpoint has shut down and its reader, writer
// and pinger have returned: the connection is closed. The dispatcher may
// still run a handler (Done).
func (e *Endpoint) IODone() <-chan struct{} { return e.ioDone }

// Info returns the connection's ConnInfo (Config.Info).
func (e *Endpoint) Info() ocpp.ConnInfo { return e.cfg.Info }

// Done is closed when the endpoint has shut down and its goroutines have
// returned: the reader, the writer, the pinger and the dispatcher, with the
// handler the dispatcher is running and the SENDs it still delivers (Drain).
//
// It does not wait for the functions registered with ocpp.AfterResponse:
// they are application code on goroutines of their own, and may close or
// shut down the endpoint themselves, which a wait for them would never
// survive. The calls they make on an ended endpoint fail at once. Nor does
// it wait for the goroutine of a CloseWith, which only runs shutdown: that
// has closed the connection before any of the four can return.
func (e *Endpoint) Done() <-chan struct{} { return e.done }

// Err returns why the endpoint shut down: ocpp.ErrClosed after Close,
// otherwise an error wrapping ocpp.ErrConnectionLost. It returns nil while
// the endpoint runs.
func (e *Endpoint) Err() error {
	select {
	case <-e.ctx.Done():
		return e.cause
	default:
		return nil
	}
}

// Close closes the connection with a normal closure at once: frames still
// queued or being written are dropped (Shutdown waits for them). It returns
// once the connection is closed and the reader, the writer and the pinger
// have returned (within the bound of the closing handshake), and the
// dispatcher as well unless it runs application code: a handler that is
// running, or a SEND delivered after the end. Done reports when the
// dispatcher has returned too. Like Done, it does not wait for functions
// registered with ocpp.AfterResponse, which may call it. No application code
// runs on the goroutines Close waits for: it may be called from any
// callback.
//
// Close is safe to call more than once and from multiple goroutines: every
// call returns nil, after the same wait.
func (e *Endpoint) Close() error {
	e.shutdown(ocpp.ErrClosed, transport.StatusNormal, "")
	e.Start() // so that Done is closed for an endpoint that never started
	<-e.ioDone
	if e.inHandler.Load() {
		return nil
	}
	select {
	case <-e.done:
	case <-e.lateApp:
	}
	return nil
}

// Idle reports whether nothing is in flight: no outgoing CALL is outstanding
// or waiting for the slot, no frame (CALL, SEND, CALLRESULT, CALLERROR) is
// queued or being written, and no incoming CALL is queued or being handled.
// While draining, incoming CALLs that have not started do not count: they are
// not dispatched any more; nor do incoming SENDs dispatched after Drain, so
// that a peer that keeps sending cannot keep the drain from ending (they are
// still delivered, see Drain). It is what a graceful shutdown waits for.
func (e *Endpoint) Idle() bool {
	e.mu.Lock()
	pending := e.pending != nil
	e.mu.Unlock()
	incoming := e.handling.Load()
	if e.draining.Load() {
		incoming = e.active.Load()
	}
	return !pending && e.waiting.Load() == 0 && e.unwritten.Load() == 0 && incoming == 0
}

// Drain starts a graceful shutdown: new outgoing CALLs and SENDs fail with
// ocpp.ErrClosed, and incoming CALLs that have not started are no longer
// dispatched (they get no answer, as after Close). What is in flight goes on:
// wait for Idle, then Close. A connection busy in both directions reaches
// Idle once the CALLs in flight are answered. Incoming SENDs are still
// delivered, with a context that Close does not cancel, but those dispatched
// after Drain do not keep the endpoint from being Idle: the SENDs received
// before Close are delivered after it, and Done reports when they have been.
func (e *Endpoint) Drain() { e.draining.Store(true) }

// HandlerRunning reports whether a handler is running. Owners use it to
// avoid waiting for a handler from inside that handler.
func (e *Endpoint) HandlerRunning() bool { return e.inHandler.Load() }

// CloseWith closes the connection with the given WebSocket status and
// reason, and with cause as Err. It does not wait.
func (e *Endpoint) CloseWith(cause error, code int, reason string) {
	go func() {
		e.shutdown(cause, code, reason)
		e.Start()
	}()
}

// CloseWithin is CloseWith whose closing handshake is cut short after d:
// the connection is then aborted, whatever the peer does.
func (e *Endpoint) CloseWithin(cause error, code int, reason string, d time.Duration) {
	time.AfterFunc(d, func() {
		select {
		case <-e.ioDone:
		default:
			e.conn.Abort()
		}
	})
	e.CloseWith(cause, code, reason)
}

// shutdown ends the endpoint with cause. A code of zero aborts the
// connection without the closing handshake, for a peer that no longer
// responds (no pong, a write that timed out): waiting for its close frame
// would only delay noticing the loss.
func (e *Endpoint) shutdown(cause error, code int, reason string) {
	e.shutdownOnce.Do(func() {
		e.cause = cause
		// Close the WebSocket before cancelling: the reader must still be
		// reading to complete the closing handshake.
		if code == 0 {
			e.conn.Abort()
		} else {
			_ = e.conn.Close(code, reason)
		}
		e.cancel()
		e.mu.Lock()
		p := e.pending
		e.mu.Unlock()
		if p != nil {
			e.finish(p, callResult{err: cause})
		}
		if errors.Is(cause, ocpp.ErrClosed) {
			e.log.Debug("connection closed")
		} else {
			e.log.Info("connection lost", "error", cause)
		}
	})
}

// guarded runs loop, one of the connection's I/O goroutines. When
// application code on it (a frame observer, a metrics callback) calls
// runtime.Goexit, loop does not return and the goroutine ends: the
// connection is then closed as lost, so that it is not left open without
// its reader, writer or pinger.
func (e *Endpoint) guarded(name string, loop func()) {
	returned := false
	defer func() {
		if !returned {
			e.log.Error("a callback ended the connection's goroutine (runtime.Goexit); closing", "goroutine", name)
			e.shutdown(lost(fmt.Errorf("%w: a callback on the connection's %s called runtime.Goexit", ocpp.ErrHandlerPanic, name)), transport.StatusInternalError, "")
		}
	}()
	loop()
	returned = true
}

// runDispatcher runs the dispatcher and counts its end (exit) when it
// returns. When application code on it ends the goroutine (runtime.Goexit
// in a handler or the handler interceptor), the message has been answered
// and reported by deferred code (dispatch, handle, handleSend), and a new
// goroutine goes on with the next message: the connection goes on, as
// after a panic.
func (e *Endpoint) runDispatcher() {
	returned := false
	defer func() {
		if !returned {
			go e.runDispatcher()
			return
		}
		e.exit()
	}()
	e.dispatchLoop()
	returned = true
}

// lost wraps err as a lost connection.
func lost(err error) error {
	if errors.Is(err, ocpp.ErrConnectionLost) {
		return err
	}
	return fmt.Errorf("%w: %w", ocpp.ErrConnectionLost, err)
}

// NewUUID returns a random (version 4) UUID, 36 characters long.
func NewUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	var s [36]byte
	hex.Encode(s[0:8], b[0:4])
	s[8] = '-'
	hex.Encode(s[9:13], b[4:6])
	s[13] = '-'
	hex.Encode(s[14:18], b[6:8])
	s[18] = '-'
	hex.Encode(s[19:23], b[8:10])
	s[23] = '-'
	hex.Encode(s[24:36], b[10:16])
	return string(s[:])
}

// debugOn reports whether the logger records debug messages. A debug message
// of the request path is built only when it does: its arguments allocate
// even when the handler discards them (OBS-R02, cheap when unset).
func (e *Endpoint) debugOn() bool { return e.log.Enabled(context.Background(), slog.LevelDebug) }
