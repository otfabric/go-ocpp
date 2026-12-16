// SPDX-License-Identifier: MIT

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/internal/after"
	"github.com/otfabric/go-ocpp/internal/transport"
	"github.com/otfabric/go-ocpp/ocppj"
)

func (e *Endpoint) readLoop() {
	for {
		data, err := e.conn.ReadMessage(e.ctx)
		if err != nil {
			if ce, ok := errors.AsType[*transport.CloseError](err); ok {
				e.shutdown(lost(&ocpp.CloseError{Code: ce.Code, Reason: ce.Reason}), ce.Code, "")
			} else {
				e.shutdown(lost(err), transport.StatusInternalError, "")
			}
			return
		}
		if obs := e.cfg.FrameObserver; obs != nil {
			obs(e.cfg.Info, ocpp.Incoming, data)
		}
		f, err := ocppj.Decode(data, e.cfg.Info.Version, e.cfg.Limits)
		if err != nil {
			e.malformed(err)
			continue
		}
		switch f.Type {
		case ocppj.Call, ocppj.Send:
			// SENDs are handled in order with the CALLs, and never answered.
			e.handling.Add(1)
			if !e.enqueue(f) {
				e.handling.Add(-1)
				return
			}
		case ocppj.CallResult, ocppj.CallError:
			e.respond(f)
		case ocppj.CallResultError:
			// The peer could not process a CALLRESULT of ours (2.1 Part 4
			// §4.2.3). There is nothing to answer; it is reported.
			ce := &ocpp.CallError{Code: f.ErrorCode, Description: f.Description, Details: f.Details}
			err := fmt.Errorf("%w: the peer could not process the response to message %q: %w", ocpp.ErrProtocol, f.ID, ce)
			e.cfg.Metrics.OnProtocolError(e.cfg.Info, err)
			e.log.Warn("response refused by the peer", "message_id", f.ID, "error_code", string(f.ErrorCode), "error", err)
		}
	}
}

// enqueue hands an incoming CALL or SEND to the dispatcher, and reports false
// when the endpoint ended first.
//
// While an outgoing CALL awaits its response the reader never waits here:
// it keeps the frame, beyond the incoming queue, so that it goes on reading
// and reads the response (a response that arrived is never reported as a
// timeout). It keeps at most maxOverflow frames more, of at most
// maxOverflowFrames times the size limit together. Past that:
//   - a CALL closes the connection with 1008: the peer has more CALLs
//     waiting for an answer than OCPP lets it have (one outstanding;
//     OCPP-J 1.6 §4.1.1, 2.x Part 4 §4.1.1);
//   - a SEND is dropped and counted (Config.SendsDropped), and logged at
//     Warn with its action and message ID: a peer may send SENDs at any
//     time, also while a CALL is outstanding (2.1 Part 4 §4.1.1, §4.2.4),
//     so a stream of them that the dispatcher does not keep up with is
//     not a protocol error. SENDs are never answered, so the peer is not
//     told; the count and the log line are the gap the application sees.
//
// Otherwise, when the queue is full, the reader waits here for room, or for
// a CALL that awaits its response, and reads nothing meanwhile: no pong
// either, which readerWaits tells pingLoop (odd while the reader waits).
func (e *Endpoint) enqueue(f ocppj.Frame) bool {
	size := len(f.Payload)
	limit := e.cfg.Limits.MaxFrameSize
	if limit <= 0 {
		limit = defaultFrameSize
	}
	for {
		awaiting := e.awaiting.Load()
		e.inMu.Lock()
		n := len(e.inQ)
		if n < incomingQueue || (awaiting && n < incomingQueue+maxOverflow && e.inBytes+size <= maxOverflowFrames*limit) {
			e.inQ = append(e.inQ, f)
			e.inBytes += size
			e.inMu.Unlock()
			select {
			case e.inReady <- struct{}{}:
			default:
			}
			return true
		}
		e.inMu.Unlock()
		if awaiting && f.Type == ocppj.Send {
			e.handling.Add(-1)
			if c := e.cfg.SendsDropped; c != nil {
				c.Add(1)
			}
			e.log.Warn("SEND dropped: the incoming queue is full while a response is awaited", "action", f.Action, "message_id", f.ID,
				"queued", n)
			return true
		}
		if awaiting {
			err := fmt.Errorf("%w: %d messages wait for the dispatcher while a response is awaited", ocpp.ErrProtocol, n)
			e.cfg.Metrics.OnProtocolError(e.cfg.Info, err)
			e.log.Warn("closing: too many messages queued", "error", err)
			e.shutdown(lost(err), transport.StatusPolicy, "too many messages queued")
			return false
		}
		e.readerWaits.Add(1)
		select {
		case <-e.inRoom:
		case <-e.wake:
		case <-e.ctx.Done():
			e.readerWaits.Add(1)
			return false
		}
		e.readerWaits.Add(1)
	}
}

