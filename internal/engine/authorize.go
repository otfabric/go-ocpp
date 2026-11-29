// SPDX-License-Identifier: MIT

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"runtime/debug"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/ocppj"
)

// authorizeIncoming asks the message authorizer about the incoming CALL or
// SEND f, on the dispatcher goroutine, before its handler and the handler
// interceptor. It returns nil to go on, or the error that refuses f, which
// wraps ocpp.ErrNotAuthorized. The end of the connection while the
// decision is pending ends it: a nil decision after it refuses
// (ocpp.ErrDecisionEnded). A SEND delivered after the end (Drain,
// deliverReceivedSends) is decided after it, and its decision stands.
func (e *Endpoint) authorizeIncoming(ctx context.Context, info ocpp.CallInfo, f ocppj.Frame) error {
	a := e.cfg.Authorizer
	if a == nil {
		return nil
	}
	endedBefore := e.ctx.Err() != nil
	req := ocpp.MessageRequest{CallInfo: info, Send: f.Type == ocppj.Send, Payload: bytes.Clone(f.Payload), Peer: e.cfg.Peer}
	return e.decide(ctx, a, req, func() bool { return !endedBefore && e.ctx.Err() != nil })
}

// authorizeOutgoing asks the message authorizer about an outgoing CALL or
// SEND, on the caller's goroutine, before it waits for the outgoing slot
// or is queued. A nil decision lets it go on; when the connection ended
// meanwhile, the call then fails as any call on an ended connection does.
func (e *Endpoint) authorizeOutgoing(ctx context.Context, info ocpp.CallInfo, send bool, payload json.RawMessage) error {
	a := e.cfg.Authorizer
	if a == nil {
		return nil
	}
	req := ocpp.MessageRequest{CallInfo: info, Send: send, Payload: bytes.Clone(payload), Peer: e.cfg.Peer}
	return e.decide(ctx, a, req, func() bool { return false })
}

// decide runs the authorizer a for req and reports the decision. A panic
// or a runtime.Goexit refuses (ocpp.DecisionFailed): a panic is recovered
// here; after a Goexit the deferred code of the caller answers the message
// (handle, handleSend), and the goroutine ends. ended reports whether the
// event that ends a pending decision happened.
func (e *Endpoint) decide(ctx context.Context, a ocpp.MessageAuthorizer, req ocpp.MessageRequest, ended func() bool) (refused error) {
	start := time.Now()
	outcome := ocpp.DecisionAllowed
	var derr error // the decision's own error, as the observer gets it
	returned := false
	defer func() {
		if r := recover(); r != nil {
			e.log.Error("message authorizer did not return normally; refused", "action", req.Action, "message_id", req.MessageID,
				"direction", req.Direction.String(), "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			outcome, derr = ocpp.DecisionFailed, fmt.Errorf("%w: %v", ocpp.ErrHandlerPanic, r)
			refused = fmt.Errorf("%w: %w", ocpp.ErrNotAuthorized, derr)
		} else if !returned {
			e.log.Error("message authorizer did not return normally (runtime.Goexit); refused", "action", req.Action,
				"message_id", req.MessageID, "direction", req.Direction.String())
			outcome, derr = ocpp.DecisionFailed, errExited
		}
		e.observeDecision(req, outcome, derr, time.Since(start))
	}()
	err := a.AuthorizeMessage(ctx, req)
	returned = true
	switch {
	case err != nil:
		outcome, derr = ocpp.DecisionRefused, err
	case ended():
		outcome, derr = ocpp.DecisionEnded, ocpp.ErrDecisionEnded
	default:
		return nil
	}
	return fmt.Errorf("%w: %w", ocpp.ErrNotAuthorized, derr)
}

// observeDecision reports a decision to the decision observer and the log.
func (e *Endpoint) observeDecision(req ocpp.MessageRequest, outcome ocpp.DecisionOutcome, err error, d time.Duration) {
	if outcome == ocpp.DecisionAllowed {
		e.log.Debug("message allowed", "action", req.Action, "message_id", req.MessageID, "direction", req.Direction.String())
	} else {
		e.log.Info("message refused", "action", req.Action, "message_id", req.MessageID, "direction", req.Direction.String(),
			"outcome", outcome.String(), "error", err)
	}
	if o := e.cfg.DecisionObserver; o != nil {
		o(ocpp.Decision{Info: req.CallInfo, Send: req.Send, Outcome: outcome, Err: err, Duration: d})
	}
}
