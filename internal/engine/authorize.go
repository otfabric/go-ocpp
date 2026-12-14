// SPDX-License-Identifier: MIT

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/ocppj"
)

// authorizeIncoming asks the message authorizer about the incoming CALL or
// SEND f before its handler and the handler interceptor. It returns nil to
// go on, or the error that refuses f, which wraps ocpp.ErrNotAuthorized.
//
// The authorizer runs on a goroutine of its own, holding a unit of
// DecisionBudget until it returns, and the dispatcher waits for it at most
// ResponseTimeout (DecisionTimedOut, refused): past that the answer would
// come after the peer's own timeout. When no unit is free the message is
// refused at once (DecisionTimedOut, ocpp.ErrBusy), without asking. The end
// of the connection while the decision is pending ends it: its context is
// cancelled and it is refused at once (ocpp.ErrDecisionEnded), also for a
// SEND dispatched while draining, and a nil decision that the dispatcher
// still receives after the end refuses too. A SEND delivered after the end
// (deliverReceivedSends) is still decided, with a context the end does not
// cancel, and its decision stands. A message is never handled
// without a decision.
func (e *Endpoint) authorizeIncoming(ctx context.Context, info ocpp.CallInfo, f ocppj.Frame) error {
	a := e.cfg.Authorizer
	if a == nil {
		return nil
	}
	endedBefore := e.ctx.Err() != nil
	req := ocpp.MessageRequest{CallInfo: info, Send: f.Type == ocppj.Send, Payload: bytes.Clone(f.Payload), Peer: e.cfg.Peer}
	ended := func() bool { return !endedBefore && e.ctx.Err() != nil }
	start := time.Now()
	if b := e.cfg.DecisionBudget; b != nil && !b.Acquire() {
		derr := fmt.Errorf("%w: no capacity for a decision of the message authorizer", ocpp.ErrBusy)
		e.observeDecision(req, ocpp.DecisionTimedOut, derr, time.Since(start))
		return notAuthorized{derr}
	}
	dctx, cancel := context.WithTimeout(ctx, e.cfg.ResponseTimeout)
	defer cancel()
	if !endedBefore {
		// ctx may be one the end does not cancel (a SEND dispatched while
		// draining, for its handler): the decision ends with the
		// connection all the same.
		stop := context.AfterFunc(e.ctx, cancel)
		defer stop()
	}
	// The decision is stored before decided is closed: one stored by the
	// time the dispatcher looks counts, also when the deadline or the end
	// came in the same moment.
	var result atomic.Pointer[decision]
	decided := make(chan struct{})
	go func() {
		// A Goexit of the authorizer ends this goroutine: the failure is
		// still stored, by deferred code.
		d := decision{outcome: ocpp.DecisionFailed, err: errExited}
		defer func() {
			if b := e.cfg.DecisionBudget; b != nil {
				b.Release()
			}
			result.Store(&d)
			close(decided)
		}()
		d = e.decide(dctx, a, req)
	}()
	select {
	case <-decided:
	case <-dctx.Done():
	}
	got := result.Load()
	var d decision
	switch {
	case ended() && (got == nil || got.outcome == ocpp.DecisionAllowed):
		// Pending, or allowed, when the connection ended: refused. One
		// still pending is abandoned: it runs on, holding its unit.
		d = decision{outcome: ocpp.DecisionEnded, err: ocpp.ErrDecisionEnded}
		if c := e.cfg.DecisionsAbandoned; c != nil && got == nil {
			c.Add(1)
		}
	case got != nil:
		d = *got
	default:
		d = decision{outcome: ocpp.DecisionTimedOut, err: fmt.Errorf("%w: no decision of the message authorizer within %s: %w",
			ocpp.ErrTimeout, e.cfg.ResponseTimeout, context.DeadlineExceeded)}
		if c := e.cfg.DecisionTimeouts; c != nil {
			c.Add(1)
		}
	}
	if got == nil {
		e.log.Warn("message refused: the message authorizer did not decide in time", "action", req.Action, "message_id", req.MessageID,
			"outcome", d.outcome.String())
	}
	e.observeDecision(req, d.outcome, d.err, time.Since(start))
	if d.outcome == ocpp.DecisionAllowed {
		return nil
	}
	return notAuthorized{d.err}
}