// next takes the next incoming CALL or SEND, waiting for one until the
// endpoint ends; it reports false then, once none is queued.
func (e *Endpoint) next() (ocppj.Frame, bool) {
	for {
		if f, ok := e.take1(); ok {
			return f, true
		}
		select {
		case <-e.inReady:
		case <-e.ctx.Done():
			return e.take1()
		}
	}
}

// take1 takes the next incoming CALL or SEND, if one is queued.
func (e *Endpoint) take1() (ocppj.Frame, bool) {
	e.inMu.Lock()
	if len(e.inQ) == 0 {
		e.inMu.Unlock()
		return ocppj.Frame{}, false
	}
	f := e.inQ[0]
	e.inQ[0] = ocppj.Frame{}
	e.inQ = e.inQ[1:]
	if len(e.inQ) == 0 {
		e.inQ = nil
	}
	e.inBytes -= len(f.Payload)
	e.inMu.Unlock()
	select {
	case e.inRoom <- struct{}{}:
	default:
	}
	return f, true
}

// queued returns how many incoming CALLs and SENDs wait for the dispatcher.
func (e *Endpoint) queued() int {
	e.inMu.Lock()
	defer e.inMu.Unlock()
	return len(e.inQ)
}

// malformed handles a frame that does not decode (SPECIFICATIONS.md T3, T9):
//
//   - A frame of an unknown message type is ignored (2.x Part 4 §4.1.3 as
//     amended by errata 1161 and 1163; OCPP-J 1.6 says nothing else).
//   - A corrupt CALL, or a frame whose message type cannot be read, is
//     answered with a CALLERROR: with its message ID, or, in OCPP 2.x, with
//     "-1" when the ID cannot be read either (2.x Part 4 §4.2.3). OCPP-J 1.6
//     defines no ID for that case, so on 1.6 such a frame is dropped.
//   - A malformed CALLRESULT or CALLERROR is dropped: a CALLERROR in reply
//     would answer a message that is not a CALL.
func (e *Endpoint) malformed(err error) {
	err = fmt.Errorf("%w: %w", ocpp.ErrProtocol, err)
	e.cfg.Metrics.OnProtocolError(e.cfg.Info, err)
	if n := e.badMessages.Add(1); e.cfg.MaxBadMessages > 0 && n >= int64(e.cfg.MaxBadMessages) {
		if n == int64(e.cfg.MaxBadMessages) {
			e.log.Warn("closing: too many malformed frames", "count", n, "error", err)
			e.CloseWith(lost(fmt.Errorf("%w: %d malformed frames received", ocpp.ErrProtocol, n)),
				transport.StatusPolicy, "too many malformed messages")
		}
		return
	}
	var de *ocppj.DecodeError
	errors.As(err, &de)
	if de == nil || de.UnknownType || (de.Type != ocppj.Call && de.Type != 0) {
		e.log.Warn("malformed frame dropped", "error", err)
		return
	}
	if e.draining.Load() {
		// While draining, CALLs that have not started get no answer (Drain);
		// a malformed one gets none either, so that a peer cannot keep the
		// drain from ending by sending them.
		e.log.Warn("malformed frame dropped while draining", "error", err)
		return
	}
	id := de.ID
	if !de.IDKnown {
		if e.cfg.Info.Version == ocpp.V16 {
			e.log.Warn("malformed frame dropped", "error", err)
			return
		}
		id = "-1"
	}
	e.log.Warn("malformed frame answered with CALLERROR", "message_id", id, "error", err)
	e.sendResult(ocppj.Frame{Type: ocppj.CallError, ID: id,
		ErrorCode: ocppj.RPCErrorCode(e.cfg.Info.Version), Description: e.limit(de.Reason)})
}

