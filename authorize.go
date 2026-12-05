// SPDX-License-Identifier: MIT

package ocpp

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// ErrNotAuthorized is what a Call or Send returns, wrapped next to the
// MessageAuthorizer's error, when the authorizer refused the outgoing CALL
// or SEND: nothing was sent. An incoming CALL that the authorizer refused
// is reported to Metrics.OnCallHandled with an error that wraps it.
var ErrNotAuthorized = errors.New("ocpp: not authorized")

// ErrDecisionEnded is the error of a decision ended by the event that ends
// a pending decision: the connection of an incoming CALL or SEND ended
// while its MessageAuthorizer ran (refused at once, and so is an allow
// returned later), or, on the server, the station's HTTP request ended or
// Shutdown or Close began while the Authenticator ran (refused at once,
// with HTTP 503; its decision is ignored). The operation is refused. Decision.Err wraps it; see MessageAuthorizer.
var ErrDecisionEnded = errors.New("ocpp: decision returned after the connection ended")

// MessageRequest is what a MessageAuthorizer decides on: one CALL or SEND,
// incoming before its handler, outgoing before it is sent.
//
// It is a description: changing it, its Payload included, changes nothing
// the library executes.
type MessageRequest struct {
	// CallInfo is the connection (ConnInfo, with its SessionID), the
	// action, the message ID and the direction: Incoming for a message the
	// peer sent, Outgoing for one this end is about to send. For an
	// incoming message the action is the peer's, also when it is not an
	// action of the version.
	CallInfo
	// Send is true for a SEND (OCPP 2.1), which is never answered.
	Send bool
	// Payload is a copy of the message's payload: for an incoming message
	// as it arrived, before the version package decoded or validated it;
	// for an outgoing one as it will be sent.
	Payload json.RawMessage
	// Peer is the other end of the connection, as a handler gets it: a
	// *server.Session on the server, the *client.Client on the client.
	Peer Peer
}

// MessageAuthorizer decides whether a CALL or SEND may be handled
// (incoming) or sent (outgoing), so that an application enforces its own
// rules for what each peer may ask and what its own components may send
// in one place, before any handler and before anything is sent. Set it with
// the server's or the client's WithMessageAuthorizer; without it every
// message goes on as the protocol says.
//
// A nil error allows; any error refuses. It is supplemental: it is asked
// after the frame has been decoded and before the version package
// validates the payload, and validation, the direction and version checks
// and the handler's own answer still apply to what it allows, so it can
// refuse what they would allow and never allow what they refuse.
//
//   - An incoming CALL that is refused is answered with a CALLERROR: the
//     code of a *CallError the authorizer returned (wrapped or not) when
//     the version defines it, with its description and details; otherwise
//     SecurityError with no description. The error text stays local. Its
//     handler does not run.
//   - An incoming SEND that is refused is dropped: a SEND has no answer.
//   - An outgoing CALL or SEND that is refused is not sent: Call or Send
//     returns an error wrapping ErrNotAuthorized and the authorizer's error.
//
// An authorizer that panics or calls runtime.Goexit refuses: an incoming
// CALL is answered with InternalError, and the connection goes on, as
// after a handler that does not return normally; an outgoing one is not
// sent, and its Call returns an error wrapping ErrNotAuthorized and
// ErrHandlerPanic (after a Goexit the caller's goroutine has ended).
//
// Where it runs, and what waits: an incoming message is decided on a
// goroutine of its own, in arrival order with the CALLs and SENDs of that
// connection, and the connection's dispatcher waits for the decision, as
// for its handler: meanwhile the later messages of that connection wait in
// its incoming queue (16 messages), then reading waits, and nothing of any
// other connection does. The dispatcher waits at most the response timeout
// (WithResponseTimeout): a decision not taken by then refuses
// (DecisionTimedOut, an error wrapping ErrTimeout), since its answer would
// come after the peer's own timeout. The abandoned callback goes on until
// it returns, holding a unit of a bounded number of decisions (the server:
// WithMaxStations, an eighth per station; the client: 16): with none free,
// the next incoming message is refused at once without asking
// (DecisionTimedOut, an error wrapping ErrBusy). The client's and
// server's Stats count both. An outgoing message is decided on the
// goroutine that calls Call or Send, before it waits for the outgoing slot.
//
// Its context: for an incoming message, the connection's, cancelled when
// the connection ends (Close, Shutdown's close, a lost connection, a
// replacement), with the response timeout as its deadline; for an outgoing
// message, the caller's. The end of the connection ends a pending
// decision, also of a SEND dispatched while the connection drains (whose
// handler gets a context the end does not cancel): its context is
// cancelled, it refuses at once, with ErrDecisionEnded, and so does an
// allow returned after it; the handler does not run. Shutdown and Drain do
// not end it: an incoming CALL whose decision has started counts as
// started, and Shutdown waits for it as for a handler, within the response
// timeout. A SEND received before the connection ended is still delivered
// after it (Drain), and still decided first: the authorizer is asked about
// it with a context the end does not cancel, which still has the response
// timeout as its deadline. A decision that blocks grants nothing while it
// blocks.
//
// What it grants: one message, handled once or sent once. Functions the
// handler registers with AfterResponse, and what the application does
// later because of the message (a reservation, a charging profile with a
// start time, a scheduled firmware update), are the application's: the
// authorizer is not asked again for them.
//
// Called from the authorizer, Close of the connection makes the decision
// late, and so refused; Shutdown waits for it (and so until its own
// context ends or the response timeout passes), as from a handler.
type MessageAuthorizer interface {
	AuthorizeMessage(ctx context.Context, r MessageRequest) error
}

