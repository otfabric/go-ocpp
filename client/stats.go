// SPDX-License-Identifier: MIT

package client

// Stats are the client's own counts of what it bounds and drops
// (Client.Stats). They are kept by the library and do not depend on any
// callback of the application, so they stay accurate while an observation
// callback blocks.
type Stats struct {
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
	// ObservationsAbandoned counts the observation callbacks (or log
	// handler calls) that were still running when Close or Shutdown stopped
	// waiting for the delivery: they run on, on the delivering goroutine,
	// and nothing queued before is delivered after them.
	ObservationsAbandoned uint64
	// AfterResponseRunning is the number of functions registered with
	// ocpp.AfterResponse that run (WithMaxAfterResponse), and
	// AfterResponseRefused how many registrations were refused because the
	// budget was taken.
	AfterResponseRunning int
	AfterResponseRefused uint64
	// DecisionsRunning is the number of decisions of the message authorizer
	// about incoming messages that run, abandoned ones included (at most
	// 16); DecisionsRefused counts the incoming messages refused because
	// none was free, and DecisionsTimedOut those refused because the
	// authorizer did not decide within the response timeout
	// (ocpp.DecisionTimedOut).
	DecisionsRunning  int
	DecisionsRefused  uint64
	DecisionsTimedOut uint64
}

// Stats returns the client's counts. It calls no application code.
func (c *Client) Stats() Stats {
	return Stats{
		ObservationsAbandoned: c.obs.Abandoned(),
		ObservationsDropped:   c.obs.Dropped(),
		AfterResponseRunning:  c.after.Running(),
		AfterResponseRefused:  c.after.Refused(),
		DecisionsRunning:      c.decisions.Running(),
		DecisionsRefused:      c.decisions.Refused(),
		DecisionsTimedOut:     c.decisionTimeouts.Load(),
	}
}