// pingLoop sends a WebSocket ping every PingInterval. A pong that does not
// arrive within the interval means the peer is unreachable (a half-open
// TCP connection, say), and the connection is closed as lost.
//
// A pong is read by the reader only. A ping whose interval the reader spent,
// in whole or in part, waiting for room in the incoming queue (enqueue) says
// nothing about the peer: it is not counted, and the next ping goes out an
// interval later. A peer that is unreachable is then noticed once the reader
// reads again.
func (e *Endpoint) pingLoop() {
	t := time.NewTicker(e.cfg.PingInterval)
	defer t.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-t.C:
		}
		before := e.readerWaits.Load()
		ctx, cancel := context.WithTimeout(e.ctx, e.cfg.PingInterval)
		err := e.conn.Ping(ctx)
		cancel()
		if err != nil && e.ctx.Err() == nil {
			if errors.Is(err, context.DeadlineExceeded) && (before%2 == 1 || e.readerWaits.Load() != before) {
				e.log.Debug("pong not awaited: reading waits for the incoming queue", "interval", e.cfg.PingInterval)
				continue
			}
			e.log.Warn("no pong: closing", "error", err)
			e.CloseWith(lost(fmt.Errorf("no pong within %s: %w", e.cfg.PingInterval, err)), 0, "")
			return
		}
	}
}

func (e *Endpoint) writeLoop() {
	// held is a CALL taken off its queue in the same moment as a result
	// arrived: it is written after the result.
	var held *outCall
	for {
		// Results of incoming CALLs go before new outgoing CALLs.
		var data []byte
		select {
		case data = <-e.results:
		default:
			c := held
			held = nil
			if c == nil {
				select {
				case data = <-e.results:
				case got := <-e.calls:
					c = &got
				case data = <-e.sends:
				case <-e.ctx.Done():
					return
				}
			}
			if c != nil {
				// A result queued while the select above was entered (an
				// AfterResponse function sends its CALL right after its
				// handler's result is queued) still goes first.
				select {
				case data = <-e.results:
					held = c
				default:
					if !e.take(c.p) {
						// The call ended (timed out, or its context ended)
						// before its frame was taken: its caller has been told
						// it failed, so the CALL is not sent.
						e.unwritten.Add(-1)
						continue
					}
					data = c.data
				}
			}
		}
		ctx, cancel := context.WithTimeout(e.ctx, e.cfg.WriteTimeout)
		err := e.conn.WriteMessage(ctx, data)
		cancel()
		if err == nil {
			if obs := e.cfg.FrameObserver; obs != nil {
				obs(e.cfg.Info, ocpp.Outgoing, data)
			}
		}
		e.unwritten.Add(-1)
		if err != nil {
			e.shutdown(lost(fmt.Errorf("write: %w", err)), 0, "")
			return
		}
	}
}

func (e *Endpoint) sendResult(f ocppj.Frame) {
	data, err := ocppj.Encode(f)
	if err != nil {
		e.log.Error("cannot encode a response", "message_id", f.ID, "error", err)
		return
	}
	e.unwritten.Add(1)
	select {
	case e.results <- data:
	case <-e.ctx.Done():
		e.unwritten.Add(-1)
	}
}

func (e *Endpoint) dispatchLoop() {
	for {
		f, ok := e.next()
		if !ok {
			return
		}
		if e.limiter != nil && !e.limiter.wait(e.ctx) {
			// Ended while waiting: deliver this SEND and those queued.
			if f.Type == ocppj.Send {
				e.dispatch(context.WithoutCancel(e.ctx), f, false)
			} else {
				e.handling.Add(-1)
			}
			e.deliverReceivedSends()
			return
		}
		// Counted before draining is checked, so that a Drain that
		// begins after the check sees this message as started (Idle).
		e.active.Add(1)
		if e.draining.Load() || e.ctx.Err() != nil {
			// A CALL that has not started is not answered any more, while
			// draining or once the endpoint has ended. A SEND needs no
			// answer and is delivered, but does not count as in flight: a
			// peer that keeps sending must not keep a drain from ending.
			// Its handler gets a context that the Close ending the drain
			// does not cancel, as for the SENDs delivered after the end;
			// its decision still ends with the connection
			// (authorizeIncoming).
			e.active.Add(-1)
			if f.Type == ocppj.Send {
				e.dispatch(context.WithoutCancel(e.ctx), f, false)
			} else {
				e.handling.Add(-1)
			}
			continue
		}
		e.dispatch(e.ctx, f, true)
	}
}

