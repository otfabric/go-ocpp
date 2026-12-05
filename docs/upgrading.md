# Upgrading go-ocpp

Behaviour changes that a minor release makes, and what an application does
about them. Each release's full notes are in [RELEASE.md](../RELEASE.md).

## v0.8.0: application code off the library's goroutines

What changed: no goroutine of a connection, of the client's supervisor,
of the server's accept loop or of `Shutdown` waits for application code.

- Observations (Metrics callbacks but the client's `OnConnect` and
  `OnDisconnect`, the frame observer, the decision observer, the log
  handler) are delivered from a bounded queue by a goroutine of the client
  or server. They run after the operation that caused them may have
  returned, and are dropped and counted when the queue is full.
- The message authorizer's decision about an incoming message is waited
  for at most the response timeout, and its context has that deadline;
  past it the message is refused with `ocpp.DecisionTimedOut`. A budget
  of decisions in progress applies (the server: `WithMaxStations`, an
  eighth per station; the client: 16).
- `ocpp.AfterResponse` returns false past `WithMaxAfterResponse`.
- The server removes a session when its connection closes, also while its
  handler or onConnect still runs, and counts such a session against
  `WithMaxStations` (`Stats().Lingering`). onDisconnect runs after
  onConnect has returned and the connection has closed. `Shutdown` waits
  for the connections and for onConnect and onDisconnect (within its
  context and the response timeout, then counted in `Stats().SessionHandlersAbandoned`),
  not for other application code; its errors match `ocpp.ErrClosed`.
- `Client.Close` reports `Closed` from a goroutine of the library and
  returns without waiting for it, for a running handler, or for a dial in
  progress.
- While a CALL awaits its response, the reader reads past a full incoming
  queue (up to 256 messages more); a peer that sends more is closed with
  1008.

What to do:

- Code that reads what a metrics callback, frame observer or decision
  observer recorded right after `Call`, `Close` or `Connect` returns: wait
  for the observation (a channel, a condition), or read it from the
  return value or a call interceptor, which still runs on the caller's
  goroutine.
- An observer that relied on blocking to slow the library down (a
  back-pressure trick) no longer does: watch `Stats().ObservationsDropped`
  and size the consumer instead.
- A frame observer that copied the frame may stop copying: it gets its
  own copy.
- A `switch` over `ocpp.DecisionOutcome`: add `DecisionTimedOut`. A
  message authorizer that may take longer than the response timeout (a
  remote policy service): answer from a cache, or raise the response
  timeout; a late answer refuses.
- A handler that registers `AfterResponse` work: check its result; on
  false, do the work otherwise or not at all.
- Code that waited for `Closed` in the state handler before `Close`
  returned: wait for it in the handler (a channel), or use `Done`.
- Code that waited in `Server.Shutdown` for handlers to finish: a handler
  that must finish watches its context, which ends when the connection
  closes; `Stats().Lingering` says how many still run.
- An onConnect or onDisconnect that calls `Server.Shutdown`: it now waits
  for that call until its context ends or the response timeout passes;
  call `Server.Close` there, or `Shutdown` from another goroutine. Code that
  compared the error of `Shutdown` with `ctx.Err()`: use `errors.Is`.
- A retry after `ErrTimeout`: the CALL may have been executed; retry only
  idempotent requests (ERRORS.md, Retries).

## v0.7.0: the client's state handler runs without the client's lock

What changed: `client.WithStateHandler`, and the client's
`Metrics.OnConnect` and `Metrics.OnDisconnect`, are called after the state
change they report and after the client's lock is released, in the order
of the changes and one call at a time. Up to v0.6.0 they were called with
the lock held, on the goroutine that made the change.

- They may call the client. `Send`, `SetReconnect`, `Connect` and `Close`
  from them deadlocked up to v0.6.0; now they return. `Call` and `Send`
  fail with `ocpp.ErrNotConnected` unless the client is connected.
- They may run on another goroutine than the one that made the change. The
  goroutine of `Connect` or `Close` reports unless a report is already
  running; a lost connection and a redial are reported from a goroutine of
  the library.
- `State` and `Err` read from the state handler are the current ones, which
  may be later than the change being reported.
- `Connect` from the state handler while a `Connect` reports Connecting
  fails at once with an error wrapping `ocpp.ErrBusy`.
- `Close` does not wait for a state handler that runs on another goroutine;
  `Closed` is reported after that call returns.

What to do:

- A state handler that switched on `c.State()` or `c.Err()`: use its
  arguments, which are the change it is told of.
- A state handler that started a goroutine to call `SetReconnect`, `Send`
  or `Close` to avoid the deadlock may call them directly.
- A state handler that calls `Connect` on `Connecting`: expect
  `ocpp.ErrBusy` (`errors.Is`); call it on `Disconnected` instead.
- Code that expects every state change to be reported before `Connect` or
  `Close` returns: that still holds when no state handler call is running
  on another goroutine; otherwise wait for the change in the handler.
- A state handler that blocks still holds the goroutine that reports, and
  the changes after it wait (at most 16, then `Connect` fails with
  `ocpp.ErrBusy`). Keep it short, or hand the work to a goroutine of your
  own.

## v0.7.0: the server's Authenticator has a budget and a deadline

What changed: the server counts the requests whose `Authenticator` has not
returned against `WithMaxStations`, and refuses the next station with HTTP
503 (`ErrStationLimit`) while they fill it. The `Authenticator`'s context
ends at `WithHandshakeTimeout` (10 s by default) after it is called; an
allow returned after that is refused with HTTP 503.

What to do:

- An `Authenticator` that can take longer than `WithHandshakeTimeout`:
  raise the timeout, or make it answer within it (a cache, a timeout of
  its own on the lookup).
- An `Authenticator` should return when its context ends: until it
  returns, its request keeps its place in the budget.
