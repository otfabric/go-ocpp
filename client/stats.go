// SPDX-License-Identifier: MIT

package client

// Stats are the client's own counts of what it bounds and drops
// (Client.Stats). They are kept by the library and do not depend on any
// callback of the application, so they stay accurate while an observation
// callback blocks.
//
// Each count of application code that runs (the Running fields) has a
// cumulative total next to it that keeps what the client stopped waiting
// for after that code has returned (the Abandoned fields,
// DecisionsTimedOut), or, for AfterResponse functions, which nothing waits
// for, how many started.
type Stats struct {
	// HandlersAbandoned counts the connections that ended while
	// application code ran on their dispatcher (a handler, the handler
	// interceptor, a SEND handler): neither Close, Shutdown past its bound,
	// nor the reconnection after a lost connection waits for it. Done
	// stays open until it returns.
	HandlersAbandoned uint64
	// StateHandlersAbandoned counts the calls of the state handler, or of
	// Metrics.OnConnect or OnDisconnect, that were running when Close or
	// Shutdown closed the client: Closed is reported after them, and
	// nothing waits for them.
	StateHandlersAbandoned uint64
	// StateChangesDropped counts the state changes (and the
	// Metrics.OnConnect and OnDisconnect calls reported in order with them)
	// that were never reported because 16 were waiting for a state handler
	// or connection metric that had not returned: the oldest is dropped
	// for the newest, and each drop is logged at Warn.
	StateChangesDropped uint64
	// ObservationsDropped counts the observations (Metrics callbacks but
	// OnConnect and OnDisconnect, frame observer and decision observer
	// calls, log records) dropped because the bounded queue that delivers
	// them was full: an observation callback or log handler was slower
	// than what was observed. The next delivery after a drop logs, at
	// Warn, how many.
	// It also counts, not announced, what was still queued when
	// Close or Shutdown stopped waiting for the delivery (OBSERVABILITY.md,
	// After Close).
	ObservationsDropped uint64
	// SecurityObservationsDropped counts the security facts among them
	// (decision observations, authentication results, the log records of
	// refused messages): they have a lane of the queue, and 32 places of
	// it, of their own, so they are lost only when more of them wait than
	// the queue holds.
	SecurityObservationsDropped uint64
	// ObservationsAbandoned counts the observation callbacks (or log
	// handler calls) that were still running when Close or Shutdown stopped
	// waiting for the delivery, each callback once: they run on, on the
	// delivering goroutine, and nothing queued before is delivered after
	// them.
	ObservationsAbandoned uint64
	// AfterResponseRunning is the number of functions registered with
	// ocpp.AfterResponse that run (WithMaxAfterResponse),
	// AfterResponseStarted how many have been registered in all, and
	// AfterResponseRefused how many registrations were refused because the
	// budget was taken. Nothing waits for these functions: those that run
	// when Close returns run on.
	AfterResponseRunning int
	AfterResponseStarted uint64
	AfterResponseRefused uint64
	// DecisionsRunning is the number of decisions of the message authorizer
	// about incoming messages that run, abandoned ones included (at most
	// 16); DecisionsRefused counts the incoming messages refused because
	// none was free, DecisionsTimedOut those refused because the
	// authorizer did not decide within the response timeout
	// (ocpp.DecisionTimedOut), and DecisionsAbandoned those refused because
	// their connection ended while the authorizer had not decided
	// (ocpp.DecisionEnded). The decisions of the last two run on, holding
	// their place, until they return.
	DecisionsRunning   int
	DecisionsRefused   uint64
	DecisionsTimedOut  uint64
	DecisionsAbandoned uint64
	// SendsDropped counts the incoming SENDs (OCPP 2.1) dropped because the
	// CSMS sent more than the incoming queue holds while a CALL of the
	// client awaited its answer; each is logged at Warn with its action
	// and message ID.
	SendsDropped uint64
}

// Stats returns the client's counts. It calls no application code.
func (c *Client) Stats() Stats {
	c.mu.Lock()
	dropped, abandoned := c.stateDropped, c.stateAbandoned
	c.mu.Unlock()
	return Stats{
		HandlersAbandoned:           c.handlersAbandoned.Load(),
		StateHandlersAbandoned:      abandoned,
		StateChangesDropped:         dropped,
		ObservationsAbandoned:       c.obs.Abandoned(),
		ObservationsDropped:         c.obs.Dropped(),
		SecurityObservationsDropped: c.obs.SecurityDropped(),
		AfterResponseRunning:        c.after.Running(),
		AfterResponseStarted:        c.after.Acquired(),
		AfterResponseRefused:        c.after.Refused(),
		DecisionsRunning:            c.decisions.Running(),
		DecisionsRefused:            c.decisions.Refused(),
		DecisionsTimedOut:           c.decisionTimeouts.Load(),
		DecisionsAbandoned:          c.decisionsAbandoned.Load(),
		SendsDropped:                c.sendsDropped.Load(),
	}
}