// dispatch decides and handles one incoming CALL or SEND on the dispatcher
// goroutine, and keeps the counts that Idle and Close read. They are kept
// by deferred code, so that they stay right when application code calls
// runtime.Goexit (runDispatcher). counted says whether f counts as active
// (started before a drain).
func (e *Endpoint) dispatch(ctx context.Context, f ocppj.Frame, counted bool) {
	e.inHandler.Store(true)
	if e.ctx.Err() != nil {
		// Application code after the end: Close does not wait for it.
		e.lateAppOnce.Do(func() { close(e.lateApp) })
	}
	defer func() {
		e.inHandler.Store(false)
		e.appRunning.Store(false) // also when application code called runtime.Goexit
		if counted {
			e.active.Add(-1)
		}
		e.handling.Add(-1)
	}()
	if f.Type == ocppj.Send {
		e.handleSend(ctx, f)
		return
	}
	e.handle(f)
}

// deliverReceivedSends handles the SENDs that were received in full before the
// endpoint ended (a station that sends and closes: the close frame can be read
// before the SEND is dispatched). A SEND needs no answer, so it is delivered,
// with a context that is not cancelled; CALLs still queued are dropped, since
// they can no longer be answered.
func (e *Endpoint) deliverReceivedSends() {
	ctx := context.WithoutCancel(e.ctx)
	for {
		f, ok := e.take1()
		if !ok {
			return
		}
		if f.Type == ocppj.Send {
			e.dispatch(ctx, f, false)
		} else {
			e.handling.Add(-1)
		}
	}
}

// errExited is the error of application code on the dispatcher that
// called runtime.Goexit.
var errExited = fmt.Errorf("%w: runtime.Goexit", ocpp.ErrHandlerPanic)

// handleSend runs the dispatcher for one incoming SEND (2.1). A SEND is
// never answered (2.1 Part 4 §4.2.4): errors are logged and counted only.
func (e *Endpoint) handleSend(ctx context.Context, f ocppj.Frame) {
	start := time.Now()
	info := ocpp.CallInfo{ConnInfo: e.cfg.Info, Action: f.Action, MessageID: f.ID, Direction: ocpp.Incoming}
	var err error
	returned := false
	defer func() {
		if !returned {
			// The authorizer, the handler or the interceptor called
			// runtime.Goexit: report it as a panic would be.
			e.log.Error("handler did not return normally (runtime.Goexit)", "action", f.Action, "message_id", f.ID)
			err = errExited
		}
		e.cfg.Metrics.OnCallHandled(e.cfg.Info, f.Action, time.Since(start), err)
		if err != nil {
			e.log.Warn("SEND not processed", "action", f.Action, "message_id", f.ID, "error", err)
			return
		}
		if e.debugOn() {
			e.log.Debug("SEND handled", "action", f.Action, "message_id", f.ID, "direction", "incoming", "duration", time.Since(start))
		}
	}()
	if err = e.authorizeIncoming(ctx, info, f); err != nil {
		returned = true
		return
	}
	run := func(ctx context.Context) (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = e.recovered(f, r)
			}
		}()
		sd, ok := e.cfg.Dispatcher.(ocpp.SendDispatcher)
		if !ok {
			return fmt.Errorf("no handler for SEND messages")
		}
		return sd.DispatchSend(ctx, e.cfg.Peer, f.Action, f.Payload)
	}
	e.appRunning.Store(true)
	if e.cfg.HandlerInterceptor != nil {
		err = e.intercept(ctx, info, f, run)
	} else {
		err = run(ctx)
	}
	e.appRunning.Store(false)
	returned = true
}

