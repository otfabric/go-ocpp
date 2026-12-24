# go-ocpp Releases

Releases are cut with the `Release` workflow (semantic versioning, annotated
tag, GitHub release); the section of the version below is the release's
notes. Before v1.0.0 a minor release may change the API: every change is
listed here, and COMPATIBILITY.md has the stability rules.

## v0.10.0

**Date:** 2026-12-24
**Previous release:** v0.9.0

## Summary

A minor release that changes how the server counts connections and
sessions, and how soon it notices a station that stopped answering. A
server that listens itself (`ListenAndServe`, `Serve`, and the new
`ServeWith`) counts every connection from accept: at most
`WithMaxStations` connections wait for their request, TLS handshakes
included, and one deadline, `WithHandshakeTimeout` from accept, bounds the
TLS handshake and the request headers together. One source (an IPv4
address, an IPv6 /64, or every remote address that is not an IP address,
together) has one share of everything it holds over a connection's whole
life: its connections from accept until they close, its requests in
`ServeHTTP`, waiting for the `Authenticator` included, and its sessions,
also those that have ended or were replaced while their application code
runs. The share is set with the new `WithMaxStationsPerSource`; by default
it is 1 with one or two stations, and with three or more
max(2, `WithMaxStations`/8), always below the total. A replaced session
is closed at once and gives its place back within `ReplacedDrain` (2 s).
Every TCP connection of the server's own listener has a TCP keep-alive
(15 s, then 3 probes 5 s apart), and writes and pongs have deadlines of
at most `DeadPeerBound` (30 s). New API: `Server.ServeWith`,
`WithMaxStationsPerSource`, `WithTCPKeepAlive`, the constants
`DefaultKeepAliveIdle`, `DefaultKeepAliveInterval`,
`DefaultKeepAliveCount`, `DeadPeerBound` and `ReplacedDrain`, fields of
`server.Stats`. The debug messages of the request path are built only when
the logger records them. The policy pin moves to otfabric/engineering
policy 1.11 and the interop suite to the ocpp-interop v0.10.4 images; it
also exchanges their `full` and `enums` fixtures. No dependency changes.

## Changes

### Breaking

