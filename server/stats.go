// SPDX-License-Identifier: MIT

package server

// Stats are the server's own counts of what it bounds and drops (Server.Stats).
// They are kept by the library and do not depend on any callback of the
// application, so they stay accurate while an observation callback blocks.
//
// Each count of application code that runs (a gauge: Lingering, the
// Running fields) has a cumulative total next to it that keeps what the
// server stopped waiting for after that code has returned (the Abandoned
// fields, DecisionsTimedOut), or, for AfterResponse functions, which
// nothing waits for, how many started.
type Stats struct {
	// Sessions is the number of sessions (Stations).
	Sessions int
	// Lingering is the number of sessions that have ended but whose
	// application code still runs: a handler, onConnect or onDisconnect
	// that has not returned. Each still counts against WithMaxStations.
	Lingering int
	// HandlersAbandoned counts the sessions whose connection closed while
	// application code ran on their dispatcher (a handler, the handler
	// interceptor, a SEND handler): Close and Shutdown do not wait for it.
	// The session counts as Lingering until it returns.
	HandlersAbandoned uint64
	// ConnectionsAbandoned counts the registered sessions whose connection
	// had not closed (their reader, writer and pinger had not returned)
	// when Close or Shutdown stopped waiting for it, each session once.
	ConnectionsAbandoned uint64
	// ObservationsDropped counts the observations (Metrics callbacks,
	// frame observer and decision observer calls, log records) dropped
	// because the bounded queue that delivers them was full: an
	// observation callback or log handler was slower than what was
	// observed. The next delivery after a drop logs, at Warn, how many.
	// It also counts, not announced, what was still queued when
	// Shutdown or Close stopped waiting for the delivery (OBSERVABILITY.md,
	// After Close).
	ObservationsDropped uint64
	// SecurityObservationsDropped counts the security facts among them
	// (decision observations, authentication results, the log records of
	// refused messages): they have a lane of the queue, and 32 places of
	// it, of their own, so they are lost only when more of them wait than
	// the queue holds.
	SecurityObservationsDropped uint64
	// ObservationsCoalesced counts the reports of refused connections
	// (Metrics.OnConnectFailed and their log records) that were counted
	// instead of queued: those of a refusal before the Authenticator (no
	// or an invalid station identity, a foreign Origin, the Authenticator's
	// budget, a failed TLS handshake) once those of one source and reason
	// held an eighth of the observation queue. Once none of them is queued
	// any more, a Warn record says how many, with the source and reason.
	ObservationsCoalesced uint64
	// ObservationsAbandoned counts the observation callbacks (or log
	// handler calls) that were still running when Shutdown or Close stopped
	// waiting for the delivery, each callback once: they run on, on the
	// delivering goroutine, and nothing queued before is delivered after
	// them.
	ObservationsAbandoned uint64
	// SessionHandlersAbandoned counts the calls of the session handlers
	// (onConnect and onDisconnect, WithSessionHandler) that were still
	// running when Shutdown or Close stopped waiting for them, each call
	// once: they run on, and the session counts as Lingering until they
	// return.
	SessionHandlersAbandoned uint64
	// AfterResponseRunning is the number of functions registered with
	// ocpp.AfterResponse that run (WithMaxAfterResponse),
	// AfterResponseStarted how many have been registered in all, and
	// AfterResponseRefused how many registrations were refused because the
	// budget, or the station's share of it, was taken. Nothing waits for
	// these functions: those that run when Close returns run on.
	AfterResponseRunning int
	AfterResponseStarted uint64
	AfterResponseRefused uint64
	// DecisionsRunning is the number of decisions of the message authorizer
	// about incoming messages that run, abandoned ones included;
	// DecisionsRefused counts the incoming messages refused because none
	// was free (WithMaxStations, an eighth per station),
	// DecisionsTimedOut those refused because the authorizer did not decide
	// within the response timeout (ocpp.DecisionTimedOut), and
	// DecisionsAbandoned those refused because their connection ended while
	// the authorizer had not decided (ocpp.DecisionEnded). The decisions of
	// the last two run on, holding their place, until they return.
	DecisionsRunning   int
	DecisionsRefused   uint64
	DecisionsTimedOut  uint64
	DecisionsAbandoned uint64
	// AuthenticationsRunning is the number of calls of the Authenticator
	// that have not returned, and AuthenticationsAbandoned counts the
	// requests refused with HTTP 503 without its decision: it did not
	// decide within WithHandshakeTimeout, or Shutdown or Close began, or
	// the station left. Such a call runs on, holding its place in
	// WithMaxStations, and its decision is ignored.
	AuthenticationsRunning   int
	AuthenticationsAbandoned uint64
	// TLSHandshakesRunning is the number of TLS handshakes of Serve,
	// ListenAndServe and ServeWith that have not returned, and
	// TLSHandshakesAbandoned counts those whose connection was closed at WithHandshakeTimeout or
	// by Shutdown or Close before they ended. A tls.Config callback that
	// ignores its context runs on, holding its place, until it returns.
	TLSHandshakesRunning   int
	TLSHandshakesAbandoned uint64
	// SendsDropped counts the incoming SENDs (OCPP 2.1) dropped because the
	// station sent more than the incoming queue holds while a CALL of the
	// server awaited its answer; each is logged at Warn with its action
	// and message ID.
	SendsDropped uint64
	// ConnectionsPending is the number of connections that Serve,
	// ListenAndServe and ServeWith accepted whose request has not reached
	// the handler, TLS handshakes included (at most WithMaxStations).
	// ConnectionsRefused counts the connections they closed at accept
	// because WithMaxStations connections were pending or their source
	// held its share (WithMaxStationsPerSource), and ConnectionsTimedOut
	// those they closed because their request had not reached the handler
	// within WithHandshakeTimeout of their accept. PendingConnectionsClosed
	// counts the pending connections that Shutdown or Close closed.
	ConnectionsPending       int
	ConnectionsRefused       uint64
	ConnectionsTimedOut      uint64
	PendingConnectionsClosed uint64
	// SourceShareRefused counts the requests refused with HTTP 503 because
	// their source held its share (WithMaxStationsPerSource) of requests
	// and sessions.
	SourceShareRefused uint64
}