// handle decides and runs the dispatcher for one incoming CALL, and sends
// its answer.
func (e *Endpoint) handle(f ocppj.Frame) {
	start := time.Now()
	info := ocpp.CallInfo{ConnInfo: e.cfg.Info, Action: f.Action, MessageID: f.ID, Direction: ocpp.Incoming}
	hctx, afterList := after.With(e.ctx, e.cfg.AfterBudget)
	var result json.RawMessage
	var err error
	returned := false
	// The answer is decided and queued by deferred code, so that a CALL is
	// answered also when the authorizer, the handler or the interceptor
	// calls runtime.Goexit; runDispatcher then goes on with the next one.
	// Functions registered with ocpp.AfterResponse run once the result is
	// queued (the writer sends queued results before new CALLs, so what
	// they send goes out after the response), by deferred code of their
	// own, which runs however answer ends.
	defer func() {
		if fs := afterList.Take(); len(fs) > 0 {
			go e.runAfter(f, fs, afterList)
		}
	}()
	defer func() {
		if !returned {
			e.log.Error("handler did not return normally (runtime.Goexit)", "action", f.Action, "message_id", f.ID)
			result, err = nil, errExited
		}
		e.answer(f, start, result, err)
	}()
	if err = e.authorizeIncoming(e.ctx, info, f); err != nil {
		returned = true
		return
	}
	run := func(ctx context.Context) (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = e.recovered(f, r)
			}
		}()
		if e.cfg.Dispatcher == nil {
			return ocpp.NewCallError(ocpp.NotImplemented, "")
		}
		result, err = e.cfg.Dispatcher.Dispatch(ctx, e.cfg.Peer, f.Action, f.Payload)
		return err
	}
	e.appRunning.Store(true)
	if e.cfg.HandlerInterceptor != nil {
		err = e.intercept(hctx, info, f, run)
	} else {
		err = run(hctx)
	}
	e.appRunning.Store(false)
	returned = true
}

// answer reports the end of the incoming CALL f and queues its answer: the
// handler's result, or a CALLERROR for err.
//
// err is the application's (the handler's, the interceptor's, or the
// authorizer's refusal it wraps), and so are the methods that choosing the
// CALLERROR calls on it (Is, As, Unwrap, Error). They run here under the
// same containment as the handler: one that panics or calls
// runtime.Goexit is logged, and the CALL is answered with InternalError
// all the same, by deferred code.
func (e *Endpoint) answer(f ocppj.Frame, start time.Time, result json.RawMessage, err error) {
	if err == nil && !isObject(result) {
		err = errors.New("handler returned no response object")
	}
	e.cfg.Metrics.OnCallHandled(e.cfg.Info, f.Action, time.Since(start), err)
	if err == nil {
		if e.debugOn() {
			e.log.Debug("call handled", "action", f.Action, "message_id", f.ID, "direction", "incoming", "duration", time.Since(start))
		}
		e.sendResult(ocppj.Frame{Type: ocppj.CallResult, ID: f.ID, Payload: result})
		return
	}
	out := ocppj.Frame{Type: ocppj.CallError, ID: f.ID, ErrorCode: ocpp.InternalError}
	returned := false
	defer func() {
		e.appRunning.Store(false)
		if r := recover(); r != nil {
			_ = e.recoveredFrom("the handler's error did not return normally when inspected; sent InternalError", f, r)
			out = ocppj.Frame{Type: ocppj.CallError, ID: f.ID, ErrorCode: ocpp.InternalError}
		} else if !returned {
			e.log.Error("the handler's error did not return normally when inspected (runtime.Goexit); sent InternalError", "action", f.Action,
				"message_id", f.ID)
			out = ocppj.Frame{Type: ocppj.CallError, ID: f.ID, ErrorCode: ocpp.InternalError}
		}
		e.sendResult(out)
	}()
	e.appRunning.Store(true) // err's methods are application code
	out.ErrorCode, out.Description, out.Details = e.errorCode(err, f), e.limit(e.description(err)), e.details(err)
	returned = true
}

// details returns the CALLERROR details: a *ocpp.CallError's own, when they
// are a JSON object and its code is one the version defines (otherwise the
// error is answered as InternalError, without its text); {} else.
func (e *Endpoint) details(err error) json.RawMessage {
	var ce *ocpp.CallError
	if errors.As(err, &ce) && ocppj.ValidErrorCode(e.cfg.Info.Version, ce.Code) && isObject(ce.Details) {
		return ce.Details
	}
	return nil
}

// intercept runs the handler interceptor around run, for the incoming CALL
// or SEND f. The interceptor is application code on the dispatcher
// goroutine: when it does not return normally it is recovered here, logged
// with its stack, and its error is that of a handler that did not return
// (ocpp.ErrHandlerPanic): a CALL is answered with InternalError, and the
// dispatcher goes on with the next message.
func (e *Endpoint) intercept(ctx context.Context, info ocpp.CallInfo, f ocppj.Frame, run func(context.Context) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = e.recoveredFrom("handler interceptor did not return normally", f, r)
		}
	}()
	return e.cfg.HandlerInterceptor(ctx, info, run)
}