// notAuthorized is the refusal of an incoming message: it wraps
// ocpp.ErrNotAuthorized and the decision's error without calling any
// method of it, which is application code; what inspects it does so where
// a panic or runtime.Goexit of that code is contained (answer).
type notAuthorized struct{ err error }

func (n notAuthorized) Error() string   { return ocpp.ErrNotAuthorized.Error() + ": " + n.err.Error() }
func (n notAuthorized) Unwrap() []error { return []error{ocpp.ErrNotAuthorized, n.err} }

// authorizeOutgoing asks the message authorizer about an outgoing CALL or
// SEND, on the caller's goroutine, before it waits for the outgoing slot
// or is queued, with the caller's context. A nil decision lets it go on;
// when the connection ended meanwhile, the call then fails as any call on
// an ended connection does.
func (e *Endpoint) authorizeOutgoing(ctx context.Context, info ocpp.CallInfo, send bool, payload json.RawMessage) error {
	a := e.cfg.Authorizer
	if a == nil {
		return nil
	}
	req := ocpp.MessageRequest{CallInfo: info, Send: send, Payload: bytes.Clone(payload), Peer: e.cfg.Peer}
	start := time.Now()
	returned := false
	d := decision{outcome: ocpp.DecisionFailed, err: errExited}
	defer func() {
		if !returned { // a Goexit of the authorizer ends the caller's goroutine
			e.observeDecision(req, d.outcome, d.err, time.Since(start))
		}
	}()
	d = e.decide(ctx, a, req)
	returned = true
	e.observeDecision(req, d.outcome, d.err, time.Since(start))
	if d.outcome == ocpp.DecisionAllowed {
		return nil
	}
	return fmt.Errorf("%w: %w", ocpp.ErrNotAuthorized, d.err)
}

// decision is how a decision ended, and the decision's own error, as the
// observer gets it.
type decision struct {
	outcome ocpp.DecisionOutcome
	err     error
}

// decide runs the authorizer a for req. A panic or a runtime.Goexit refuses
// (ocpp.DecisionFailed): a panic is recovered here; a Goexit ends the
// goroutine, after the deferred code has reported the failure (on the
// outgoing path the caller's goroutine ends with it, as before).
func (e *Endpoint) decide(ctx context.Context, a ocpp.MessageAuthorizer, req ocpp.MessageRequest) (d decision) {
	returned := false
	defer func() {
		if r := recover(); r != nil {
			e.log.Error("message authorizer did not return normally; refused", "action", req.Action, "message_id", req.MessageID,
				"direction", req.Direction.String(), "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			d = decision{outcome: ocpp.DecisionFailed, err: fmt.Errorf("%w: %v", ocpp.ErrHandlerPanic, r)}
		} else if !returned {
			e.log.Error("message authorizer did not return normally (runtime.Goexit); refused", "action", req.Action,
				"message_id", req.MessageID, "direction", req.Direction.String())
		}
	}()
	err := a.AuthorizeMessage(ctx, req)
	returned = true
	if err != nil {
		return decision{outcome: ocpp.DecisionRefused, err: err}
	}
	return decision{outcome: ocpp.DecisionAllowed}
}

// securityContext is the context of the log records of security facts.
func (e *Endpoint) securityContext() context.Context {
	if ctx := e.cfg.SecurityContext; ctx != nil {
		return ctx
	}
	return context.Background()
}

// observeDecision reports a decision to the decision observer and the log.
func (e *Endpoint) observeDecision(req ocpp.MessageRequest, outcome ocpp.DecisionOutcome, err error, d time.Duration) {
	if outcome == ocpp.DecisionAllowed {
		if e.debugOn() {
			e.log.Debug("message allowed", "action", req.Action, "message_id", req.MessageID, "direction", req.Direction.String())
		}
	} else {
		// A refusal is a security fact: its record is logged with the
		// context the owner marks those with (Config.SecurityContext).
		e.log.Log(e.securityContext(), slog.LevelInfo, "message refused", "action", req.Action,
			"message_id", req.MessageID, "direction", req.Direction.String(), "outcome", outcome.String(), "error", err)
	}
	if o := e.cfg.DecisionObserver; o != nil {
		o(ocpp.Decision{Info: req.CallInfo, Send: req.Send, Outcome: outcome, Err: err, Duration: d})
	}
}