// Stats returns the server's counts. It calls no application code.
func (s *Server) Stats() Stats {
	s.mu.Lock()
	sessions, lingering, abandoned, conns, deciding := len(s.sessions), s.lingering, s.handlersAbandoned, s.connsAbandoned, s.deciding
	s.mu.Unlock()
	return Stats{
		Sessions:                    sessions,
		Lingering:                   lingering,
		HandlersAbandoned:           s.dispatchAbandoned.Load(),
		ConnectionsAbandoned:        conns,
		ObservationsAbandoned:       s.obs.Abandoned(),
		ObservationsDropped:         s.obs.Dropped(),
		SecurityObservationsDropped: s.obs.SecurityDropped(),
		ObservationsCoalesced:       s.obs.Coalesced(),
		SessionHandlersAbandoned:    abandoned,
		AfterResponseRunning:        s.after.Running(),
		AfterResponseStarted:        s.after.Acquired(),
		AfterResponseRefused:        s.after.Refused(),
		DecisionsRunning:            s.decisions.Running(),
		DecisionsRefused:            s.decisions.Refused(),
		DecisionsTimedOut:           s.decisionTimeouts.Load(),
		DecisionsAbandoned:          s.decisionsAbandoned.Load(),
		AuthenticationsRunning:      deciding,
		AuthenticationsAbandoned:    s.authAbandoned.Load(),
		TLSHandshakesRunning:        int(s.accept.tlsRunning.Load()),
		TLSHandshakesAbandoned:      s.accept.tlsAbandoned.Load(),
		SendsDropped:                s.sendsDropped.Load(),
		ConnectionsPending:          int(s.accept.pending.Load()),
		ConnectionsRefused:          s.accept.refused.Load(),
		ConnectionsTimedOut:         s.accept.timedOut.Load(),
		PendingConnectionsClosed:    s.accept.closedPending.Load(),
		SourceShareRefused:          s.sourceRefused.Load(),
	}
}