// MessageAuthorizerFunc adapts a function to a MessageAuthorizer.
type MessageAuthorizerFunc func(ctx context.Context, r MessageRequest) error

// AuthorizeMessage calls f.
func (f MessageAuthorizerFunc) AuthorizeMessage(ctx context.Context, r MessageRequest) error {
	return f(ctx, r)
}

// DecisionOutcome is how a decision ended.
type DecisionOutcome uint8

// The outcomes.
const (
	// DecisionAllowed: the decision point returned nil, in time.
	DecisionAllowed DecisionOutcome = iota + 1
	// DecisionRefused: it returned an error.
	DecisionRefused
	// DecisionFailed: it panicked or called runtime.Goexit; refused.
	DecisionFailed
	// DecisionEnded: it allowed after the event that ends a pending
	// decision, or had not returned by then (ErrDecisionEnded); refused.
	// For the server's Authenticator the events are the end of the
	// station's request and the start of Shutdown or Close.
	DecisionEnded
	// DecisionTimedOut: a MessageAuthorizer deciding an incoming CALL or
	// SEND did not return within the response timeout, or no capacity was
	// free to ask it (ErrBusy); or the server's Authenticator did not
	// return within the handshake timeout. Refused without waiting for it.
	// Err wraps ErrTimeout and context.DeadlineExceeded, or ErrBusy.
	DecisionTimedOut
)

// String returns the outcome's name: "allowed", "refused", "failed",
// "ended" or "timed out".
func (o DecisionOutcome) String() string {
	switch o {
	case DecisionAllowed:
		return "allowed"
	case DecisionRefused:
		return "refused"
	case DecisionFailed:
		return "failed"
	case DecisionEnded:
		return "ended"
	case DecisionTimedOut:
		return "timed out"
	default:
		return "DecisionOutcome(" + itoa(uint8(o)) + ")"
	}
}

// Decision is one decision of a decision point, as a DecisionObserver
// gets it: a MessageAuthorizer's about a CALL or SEND, or, on the server,
// the Authenticator's about a connection.
//
// It reports the stage "decided" and no later one: an allowed incoming
// CALL is reported before its handler runs, an allowed outgoing one before
// it is queued, and an allowed connection before the limits are checked
// and the WebSocket upgrade is made. Whether the handler then ran, the
// answer was written or the connection was opened are other facts
// (Metrics.OnCallHandled, OnCallDone, OnConnect, OnConnectFailed).
type Decision struct {
	// Info identifies what was decided. For a message: the connection
	// (Info.SessionID, also in every Metrics callback of that connection),
	// the action, the message ID and the direction. For a connection
	// (the server's Authenticator): Info.StationID and Info.RemoteAddr of
	// the request, Info.Role CSMS, and empty Action, MessageID, SessionID
	// and Direction, since no session exists yet.
	Info CallInfo
	// Send is true for a SEND (OCPP 2.1).
	Send bool
	// Outcome is how the decision ended.
	Outcome DecisionOutcome
	// Err is nil when allowed; otherwise the decision point's error, or an
	// error wrapping ErrHandlerPanic (DecisionFailed) or ErrDecisionEnded
	// (DecisionEnded).
	Err error
	// Duration is how long the decision point ran.
	Duration time.Duration
}

// DecisionObserver receives every decision of the decision points of a
// client or server (WithDecisionObserver), allowed ones included. It is
// called after the decision, on the goroutine of the client or server that
// delivers the security facts from a bounded queue, in order, one at a
// time: never on the goroutine that decided, which does not wait for it,
// and not behind the ordinary observations, so a Metrics callback or frame
// observer that blocks does not hold it up. What does not fit the queue is
// dropped and counted (the client's and server's Stats,
// SecurityObservationsDropped), and the next delivery logs how many.
//
// It cannot change an outcome: the decision is taken before it is called,
// and one that panics is recovered and logged. The Decision is the
// observer's own copy.
type DecisionObserver func(Decision)