No exported identifier is removed or changed; `server.Stats` gains fields
(a composite literal of it without field names no longer compiles). The
contracts below change;
[docs/upgrading.md](docs/upgrading.md#v0100-one-share-per-source-from-accept)
has examples.

- **A server that listens itself counts connections from accept.**
  Before: `Serve` and `ListenAndServe` counted a connection only while its
  TLS handshake ran (with `WithTLS`) and once its request reached
  `ServeHTTP`; between the two, and on a plain listener from accept, a
  connection that had not sent its request headers was not counted, and
  `WithHandshakeTimeout` bounded the TLS handshake and the headers each on
  their own. Now: every connection is counted from accept until its
  request reaches the handler, and again while a kept-alive connection
  waits for its next request: at most `WithMaxStations` at a time
  (`Stats().ConnectionsPending`); past it a connection is closed at once
  (`Stats().ConnectionsRefused`, `ErrStationLimit` to
  `Metrics.OnConnectFailed`). One deadline, `WithHandshakeTimeout` from
  accept, bounds the TLS handshake and the headers together, however
  slowly their bytes arrive (`Stats().ConnectionsTimedOut`). No option
  restores the uncounted phase. Who notices: a CSMS to which more than
  `WithMaxStations` connections arrive at once (stations reconnecting
  after a restart): those past it are closed and redial; a station whose
  TLS handshake and request together take longer than the handshake
  timeout (10 s by default) on a slow link.
- **One share per source over a connection's whole life.** Before: one
  source had at most an eighth of `WithMaxStations` (at least one) of the
  requests waiting for the `Authenticator` and of the TLS handshakes in
  progress; its connections before the request and its sessions had no
  share. Now: one share, `WithMaxStationsPerSource`, counts everything a
  source holds at once: with `Serve`, `ListenAndServe` or `ServeWith` its
  connections from accept until they close, whatever they are doing; its
  requests in `ServeHTTP`, waiting for the `Authenticator` included; calls
  of the `Authenticator` that outlive their request, until they return; and
  its sessions, also a session that has ended or was replaced while its
  application code runs (`Stats().Lingering`). Past it a connection is
  closed at accept, and a request is refused with HTTP 503 before the
  `Authenticator` is asked, before the replace policy, and without
  reading its body (`ErrStationLimit`, `Stats().SourceShareRefused`).
  Authenticated stations have no share of their own. The default share is
  1 with one or two stations, and with three or more
  max(2, `WithMaxStations`/8), always below the total; `New` refuses a
  share that is negative, or not below `WithMaxStations` when that is
  above one (`ocpp.ErrInvalidOption`). No option restores the uncounted
  phase or lets one source take every place. Who notices: deployments
  with more stations behind one address than the default share, which now
  share one source's places: an OCPP 2.0.1 Local Controller, many
  stations behind one NAT, a CSMS behind a reverse proxy (every station
  has the proxy's address), and tests and tools that connect many
  stations from the loopback address. They configure
  `WithMaxStationsPerSource`, still below the total.
- **A replacement counts against its own source; the replaced session is
  released within `ReplacedDrain`.** Before: sessions were not counted per
  source, and a replaced session's closing handshake could take up to its
  bound (10 s). Now: a connection that replaces a session of the same
  identity (`ReplaceExisting`) takes a place of its own source's share; the
  replaced session is closed at once, its closing handshake is cut short
  at `ReplacedDrain` (2 s) whatever the station does, and its place in its
  source's share is given back then, or, while its application code (a
  handler, onConnect, onDisconnect) still runs, when that returns. Who
  notices: a station that does not answer the closing handshake of its
  replaced connection within 2 s, whose connection is now closed then; an
  application whose handlers of replaced sessions block, which keep their
  source's places until they return.
- **A station that stopped answering is noticed within `DeadPeerBound`.**
  Before: the server's own listener left TCP keep-alive at Go's default
  (15 s, then 9 probes 15 s apart: 150 s), `WithWriteTimeout` accepted
  any duration, and a pong was awaited for the whole `WithPingInterval`.
  Now: every connection that `ListenAndServe`, `Serve` and `ServeWith`
  accept from a TCP listener has a TCP keep-alive of 15 s, then 3 probes
  5 s apart, set below TLS, and on Linux a `TCP_USER_TIMEOUT` of the same
  30 s, so that unacknowledged data is bounded too; `WithTCPKeepAlive`
  may only shorten it, and `New` refuses one that is off, zero, negative
  or longer (`ocpp.ErrInvalidOption`). `WithWriteTimeout` above
  `DeadPeerBound` (30 s) is refused, and a pong is awaited at most the
  write timeout. With one or two stations, a station that reconnects from
  the same address is admitted once its previous connection is detected
  closed (within about 30 s, or sooner with a ping interval). Where the
  platform cannot set every keep-alive value, its own values apply to
  what it cannot set, and the first such connection is logged at Warn:
  OpenBSD sets no keep-alive value per connection, so its system-wide
  `net.inet.tcp.keepidle` and `keepintvl` apply (by default 2 hours, then
  8 probes 75 s apart: about 2 h 10 min; OpenBSD `sys/netinet/tcp_timer.h`
  revision 1.28), and Windows before 10 version 1709 cannot set the count
  (10 probes: 15 s + 10 × 5 s = 65 s). On every platform other than
  Linux, data in flight to a station is bounded by the write deadline only
  while it is written. In these cases `WithPingInterval(d)` bounds the
  detection at about 2d on any platform. A listener whose connections are
  not TCP relies on its own transport to notice a station that stopped
  answering; its connections count against their source's share all the
  same. Who notices: an application that set `WithWriteTimeout` above
  30 s, or `WithPingInterval` above the write timeout and relied on the
  longer pong wait.
- **A refusal for the share comes first.** Before: a second connection of
  a connected identity from the same address was refused with HTTP 409
  (`RejectNew`), and a wrong password with 401. Now: a request from a
  source that holds its share is refused with HTTP 503 before either. Who
  notices: tools and tests that expect 409 or 401 for a request from an
  address at its share.
- **Remote addresses that are not IP addresses are one source.** Before:
  each such `RemoteAddr` (a Unix socket, an in-memory pipe, an empty
  address) was a source of its own, by its text. Now: they are one source,
  shared by all of them. Who notices: an application that mounts the
  `Server` on a transport without IP remote addresses (a Unix socket
  behind a proxy, an in-memory listener); give it a share that fits,
  below the total.
- **A mounted `Server` counts from `ServeHTTP` on.** Before and now, an
  `http.Server` of the application that serves its listener itself reads
  the request headers before the `Server` sees the request, so only the
  application bounds that phase, and its connections' keep-alive is the
  application's. New: the share counts their requests and sessions from
  `ServeHTTP` on; `ServeWith` serves the application's `http.Server` with
  the accounting and the keep-alive of `Serve` from accept. Who notices:
  an application that mounts the `Server` (see the share above).
- **Error texts.** `ErrStationLimit` errors now say "N connections wait
  for their request" (the total of pending connections) and "N
  connections from SOURCE" (the share). Who notices: code that matched
  the text instead of `errors.Is`.

### Migration

- A site with more stations behind one address than the default share (a
  Local Controller, a NAT, a reverse proxy): set the share explicitly,
  below the total.

  ```go
  srv, err := server.New(
  	server.WithMaxStations(2000),
  	server.WithMaxStationsPerSource(1500), // the Local Controller's stations, below the total
  	// ...
  )
  ```

- An application with an `http.Server` of its own (other routes, a
  handler in front of the `Server`): serve it with `ServeWith`, which
  counts its connections from accept and sets their keep-alive;
  `Shutdown` and `Close` of the `Server` close it.

  ```go
  mux := http.NewServeMux()
  mux.Handle("/ocpp/", srv)
  mux.HandleFunc("/health", health)
  hs := &http.Server{Handler: mux, ReadHeaderTimeout: 20 * time.Second}
  go func() { errc <- srv.ServeWith(hs, ln) }() // ocpp.ErrClosed after Shutdown
  ```

- One or two stations that reconnect from the address of their open
  session: they are admitted once the previous connection is noticed
  closed; set `WithPingInterval` to notice it sooner.
- `WithWriteTimeout` above 30 s: lower it to `DeadPeerBound` or below.
- Code that matches the text of `ErrStationLimit`: use `errors.Is`. Read
  `Stats().ConnectionsRefused`, `ConnectionsTimedOut` and
  `SourceShareRefused` for the connections and requests the total, the
  deadline and the share refused.

### Fixed

- `internal/engine`: the request path's debug messages are guarded by the
  logger's level, so a CALL and a SEND allocate nothing for them when debug
  is off (OBS-R02). The allocation budgets fall to 7/1 (go1.26) and 9/1
  (go1.27), measured on linux/amd64, linux/386 and darwin/arm64.

### Changed

- Engineering policy 1.11 (`.otfabric/policy.yaml`); the shared workflows
  move to otfabric/.github v3.10.0. OBS-R03, new in 1.11, has been met
  since v0.9.0.
- Interop: pinned to the otfabric/ocpp-interop v0.10.4 images by digest
  (was v0.10.0); their upstreams are those of v0.10.0.

### Tests

- On Linux, `TestUserTimeoutOnTCPConnections` reads the keep-alive values
  and `TCP_USER_TIMEOUT` back from an accepted connection.
- `TestRequestPathDebugMessages`: the debug messages are still written at
  debug.
- The goroutine-leak check of the server's unregistered-connection tests
  ignores the runtime's cleanup and finalizer goroutines.
- `TestAuthenticatorBudget` asserts exactly one `ErrStationLimit` among
  the reported connect failures, not that it is the last: the refusals of
  the waiting handshakes at their deadline are reported on their own
  goroutines and came after it once on the 32-bit job.
- `TestPostBoundedInBytes` holds the security lane as well as the ordinary
  one: that lane could deliver the first security fact, and free its
  bytes, before the second was posted (seen on windows-latest).
- Interop: the exchange tests run every fixture of ocpp-interop (`full`,
  every optional field; `enums-*`, every enumeration value) besides the
  baseline; an image without one skips it.

### Documentation

- API_SERVER.md: the TLS_RSA AES-GCM suites that OCPP 2.x requires of a
  CSMS (A00.FR.318) are not in Go's default list since Go 1.22; a CSMS
  that must offer them names them in `CipherSuites`.

## Verification

- `make check`; `go test -race` of the changed packages; the concurrency
  tests 50 times at `-cpu 2,4`.
- Changed-line coverage against v0.9.0: no uncovered changed statement.
- gorelease against v0.9.0.
- The tests on linux/386 (what the Hardening workflow runs).
- Interop against the ocpp-interop v0.10.4 images (CI).
- ocppctl and ocpp-interop (`own/go-ocpp`) build and pass their tests
  with a local `replace`.

---

## v0.9.0

**Date:** 2026-12-05
**Previous release:** v0.8.1

## Summary

A minor release that completes the work of v0.8.0 on application code
(otfabric/engineering CONC-R01 and CONC-R02). The client's supervisor no
longer waits for a handler or the state handler: a lost connection is
noticed, reported and redialled while either still runs. The client's
`Shutdown` and the server's wait for the `Authenticator` have a bound of
the library. Every gauge of application code that the library stopped
waiting for has a cumulative total next to it in `Stats`. The methods of
an error a handler returns run under the handler's containment. A station
that streams SENDs while the CSMS awaits an answer no longer loses its
connection: SENDs past the incoming queue are dropped and counted. The
reports of refusals made before the `Authenticator` are counted instead of
queued past a share per source, and security facts have places, a
delivering goroutine and a loss counter of their own in the observation
queue (otfabric/engineering OBS-R03, ahead of policy 1.11). `Server.Close` waits for the connections to
close, within the bound of the closing handshake, which is now bounded
for every client transport. New API: fields of `client.Stats` and
`server.Stats`. No dependency changes; the policy pin is unchanged.

## Changes

### Breaking

No exported identifier is removed or changed; `client.Stats` and
`server.Stats` gain fields (a composite literal of them without field
names no longer compiles). The contracts below change;
[docs/upgrading.md](docs/upgrading.md#v090-nothing-waits-for-application-code)
has examples.

- **The client redials while a handler runs.** Before: after a lost
  connection, the client's supervisor waited until the handler running on
  that connection returned; until then `State` said Connected, `Connect`
  returned nil, and nothing was redialled. Now: the loss is recorded, and
  redialled with `WithReconnect`, once the connection's reader, writer and
  pinger have returned; the handler runs on, `Done` stays open until it
  returns, and it is counted (`Stats().HandlersAbandoned`). A new
  connection has a dispatcher of its own, so a handler of the new
  connection can run while the old one still does. Who notices: a station
  whose handler blocks (hardware, a slow backend) and that relied on the
  old connection being kept until it returned; such a handler's `Call`s
  now go to the new connection, or fail with `ocpp.ErrNotConnected`.
- **The client's state handler no longer holds the redial.** Before: once
  16 changes waited for a state handler that did not return, the
  supervisor waited for it before it recorded the next lost connection.
  Now: a change the supervisor or `Close` records drops the oldest one
  waiting, logged at Warn and counted (`Stats().StateChangesDropped`); the
  handler is told the latest changes when it returns. `Close` counts a
  state handler or connection metric it leaves running
  (`Stats().StateHandlersAbandoned`). Who notices: a state handler that
  blocks for long and counted every change; it now sees the newest ones.
  `Connect` still fails with `ocpp.ErrBusy` past the 16.
- **`Client.Shutdown` ends its drain at the response timeout.** Before:
  it waited for the calls and handlers in flight until its context ended,
  without a bound of its own; from a handler, it waited for itself until
  then. Now: at the response timeout at the latest, as the server's
  `Shutdown` does; it then returns `context.DeadlineExceeded` and closes,
  and a handler left running is counted. Who notices: code that called
  `Shutdown(context.Background())` to wait as long as a handler takes.
- **The server's wait for the `Authenticator` is bounded.** Before: the
  `Authenticator` ran on the station's request goroutine, and a call that
  ignored its context kept the station without an answer until it
  returned; then a late allow was refused with HTTP 503 and
  `ocpp.DecisionEnded`. Now: it runs on a goroutine of its own; the
  request waits at most `WithHandshakeTimeout`, and not past the start of
  `Shutdown` or `Close`: then it is refused with HTTP 503 at once
  (`ocpp.DecisionTimedOut`, an error wrapping `ocpp.ErrTimeout`, at the
  handshake timeout; `ocpp.DecisionEnded` at `Shutdown`, `Close` or the
  station leaving), and the call is counted
  (`Stats().AuthenticationsAbandoned`). It keeps its place in
  `WithMaxStations` until it returns (`Stats().AuthenticationsRunning`);
  its decision, when it comes, is ignored and logged at Warn. A refusal
  whose error panics while the server reads it refuses with HTTP 500, like
  a panicking `Authenticator`; a `runtime.Goexit` in the `Authenticator`
  now answers HTTP 500 too, instead of closing the connection. Who
  notices: a decision observer or `Metrics.OnConnectFailed` that expected
  `DecisionEnded` or `ErrDecisionEnded` for an `Authenticator` past the
  handshake timeout; an `Authenticator` that read the request after
  returning.
- **A SEND stream no longer closes the connection.** Before: while a CALL
  of this end awaited its answer, a peer that had more than 256 messages
  (or 16 times the message size limit) queued beyond the 16 had its
  connection closed with 1008, SENDs included. Now: past that bound a
  SEND is dropped, counted (`Stats().SendsDropped`) and logged at Warn
  with its action and message ID, and reading goes on; a CALL past it
  still closes the connection with 1008, since a peer may have only one
  outstanding (OCPP-J 1.6 §4.1.1, 2.x Part 4 §4.1.1). A SEND may be sent
  at any time, also while a CALL is outstanding (2.1 Part 4 §4.1.1,
  §4.2.4; SPECIFICATIONS.md T5). Who notices: a CSMS or station whose SEND
  handler falls behind a peer's stream while it awaits an answer; it now
  loses the SENDs past the bound instead of the connection, and sees them
  in `SendsDropped`.
- **`Server.Close` waits for the connections.** Before: it started
  closing the sessions and returned at once. Now: it returns once the
  sessions' connections have closed and their reader, writer and pinger
  have returned, within the bound of the closing handshake (10 s), after
  which a connection that has not closed is counted
  (`Stats().ConnectionsAbandoned`; `Shutdown` counts the same at its
  context). The onDisconnect calls of the sessions it closed that run when
  it returns are now counted in `Stats().SessionHandlersAbandoned`. Who
  notices: code that called `Close` on a hot path expecting it to return
  at once.
- **Observation classes.** Before: every observation took any place of
  the one queue (1024 entries, 4 MiB), and one goroutine delivered them
  all, one at a time. Now: security facts (decision observations, the
  `Metrics.OnConnectFailed` reports and log records of authentication
  refusals, the log records of refused messages) are delivered by a
  goroutine of their own, so that a callback blocked on an ordinary
  observation does not hold them up; the last 32 places (and 128 KiB) are
  kept for them; and their losses are counted apart
  (`Stats().SecurityObservationsDropped`; the "observations dropped"
  record says `security=true`). The reports of a
  refusal made before the `Authenticator` (no or an invalid identity, a
  foreign Origin, the `Authenticator`'s budget, a failed TLS handshake)
  hold at most an eighth of the queue per source and reason: past it they
  are counted (`Stats().ObservationsCoalesced`), not queued, and a Warn
  record says how many, with the source and reason, once none of them is
  queued any more. Who notices: a consumer of `OnConnectFailed` that
  counted every refused request of a flood, which now counts them from
  `ObservationsCoalesced` and that record.
- **`Metrics` implementations must be safe for concurrent use.** Before:
  v0.8.x documented the callbacks as called one at a time (but the
  client's `OnConnect` and `OnDisconnect`), and stated no concurrency
  contract. Now: the `ocpp.Metrics` contract says that an implementation
  must be safe for concurrent use: a callback may run on the security
  lane (`OnConnectFailed` for a station that reached the `Authenticator`)
  while another runs on the ordinary one. Who notices: a `Metrics`
  implementation written for v0.8.x that keeps unsynchronised state
  (earlier versions called it concurrently too).
- **Security facts keep their order, not the order with the rest.**
  Before: one goroutine delivered every observation, in the order it
  happened. Now: security facts are delivered in the order they were
  queued, and the other observations in theirs, but the order between
  the two lanes is not kept: a decision may be observed before, or
  after, the metrics and frames of the same message. Who notices: a
  consumer that relied on a decision being observed after the metrics of
  the same message.
- **`ObservationsAbandoned` counts a callback once.** Before: each call of
  `Close` or `Shutdown` that found the same callback running counted it
  again. Who notices: a dashboard that summed it across repeated closes.
- **onDisconnect is recovered by the library.** Before: a panic of
  onDisconnect left `ServeHTTP` and the `http.Server` that ran the request
  recovered and logged it. Now: the library recovers it and logs it at
  Error with its stack ("session handler panic"), like onConnect, and logs
  a `runtime.Goexit` there at Error too. Who notices: monitoring that
  looked for "http: panic serving".

Consumer assessment (the organisation's dependants, read at their default
branches): ocppctl (v0.6.4, on go-ocpp v0.8.1) runs its station with
`WithReconnect`, a short `WithStateHandler` and an `*http.Transport`, and
closes it with `Client.Shutdown` bounded at 5 s, below the response
timeout, so the new bound changes nothing there. Its CSMS has an
`Authenticator` that checks Basic credentials in memory and returns at
once, `WithSessionHandler`, `WithMetrics`, a frame observer and
`Shutdown` bounded at 5 s. It reads no `Stats` of go-ocpp and sets no
decision observer. It builds and its tests pass against this release
through a local `replace`; it needs no code change. ocpp-interop's
go-ocpp adapter (`own/go-ocpp`; ocpp-interop v0.10.4, on v0.8.1) uses a
frame observer, `OnProtocolError`, a call interceptor, a session handler,
an `Authenticator` that decides from its fixture at once, and
`Client.Shutdown` and `Server.Shutdown` bounded at 5 s; it reads no
`Stats`. It builds and its tests pass through a local `replace`; its
scenario results should be re-run against v0.9.0 before its pin moves.

### Fixed

- The client notices and redials a lost connection while a handler of
  that connection runs, and `State`, `Err` and `Connect` say so.
- The client's supervisor never waits for the state handler.
- `Client.Shutdown`, also from a handler, returns at the response timeout
  at the latest.
- The server answers a station whose `Authenticator` does not return with
  HTTP 503 at `WithHandshakeTimeout`, or at `Shutdown`.
- A panic or `runtime.Goexit` in a method of an error that a handler, the
  handler interceptor or the message authorizer returned no longer ends
  the process or leaves the CALL unanswered: the CALL is answered with
  `InternalError`, and the functions the handler registered with
  `ocpp.AfterResponse` run and give back their units.
- A 2.1 SEND stream that the receiving end's SEND handler does not keep up
  with while it awaits an answer no longer closes the connection.
- A blocked observation callback is counted as abandoned once.
- Another station's authentication refusal is delivered to
  `Metrics.OnConnectFailed` while a flood of refused requests from one
  source fills the observation queue.
- The closing handshake of a client whose `WithHTTPClient` transport is
  not an `*http.Transport` is bounded (10 s): the body of the 101 response
  is closed then.
- An onDisconnect that panics is recovered and logged by the library.
- A refused request whose announced body never comes no longer keeps its
  connection open: nothing more of it is read once the refusal is
  written.
- The closing handshake with a station that offered no supported
  subprotocol ends at `WithHandshakeTimeout`, and at once at `Shutdown`
  or `Close`, which wait for it. Every connection that does not become a
  session is now closed within `WithHandshakeTimeout`.

### Added

- `server.Stats`: `HandlersAbandoned`, `ConnectionsAbandoned`,
  `ObservationsCoalesced`, `AfterResponseStarted`, `DecisionsAbandoned`,
  `AuthenticationsRunning`, `AuthenticationsAbandoned`,
  `TLSHandshakesRunning`, `TLSHandshakesAbandoned`, `SendsDropped`,
  `SecurityObservationsDropped`.
- `client.Stats`: `HandlersAbandoned`, `StateHandlersAbandoned`,
  `StateChangesDropped`, `AfterResponseStarted`, `DecisionsAbandoned`,
  `SendsDropped`, `SecurityObservationsDropped`.

### Corrections to the v0.8.0 notes

- The v0.8.0 summary and docs/upgrading.md said that no goroutine of the
  client's supervisor waits for application code. It did: after a lost
  connection it waited for the connection's handler, and past 16 waiting
  changes for the state handler. v0.9.0 removes both waits; the v0.8.0
  section now says so.
- The v0.8.0 notes said that the regression tests of `isolation_test.go`
  and `teardown_test.go` fail at v0.7.1 except two. Three more of
  `teardown_test.go` pass there: `TestShutdownWaitsForOnDisconnect`,
  `TestShutdownWaitsForOnConnect` and
  `TestPanickingOnDisconnectReleasesItsSession`; so do
  `TestCloseDeliversQueuedObservations` (`settle_test.go`),
  `TestObservationPanicLogged` and `TestClientDoneAfterAbandonedHandler`
  (`stats_test.go`). They guard behaviour v0.7.1 already had; the v0.8.0
  section now says so.

### Tests

Each fails at v0.8.1 (run there with stubs for the new `Stats` fields and
`engine.Config` counters only):

- `e2e/accounting_test.go`: `TestLostConnectionNoticedWhileHandlerRuns`
  (not redialled; `State` stays Connected),
  `TestClientShutdownBoundedByResponseTimeout` (does not return),
  `TestAuthenticatorWaitBounded` (no answer within the test's 60 s),
  `TestErrorInspectionContained` (the process ends),
  `TestRepeatedCloseCountsObservationCallbackOnce`
  (`ObservationsAbandoned` 3), `TestServerCloseWaitsForConnections`
  (sessions left when `Close` returns), `TestOnDisconnectPanicLogged` (not
  logged by the library), and, for the new accounting only,
  `TestAbandonedWorkCounted` and
  `TestShutdownCountsConnectionsItStopsWaitingFor`.
- `e2e/statehandler_test.go`: `TestStateHandlerSupervisorBacklog` now
  expects every loss to be redialled while the state handler blocks, and
  the oldest changes dropped and counted (at v0.8.1: not redialled).
- `e2e/sendstream_test.go`: `TestSendStreamWhileAwaitingKeepsConnection`
  (closed with 1008). `e2e/parallel_test.go`: `TestParallelSends` holds the
  SEND handler until the CALLs are done, so that it no longer depends on
  load (closed with 1008 at v0.8.1).
- `e2e/securityfacts_test.go`: `TestRefusalFloodKeepsAuthenticationRefusals`
  (OBS-R03: with the ordinary consumer blocked and a flood of requests
  without an identity, another station's authentication refusal is still
  admitted and delivered; at v0.8.1 it is never delivered).
  `internal/obsq`: `TestSecurityFactsBesideBlockedOrdinaryConsumer`
  (OBS-R03, deterministic: an ordinary flood with the ordinary consumer
  blocked; security facts are admitted and delivered, and their losses
  counted apart).
- `internal/engine`: `TestIncomingOverflowWhileAwaiting` and
  `TestIncomingOverflowBoundedInBytes` (replacing
  `TestIncomingOverflowWhileAwaitingClosesConnection`): a CALL past the
  bound closes with 1008, a SEND is dropped and counted (the SEND cases
  fail at v0.8.1). `internal/obsq`: `TestSettleCountsACallbackOnce` (fails
  at v0.8.1), `TestReservedForSecurityFacts`,
  `TestRefusalReportsCoalesced`, `TestCoalesceWithoutOnCoalesceAndSettle`,
  `TestConnectFailed`, `TestLoggerClass`. `internal/transport`:
  `TestDialCloseBounded` gains a case with a transport of its own (does not
  return at v0.8.1).
- `server`: `TestUnregisteredConnectionsBoundedByHandshakeTimeout` and
  `TestCloseEndsUnregisteredConnections` (deterministic, `testing/synctest`
  with in-memory connections and goroutine-stack inspection): connections
  that never become a session (silent, partial headers, a refused request
  whose body never comes, waiting for an `Authenticator` that ignores its
  context, no supported subprotocol with the close not answered, a TLS
  handshake not started, a completed TLS handshake with no request) are
  closed at `WithHandshakeTimeout`, or by `Close` without the clock
  moving, and leave no goroutine of the library behind (at v0.8.1 the
  refused request, the request waiting for the `Authenticator` and the
  closing handshake are still open at the handshake timeout).
  `internal/obsq`: `TestSecurityFactsInAdmissionOrder` (OBS-R03: security
  facts posted by several goroutines are delivered in admission order,
  also across a callback that panics or calls `runtime.Goexit`).
- Unit tests of paths the regression tests do not reach:
  `internal/engine` `TestNotAuthorizedError`, `internal/transport`
  `TestRecordUpgradeDefaultTransport`, `server` `TestTLSReportOverflow`;
  `TestOnDisconnectPanicLogged` covers `runtime.Goexit` too.
- TESTING.md: the C-rows list them.

### Documentation

- API_CLIENT.md, API_SERVER.md, OBSERVABILITY.md (what can be lost, and
  what counts it), LIMITATIONS.md, ARCHITECTURE.md, SECURITY.md,
  ERRORS.md, docs/upgrading.md (with examples), docs/api.

## Verification

- `make check`; `go test -race` of the changed packages; the concurrency
  tests 50 times at `-cpu 2,4`.
- Changed-line coverage against v0.8.1: no uncovered changed statement.
- gorelease against v0.8.1.
- ocppctl and ocpp-interop (`own/go-ocpp`) build and pass their tests
  with a local `replace`.

---

## v0.8.1

**Date:** 2026-12-05
**Previous release:** v0.8.0

## Summary

A patch release. The end of a connection now ends the message
authorizer's decision of a SEND dispatched while the connection drains,
as it does for every other incoming message: the decision's context is
cancelled and the SEND is refused at once (`DecisionEnded`). Before, that
decision ran on until the authorizer returned or the response timeout
passed. No API changes; no dependency changes.

## Changes

### Fixed

- `ocpp.MessageAuthorizer`: a SEND dispatched while the connection drains
  is decided with a context that the end of the connection cancels; a
  decision still pending at the end is refused at once with
  `ErrDecisionEnded`. Its handler still gets a context the end does not
  cancel. A SEND delivered after the end is unchanged: decided with a
  context the end does not cancel, and its decision stands.

### Tests

- `internal/engine`: `TestDrainSendDecisionEndsWithConnection` (fails at
  v0.8.0: the decision's context is not cancelled at the end),
  `TestSendAfterEndDecisionStands`.
- TESTING.md: the C7 row lists them.

### Documentation

- `ocpp.MessageAuthorizer` (its context), docs/api/go-ocpp.md.

## Verification

- `make check`; `go test -race -count=3 ./...`.
- gorelease against v0.8.0.

---

## v0.8.0

**Date:** 2026-12-05
**Previous release:** v0.7.1

## Summary

A minor release for otfabric/engineering CONC-R01 and CONC-R02
(application code execution). No goroutine of a connection, of the
server's accept loop, of the refusal of a connection or of `Shutdown`
waits for application code any more (corrected in v0.9.0: the client's
supervisor still did, after a lost connection for that connection's
handler, and past 16 waiting changes for the state handler; v0.9.0
removes both waits):
observations (metrics callbacks, frame and decision observers, log
records) are delivered from a bounded queue, dropped and counted when it
is full; the message authorizer's decisions about incoming messages have a
deadline and a budget; `AfterResponse` functions have a budget; a session
is removed when its connection closes, and one whose application code
still runs is counted against `WithMaxStations`; `Close` waits for no
application code, and the server's `Shutdown` only for the session
handlers, within its context and the response timeout, counting a call it stops
waiting for. A response that arrives behind a full
incoming queue is read, not reported as a timeout. New API: `Stats` and
`WithMaxAfterResponse` on the client and the server,
`ocpp.DecisionTimedOut`. No dependency changes; the policy pin is
unchanged.

## Changes

### Breaking

`ocpp.DecisionOutcome` gains a value, and the client and server gain
`Stats` and `WithMaxAfterResponse`; no exported identifier is removed or
changed. The contracts below change; [docs/upgrading.md](docs/upgrading.md)
says what to check.

- Metrics callbacks (but the client's `OnConnect` and `OnDisconnect`),
  frame observers, decision observers and the logger's handler are called
  on a goroutine of the client or server from a bounded queue (1024
  entries, 4 MiB), in order, one at a time, no longer on the goroutine
  where the event happened. A callback no longer sees its event before the
  operation that caused it returns (a `Call`, a `Close`); what does not fit
  the queue is dropped and counted (`Stats().ObservationsDropped`), and the
  next delivery logs the count at Warn. The frame observer gets a copy of
  the frame. A `runtime.Goexit` in an observation ends only the delivering
  goroutine; it no longer closes the connection. The client's `Close` and
  `Shutdown` and the server's `Shutdown` deliver what is queued before
  they return, within 500 ms (and the context of `Shutdown`); past that,
  what is still queued is dropped and counted
  (`Stats().ObservationsDropped`), and a callback still running is counted
  as abandoned (`Stats().ObservationsAbandoned`). The server's `Close`
  drops and counts what is queued when it returns, the same way.
- The message authorizer's decision about an incoming message runs on a
  goroutine of its own with the response timeout as its context's
  deadline, and is waited for at most that long: past it the message is
  refused (`ocpp.DecisionTimedOut`, an error wrapping `ocpp.ErrTimeout`).
  An abandoned decision holds a unit of a budget until it returns (the
  server: `WithMaxStations`, an eighth per station; the client: 16); with
  none free a message is refused at once (`DecisionTimedOut`, an error
  wrapping `ocpp.ErrBusy`). The end of the connection refuses a pending
  decision at once (`DecisionEnded`) instead of when the authorizer
  returns. A `switch` over `DecisionOutcome` needs the new value.
- `ocpp.AfterResponse` returns false, and the function does not run, past
  `WithMaxAfterResponse` (the server: 1024, an eighth per station; the
  client: 64).
- The server removes a session, and reports its end to `Metrics`, when its
  connection closes, no longer when its handlers and its onConnect have
  returned; onDisconnect runs after onConnect has returned and the
  connection has closed. A session whose handler, onConnect or
  onDisconnect still runs after it ended, or that was replaced, counts
  against `WithMaxStations` until they return (`Stats().Lingering`).
- `Server.Shutdown` waits for the connections to close, not for handlers;
  the drain of `Server.Shutdown` and `Session.Shutdown` ends
  at the response timeout at the latest.
- `Server.Shutdown` now waits for the session handler within its context:
  for the onConnect and onDisconnect calls that run, the onDisconnect of
  the sessions it closed included, until they return, ctx ends or the
  response timeout passes (never unbounded: `WithResponseTimeout` with
  zero or a negative value means the default, 30 s). Each call still running then is counted once as abandoned (new
  `Stats().SessionHandlersAbandoned`) and runs on, and `Shutdown` returns
  an error that matches `ocpp.ErrClosed` and ctx's error
  (`context.DeadlineExceeded` when the response timeout passed first);
  every error it returns now matches `ocpp.ErrClosed`. Called from a
  session handler, `Shutdown` waits for that call too, until ctx ends or
  the response timeout passes. `Server.Close` returns at once and counts
  each session handler call that runs, the one it is called from
  included.
- `Session.Done` is closed after the session no longer holds the server
  for its dispatcher: once it is, `Stats().Lingering` no longer counts the
  session for its handlers. An onDisconnect that panics releases its
  session (it no longer lingers).
- `Client.Close` reports `Closed` to the state handler from a goroutine of
  the library and does not wait for it; it does not wait for a handler
  that runs, nor for a redial that is dialing. `Done` is closed by the last
  of the client's goroutines to return.
- While a CALL of this end awaits its response, the reader no longer waits
  for room in the incoming queue: it queues up to 256 messages (or 16
  times the message size limit) more, and a peer that sends more meanwhile
  has its connection closed with 1008.

Consumer assessment (the organisation's dependants, read at their default
branches): ocppctl (v0.6.3, on `github.com/otfabric/go-ocpp` v0.7.1) sets a frame
observer and a logger for its traces, client metrics for `OnConnect` only
(unchanged: reported in order with the state changes), a state handler that
does not depend on `Closed`, `server.WithSessionHandler`,
`WithIncomingRateLimit` and `AfterResponse` functions that only enqueue
work. It needs no code change; its trace lines may now be written after the
result of the command they belong to. ocpp-interop's go-ocpp adapter
(`own/go-ocpp`; ocpp-interop v0.10.3, on v0.7.1) builds its events from a
frame observer and `OnProtocolError`, and records what it sent in a call
interceptor (not affected); its session handler reports connects and
closes (unchanged: run by the server as before). Its frame events are now emitted from the delivery goroutine,
possibly after the result document of the call they belong to; within the
queue the frame observer and `OnProtocolError` keep their order. Its
scenario results should be re-run against v0.8.0 before its pin moves.
Neither switches over `DecisionOutcome`.

### Fixed

- Resource use in the server's reporting of refused connections and
  failed handshakes, in its delivery of observations and in the functions
  registered with `ocpp.AfterResponse` is bounded and counted.
- A response that arrives behind a full incoming queue is read and
  delivered: it is no longer reported as `ErrTimeout`.
- The `http.Server` of `ListenAndServe` and `Serve` logs through the
  bounded queue: a log handler that blocks no longer stops accepting
  connections.
- An ended session is removed when its connection closes: a station whose
  previous connection has a handler or onConnect that does not return can
  connect again under `RejectNew`.
- `Shutdown` called from onDisconnect returns; `Shutdown` at its bound
  leaves no goroutine of the library waiting for an abandoned handler.
- `Client.Close` returns while a metrics callback of the redial, a state
  handler reporting `Closed`, or a dial through a transport that ignores
  its context blocks.

### Tests

- `e2e/isolation_test.go`: `TestSharedSinkFilledByOneStationStallsAnother`,
  `TestSharedSlogHandlerBlockedByOneStation`,
  `TestEndReportedWhileSharedSinkBlocked`,
  `TestFrameObserverDoesNotHoldSessionClose`,
  `TestProtocolErrorMetricDoesNotDelayResponses`,
  `TestReaderLogDoesNotDelayResponses`, `TestRefusalReportsBounded`,
  `TestAcceptErrorLogDoesNotStopAccepting`,
  `TestOneStationsLogDoesNotStopAccepting`,
  `TestObserverBlockedForOneStationOnly`.
- `e2e/teardown_test.go`: `TestBlockedHandlerDoesNotKeepSessionRegistered`,
  `TestBlockedOnConnectDoesNotKeepSessionRegistered`,
  `TestShutdownLeavesOnlyTheAbandonedHandler`,
  `TestShutdownFromOnDisconnectReturns`,
  `TestReconnectMetricDoesNotHoldClientClose`,
  `TestStateHandlerDoesNotHoldClientClose`,
  `TestClientCloseDoesNotWaitForDial`, `TestServerAfterResponseBounded`,
  `TestClientAfterResponseBounded`, `TestIncomingAuthorizerHasDeadline`,
  `TestAuthorizerStallIsPerStationAndFailsClosed`.
- `e2e/stats_test.go`: `TestAuthorizerDeadlineRefuses`,
  `TestClientAuthorizerDeadlineRefuses`, `TestMaxAfterResponse`,
  `TestLingeringSessionCounts`, `TestReplacedSessionLingers`,
  `TestObservationsDroppedAndAnnounced`, `TestObservationPanicLogged`,
  `TestClientDoneAfterAbandonedHandler`.
- `internal/engine`: `TestResponseReadBehindFullIncomingQueue`,
  `TestIncomingOverflowWhileAwaitingClosesConnection`,
  `TestIncomingOverflowBoundedInBytes`,
  `TestReaderWaitingForRoomReadsResponse`,
  `TestCallBehindRateLimitedSendDropped`,
  `TestOutgoingAuthorizerGoexitObserved`. `server`:
  `TestHandshakeCompletedDuringShutdown`. `client`:
  `TestClosedBeforeRedialDoesNotDial`. `e2e/settle_test.go`:
  `TestCloseDeliversQueuedObservations`,
  `TestCloseDropsObservationsPastItsBound`,
  `TestServerCloseDropsQueuedObservations`. `e2e/teardown_test.go`:
  `TestShutdownBoundsTheWaitForOnDisconnect`,
  `TestShutdownWaitsForOnDisconnect`, `TestCloseCountsRunningOnDisconnect`,
  `TestCloseFromOnDisconnectReturns`, `TestShutdownBoundsTheWaitForOnConnect`,
  `TestShutdownWaitsForOnConnect`,
  `TestPanickingOnDisconnectReleasesItsSession`;
  `TestShutdownFromOnDisconnectReturns` now expects the bounded wait and
  the count. `server`: `TestShutdownBoundsTheSessionHandlerWait`. `internal/obsq`: the queue and
  its wrappers (100 % of statements).
- The regression tests of `isolation_test.go`, `teardown_test.go` and
  `TestResponseReadBehindFullIncomingQueue` fail at v0.7.1, except
  `TestObserverBlockedForOneStationOnly` and
  `TestAuthorizerStallIsPerStationAndFailsClosed`, which pass there too:
  they show that a stall stays with its own station. Corrected in v0.9.0:
  `TestShutdownWaitsForOnDisconnect`, `TestShutdownWaitsForOnConnect` and
  `TestPanickingOnDisconnectReleasesItsSession` (`teardown_test.go`) pass
  at v0.7.1 too, and so do `TestCloseDeliversQueuedObservations`
  (`settle_test.go`), `TestObservationPanicLogged` and
  `TestClientDoneAfterAbandonedHandler` (`stats_test.go`): they guard
  behaviour v0.7.1 already had.
- Tests that read an observation right after the operation that caused it
  now wait for it (`TestReconnectStopsOnClose` compares the attempts
  reported once `Close` has returned with those at `Done`;
  `TestServerCloseTwiceAndConcurrently` checks onDisconnect and the
  lingering count once `Shutdown` has returned).
- TESTING.md lists the C1-C12 rows of otfabric/engineering's callback
  regression evidence for every callback.

### Documentation

- API.md (concurrency, decision points), API_CLIENT.md, API_SERVER.md,
  OBSERVABILITY.md (delivery), ARCHITECTURE.md, SECURITY.md, ERRORS.md
  (`ErrTimeout`: the CALL may have been executed; retries of idempotent
  requests only), LIMITATIONS.md, docs/upgrading.md.
- `server.Authenticator`: a panic or `runtime.Goexit` is recovered by the
  server and refuses (HTTP 500); the doc said it was not recovered.
- `ocpp.MessageAuthorizer`: a SEND received before the connection ended is
  still delivered after it and still decided first.

## Verification

- `make check`; `go test -race -count=3 ./...`.
- Changed-line coverage against v0.7.1: no uncovered changed statement.
- gorelease against v0.7.1: compatible additions only; v0.8.0 is a valid
  version.
- govulncheck: no vulnerabilities.

---

## v0.7.1

**Date:** 2026-12-04
**Previous release:** v0.7.0

## Summary

A patch release. The requests that wait for the server's `Authenticator`
are now also counted per source: one source holds at most an eighth of
`WithMaxStations` of them, as it already did of the TLS handshakes. With
this, [GHSA-vhgf-h95f-9v25](https://github.com/otfabric/go-ocpp/security/advisories/GHSA-vhgf-h95f-9v25)
is closed in v0.7.1. No API changes; no dependency changes; the policy pin
stays at 1.7.

## Changes

### Fixed

- At most an eighth of `WithMaxStations` (at least one) requests from one
  source wait for the `Authenticator` at a time; the next request from
  that source is refused with HTTP 503 (`ErrStationLimit`) without asking
  it, and reported to `Metrics.OnConnectFailed`. A source is an IPv4
  address, or an IPv6 /64, of the request's `RemoteAddr`, as for the TLS
  handshakes. Its unit is given back when the `Authenticator` returns,
  however it returns. Over ws:// and wss://, own listener or mounted.

### Tests

- `e2e`: `TestAuthenticatorShareOfOneSource`, over ws:// and over wss://
  through the server's own TLS listener: one source's requests past its
  share are answered 503 at once, a request from another source still
  reaches the `Authenticator`, and the source is asked again once its
  decisions returned. It fails at v0.7.0.
- `TestAuthenticatorBudget` sends each station from its own source, so
  that the budget, not one source's share, is what refuses.

### Documentation

- `WithMaxStations`; API_SERVER.md, SECURITY.md (admission budget),
  LIMITATIONS.md: behind a reverse proxy `RemoteAddr` is the proxy's, so
  the share limits the proxy as a whole; limit per client in front.
  TESTING.md.

## Verification

- `make check`.
- gorelease against v0.7.0: no API changes; v0.7.1 is a valid version.

---

## v0.7.0

**Date:** 2026-12-04
**Previous release:** v0.6.0

## Summary

A minor release for otfabric/engineering policy 1.8 (CONC-R01, CONC-R02:
application code outside internal locks). The client's state handler, its
`Metrics.OnConnect` and `OnDisconnect` and its "connected" log line no
longer run with the client's lock held: a state handler that called `Send`
or `SetReconnect`, or a metrics callback that called the client,
deadlocked the whole client, `Close` included. They are now reported after
the lock is released, in order, one call at a time. Pending
authentications, and the TLS handshakes of a server that listens itself,
are bounded in time and counted. No API changes; no dependency changes;
the policy pin stays at 1.7.

Policy 1.8 findings ([gap assessment](https://github.com/otfabric/engineering/blob/main/audit/reviews/policy-1.8/go-ocpp.md)):
closed: OCPP-1 and OCPP-6 (priority P0), OCPP-6 being
[GHSA-vhgf-h95f-9v25](https://github.com/otfabric/go-ocpp/security/advisories/GHSA-vhgf-h95f-9v25).
Still open:
OCPP-2 to OCPP-5, OCPP-7 and OCPP-8; in particular a blocking frame
observer or log handler on a connection's reader or writer (OCPP-3), and
the bounded, counted wait for a state handler that blocks on the
goroutine of `Connect` (OCPP-3, OCPP-7).

## Changes

### Breaking

No exported identifier changes. The contract of `client.WithStateHandler`
changes; [docs/upgrading.md](docs/upgrading.md) says what to check. Among
the organisation's dependants, ocppctl and ocpp-interop's go-ocpp adapter
do not set a state handler.

- The state handler, `Metrics.OnConnect` and `Metrics.OnDisconnect` of the
  client run without the client's lock, after the change they report. They
  may call the client: `Call`, `Send`, `SetReconnect`, `Connect` and
  `Close`. Before, they ran with the lock held, and every such call but
  `Call` deadlocked.
- They may run on another goroutine than the one that made the change:
  the goroutine of `Connect` or `Close` reports unless a report is already
  running, whose goroutine then reports next; the supervisor's changes (a
  lost connection, a redial) are reported from a goroutine of the library.
  Calls never overlap, and the order is the order of the changes.
- `State` and `Err` read in the state handler are the client's current
  values, which may be later than the change reported; the handler's
  arguments are the change.
- `Connect` fails at once with an error wrapping `ocpp.ErrConnectFailed`
  and `ocpp.ErrBusy` while another `Connect` reports Connecting (a
  `Connect` from the state handler, which would otherwise wait for a dial
  that waits for the handler), and while 16 changes wait for a state
  handler that does not return.
- `Close` does not wait for a state handler running on another goroutine,
  and reports `Closed` after it; `Done` does not wait for it either.
- A `runtime.Goexit` in the state handler or in `OnConnect` or
  `OnDisconnect` ends only the goroutine it runs on; the next changes are
  reported from a goroutine of the library. A `Connect` whose goroutine it
  ends while reporting Connecting is reported as failed (Disconnected, with
  an error wrapping `ocpp.ErrConnectFailed` and `ocpp.ErrHandlerPanic`).
  Before, it left the client's lock held.

### Fixed

- The server counts the requests that wait for its `Authenticator`. At
  `WithMaxStations` such requests, the next station is refused with HTTP
  503 (`ErrStationLimit`) without asking the `Authenticator`. A request
  keeps its place until the `Authenticator` returns, also by panic or
  `runtime.Goexit`.
- The `Authenticator`'s context ends at `WithHandshakeTimeout` (10 s by
  default) after it is called, also when the application runs its own
  `http.Server`; an allow returned after that refuses with HTTP 503
  (`ocpp.ErrDecisionEnded`), as an allow after the station left already
  did.
- With `WithTLS`, `ListenAndServe` and `Serve` run the TLS handshakes
  themselves, each on a goroutine of its own, before the connection
  reaches their `http.Server`: at most `WithMaxStations` at a time, of
  which one source (an IPv4 address, or an IPv6 /64) has at most an eighth
  (at least one). A connection past either is closed at once and reported
  to `Metrics.OnConnectFailed` (`ErrStationLimit`) and the log, off the
  goroutine that accepts. A handshake's context ends at
  `WithHandshakeTimeout`, `Shutdown` or `Close`, and its connection is
  closed then, also while a `tls.Config` callback ignores the context; such
  a callback keeps its place until it returns. A handshake that fails is
  reported the same way, where before only net/http logged it. Before, the
  handshakes ran inside net/http, neither counted nor closed at the
  deadline. A `Server` mounted in an `http.Server` of the application
  leaves the TLS handshake to that server, as before (now documented).

### Tests

- `e2e`: `TestAuthenticatorBudget` (C5: with the budget taken, the next
  station gets HTTP 503 at once, the `Authenticator` is not asked, and an
  admitted session is served) and `TestAuthenticatorDeadline` (C1: the
  context's deadline, and a late allow refused).
  `TestTLSHandshakeShareOfOneSource` (C1, C5: one source, IPv4 or a
  /64, past its share is closed at once and reported, while another
  source's handshake completes), `TestTLSHandshakeBudget` (C5: past the
  budget, and every refusal reported while the report blocks),
  `TestTLSHandshakeDeadlineClosesTheConnection` (C11: the deadline closes
  the connection while `GetCertificate` ignores it, and its place is held
  until it returns) and `TestShutdownEndsTLSHandshakes` (C4) fail at
  v0.6.0 (they wait without end). `server`: `TestSourceOf`,
  `TestTLSAcceptorPassesListenerErrors`, `TestTLSAcceptorClose`.
  `TestAuthenticatorNotAskedAfterShutdown`: a station that connects
  through the application's HTTP server after `Shutdown` began gets HTTP
  503 (`ocpp.ErrClosed`) without asking the `Authenticator`.
- `e2e`: `TestStateHandlerCallsTheClient` (C2, C3),
  `TestStateHandlerCallsClose` (C4), `TestStateHandlerBlocks` (C1, C11),
  `TestStateHandlerBacklogIsBounded` (C5), `TestStateHandlerGoexit` (C10),
  `TestStateHandlerClosesWhileConnecting` (C4: Close from the report of
  Connecting fails that Connect with `ErrClosed`, without a dial) and
  `TestStateHandlerSupervisorBacklog` (C5: the supervisor waits to record
  a loss while 16 changes wait, until the handler returns or Close).
  Each waits for events, never for a fixed time. At v0.6.0 the first four
  deadlock.
- `e2e` `TestClientDoneAndErr` and `TestClientDoneWhileReconnecting`
  compare `Err` in the state handler with the change's error only while
  the state is still the one reported.
- `e2e` `TestMessageAuthorizerRefuseAllSweep` waits for the server's
  `OnConnect` before it joins decisions to it, and `internal/engine`
  `TestDispatcherGoexitAndPanic` waits for the dispatcher to mark itself
  idle after its answer is written; each failed about once in 300 runs at
  v0.6.0 under load.

### Documentation

- `client.WithStateHandler`, `Client.Connect`, `Client.Close`,
  `Client.Done`, `Client.Err`, `ocpp.Metrics`; API_CLIENT.md,
  OBSERVABILITY.md, LIMITATIONS.md, ARCHITECTURE.md, TESTING.md (the
  state handler's C rows). docs/api regenerated.
- `server.Authenticator`, `WithMaxStations`, `WithHandshakeTimeout`,
  `WithTLS`, `Server.Serve`, `ErrStationLimit`; API_SERVER.md (a mounted
  `Server`'s TLS handshake is the application's), LIMITATIONS.md.
- New: docs/upgrading.md.

## Verification

- `make check` (Go 1.27.4; `make test-min` on Go 1.26.0).
- gorelease against v0.6.0: no API changes; v0.7.0 is a valid version.
  The change is behavioural (above).

---

## v0.6.0

**Date:** 2026-11-29
**Previous release:** v0.5.0

## Summary

A minor release for otfabric/engineering policy 1.7 (SEC-R02, decision
points; OBS-R02, security-relevant facts). The client and the server gain
a message authorizer, one place that decides whether each incoming CALL
or SEND may be handled and each outgoing one sent, and a decision
observer that reports every decision of it and of the server's
`Authenticator`. Application code that does not return normally, by a
panic or by `runtime.Goexit`, no longer leaves a connection or a session
half served, and observation callbacks that panic are recovered. Refused
connections are reported with typed errors, and `ConnInfo` says where a
connection came from. No dependency changes; the policy pin moves to 1.7.

## Changes

### Breaking

Who is affected was checked against the two dependants in the
organisation, ocppctl and ocpp-interop's own go-ocpp adapter (both on
v0.5.0): neither builds `ConnInfo` without field names, compares the
error texts below, or relies on a callback panicking through the library.

- `ocpp.ConnInfo` has a new field, `RemoteAddr`. A composite literal
  without field names no longer compiles; with field names it does.
- The server's `Authenticator` is recovered by the server: one that panics
  refuses the station with HTTP 500, is logged at Error with its stack and
  reported to `OnConnectFailed` with an error wrapping
  `server.ErrNotAuthenticated` and `ocpp.ErrHandlerPanic`; before, the
  panic reached the HTTP server, which closed the connection. One that
  allows after the station's request ended, or after `Shutdown` or `Close`
  began, refuses with HTTP 503 (`ocpp.ErrDecisionEnded`).
- The errors `Metrics.OnConnectFailed` gets from the server wrap typed
  sentinels, and their texts change: an authenticator refusal reads
  `ocpp: authentication refused: …` (it was `authentication: …`), and the
  others start with the sentinel's text. Test with `errors.Is`.
- A URL without a station identity (HTTP 404) is now reported to
  `OnConnectFailed`, with `server.ErrInvalidIdentity`.
- Metrics methods, frame observers and the client's state handler that
  panic are recovered and logged; before, a panic on a connection's goroutine ended the process, and one on the HTTP request's goroutine reached the HTTP server. A
  `runtime.Goexit` in a metrics method or a frame observer on a
  connection's reader, writer or pinger closes that connection as lost
  (1011, `ocpp.ErrHandlerPanic`).
- The client's `ConnInfo.SessionID` is a random identifier per connection,
  as the server's is; it was empty. The client's log entries of a
  connection carry `session_id`. An application that used an empty
  `SessionID` to tell the client's callbacks from the server's tests
  `Role` instead.
- `Metrics.OnCallHandled` is called when the answer to a CALL is decided,
  before it is queued and written, as the code did; its documentation said
  "answered".

### Added

- `ocpp.MessageAuthorizer`, `ocpp.MessageAuthorizerFunc`,
  `ocpp.MessageRequest`, and `client.WithMessageAuthorizer` and
  `server.WithMessageAuthorizer`: asked about every incoming CALL and SEND
  before its handler, and every outgoing one before it is sent, with a
  copy of the payload. A refused incoming CALL is answered with
  `SecurityError` (or the code of the `*ocpp.CallError` it returned), a
  refused SEND is dropped, a refused outgoing message is not sent and its
  `Call` or `Send` returns `ocpp.ErrNotAuthorized`. One that panics or
  calls `runtime.Goexit` refuses; one that allows after the connection
  ended refuses. A nil authorizer makes `New` fail.
- `ocpp.Decision`, `ocpp.DecisionObserver`, `ocpp.DecisionOutcome`
  (`DecisionAllowed`, `DecisionRefused`, `DecisionFailed`,
  `DecisionEnded`), and `client.WithDecisionObserver` and
  `server.WithDecisionObserver`: every decision of the message authorizer
  and of the server's `Authenticator`, with its outcome, error, duration
  and the connection's `SessionID` and the message ID.
- `ocpp.ErrNotAuthorized`, `ocpp.ErrDecisionEnded`.
- `server.ErrInvalidIdentity`, `server.ErrOriginRefused`,
  `server.ErrNotAuthenticated`, `server.ErrAlreadyConnected`,
  `server.ErrStationLimit`: what a refused connection's error wraps.
- `ocpp.ConnInfo.RemoteAddr`: the network address of the station's
  request on the server, also for a refused connection.
- `server.New` refuses a nil `AuthenticatorFunc`.
- `client.New` and `server.New` log at Warn when the dispatcher for OCPP
  2.1 does not implement `ocpp.SendDispatcher` (a wrapper that does not
  forward `DispatchSend`), whose SENDs would otherwise be dropped without
  a word at start.

### Fixed

- A server `WithSessionHandler` onConnect that called `runtime.Goexit`, or
  a metrics `OnConnect` that panicked, left the session registered after
  its connection ended; the session is now removed and its end reported.
- A handler, handler interceptor or SEND handler that called
  `runtime.Goexit` left the connection without a dispatcher: its CALL was
  not answered and later messages were not handled. The CALL is now
  answered with `InternalError` and a new dispatcher goroutine goes on.
- A function registered with `ocpp.AfterResponse` that called
  `runtime.Goexit` stopped the functions after it; they now run.
- A CALL that a function registered with `ocpp.AfterResponse` sent could
  in rare timing be written before the response of the CALL that
  registered it; the writer now sends queued results first.
- The documented order of the server's handshake checks: the Origin check
  runs before the authenticator, as the code did.
- The `OnConnectFailed` documentation said `info.Version` is zero; on the
  server it is the version chosen from the station's offer.

### Tests

- `internal/engine`: `TestAuthorizerRefusesIncomingCall`,
  `TestAuthorizerRefusesIncomingSend`, `TestAuthorizerRequestIsACopy`,
  `TestDispatcherGoexitAndPanic` (authorizer, handler, interceptor and SEND
  handler; the next CALL is answered), `TestAuthorizerLateDecision`,
  `TestAuthorizerPendingDuringDrain`, `TestAuthorizerOutgoing`,
  `TestAuthorizerNotAskedForLibraryAnswers`, `TestIOGoroutineGoexit`,
  `TestAfterResponseGoexit`, and `TestRequestPathAllocationBudgetUnset`
  (allocations of the request path with nothing configured, held to the
  counts of v0.5.0).
- `ocpp`: `TestDecisionOutcomeString`, `TestMessageAuthorizerFunc`.
- `internal/hooks`: `TestRecovered`, `TestUnsetIsNotWrapped`,
  `TestCheckSendDispatcher`.
- `e2e`: `TestAuthenticatorDoesNotReturnNormally`,
  `TestAuthenticatorLateDecision`, `TestSessionHandlerGoexit`,
  `TestObservationsThatPanic`, `TestRefusalReasons`,
  `TestNilDecisionPoints`, `TestMessageAuthorizerRefuseAllSweep` (every
  version, both roles, both directions, every action, the 2.1 SENDs and
  an unknown action: no handler runs, every CALL gets `SecurityError`,
  every decision is reported with the connection's `SessionID`), and
  `TestClientSessionIDPerConnection`.

### Documentation

- Decision points (kinds, where they run, what they hold, context, late
  decisions, what they grant, how to end a grant): SECURITY.md, API.md,
  API_SERVER.md, API_CLIENT.md, LIMITATIONS.md, ARCHITECTURE.md.
- Security-relevant facts (stage and key per fact, delivery, the cost when
  unset): OBSERVABILITY.md. Errors and refusals: ERRORS.md. What is
  recovered, by where it runs: API.md. docs/api regenerated.
- The policy pin moves to otfabric/engineering 1.7 (`.otfabric/policy.yaml`,
  docs.yml, AGENTS.md).

## Verification

- `make check` (Go 1.27.4; `make test-min` on Go 1.26.0): lint, vet,
  govulncheck, race tests, coverage (98.2 % total, every package at least
  90 %), cross builds, examples, docsync. Every changed line outside tests
  is covered.
- `make e2e`; `make chaos` (30 s); `make soak SOAKTIME=2m` (chaos for
  2 minutes, then the parallel and exhaustion tests 20 times); `make fuzz`
  (every target 30 s): all pass.
- gorelease against v0.5.0: compatible changes only (23 additions in `ocpp`, `client` and `server`), "v0.6.0 is a valid semantic version for this release". The breaking changes above are behaviour and error texts, plus the unkeyed-literal case of a new struct field, which API diffing counts as compatible.
- The allocation budget of the unset request path is the count of v0.5.0
  on Go 1.26.0 and 1.27.4 (CALL 10 and 12, SEND 3).
- ocppctl and ocpp-interop's `own/go-ocpp` adapter build, vet and pass
  their tests against this release.

---

## v0.5.0

**Date:** 2026-11-16
**Previous release:** v0.4.1

## Summary

A minor release with additions to the API. `client.Client` gains `Done`
and `Err`, as `server.Session` has them: an application can wait for the
end of a client and read why it is not connected without a state handler.
`server.Secret` writes `[redacted]` through `encoding/json`,
`encoding.TextMarshaler` and `log/slog`, as it does through `fmt`. No
dependency changes.

## Changes

### Breaking

- `server.Secret` marshals and logs as `[redacted]`: `json.Marshal` and
  `xml.Marshal` of a `Secret`, or of a struct that holds one such as
  `server.ConnectRequest`, write `"[redacted]"` for it, and so do the text
  and JSON handlers of `log/slog`, as `fmt` already did. Who notices: an
  application that encodes a `ConnectRequest` or a `Secret` and uses the
  password from that output, for example a JSON copy of the request handed
  to another process. To keep the value, convert it where it is needed:
  `string(r.Password)`, in a field of type `string` of the application's
  own struct. Decoding into a `Secret` is unchanged.

### Added

- `client.Client.Done()`: a channel that is closed when the client has
  ended, once `Close` or `Shutdown` has closed it and the connection's
  reader, writer, pinger and dispatcher and the redialling supervisor have
  returned; for a `Close` from a handler, once that handler has returned.
  A lost connection does not close it: the client can connect again.
- `client.Client.Err()`: the error of the last state change, as the state
  handler is given it: nil before the first `Connect` and while connecting
  or connected; while disconnected, an error wrapping
  `ocpp.ErrConnectionLost` (with an `*ocpp.CloseError` when the CSMS sent
  a close frame) or the error of the failed `Connect`, wrapping
  `ocpp.ErrConnectFailed`; `ocpp.ErrClosed` once closed. It does not take
  the client's lock, so the state handler may call it.
- `server.Secret.MarshalJSON`, `MarshalText` and `LogValue`, each giving
  `[redacted]`.

### Documentation

- `Done` and `Err` of the client: API_CLIENT.md, ERRORS.md,
  OBSERVABILITY.md, and TESTING.md (the lifecycle contract matrix).
- What `server.Secret` writes, and how to get its value: API_SERVER.md,
  SECURITY.md, ARCHITECTURE.md, examples/security-profiles.

## Verification

- `make check` (Go 1.27.4): lint, vet, govulncheck, race tests, coverage,
  docsync.
- New tests: `server` `TestSecretIsRedacted` (`fmt`, `encoding/json`,
  `encoding/xml`, `MarshalText`, both `slog` handlers; the value, a
  pointer, a `ConnectRequest`, a group; decoding unchanged); `e2e`
  `TestClientDoneAndErr` and `TestClientDoneWhileReconnecting` (`Done`
  stays open across a lost connection, a failed `Connect` and a reconnect;
  `Err` in every state, also read from the state handler). `Done` and `Err`
  are also checked by `TestClientCloseTwiceAndConcurrently`,
  `TestClientCloseBeforeConnect`, `TestClientCloseFromHandler` (`Done` is
  closed only after the handler that called `Close` has returned) and
  `TestClientShutdown`.
- ocppctl builds and passes its tests against this release.

---

## v0.4.1

**Date:** 2026-11-15
**Previous release:** v0.4.0

## Summary

A patch release without API changes. Text is checked before it is decoded,
so that the strings a handler receives are the text that was sent.
Application code that runs on a connection's goroutines is recovered where
the engine calls it. A ping is not counted while the connection's own
reader waits, `OnCallDone` reports what `Call` returns, and the rate of
`WithIncomingRateLimit` is checked. The tests gain the lifecycle contract
matrix, ownership tests, one goroutine check that compares stacks, and a
nightly run on a 32-bit architecture.

## Changes

### Changed

- A WebSocket text message that is not valid UTF-8 closes the connection
  with status 1007 (RFC 6455 §8.1). A frame that holds the `\u` escape of
  a surrogate without its pair (or, for a caller of `ocppj.Decode`, bytes
  that are not UTF-8) is a malformed frame: a CALL is answered with
  `RpcFrameworkError` (`FormationViolation` in 1.6) under its message ID
  when that is readable, other frames are dropped as ERRORS.md lists, and
  each counts for `WithMaxBadMessages`. `ValidateRequest`,
  `ValidateResponse` and the dispatchers of the version packages refuse
  such a payload with `FormatViolation` (`FormationViolation` in 1.6).
  `encoding/json` decodes that text to U+FFFD; go-ocpp does not hand it on.
  The literal character U+FFFD and its own escape are text like any other.
- A handler interceptor (`WithHandlerInterceptor`) that does not return
  normally is recovered like a handler: it is logged with its stack,
  reported to `Metrics.OnCallHandled` as `ErrHandlerPanic`, the CALL is
  answered with `InternalError`, and the connection goes on. A function
  registered with `ocpp.AfterResponse` that does not return normally is
  recovered and logged with its stack, and the functions registered after
  it run.
- With `WithPingInterval`, a ping is not counted as lost while the
  connection's reader waits for room in its incoming queue (16 CALLs and
  SENDs behind a slow handler or `WithIncomingRateLimit`), when no pong can
  be read; the next ping goes out an interval later.
- `Metrics.OnCallDone` is called once for every CALL handed to a connection,
  with the error `Call` returns: after the response has been decoded and
  validated, as OBSERVABILITY.md describes it, and also for a CALL that
  ends before it has the outgoing slot (`ErrBusy`, the caller's context, a
  connection that has ended). A `Call` whose context ends after its CALL
  was written is reported when it returns, with the context's error.
- The error of a response timeout matches `context.DeadlineExceeded` as
  well as `ocpp.ErrTimeout`; its text ends with ": context deadline
  exceeded". The error of a `Call` that ends with its caller's own deadline
  is unchanged.
- `client.New` and `server.New` return `ErrInvalidOption` for a
  `WithIncomingRateLimit` rate that is not a finite number. The wait for
  the next message is bounded for every rate: it is taken in steps of at
  most an hour.

### Documentation

- What `Close` and `Done` wait for is stated for `Client`, `Server` and
  `Session`: the connection's reader, writer, pinger and dispatcher (and
  the client's supervisor), not the functions registered with
  `ocpp.AfterResponse`. `Close` is safe to call more than once and from
  multiple goroutines.
- Every callback type says on which goroutine it runs and what happens
  when it does not return normally (handlers, interceptors,
  `AfterResponse`, the frame observer, metrics, the client's state handler,
  the session handler, the authenticator).
- Who owns a slice that crosses the API: a request is borrowed until `Call`
  returns, a dispatcher owns its payload, a `Frame` of `ocppj.Decode` owns
  its memory, a message belongs to whoever holds it.
- Corrected: TLS verification is what the application's `tls.Config` says
  (SECURITY.md, API_CLIENT.md); OCPP 2.1 is tested against six independent
  implementations (README.md); a station that offers no supported
  subprotocol gets a completed handshake and a close with 1008
  (ARCHITECTURE.md).
- Recorded: `server.CertificateAuth` comparing the certificate's
  CommonName with the station identity is an implementation choice
  (ARCHITECTURE.md, the function's comment); responses that match no CALL
  are not counted by `WithMaxBadMessages`, functions registered with
  `AfterResponse` are not waited for, and pings say nothing while the
  incoming queue is full (LIMITATIONS.md).

### Tests and CI

- TESTING.md has the lifecycle contract matrix (L1 to L16) for `Client`,
  `Server`, `Session`, the engine and the transport, with the tests of
  each row and the reason where a row does not apply.
- New contract tests: `Close` twice and from several goroutines on every
  type, `Close` from a handler of a client and of a session, a response on
  another connection with the same message ID.
- One goroutine check for all tests, `internal/leakcheck`, which compares
  stacks and names the goroutine; `internal/transport` uses it too. The
  fixed sleeps of the engine tests and of one transport test are waits for
  events.
- `make fuzz-check` compares the fuzz target lists of the Makefile and of
  `hardening.yml` with `go test -list '^Fuzz'`; `make coverpkg-check`
  compares `coverpkg` in `ci.yml` with `COVER_PKGS`, which now are the
  same 14 packages (98.2 %). Both run in `make check` and in CI. A tenth
  fuzz target, `FuzzWellFormed`.
- The Hardening workflow runs every test as `GOARCH=386` each night.
- The Release workflow builds, vets and tests ocppctl against the release
  candidate (`consumers`).

## Verification

- `make check` (Go 1.27.4): lint, vet, govulncheck, race tests, coverage,
  docsync.
- Every test as linux/386.
- Regression tests: `ocppj` (`TestDecodeTextNotWellFormed`,
  `TestDecodeTextWellFormed`), `internal/jsontext`, `internal/wire`
  (`TestDecodeTextNotWellFormed`), the version packages
  (`TestTextNotWellFormed`), `internal/transport` (`TestTextNotUTF8`),
  `internal/engine` (`TestTextNotWellFormedIsMalformed`,
  `TestAfterResponseFunctionThatDoesNotReturnNormally`,
  `TestHandlerInterceptorThatDoesNotReturnNormally`,
  `TestPingWhileReaderWaitsForRoom`, `TestOnCallDoneAfterDecoding`,
  `TestOnCallDoneWithoutTheSlot`, `TestOnCallDoneOncePerCall`,
  `TestTimeoutAndLateResponse`, `TestLimiterDelay`, `TestLimiterLowRates`),
  `client` and `server` (`TestIncomingRateOption`), `e2e`
  (`TestTextNotUTF8ClosesSession`, `TestTextNotUTF8ClosesClient`,
  `TestSurrogateEscapeWithoutPair`, `TestPingWhileIncomingQueueIsFull`).
- ocppctl builds and passes its tests against this release.

---

## v0.4.0

**Date:** 2026-11-14
**Previous release:** v0.3.3

## Summary

Tighter bounds on connections and payloads: every WebSocket closing
handshake ends within 10 s, a station that keeps sending SENDs no longer
holds a drain, null array elements and repeated property names are refused
as the schemas require, and a CALL that was never written is no longer
sent late. No API changes; a minor release because some behaviour changes.

## Changes

### Fixed

- WebSocket closing handshakes (`Close`, `Shutdown`, the close after a
  binary message or after a refused subprotocol, on the server and the
  client) end within 10 s, after which the connection is closed, whatever
  the peer sends meanwhile. Sessions are unregistered and `Shutdown`
  completes in that time. On the client this needs an `*http.Transport`
  (the default; LIMITATIONS.md).
- A 2.1 station that keeps sending SENDs no longer keeps
  `Server.Shutdown` or `Session.Shutdown` from ending: SENDs received
  while draining are still delivered, but do not count as in flight.
- A `null` element in an array of integers or strings is refused with
  `TypeConstraintViolation` at `field[i]`, as the schema requires, instead
  of reaching the handler (or the caller, in a response) as `0` or `""`.
- A CALL whose `Call` timed out or whose context ended before it was
  written is no longer sent; its slot is free at once.
- A frame whose message type is not an integer and whose message ID is
  longer than 36 characters is answered with `RpcFrameworkError` and ID
  `"-1"` on 2.x (ERRORS.md), instead of no answer.
- `ocppcert.Hash` reports trailing data after the issuer's public key with
  its own message.

### Changed

- An object that names a property twice is refused with `FormatViolation`
  (`FormationViolation` in 1.6) instead of being merged.
- DataTransfer `data`, which the 2.x schemas leave untyped, accepts `null`.
- A CALLRESULTERROR (2.1) for a response that does not decode carries
  `TypeConstraintViolation` (`FormatViolation` for invalid JSON) and a fixed
  description; the decoder's text is only logged.
- Refusals made by the WebSocket upgrade itself (a foreign Origin, a
  malformed upgrade request) are answered with `Connection: close`, and
  the Origin check runs before the authenticator.
- `client.WithHeader` headers are not sent after a handshake redirect to
  another host that is not a subdomain, as for Authorization.
- Decoding a frame with more elements than any message type has no longer
  allocates for each element.
- CI: the soak duration input of the Hardening workflow is passed through
  the environment; Spec check does not persist the checkout credentials.

## Verification

- `make check` (Go 1.27.4): lint, vet, race tests, coverage.
- Regression tests: `internal/transport/close_test.go`,
  `e2e` (`TestStalledClosingHandshake`, `TestClientStalledClosingHandshake`,
  `TestShutdownWhileStationKeepsSending`, `TestRefusedConnectionNotKeptIdle`),
  `internal/engine` (`TestDrainNotHeldBySends`, `TestUnsentCallNotWritten`,
  `TestCallResultErrorSyntax`, `TestLongIDWithBadTypeAnswered`), `ocppj`
  (`TestDecodeManyElementsAllocations`), the version packages
  (`TestNullArrayElement`, `TestDuplicateKey`, `TestDataTransferNull`),
  `client/redirect_test.go`.

---

## v0.3.3

**Date:** 2026-11-07
**Previous release:** v0.3.2

## Summary

Interop qualified against otfabric/ocpp-interop v0.10.0, which adds two
references: hupe1980/ocpp-kit 0.3.0 (Rust) and seanlee0923/ocpp v0.3.0
(Go). SEND and CALLRESULTERROR now pass against a second independent
implementation in both directions, and compression with go-ocpp as the CSMS
against a second independent station. No library code changes.

## Changes

### Changed

- Interop pinned to the ocpp-interop v0.10.0 reference images by digest,
  `ocppkit` and `seanlee` added (`interop/harness.go`, the Makefile,
  `.github/workflows/interop.yml`, with the `ocppkit_image` and
  `seanlee_image` workflow inputs).
- The interop suite reads the security profiles of each role (contract
  0.7): a reference station that always authenticates (ocppkit) is
  admitted by go-ocpp's CSMS with HTTP Basic authentication and the
  fixture's password, and the Basic authentication and TLS tests check the
  profiles of the role they test.
- INTEROPERABILITY.md, FEATURES.md, LIMITATIONS.md, README and
  `docs/compatibility` describe the new run. The two "not covered" items
  above are closed; a reference Local Controller now exists (ocpp-kit's,
  contract 0.8).

## Verification

- `make test-interop` against the v0.10.0 images (linux/arm64): 2872
  scenarios pass, 0 fail, 217 skipped with their reasons (v0.7.0: 1918 /
  179). Against ocpp-kit: 534 pass, 2 skipped (NotifyWebPaymentStarted,
  hupe1980/ocpp-kit#1); against seanlee0923/ocpp: 420 pass, 36 skipped
  (the 1.6 Security Whitepaper messages it does not have, SEND,
  CALLRESULTERROR, compression).

---

## v0.3.2

**Date:** 2026-11-06
**Previous release:** v0.3.1

## Summary

OCPP 2.1 SEND and CALLRESULTERROR are tested against an independent
implementation for the first time: interop is qualified against
otfabric/ocpp-interop v0.7.0 (contract 0.6), which adds cB-Sigma/ocpp
v0.2.0 as a reference. No library code changes.

## Changes

### Changed

- Interop pinned to the ocpp-interop v0.7.0 reference images by digest,
  `cbsigma` among them (`interop/harness.go`, the Makefile,
  `.github/workflows/interop.yml`).
- SEND: go-ocpp's SEND to a reference that declares `send` is checked
  against the reference's `send-received` event, and a reference's SEND
  (contract 0.6) against what go-ocpp received; the test dispatcher takes
  SENDs (`ocpp.SendDispatcher`).
- New `TestStationCallResultError` and `TestReferenceStationCallResultError`:
  CALLRESULTERROR in both directions, go-ocpp as station and as CSMS.
- INTEROPERABILITY.md, FEATURES.md, LIMITATIONS.md, README and
  `docs/compatibility` describe the new run. They no longer say that no
  independent implementation has SEND or CALLRESULTERROR, or a Local
  Controller: cB-Sigma/ocpp has the first two, hupe1980/ocpp-kit v0.3.0 all
  three (not yet a reference).

## Verification

- `make test-interop` against the v0.7.0 images (linux/arm64): 1918
  scenarios pass, 0 fail, 179 skipped with their reasons (v0.6.2: 1468 /
  153). Against cB-Sigma: 450 pass, 6 skipped (compression). SEND
  (`notifyPeriodicEventStream`) and CALLRESULTERROR pass in both directions;
  all 91 OCPP 2.1 actions are exchanged with an independent stack.

---

## v0.3.1

**Date:** 2026-11-06
**Previous release:** v0.3.0

## Summary

Interop qualified against otfabric/ocpp-interop v0.6.2: CitrineOS core
v2.1.0, EVerest libocpp of everest-core 2026.02.2 and new base images. No
library code changes.

## Changes

### Changed

- Interop pinned to the ocpp-interop v0.6.2 reference images by digest
  (`interop/harness.go`, the Makefile, `.github/workflows/interop.yml`).
- CitrineOS v2.1.0 gives its TLS server a certificate of its own, so the
  known issue of TLS by IP address (profiles 2 and 3, `tls-profile2-csms`,
  `tls-profile3-csms`) is gone: those six scenarios run and pass. It also
  answers the 1.6 SecurityEventNotification, which v2.0.1 answered
  `NotImplemented`.
- INTEROPERABILITY.md, FEATURES.md, README and `docs/compatibility`
  (`make compat`) describe the new run.

## Verification

- `make test-interop` against the v0.6.2 images (linux/arm64): 1468
  scenarios pass, 0 fail, 153 skipped with their reasons (v0.5.3: 1458 /
  163); by version 1.6J 399 / 34, 2.0.1 634 / 32, 2.1 434 / 86.

---

## v0.3.0

**Date:** 2026-11-06
**Previous release:** v0.2.0

## Summary

An application can now see whether a connection's WebSocket handshake
negotiated compression (RFC 7692 permessage-deflate). Additive: no existing
behaviour changes.

## Changes

### Added

- `ocpp.ConnInfo.Compression`: true when the handshake negotiated
  permessage-deflate, in every callback that gets the connection's
  `ConnInfo` (metrics, frame observer, interceptors). At the client, it is
  true when `WithCompression` offered it and the CSMS accepted it; at the
  server, when the station offered it (the server accepts it whenever it is
  offered). False before the handshake completes (`OnConnectFailed`,
  `OnReconnectAttempt`). It is read from the `Sec-WebSocket-Extensions`
  header of the handshake's answer.
- `server.Session.Compression()`: the same for a station's session.

## Verification

- `TestConnInfoCompression` (e2e): OCPP 1.6, 2.0.1 and 2.1, with and without
  `WithCompression`, at both ends, in `OnConnect`, `OnDisconnect`, the frame
  observer and `Session.Compression`. `TestCompressionReported` and
  `TestDeflate` (transport): every combination of offered and accepted, and
  the header parsing.
- Interop (`-tags=interop`, the pinned ocpp-interop v0.5.3 images):
  `TestStationCompression` checks `ConnInfo.Compression` against each
  reference CSMS that accepts compression (The Mobility House and CitrineOS,
  OCPP 1.6, 2.0.1 and 2.1), `TestReferenceStationCompression`
  `Session.Compression` against each reference station that offers it (The
  Mobility House, 1.6, 2.0.1 and 2.1). 9 passed, 0 failed.

---

## v0.2.0

**Date:** 2026-11-05
**Previous release:** v0.1.5

## Summary

SAST clean (gosec 13 -> 0 at severity and confidence low, nothing waived),
and 14 defects fixed, 13 of them found by new hostile-peer tests: a hostile station
against the server, a hostile CSMS against the client. The most serious: a
`wss://` client followed a redirect to `ws://`, sending its Basic
credentials in clear text, and refused handshakes could hold any number of
idle server connections.

**Upgrade notes:**

- `Client.Connect` while another `Connect`, or a redial of `WithReconnect`,
  is in progress now waits for that attempt (until its own ctx ends) and
  returns its outcome. It returned nil at once before, with the client still
  connecting.
- The client refuses an HTTP redirect from `wss://` to `ws://` during the
  handshake: `Connect` fails with a `*HandshakeError` carrying the 3xx.
  `WithHTTPClient`'s client is used through a copy; the application's own
  is not changed.
- `client.New` refuses a Basic user name that contains `:` (RFC 7617 §2),
  and `ocppcert.Hash` a certificate with a nil or negative serial number.
- A 101 whose upgrade headers are broken is no longer reported as a
  `*HandshakeError{StatusCode: 101}`.

## Changes

### Fixed

- **Client: a `wss://` to `ws://` redirect went to clear text.** With
  `WithTLS`, `WithHTTPClient` or the default HTTP client, a TLS server that
  answered 301/302/307/308 with a `ws://` or `http://` location moved the
  station onto a clear-text connection without `WithInsecureTransport`, and
  Go's HTTP client sent the `Authorization` header there (it keeps it on a
  redirect to the same host, also on another port).
- **Server: refused connections stayed open.** A handshake the server
  refused (unknown station, wrong credentials, bad path or identity, limits)
  left its HTTP connection open as an idle keep-alive connection, without
  a timeout on the server's own listener: one refused request per
  connection could hold any number of file descriptors, past
  `WithMaxStations`. Refusals now carry `Connection: close`, and `Serve`
  sets `IdleTimeout` to the handshake timeout.
- **Engine: a malformed CALL during a drain was answered.** While a session
  drains, a malformed CALL is now dropped like a valid one that has not
  started: a peer that sent them without reading the CALLERRORs kept a frame
  unwritten, so `Shutdown` never saw the session idle and waited for its
  ctx or the write timeout.
- **Server: a panic in onConnect left the session registered.** A panic
  in the onConnect function of `WithSessionHandler` unwound `ServeHTTP`
  (net/http recovers it) while the session went on; once it ended it stayed
  in `Stations`, onDisconnect was not called, and with `RejectNew` the
  station could not connect again. The panic is now logged at Error with
  its stack, like a handler's, and the session goes on.
- **Integral numbers decided on the float64.** The draft-06 integer rule
  accepted numbers that are not integers but round to one in a float64
  (`0.99999999999999999999`, `1e-400`, `9007199254740992.5`), and rewrote
  `9007199254740993.0` as `9007199254740992`. Integrality is now decided on
  the decimal text.
- **Client: a broken 101 held Connect past the handshake timeout.** A CSMS
  that answered the handshake with a 101 whose upgrade headers are broken
  (a subprotocol not offered, say) and kept the connection open held
  `Connect` about 3 s past `WithHandshakeTimeout`, and `Close` could not
  shorten it: coder/websocket reads the start of such a response under a
  timer of its own. The handshake's connection is now closed when its
  context ends, for every HTTP client whose transport is an
  `*http.Transport`.
- **Client: Close did not end a Connect stalled in the handshake.** Only a
  redial was cancelled by `Close`; a first `Connect` waited for the whole
  handshake timeout before returning `ErrClosed`.
- **Client: Connect returned while another attempt was still running** (see
  the upgrade notes); a caller waiting on a failing attempt never saw its
  error.
- **Client: a state handler that read the client deadlocked.** The handler
  runs while the client's lock is held; `State` and `Version` now read
  without it, so the handler may call them (it still must not call `Close`,
  `Connect` or `Call`).
- **Client: `SetReconnect(nil)` during a redial panicked** (nil dereference
  in the back-off). The running redial finishes with the settings it had, as
  documented.
- **Client: `Reconnect{RandomRange: math.MaxInt64}` panicked**, and a
  `WaitMinimum` plus `RandomRange` past `math.MaxInt64` wrapped to a
  negative delay, reconnecting at once in a tight loop. Both saturate.
- **Client: a broken 101 was reported as `HandshakeError{101}`**, although
  the CSMS refused nothing.
- **Client: a Basic user name with `:` was accepted**; the CSMS would split
  it at the colon.
- **ocppcert: `Hash` returned serial `"<nil>"` or `"-5"`** for a nil or
  negative serial (RFC 5280 §4.1.2.2).

### Changed

- SAST: the reconnect supervisor derives its dial contexts from
  `context.WithoutCancel` of `Connect`'s context, so its values (trace IDs)
  reach the redials; reconnect jitter comes from `crypto/rand`, so stations
  sharing a `math/rand` seed do not reconnect in lockstep;
  `internal/specsync` hashes `schemas/` inside an `os.Root`, and the
  generators write files 0600 and directories 0750.
- `go fix ./...` for Go 1.26 (already the floor).
- Interop pinned to otfabric/ocpp-interop v0.5.3 (contract 0.5, the same
  upstreams as v0.4.1); shared workflows v3.3.1.

### Added

- LIMITATIONS.md "Bounds left to the application": peer-chosen metric and
  span labels (incoming actions, identities of refused connections),
  closing connections not counted by `WithMaxStations`, and no length bound
  on a 1.6 identity; OBSERVABILITY.md says which labels the peer chooses.
- `e2e/hostile_server_test.go` and `e2e/hostile_client_test.go`: raw
  WebSocket peers that abuse the handshake, redirects, framing, control
  frames, results, floods, Close in every state and reconnect races, with
  goroutine-leak checks. Unit tests for each fix
  (`client/connect_test.go` with `testing/synctest`,
  `internal/engine/hostile_test.go`, `internal/transport/dial_test.go`).
- Fuzz targets `internal/wire:FuzzIntegralNumbers` (checked against exact
  `big.Rat` arithmetic), `client:FuzzNew` and `ocppcert:FuzzHash`, in
  `make fuzz` and the nightly Hardening workflow.

## Verification

- Every fix has a test that failed before it.
- `make check` (coverage 98.2 %, every changed line covered); Linux
  `-race` and `GOARCH=386` in `golang:1.26`; the hostile tests 4 copies in
  parallel at `-race -count=4 -cpu 1,8`.
- SAST (engineering `make sast`, low/low): PASS, 0 findings.
- Interop against the ocpp-interop v0.5.3 images (linux/arm64): **1458
  pass, 0 fail, 163 skipped**, the same counts as against v0.4.1.

---

## v0.1.5

**Date:** 2026-10-31
**Previous release:** v0.1.4

### Changed

- Policy 1.2: build output in `bin/` and `release/`, a per-package coverage floor, and more tests and CI. No change in behaviour.

---

## v0.1.4

**Date:** 2026-10-19
**Previous release:** v0.1.3

## Summary

A handler's CALLERROR details reach the peer, and every behaviour that
differs between OCPP versions is now tested end to end in every version.

**Upgrade notes:** none.

## Changes

### Fixed

- **A handler's CALLERROR details were dropped.** A handler that answered
  with an `*ocpp.CallError` carrying `Details` sent a CALLERROR with `{}`:
  the engine passed on its code and description only. The details are now
  sent when they are a JSON object and the code is one the version defines
  (otherwise the error is answered as `InternalError`, without its text or
  details, as before). Found by the new per-version e2e suite.

### Added

- **`TestProtocolPerVersion`** (e2e), for 1.6J, 2.0.1 and 2.1 each, over real
  WebSocket connections with go-ocpp on both ends and against raw WebSocket
  peers: CALLERROR propagation with code, description and details in both
  directions; a code the version does not define, a handler error and a
  handler panic answered with `InternalError` (the connection goes on);
  NotImplemented for an unknown action and NotSupported for an action of the
  other role; the validation code of each version for a missing field
  (Occurence/Occurrence), an unknown property (Formation/Format), a wrong
  type and a value out of its constraints; a malformed CALL answered with
  the version's RPC code, an unreadable frame answered with ID `-1` in 2.x
  and dropped in 1.6, an unknown message type, a response to no CALL and a
  SEND dropped or delivered without an answer; an invalid response returned
  as a `*ValidationError` wrapped in `ErrProtocol`, and answered with a
  CALLRESULTERROR in 2.1 only; a response timeout followed by a late
  response, which is dropped; the 2.x identity rule. `Client.Role` and
  `Session.Role`.
- **`TestCustomAuthenticator`** (e2e, every version): an `Authenticator`
  sees the `ConnectRequest` (identity, Basic credentials, the request), and a
  `StatusError` refuses with its HTTP status (403, 503), any other error and
  an invalid status with 401; the password does not print.
- **`TestSetReconnect`** (e2e): `SetReconnect` changes the back-off of a
  running client, rejects a back-off without `WaitMinimum`, and nil stops
  the reconnection after the next loss.

## Verification

- The three new tests pass 3 times in a row under `-race`; the details fix is
  caught by `TestProtocolPerVersion` on v0.1.3.
- `make check`.

---

## v0.1.3

**Date:** 2026-10-19
**Previous release:** v0.1.2

## Summary

A SEND received just before the peer closes the connection is always
delivered, and three examples no longer race the server's registration of a
session. Found by the release run of v0.1.2.

**Upgrade notes:** none. A SEND handler that runs after the endpoint has ended
gets a context that is not cancelled.

## Changes

### Fixed

- **A SEND received just before the peer closed could be dropped.** When the
  close frame was read before the dispatcher had taken the SEND off its queue,
  the dispatcher chose at random between the SEND and the end of the
  endpoint, and could end without handling it. SENDs received before the end
  are now always delivered, with a context that is not cancelled when the
  endpoint has already ended, and also while draining. CALLs that have not
  started are still dropped, since they can no longer be answered. v0.1.2's
  `TestClientShutdownWritesQueuedSend` failed once on a release runner for
  this reason: the station had written the SEND, the server dropped it.
- **Three examples could fail on a loaded machine** (vendor-extensions,
  device-model, smart-charging): they looked the session up with
  `Server.Station` right after the station's `Connect` returned, a moment
  before the server registers it. They now take it from the session handler,
  and `Server.Station` documents when a session is registered.

### Changed

- **Interop pinned to otfabric/ocpp-interop v0.4.1.** Its EVerest adapter
  declares every action libocpp exchanges, which turns 32 skipped scenarios
  into passes; the other adapters are unchanged.
- **A CALL is not dispatched once the endpoint has ended**, also when the
  dispatcher takes it off the queue before it sees the end: its answer could
  not be sent. Before, it depended on the order of a `select`.
- The in-memory test pipe (`internal/transport`) delivers the messages written
  before a close first, as a WebSocket does, so that tests over it see what a
  real connection would.

## Verification

- `TestSendBeforeCloseIsDelivered` (engine, 200 rounds a run) fails on v0.1.2
  in every run and passes 2000 rounds under `-race`.
- The drain tests of v0.1.2 (100 rounds each) 30 times under `-race`, twice in
  parallel: 6000 rounds a test, no failure.
- New engine tests for each delivery path: a SEND while draining
  (`TestDrainDeliversSends`), SENDs and a CALL queued behind a running
  handler when the peer closes (`TestQueuedSendsDeliveredAfterTheEnd`, 50
  rounds), a SEND waiting for the incoming rate limit
  (`TestSendWaitingForRateLimitDelivered`). Every new line is covered.
- Interop against the v0.4.1 images (linux/arm64): **1458 pass, 0 fail, 163
  skipped** with reasons (1.6J 393/40, 2.0.1 632/34, 2.1 432/88; v0.4.0:
  1426/195).
- `make check`.

---

## v0.1.2

**Date:** 2026-10-19
**Previous release:** v0.1.1

## Summary

Two fixes found while building ocppctl on go-ocpp: a graceful shutdown no
longer loses a frame that is being written, and integers follow the JSON
Schema draft of each OCA schema, so `20000.0` is an integer in OCPP 1.6
Security, 2.0.1 and 2.1 messages (EVerest libocpp writes integers so).
Interop moves to ocpp-interop v0.4.0, with CitrineOS as a fifth reference
and the second independent OCPP 2.1 CSMS.

**Upgrade notes:** `Server.Shutdown` now drains the sessions before it
closes them: CALLs and SENDs to stations made after it starts fail with
`ErrClosed`, and it waits (bounded by its context) for what is in flight;
use `Close` to close at once. One addition to the API: `Session.Shutdown`.

## Changes

### Fixed

- **A frame being written was lost on `Client.Shutdown`.** The endpoint
  counted itself idle once its writer had taken a frame off the queue, before
  the write completed, and did not count queued answers at all; `Close` then
  cancelled the write. A SEND queued just before `Shutdown`, or the answer of
  a handler followed by a `Shutdown` from `ocpp.AfterResponse` (a station
  that accepts a Reset and restarts), could be lost. The endpoint now counts
  every frame until it is written, and every incoming CALL until its answer
  is queued. `Shutdown` drains: new outgoing CALLs and SENDs fail with
  `ErrClosed`, incoming CALLs that have not started are no longer
  dispatched, and it waits until what is in flight is done, so it also ends
  on a connection that is busy in both directions.
- **Integral numbers refused for integers.** A number with a zero fractional
  part (`20000.0`, `2e4`) was refused with TypeConstraintViolation for an
  integer field. The OCPP 1.6 Security Whitepaper, 2.0.1 and 2.1 schemas are
  JSON Schema draft-06, in which such a number is an integer; it is now
  accepted in their messages (and decoded to the Go `int`). A number with a
  fraction is still refused. The OCPP 1.6 core schemas are draft-04, in which
  an integer has no fraction or exponent: their messages still refuse
  `20000.0`. Found with EVerest libocpp's NotifyEVChargingNeeds (2.0.1).

### Added

- `Session.Shutdown(ctx)`: the graceful close of one session, as
  `Client.Shutdown` is for a station.

### Changed

- `Server.Shutdown(ctx)` drains the sessions (as `Client.Shutdown` does)
  before it closes them with 1001.
- `Close` (client, session) is documented as dropping frames still queued or
  being written; `Shutdown` is the graceful close.
- ARCHITECTURE.md: the integer rule per schema draft, as an implementation
  choice.
- **Interop moved to otfabric/ocpp-interop v0.4.0** (pinned by digest in
  `interop/harness.go`, the Makefile and `interop.yml`), which adds a fifth
  reference, `citrineos` (CitrineOS core v2.0.1, TypeScript): a CSMS for
  1.6J, 2.0.1 and 2.1, the second independent OCPP 2.1 CSMS. go-ocpp as an
  OCPP 2.1 station is now tested against two independent CSMSs (The Mobility
  House, CitrineOS), and 2.1 against three implementations in all.
- The interop harness reads the capability feature `fixtureAnswers`
  (contract 0.5; true when not declared). Against a CSMS that answers by
  itself (`fixtureAnswers: false`), a CALL from go-ocpp with an action the
  CSMS does not declare in `handles` is not compared with the fixture: a
  CALLRESULT must pass go-ocpp's validation of the version, a CALLERROR must
  carry a defined error code and is skipped as unsupported with its code and
  reason, never passed (as ocpp-interop's `scripts/interop.sh` does).
- `TestStationTLS` connects to each reference CSMS by address and by host
  name (`-sni`): CitrineOS serves TLS only to a client that sends SNI, a
  known upstream defect recorded with its evidence. The compression test
  connects again only after the reference has reported the probe
  connection closed. The readiness timeout of a reference container is
  180 s (CitrineOS starts PostgreSQL and RabbitMQ first).

## Verification

- New regression tests, each failing on v0.1.1: `TestClientShutdownWritesQueuedSend`,
  `TestClientShutdownAfterResponse`, `TestSessionShutdownWritesQueuedSend`,
  `TestServerShutdownAnswersCallInHandler` (e2e, 100 rounds each),
  `TestIdleWhileHandling` (engine), `TestIntegralNumbers` and
  `TestUnmarshalIntegralFloats` (wire), `TestIntegersFollowTheSchemaDraft`
  (1.6) and `TestIntegralFloatsAreIntegers` (2.0.1, 2.1).
- `make interop` against the five ocpp-interop v0.4.0 images (2026-10-19,
  linux/arm64): 1426 scenarios pass, 0 fail, 195 skipped with their reasons
  (1.6J 390 / 43, 2.0.1 620 / 46, 2.1 415 / 105; leaf tests of
  `go test -json`). With CitrineOS as the CSMS: 237 pass, 87 skipped (no
  station role, CSMS actions its REST API cannot send, CALLERRORs of its own
  for samples it does not process, TLS without SNI); go-ocpp's CALLs it
  answers pass as 12 / 27 / 29 (1.6J / 2.0.1 / 2.1), its CALLs to go-ocpp as
  18 / 38 / 39, with Basic authentication, TLS profiles 2 and 3 and
  compression in every version. No known issue was removed: none existed
  only because of integral numbers. `make compat` regenerated
  docs/compatibility with the citrineos columns.
- `make check`.

---

## v0.1.1

**Date:** 2026-10-18
**Previous release:** v0.1.0

## Summary

Interoperability qualified against **otfabric/ocpp-interop v0.3.1**: four
independent implementations, now with TLS (security profiles 2 and 3),
compression, every OCPP action, and OCPP 2.1 against two independent
implementations (The Mobility House, and EVerest libocpp as a station). No
change to the library or its API.

**Upgrade notes:** none.

## Changes

### Added

- **Interop against EVerest libocpp** (everest-core 2026.02.1, a station for
  1.6J, 2.0.1 and 2.1), the second independent OCPP 2.1 implementation.
- **TLS interop** (`TestStationTLS`, `TestReferenceStationTLS`): security
  profiles 2 and 3 in both roles with a CA generated per run, and the
  refusals of a wrong password, another station's certificate and an
  untrusted server.
- **Compression interop** (`TestStationCompression`,
  `TestReferenceStationCompression`), with the negotiation checked on the
  wire.
- **Every action against the references**: the ocpp-interop fixtures have a
  sample of every action, so 39/39 (1.6J), 64/64 (2.0.1) and 90/91 (2.1)
  are exchanged with an independent stack (docs/compatibility; the 2.1
  exception is NotifyPeriodicEventStream, a SEND no reference supports).
- **e2e**: `TestMatrix` exchanges every action of every version over plain
  WebSocket, compression and security profiles 1, 2 and 3;
  `TestCompressionNegotiated` checks that compression is negotiated.

### Changed

- The interop harness runs a CALL whose action a reference does not declare
  handling and counts it as passed when it is answered as the fixture says;
  otherwise it is skipped. Known upstream defects added: ocpp-go's
  GetCompositeSchedule and SetNetworkProfile, ChargeTimeEU's 2.0.1
  compression, libocpp's ReportDERControl.
- Pinned images: ocpp-interop v0.3.1 (was v0.2.0), four references.

## Verification

- Interop against the pinned v0.3.1 images (linux/arm64): 1237 scenarios
  pass, 0 fail, 98 skipped with their reasons (1.6J 289/5, 2.0.1 456/20, 2.1
  261/24). TLS profiles 2 and 3 pass with every reference in both roles;
  compression with The Mobility House in both roles and all versions.
- `make check`, as for v0.1.0.

---

## v0.1.0

**Date:** 2026-10-18
**Previous release:** none (first release)

## Summary

The first release of go-ocpp: a pure Go library for the Open Charge Point
Protocol, in both roles, the Charging Station (`client`) and the CSMS
(`server`), for **OCPP 1.6J** (with the Security Whitepaper Edition 4
extensions), **OCPP 2.0.1** (Edition 4) and **OCPP 2.1** (Edition 2),
including 2.1's SEND and CALLRESULTERROR message types.

Every action of every version — 39, 64 and 91 — is a Go type generated from
the OCA JSON schemas, validated in both directions before a handler sees it
or the peer receives it, and dispatchable in both roles. One RPC engine
serves both roles and all three versions; one server can serve all three
versions on one endpoint. The library has a single dependency
(coder/websocket).

It has been tested against three independent implementations — The
Mobility House ocpp, ChargeTimeEU Java-OCA-OCPP and lorenzodonini/ocpp-go —
in both roles, against itself for every action of every version, and
under fuzzing, chaos, soak and resource-exhaustion tests with the race
detector.

**Upgrade notes:** none; this is the first release.

## Changes

### Added

**Protocol**

- **OCPP 1.6J, 2.0.1 and 2.1** — packages `ocpp16` (39 actions: core and
  Security Whitepaper Ed. 4), `ocpp201` (64) and `ocpp21` (91), generated
  from the unmodified OCA schemas (`schemas/`, CC BY-ND 4.0, with SHA-256
  sums) by `internal/gen`: a type for every request, response, object and
  enumeration; strict decoding (unknown properties, `null`, missing
  required fields); validation; call functions that check version,
  direction and request; handler interfaces with `Unimplemented…` embeds;
  dispatchers for both roles; `Actions`, `ValidateRequest`,
  `ValidateResponse`; `coverage.json` per version.
- **OCPP-J framing** — package `ocppj`: the frame codec of every version
  (CALL, CALLRESULT, CALLERROR; CALLRESULTERROR and SEND in 2.1), strict
  decoding, per-version error codes, size limits.
- **SEND (2.1)** — `ocpp.Sender` (`Client.Send`, `Session.Send`) and
  `ocpp.SendDispatcher`; `ocpp21.NotifyPeriodicEventStream` returns only an
  error and is never answered; a SEND does not wait for the outgoing CALL.
- **CALLRESULTERROR (2.1)** — sent when a response fails decoding or
  validation; one received is logged and counted.
- **The rules of the OCA text** (SPECIFICATIONS.md, T1–T11), checked
  against Edition 4 / Edition 2 and the 2026 errata: subprotocol
  negotiation (no common subprotocol: handshake without one, then close);
  one outstanding CALL per direction; message IDs; a corrupt frame answered
  with ID "-1" on 2.x; unknown message types ignored; descriptions cut to
  255 characters on 2.x; 2.x station identities checked; the 2.x reconnect
  back-off; compression required of a CSMS.

**Roles**

- **`client`** — the Charging Station: version negotiation, security
  profiles 1–3 (`WithBasicAuth`, `WithTLS`), compression, reconnection with
  the 2.x back-off (`WithReconnect`, `DefaultReconnect()`,
  `SetReconnect`), keepalive (`WithPingInterval`), custom handshake
  headers (`WithHeader`), graceful `Shutdown`, limits and timeouts, state
  handler; a refused handshake's HTTP status as `*HandshakeError`.
- **`server`** — the CSMS: an `http.Handler` to mount anywhere, or
  `ListenAndServe`/`Serve` with TLS; authentication before the upgrade
  (`WithAuthenticator`, `BasicAuth`, `CertificateAuth`, `AnyOf`,
  `ErrUnknownStation` → 404, `*StatusError` for any other status);
  sessions per station with `Station`, `Stations`, session hooks and a
  replacement policy (`ErrReplaced`); several versions on one endpoint;
  limits on stations, message size, queues, malformed messages and incoming
  rate; Origin check; keepalive; graceful `Shutdown`; `Session.TLS()`.
- **Shared** — `ocpp.Peer`, `Caller`, `Dispatcher`, `CallError` and the
  error codes of each version, `ValidationError`, `CloseError` (how the
  peer closed: `Normal()`), `Ptr`, sentinel errors (ERRORS.md);
  `ocpp.AfterResponse` for what a handler sends after its response.

**Observability and testing**

- `log/slog` logging with `component`, station, version and session
  attributes, never credentials; `ocpp.Metrics` callbacks; call and handler
  interceptors for tracing; a frame observer; `ErrHandlerPanic` with the
  stack logged.
- **`ocpptest`** — a test kit for applications: a CSMS and a station on
  loopback, sessions, and a `Recorder` dispatcher with canned answers.
- **`ocppcert`** — CertificateHashData of a certificate, for the
  certificate management messages.

**Examples** (examples/README.md)

- Quick starts: `ocpp16`, `ocpp201`, `ocpp21`, `observability`.
- Use cases: `csms` (one CSMS for 1.6, 2.0.1 and 2.1 with authentication,
  transactions and remote start/stop), `station-simulator` (a station to
  test a CSMS with, for every version), `smart-charging`,
  `security-profiles` (profiles 1, 2 and 3, certificate rotation),
  `device-model`, `remote-management` (reset, trigger, firmware update,
  logs) and `vendor-extensions` (DataTransfer, customData, raw calls).

**Documentation**

- API reference split by role: API.md (shared packages), API_CLIENT.md,
  API_SERVER.md; ERRORS.md with the CALLERROR codes of each version, HTTP
  refusals and close codes; OBSERVABILITY.md; SECURITY.md; ARCHITECTURE.md
  with every implementation choice and its reason; SPECIFICATIONS.md;
  INTEROPERABILITY.md.
- **One action matrix per version** against the reference stacks
  (docs/compatibility, generated by `make compat`), and FEATURES.md: a
  comparison with nine other implementations and every gap with its status.

### Fixed

Found by the hardening tests before release:

- A CALL that became pending just as its connection closed waited for its
  response timeout instead of failing at once.
- After a missed pong, the connection waited for a closing handshake the
  dead peer could not answer, delaying the detection by about 5 s.
- Under `RejectNew`, connections of one identity that arrived together
  could all be admitted, the later ones replacing the earlier; one is now
  admitted and the others refused with 409.

## Verification

- **Every action, both roles, every version**: a go-ocpp station and CSMS
  exchange every action of 1.6J, 2.0.1 and 2.1 over a real WebSocket, in
  the direction the specification gives it, with payloads carrying every
  property and with the required ones only (e2e `TestMatrix`).
- **Schema conformance**: every request and response of every version,
  valid and mutated, against the OCA schemas and an independent JSON Schema
  validator.
- **Interoperability** (INTEROPERABILITY.md) against otfabric/ocpp-interop
  v0.2.0, pinned by digest: OCPP 1.6J and 2.0.1 in both roles against The
  Mobility House ocpp 2.1.0, ChargeTimeEU Java-OCA-OCPP v2.0 and
  lorenzodonini/ocpp-go v0.19.0, and OCPP 2.1 in both roles against The
  Mobility House — every fixture scenario in both directions, unknown
  actions, close, security profile 1: 465 scenarios pass, 0 fail. Skipped
  scenarios (upstream defects documented with evidence, features a
  reference does not support) are never counted as passed.
- **Hardening**: a seeded chaos proxy that fragments, delays and cuts
  connections while stations of every version call and SEND (minutes of
  chaos with thousands of cuts and no wrong answer, error or leak);
  parallel tests (T6 under load, close and shutdown under load, replacement
  storms); resource exhaustion (slow handshakes, station floods, oversized
  messages, a 16 MiB compression bomb, call floods, queue saturation, slow
  readers, half-open links); TLS and authentication refusals; all with the
  race detector and a goroutine-leak check. Fuzzing of the frame decoder,
  the engine, the server handshake and every dispatcher, 10 s per target in
  CI and 10 minutes nightly.
- **API**: `TestAPI` records the exported API; `TestDocsCoverAPI` checks
  that every exported identifier is documented and every error described.
- CI: Go 1.26 and 1.27; Linux amd64 and arm64, macOS, Windows; cross-builds
  without cgo; staticcheck, golangci-lint, govulncheck; 97% coverage
  required.

## Known limitations

- **OCPP 2.1 against one independent implementation**: of the references,
  only The Mobility House supports 2.1 (ChargeTimeEU has it on master
  only).
- **SEND and CALLRESULTERROR** are verified against go-ocpp only: no
  released reference implements them.
- **Actions without a reference scenario**: 30 of 39 (1.6J), 27 of 64
  (2.0.1) and 43 of 91 (2.1) actions are exchanged with an independent
  stack; the others are verified against go-ocpp and the schemas
  (docs/compatibility).
- **Not in the library** (FEATURES.md, with status): an offline queue for
  transaction messages, switching network profiles at runtime, a Local
  Controller, typed configuration-key constants, OpenTelemetry/Prometheus
  adapters. Charging logic, persistence, OCPP 1.6 SOAP and older versions
  are out of scope.

---