// runAfter runs the functions that the handler of the CALL f registered with
// ocpp.AfterResponse, in order, on the goroutine it is started on. Each is
// application code: one that does not return normally is recovered, logged
// with its stack, and the next one runs. Neither Done nor Close waits for
// this goroutine (see Done). Each function holds a unit of the AfterBudget
// until it returns, however it returns (l.Release).
//
// A function that calls runtime.Goexit ends this goroutine; the functions
// registered after it then run on a new one, in order.
func (e *Endpoint) runAfter(f ocppj.Frame, fs []func(), l *after.List) {
	for i, fn := range fs {
		func() {
			returned := false
			defer func() {
				l.Release()
				if r := recover(); r != nil {
					_ = e.recoveredFrom("function registered with AfterResponse did not return normally", f, r)
				} else if !returned {
					e.log.Error("function registered with AfterResponse did not return normally (runtime.Goexit)", "action", f.Action, "message_id", f.ID)
					if rest := fs[i+1:]; len(rest) > 0 {
						go e.runAfter(f, rest, l)
					}
				}
			}()
			fn()
			returned = true
		}()
	}
}

// recovered logs a handler panic with its stack and returns the error that
// reports it.
func (e *Endpoint) recovered(f ocppj.Frame, r any) error {
	e.log.Error("handler panic", "action", f.Action, "message_id", f.ID, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
	return fmt.Errorf("%w: %v", ocpp.ErrHandlerPanic, r)
}

// recoveredFrom is recovered for the application code around a handler: it
// logs, under msg, the value r that code called for the incoming message f
// was recovered from, with the stack at the point of recovery and the
// attributes of recovered, and returns the same error. No lock of the
// endpoint is held where it is called.
func (e *Endpoint) recoveredFrom(msg string, f ocppj.Frame, r any) error {
	e.log.Error(msg, "action", f.Action, "message_id", f.ID, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
	return fmt.Errorf("%w: %v", ocpp.ErrHandlerPanic, r)
}

// limit cuts an error description to the 255 characters OCPP 2.x allows
// (Part 4 §4.2.3, ErrorDescription string[255]). OCPP-J 1.6 sets no limit.
func (e *Endpoint) limit(desc string) string {
	if e.cfg.Info.Version == ocpp.V16 {
		return desc
	}
	if r := []rune(desc); len(r) > 255 {
		return string(r[:255])
	}
	return desc
}

// errorCode chooses the CALLERROR code for a handler error. Only a
// *ocpp.CallError with a code the version defines is sent as is. A refusal
// of the message authorizer without one is a SecurityError.
func (e *Endpoint) errorCode(err error, f ocppj.Frame) ocpp.ErrorCode {
	if ce, ok := errors.AsType[*ocpp.CallError](err); ok {
		if ocppj.ValidErrorCode(e.cfg.Info.Version, ce.Code) {
			if ce.Code != ocpp.NotImplemented {
				e.log.Info("call answered with CALLERROR", "action", f.Action, "message_id", f.ID, "error_code", string(ce.Code))
			}
			return ce.Code
		}
		e.log.Error("handler returned an error code the version does not define; sent InternalError",
			"action", f.Action, "message_id", f.ID, "error_code", string(ce.Code))
		return ocpp.InternalError
	}
	if errors.Is(err, ocpp.ErrNotAuthorized) && !errors.Is(err, ocpp.ErrHandlerPanic) {
		return ocpp.SecurityError
	}
	e.log.Error("handler failed; sent InternalError", "action", f.Action, "message_id", f.ID, "error", err)
	return ocpp.InternalError
}

// description returns the CALLERROR description. Only a *ocpp.CallError's
// own description is sent: other error texts stay in the local log.
func (e *Endpoint) description(err error) string {
	var ce *ocpp.CallError
	if errors.As(err, &ce) && ocppj.ValidErrorCode(e.cfg.Info.Version, ce.Code) {
		return ce.Description
	}
	return ""
}

func isObject(m json.RawMessage) bool {
	for _, c := range m {
		switch c {
		case ' ', '\t', '\r', '\n':
			continue
		case '{':
			return json.Valid(m)
		default:
			return false
		}
	}
	return false
}
