// SPDX-License-Identifier: MIT

package server

// Stats are the server's own counts of what it bounds and drops (Server.Stats).
// They are kept by the library and do not depend on any callback of the
// application, so they stay accurate while an observation callback blocks.
type Stats struct {
	// Sessions is the number of sessions (Stations).
	Sessions int
	// Lingering is the number of sessions that have ended but whose
	// application code still runs: a handler, onConnect or onDisconnect
	// that has not returned. Each still counts against WithMaxStations.
	Lingering int
	// ObservationsDropped counts the observations (Metrics callbacks,
	// frame observer and decision observer calls, log records) dropped
	// because the bounded queue that delivers them was full: an
	// observation callback or log handler was slower than what was
	// observed. The next delivery after a drop logs, at Warn, how many.
	// It also counts, not announced, what was still queued when
	// Shutdown or Close stopped waiting for the delivery (OBSERVABILITY.md,
	// After Close).
	ObservationsDropped uint64
	// ObservationsAbandoned counts the observation callbacks (or log
	// handler calls) that were still running when Shutdown or Close stopped
	// waiting for the delivery: they run on, on the delivering goroutine,
	// and nothing queued before is delivered after them.
	ObservationsAbandoned uint64
	// SessionHandlersAbandoned counts the calls of the session handlers
	// (onConnect and onDisconnect, WithSessionHandler) that were still
	// running when Shutdown or Close stopped waiting for them, each call
	// once: they run on, and the session counts as Lingering until they
	// return.
	SessionHandlersAbandoned uint64
	// AfterResponseRunning is the number of functions registered with
	// ocpp.AfterResponse that run (WithMaxAfterResponse), and
	// AfterResponseRefused how many registrations were refused because the
	// budget, or the station's share of it, was taken.
	AfterResponseRunning int
	AfterResponseRefused uint64
	// DecisionsRunning is the number of decisions of the message authorizer
	// about incoming messages that run, abandoned ones included;
	// DecisionsRefused counts the incoming messages refused because none
	// was free (WithMaxStations, an eighth per station), and
	// DecisionsTimedOut those refused because the authorizer did not decide
	// within the response timeout (ocpp.DecisionTimedOut).
	DecisionsRunning  int
	DecisionsRefused  uint64
	DecisionsTimedOut uint64
}

// Stats returns the server's counts. It calls no application code.
func (s *Server) Stats() Stats {
	s.mu.Lock()
	sessions, lingering, abandoned := len(s.sessions), s.lingering, s.handlersAbandoned
	s.mu.Unlock()
	return Stats{
		Sessions:                 sessions,
		Lingering:                lingering,
		ObservationsAbandoned:    s.obs.Abandoned(),
		ObservationsDropped:      s.obs.Dropped(),
		SessionHandlersAbandoned: abandoned,
		AfterResponseRunning:     s.after.Running(),
		AfterResponseRefused:     s.after.Refused(),
		DecisionsRunning:         s.decisions.Running(),
		DecisionsRefused:         s.decisions.Refused(),
		DecisionsTimedOut:        s.decisionTimeouts.Load(),
	}
}
