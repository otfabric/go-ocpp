# Observability

go-ocpp logs through `log/slog`, reports metrics through callbacks, and lets
tracing hook in through interceptors. None of it needs a dependency, and
nothing is logged or measured unless the application asks.

## Logging

`client.WithLogger(*slog.Logger)` and `server.WithLogger(*slog.Logger)`.
Without them the library is silent. The records are handed to the
handler from the bounded queue of observations ([Delivery](#delivery)): the
handler's `Enabled`, `WithAttrs`, `WithGroup` and `Handle`, and the
`LogValue`, `String` and `Error` methods of what is logged, run on the
delivering goroutine, never on the goroutine that logs; a handler that
blocks holds up only that delivery. The server's `http.Server` logs
through it too (`ErrorLog`, its accept loop included).

| Level | What |
|---|---|
| Debug | Each call done or handled, with its duration; connections closed locally; a ping that is not counted because reading waits for the incoming queue |
| Debug | A message the message authorizer allowed |
| Info | Listening, connected, disconnected, session replaced, connection lost; CALLERRORs a handler chose to send; a message the message authorizer refused (with `outcome` and `error`) |
| Warn | Connect failures; refused connections; malformed frames; unexpected responses; a missing pong; too many malformed frames; too many messages queued while a response is awaited (a CALL: closed with 1008; a SEND: dropped, "SEND dropped"); connection refusals not reported one by one (`source`, `reason`, `count`); an `Authenticator` that did not decide in time, or decided after its station was refused; a message refused because the message authorizer did not decide in time; observations dropped (`count`, and `security`: whether they were security facts); the first connection of a server's own listener whose TCP keep-alive the platform could not set in full ("the TCP keep-alive could not be set in full", once per listener) |
| Error | Handler errors and panics (answered with `InternalError`; a panic with its `panic` value and `stack`); handler error codes the version does not define; a panic in the server's onConnect session handler (the session goes on) |
| Error | A handler interceptor, or a function registered with `ocpp.AfterResponse`, that does not return normally: recovered, and logged with the recovered value, the `stack`, and the `action` and `message_id` of the CALL (the connection goes on) |
| Error | A message authorizer or an `Authenticator` that does not return normally (refused); a handler that calls `runtime.Goexit`; an observation callback that panicked (`callback`, `panic`, `stack`; recovered); a callback that ended a connection's reader, writer or pinger with `runtime.Goexit` (`goroutine`; the connection is closed) |

Attributes: `component` (`ocpp.client` or `ocpp.server`, on every entry),
`station_id`, `ocpp_version`, `session_id`, `message_id`, `action`,
`direction`, `duration`, `error`, `error_code`, `remote`, `status`, `addr`,
`panic`, `stack`, `outcome`, `callback`, `goroutine`, `count`. The client's entries
of a connection carry its `session_id` too.

A handler panic is also reported to `Metrics.OnCallHandled` with an error
wrapping `ocpp.ErrHandlerPanic`.
So is a handler interceptor that does not return normally. A function
registered with `ocpp.AfterResponse` is logged only: its CALL has been
answered and reported by then.

Payloads, passwords and authorization headers are never logged. A test
checks that a password used for Basic authentication appears in no log line.

## Metrics

`WithMetrics(ocpp.Metrics)`. **An implementation must be safe for
concurrent use:** its callbacks may run at the same time on different
goroutines. Callbacks are called on a goroutine of the client or server
that delivers the observations from a bounded queue, in the order they
happened, one at a time; the security facts among them in the order they
were queued, on a goroutine of their own, beside the others; the order
between the two is not kept (see [Delivery](#delivery)); never
on the goroutine where the event happens (a connection's reader, writer,
pinger or dispatcher, the goroutine of a `Call`, `Send` or `Close`, the
client's supervisor, the HTTP request of a handshake, the accept loop). The
client's `OnConnect` and `OnDisconnect` are the exception: they are
reported in order with its state changes, like the state handler. A method
that panics is recovered, logged at Error with its stack, and changes
nothing the library was doing; one that calls `runtime.Goexit` ends only
the goroutine it runs on. Embed `ocpp.NopMetrics` so that an
implementation keeps compiling when callbacks are added.

| Callback | When |
|---|---|
| `OnConnect(info)` | A connection opens |
| `OnConnectFailed(info, err)` | A client's connect fails, or the server refuses a connection (identity, Origin, authentication, subprotocol, shutdown, limits, handshake); the server's `err` wraps the sentinel of the step ([ERRORS.md](ERRORS.md#refused-connections)) |
| `OnDisconnect(info, err)` | An open connection ends; `err` is nil after a local close, `server.ErrReplaced` for a replaced session |
| `OnReconnectAttempt(info, n)` | Before a client's n-th redial |
| `OnCallDone(info, action, d, err)` | An outgoing CALL ends, once, with the error `Call` returns: nil, `*CallError`, `ErrTimeout`, `ErrBusy`, the error of the caller's context, a connection error, or, reported after the response is decoded, a response that failed validation (wrapping `ErrProtocol`). `d` is the time since the CALL took the outgoing slot, or the time it waited when it never had it. Not reported: a `Call` that fails before it reaches a connection (a client that is not connected or is closed, `Shutdown` begun, a wrong direction or version, a request that cannot be marshalled). An outgoing SEND (2.1) ends when it is queued |
| `OnCallHandled(info, action, d, err)` | The answer to an incoming CALL is decided, before it is queued and written; an incoming SEND (2.1) handled or dropped. `err` wraps `ErrNotAuthorized` when the message authorizer refused, `ErrHandlerPanic` when application code did not return normally |
| `OnProtocolError(info, err)` | A malformed frame, a response matching no pending CALL (`ErrUnexpectedResponse`), or a CALLRESULTERROR received (2.1) |

`ConnInfo.Compression` says whether the connection's handshake negotiated
permessage-deflate (RFC 7692): with the client's `WithCompression`, when the
CSMS accepted it; at the server, when the station offered it. It is false
before the handshake completes (`OnConnectFailed`, `OnReconnectAttempt`).

Every callback receives the station identity in `ConnInfo`. Labelling by it
gives one series per station: the cardinality is the application's choice.
Two values are chosen by the peer, not the application: the `action` of an
incoming CALL or SEND (also an unknown one, answered with `NotImplemented`),
and the identity in `OnConnectFailed`, which a refused connection reports
before any authentication. Map actions outside the version's set (`ocpp16.Actions`
and the like) to a fixed value, and leave the identity out of failed-connection labels, or a hostile
peer can create any number of series ([LIMITATIONS.md](LIMITATIONS.md#bounds-left-to-the-application)).

## Security-relevant facts

What a security operator needs to see, per fact: where it is reported,
the stage it names, and the key that joins it to the other facts of the
same connection.

| Fact | Reported by | Stage | Key |
|---|---|---|---|
| A connection refused before the upgrade | `OnConnectFailed`, Warn log | refused (no session) | `RemoteAddr`, `StationID` (the claimed one) |
| An admission decision | `WithDecisionObserver` (`Decision` with `Info.StationID`, `Info.RemoteAddr`; `Outcome`, `Err`, `Duration`) | decided, before the upgrade | `RemoteAddr`, `StationID` |
| A connection admitted | `OnConnect`, Info log | open | `SessionID` (from here on, both ends) |
| A message decision | `WithDecisionObserver` (`Decision` with `Info` = the message's `CallInfo`, `Send`) | decided, before the handler or before it is queued | `SessionID`, `MessageID` |
| An incoming CALL answered | `OnCallHandled` | answer decided, before it is written | `SessionID` (the log has `message_id`) |
| An outgoing CALL ended | `OnCallDone` | ended | `SessionID` |
| A malformed or unexpected frame | `OnProtocolError`, Warn log | received, dropped or answered | `SessionID` |
| A connection ended | `OnDisconnect` | closed | `SessionID` |

- Typed: every refusal and failure wraps a sentinel (`ErrNotAuthorized`,
  `ErrDecisionEnded`, `ErrHandlerPanic`, the `server.Err*` of a refused
  connection) next to the error that caused it; `Decision.Outcome` says
  how a decision ended.
- Keyed: `ConnInfo.SessionID` is a random identifier per connection on
  both ends (on the client, new for each connection, also after a
  reconnect), set from the handshake on; before it, `RemoteAddr` (server)
  and the claimed `StationID`. Metrics carry the `ConnInfo` but not the
  message ID; the decision observer and the log carry both.
- A fact reports what is known when it is reported, and says so: a
  `Decision` is the decision, not that the message was handled or sent
  (`OnCallHandled`, `OnCallDone` say that); `OnCallHandled` is the answer
  decided, not written (the write can still fail, which ends the
  connection and is reported by `OnDisconnect`).
- An observation cannot change an outcome: metrics, frame observers and
  decision observers are called after the library decided, and one that
  panics is recovered and logged. None runs on the goroutine that
  observed: one that blocks delays only the delivery of the next
  observations.
- Configured means active, unset costs nothing: each is called for every
  event of its kind once set, and nothing is wrapped, copied or allocated
  for it when unset (`TestRequestPathAllocationBudgetUnset` holds the
  request path to the allocations of v0.5.0).
- <a id="delivery"></a>Delivery: the metrics callbacks (but the client's
  `OnConnect` and `OnDisconnect`), the frame observer, the decision
  observer and the log records go into one bounded queue per client or
  server (1024 entries, 4 MiB, frames and records copied), in two lanes:
  the security facts, and the rest. A goroutine of the library delivers
  each lane, in order, at most once; it exists only while there is
  something to deliver. A callback that blocks on an ordinary observation
  holds up no security fact, and the other way round; the order between
  the two lanes is not kept. What does not fit is dropped
  and counted (`Stats().ObservationsDropped` of the client and the
  server), and before the next delivery the library logs at Warn
  "observations dropped" with the count, through the application's own
  handler. A fact is not reported when the process dies before it.
  [What can be lost](#what-can-be-lost) says which facts, and what counts
  them.
- <a id="after-close"></a>After `Close`: the client's `Close` and
  `Shutdown` and the server's `Shutdown` deliver the observations queued
  before them before they return, within their bound (500 ms, and what
  remains of the context of `Shutdown`); what is still queued then is
  dropped and counted (`Stats().ObservationsDropped`, not announced), and
  a callback still running is not waited for: it is counted as abandoned
  (`Stats().ObservationsAbandoned`), and it is the only one that may still
  run after they return. The server's `Close` waits for none: what is
  queued when it returns is dropped and counted the same way, and a
  callback that runs is counted as abandoned. Observations of what
  happens afterwards (a refusal by a server that was shut down, a session
  that ends later) are delivered as before. The server's `Shutdown` waits
  for the onConnect and onDisconnect calls that run within its context
  and the response timeout; each call still running then, and each that runs when `Close`
  returns, is counted once (`Stats().SessionHandlersAbandoned`) and runs
  on, its session counted in `Stats().Lingering` until it returns. The
  counts in `Stats()` (sessions, lingering sessions, dropped
  observations, `AfterResponse` functions and message decisions running,
  refused and timed out) are kept by the library and call no application
  code.
- A dispatcher wrapped in an application type must forward
  `DispatchSend` (implement `ocpp.SendDispatcher`), or the 2.1 SENDs it
  should handle are dropped: logged at Warn ("SEND not processed") and
  reported to `OnCallHandled` with an error. `client.New` and `server.New`
  log at Warn when the dispatcher given for OCPP 2.1 does not implement
  it.

### What can be lost

Every observation that goes through the queue can be lost; none is lost
without being counted. Three classes share the queue (otfabric/engineering
OBS-R03, security-event admission capacity):

| Class | What | Places | Past them |
|---|---|---|---|
| Security fact | Decision observations (`WithDecisionObserver`); on the server, the `OnConnectFailed` report and the log record of a station that reached the `Authenticator` (refused, failed, timed out or ended); the log record of a message the message authorizer refused | all 1024 entries and 4 MiB; a lane and a delivering goroutine of their own | dropped, `Stats().ObservationsDropped` and `Stats().SecurityObservationsDropped`; announced with `security=true` |
| Refusal before the `Authenticator` (server) | The `OnConnectFailed` report and Warn record of a request refused for its identity, its Origin, the `Authenticator`'s budget, its source's share, the server closing, or a failed TLS handshake, and on the server's own listener of a connection closed at accept (reason `accept`) or because its request did not reach the handler within the handshake timeout of its accept (reason `timeout`) | the first 992 entries and 3.875 MiB, and at most 128 entries (an eighth of the queue) per source address and reason | counted, not queued: `Stats().ObservationsCoalesced`; once none of that source and reason is queued, a Warn record "connection refusals not reported one by one: too many from one source" gives the `source`, the `reason` and the `count` |
| Everything else | Metrics callbacks, frame observers, the other log records; on the server, the `OnConnectFailed` report of a station the `Authenticator` allowed that is then refused (the server closing, the station already connected, `WithMaxStations`) | the first 992 entries and 3.875 MiB | dropped, `Stats().ObservationsDropped` |

- The last 32 entries (128 KiB) are kept for security facts: a flood of
  ordinary observations or of early refusals cannot take them, and a
  consumer blocked on an ordinary observation does not hold up their
  delivery. The security facts share those places among themselves, so a
  burst of more than 32 of them while the queue is otherwise full, or
  while their own consumer is blocked, still drops some; those losses are
  counted apart (`Stats().SecurityObservationsDropped`, also in
  `ObservationsDropped`).
- A coalesced refusal is still a refusal: the station got its HTTP status;
  only the report is counted instead of delivered one by one.
- Dropped observations are announced by a Warn record "observations
  dropped" (`count`) before the next delivery; those dropped by `Close`
  or past the bound of `Shutdown` are counted, not announced.
- A callback still running when `Close` or `Shutdown` stops waiting is
  counted once in `Stats().ObservationsAbandoned`.
- Not in this queue: the client's `OnConnect` and `OnDisconnect` and its
  state handler (`WithStateHandler`), which have a queue of their own:
  past 16 waiting changes the oldest is dropped,
  logged at Warn and counted (`Stats().StateChangesDropped` of the
  client).
- A 2.1 SEND that arrives past the bound of the incoming queue while a
  CALL of this end awaits its answer is dropped, logged at Warn ("SEND
  dropped") and counted (`Stats().SendsDropped`); it is a message, not an
  observation, and listed here because it too is lost without an answer.

## Tracing

`WithCallInterceptor` wraps every outgoing CALL, and `WithHandlerInterceptor`
the handling of every incoming one:

```go
func(ctx context.Context, info ocpp.CallInfo, next func(context.Context) error) error {
    ctx, span := tracer.Start(ctx, "ocpp "+info.Action)
    defer span.End()
    return next(ctx)
}
```

A handler interceptor runs on the connection's dispatcher goroutine. When it
does not return normally it is recovered like a handler: the CALL is
answered with `InternalError`, and `OnCallHandled` gets `ErrHandlerPanic`. A
call interceptor runs on the goroutine that calls `Call` or `Send`, and is
not recovered. Interceptors are for tracing, not decisions: the message
authorizer decides before the handler interceptor runs and before the call
interceptor is entered.

`CallInfo` carries the station, version, role, session, action, message ID
and direction. For incoming CALLs the action is the peer's: a span name built
from it has the cardinality the peer chooses (see Metrics).

## Frames

`WithFrameObserver(func(info, dir, frame))` sees every frame sent and
received, as raw JSON: a copy, which it owns, delivered from the bounded
queue of observations ([Delivery](#delivery)). It is meant for tracing tools
such as ocppctl. A panic is recovered and logged.

## Connection state

`client.WithStateHandler(func(state, err))` reports Connecting, Connected,
Disconnected (with the cause) and Closed. It is called after the change,
without the client's lock, in order and one call at a time, with the
client's `OnConnect` and `OnDisconnect` and its "connected" log line: on
the goroutine of `Connect` unless a call is running, and on a goroutine of
the library for the supervisor's changes and for `Closed` (`Close` does not
wait for it). It may call the
client, `Close` included. A panic is recovered and logged; a
`runtime.Goexit` ends only the goroutine it runs on, and the next changes
are reported from another one. While it blocks, at most 16 changes wait.
Without a handler, `Client.State` and `Client.Err` give the
current state and the error of the last change, and `Client.Done` is
closed once the client is closed. `server.WithSessionHandler` reports
sessions starting and ending, on the goroutine of the station's HTTP
request, onDisconnect after onConnect has returned and the connection has
closed; the session is removed, and `OnDisconnect` observed, when its
connection closes, without waiting for them. The server's `Shutdown`
waits for both within its context and the response timeout
([after Close](#after-close)). An onConnect that does not
return normally is recovered and logged, and the session goes on.
