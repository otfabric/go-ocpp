# Testing go-ocpp

How to run each tier. Conventions for tests are in [CONTRIBUTING.md](CONTRIBUTING.md); peers and results in [INTEROPERABILITY.md](INTEROPERABILITY.md).

## Tiers

| Tier | Command | Prerequisites | In CI |
|---|---|---|---|
| Unit, schema | `make test` | none | yes, Go 1.26 and 1.27, with `-race` |
| Oldest Go | `make test-min` | none | yes |
| End-to-end | `make e2e` | none | yes |
| Chaos | `make chaos` (`CHAOS_DURATION`, default 30s; `CHAOS_SEED`) | none | Hardening workflow, nightly |
| Soak | `make soak` (`SOAKTIME`, default 10m) | none | Hardening workflow, nightly |
| Fuzz | `make fuzz` (`FUZZTIME`, default 30s), `make fuzz-long` (10 min) | none | 10s per target on each pull request; long runs nightly |
| Fuzz target lists | `make fuzz-check` | none | yes: the lists in the Makefile and in `hardening.yml` against `go test -list '^Fuzz'` |
| 32-bit | `GOARCH=386 go test -count=1 ./...` | a host that runs 386 binaries (Linux amd64) | Hardening workflow, nightly (job `test-386`) |
| Benchmarks | `make bench` | none | no |
| Interop | `make interop` | Docker | Interop workflow |
| Compatibility matrices | `make compat` rewrites `docs/compatibility/` | Docker | no |
| Cross-compile | `make cross` | none | yes, `platforms` job, which also tests on Linux arm64, macOS and Windows |
| Generated code, schemas | `make gen-check`, `make schemas-check` | none | yes |
| Coverage package list | `make coverpkg-check` | none | yes: `coverpkg` in `ci.yml` against `COVER_PKGS` |

## Environment variables

| Variable | Effect |
|---|---|
| `OCPP_CHAOS_DURATION`, `OCPP_CHAOS_SEED` | Length of the chaos test; replays a logged seed |
| `OCPP_INTEROP_REQUIRE` | A missing image or Docker fails the interop suite instead of skipping it (`make interop` sets it) |
| `OCPP_INTEROP_ADAPTERS` | Runs the named stacks only |
| `OCPP_INTEROP_<STACK>_IMAGE` | Replaces the pinned image of one stack |
| `OCPP_WRITE_COMPAT` | `TestWriteCompatibility` writes the matrices (`make compat` sets it) |

## Coverage

`make coverage` measures `COVER_PKGS`: the library packages, whichever package's tests exercise them. Excluded: the examples, the interop suite, `e2e` and the code-generation and test helpers `internal/gen`, `internal/specsync`, `internal/schematest` and `internal/leakcheck` (see the `COVER_PKGS` line of the [Makefile](Makefile)). `make coverage-check` fails below `COVER_MIN` (98), the same minimum as `coverage-min` in `.github/workflows/ci.yml`, which measures the same packages: its `coverpkg` input is `COVER_PKGS`, the generated version packages and `internal/wire` included, and `make coverpkg-check` fails when the two lists differ. The total is 98.2 %. `make coverage-pkg-check` requires `COVER_PKG_MIN` (90) of each package of `COVER_PKGS`, in CI too; `ocpptest` is the lowest, at 93 %.

## Fuzz regressions

`make fuzz` runs the targets in `FUZZ_TARGETS`. A failing input is written to `testdata/fuzz/<target>/` of the package. Keep it with the fix ([CONTRIBUTING.md](CONTRIBUTING.md)): `go test` replays it from then on.

The ten targets are listed twice by hand, in `FUZZ_TARGETS` and in the matrix of `.github/workflows/hardening.yml`. `make fuzz-check` (in `make check` and in CI) lists the targets of the library packages with `go test -list '^Fuzz'` and fails when either list lacks one or names one that does not exist. Besides returning for every input, the targets assert what an accepted input means: `FuzzDecode` that the frame encodes and decodes to itself, and with the three `FuzzDispatch` targets that an accepted input is valid UTF-8 which `encoding/json` decodes without replacing text; `FuzzWellFormed` compares the text check with `encoding/json` for every valid JSON input.


## Lifecycle contract matrix

The contract tests of the long-lived types, by the rows of the organisation's
lifecycle standard (L1 to L16). The types are `client.Client`,
`server.Server` and `server.Session`, and underneath them
`internal/engine.Endpoint` (one per connection, which a client and a session
wrap) and `internal/transport.Conn`. A row applies to a type that has the
feature; where it does not, the reason is given, so that a row without a
test and a row that does not apply look different. Tests are in `e2e`
unless a package is named. Those of rows L1, L2, L8 and L10 wait for events
only, never for a fixed time.

| Row | Scenario | Applies to | Tests | Notes |
|---|---|---|---|---|
| L1 | Close twice | all five | `TestClientCloseTwiceAndConcurrently`, `TestClientCloseBeforeConnect`, `TestSessionCloseTwiceAndConcurrently`, `TestServerCloseTwiceAndConcurrently`; `internal/engine` `TestCloseTwice`; `internal/transport` `TestAcceptCloseBounded/Close_twice` | every Close returns nil; the connection is closed once, the state handler sees Closed once, the session handler is called once; `Done` is closed and `Err` is `ErrClosed` (client, session) |
| L2 | Close from several goroutines | all five | the three `…CloseTwiceAndConcurrently` tests (8 goroutines behind a barrier); `internal/engine` `TestCloseFromSeveralGoroutines`; `internal/transport` `TestAcceptCloseBounded/Close_twice` (a second Close while the first waits) | every call returns nil |
| L3 | Close during a blocked read | Client, Session, Endpoint, Conn | `TestCloseDuringCall`; `internal/engine` `TestCloseFailsPendingCall`, `TestCallRacingClose`; `internal/transport` `TestPipeContexts` | the pending CALL fails with `ErrClosed` |
| L4 | Close during a write | Client, Session, Endpoint | `TestSlowReader`, `TestCloseUnderLoad`; `internal/engine` `TestStuckWriter`, `TestWriteErrorLosesConnection` | |
| L5 | Close during the handshake | Client, Server, Conn | `TestCloseDuringConnect`, `TestHostileCloseDuringStalledConnect`, `TestSlowHandshake`; `client` `TestConnectWaitingClosed`; `internal/transport` `TestDialContextEnd` | n/a for Session and Endpoint: they exist once the handshake is over |
| L6 | Cancel a pending request | Client, Session, Endpoint | `internal/engine` `TestContextCancelKeepsSlot`, `TestUnsentCallNotWritten`, `TestWaitingForTheSlot`, `TestOnCallDoneOncePerCall` | recorded deviation: `Call` returns at once, but a CALL already written keeps the outgoing slot until its response or the response timeout (OCPP-J allows one outstanding CALL, T6), so the next request waits for that; a CALL not yet written frees the slot at once |
| L7 | Response after the request timed out | Client, Session, Endpoint | `TestHostileCallTimeouts`; `internal/engine` `TestTimeoutAndLateResponse` | dropped, counted once by `OnProtocolError`; the next CALL is not affected |
| L8 | Response after reconnect | Client | `TestReconnect`; `internal/engine` `TestResponseBelongsToItsConnection` | by construction: each connection has an Endpoint of its own with its own pending CALL; the engine test uses the same message ID on two connections. n/a for Server and Session: a session is one connection |
| L9 | A callback calls a public method | Client, Session, Endpoint | `TestHostileStateHandlerReadsClient`; `internal/engine` `TestCallFromHandler`, `TestAfterResponse` | |
| L10 | A callback calls Close | Client, Session, Endpoint | `TestClientCloseFromHandler`, `TestSessionCloseFromHandler`, `TestClientShutdownAfterResponse`; `internal/engine` `TestCloseFromHandler`, `TestCloseFromAfterResponse`, `TestDoneDoesNotWaitForAfterResponse` | Close from a handler returns without waiting for that handler; Close from the client's state handler returns, on the goroutine of `Connect` and on a goroutine of the library (`TestStateHandlerCallsClose`); the metrics callbacks and the frame observer must not call Close (documented, not tested) |
| L11 | Slow callback | Session, Client, Endpoint | `TestIncomingFlood`, `TestPingWhileIncomingQueueIsFull`; `internal/engine` `TestFloodWhileHandling`, `TestPingWhileReaderWaitsForRoom` | another station is served meanwhile; the slow connection's reader waits, and its pings are not counted in that time |
| L12 | Queue at capacity | Client, Session, Endpoint | `TestQueueSaturation`; `internal/engine` `TestBusy`, `TestFloodWhileHandling`, `TestOnCallDoneWithoutTheSlot` | outgoing: `ErrBusy`, reported to `OnCallDone`; incoming: the reader waits (backpressure) |
| L13 | Concurrent sessions | Server | `TestManyStations`, `TestParallelCalls`, `TestReplacementStorm`, `TestRejectNewRace` | n/a for the others: one connection each |
| L14 | Failure during construction | Client, Server, Conn | `TestHostileBrokenUpgrade`, `TestHostileAcceptThenDrop`; `internal/transport` `TestDialUnboundTransports`, `TestAcceptRefusalClosesConnection` | each with the goroutine check |
| L15 | `Shutdown(ctx)` | Client, Server, Session | `TestShutdown`, `TestClientShutdown`, `TestSessionShutdownTimeout`, `TestShutdownUnderLoad`, `TestShutdownWhileStationKeepsSending`, `TestServerShutdownAnswersCallInHandler` | `Server.Close` is `Shutdown` without waiting: it returns before the sessions have ended. n/a for Endpoint and Conn, which have no Shutdown (the roles drain an Endpoint with `Drain` and `Idle`) |
| L16 | Close racing reconnect | Client | `TestCloseDuringBackoff`, `TestCloseDuringRedial`, `TestReconnectStopsOnClose`, `TestHostileCloseInEveryState`, `TestHostileSetReconnectNilWhileRedialling` | n/a for the others: only the client reconnects |

`Done` and `Err` exist on `client.Client`, `server.Session` and the
Endpoint; `server.Server` reports its end through `Serve`'s return and the
session handler. For the client, `TestClientDoneAndErr` and
`TestClientDoneWhileReconnecting` check that `Done` stays open across a
lost connection, a failed `Connect` and a reconnect, and that `Err` is the
error of the last state change, also when the state handler reads it
while the state is still the one reported;
`TestClientCloseFromHandler` that `Done` is closed only once the handler
that called `Close` has returned.

### The client's state handler (policy 1.8)

The state handler, `Metrics.OnConnect` and `OnDisconnect` and the
"connected" log line run after the client's lock is released, in order,
through a delivery token. `e2e/statehandler_test.go` covers them with the
rows of otfabric/engineering's callback regression evidence that apply;
the other callbacks are in [the matrix below](#application-callbacks-c1-c12).

| Row | Test | What it shows |
|---|---|---|
| C1 | `TestStateHandlerBlocks` | a handler that blocks on a goroutine of the library holds no lock: `Call` and `SetReconnect` proceed |
| C2, C3 | `TestStateHandlerCallsTheClient` | `Send`, `Call`, `SetReconnect` and `Connect` from the handler on every state, through a redial and `Close`, return their documented results; none deadlocks |
| C4 | `TestStateHandlerCallsClose` | `Close` from the handler on the goroutine of `Connect` and on a goroutine of the library returns, and `Closed` is reported after the change the handler was told of |
| C4 | `TestStateHandlerClosesWhileConnecting` | `Close` from the report of Connecting returns; that `Connect` fails with `ErrClosed` and dials nothing |
| C5 | `TestStateHandlerBacklogIsBounded` | while the handler blocks, at most 16 changes wait; then `Connect` fails at once with `ErrBusy` and dials nothing |
| C5 | `TestStateHandlerSupervisorBacklog` | while the handler blocks, the supervisor records every lost connection and redials; past 16 waiting changes the oldest is dropped and counted (`StateChangesDropped`); once released the handler is told the latest change; `Close` with the handler running counts it (`StateHandlersAbandoned`) |
| C10 | `TestStateHandlerGoexit` | a `runtime.Goexit` in the handler (on `Connect`, and on a goroutine of the library) or in `OnConnect` ends only its goroutine; an abandoned `Connect` is reported as failed, the next changes are reported, and `Close` returns |
| C11 | `TestStateHandlerBlocks` | `Close` returns while the handler blocks; the one goroutine left is the handler's (no supervisor, reader, writer or dispatcher); once released it is told of `Closed`, and the leak check finds nothing |

### Admission of stations (policy 1.8)

The `Authenticator` and, on the server's own listener with `WithTLS`, the
callbacks of the `tls.Config` run counted and with a deadline
(`e2e/admission_test.go`, `e2e/tlsadmission_test.go`).

| Row | Test | What it shows |
|---|---|---|
| C1 | `TestAuthenticatorDeadline` | the `Authenticator`'s context ends at `WithHandshakeTimeout`; a late allow is refused |
| C1, C4, C11 | `TestAuthenticatorWaitBounded`, `TestAuthenticatorLateDecision` | an `Authenticator` that ignores its context: the station gets HTTP 503 at the handshake timeout (`DecisionTimedOut`), at `Shutdown` or `Close`, or when it leaves (`DecisionEnded`), without waiting for it; the call is counted (`AuthenticationsAbandoned`) and keeps its place until it returns; its late decision admits nothing |
| C1, C5 | `TestTLSHandshakeShareOfOneSource` | one source (an IPv4 address, or an IPv6 /64) has at most its share (`WithMaxStationsPerSource`, by default an eighth of `WithMaxStations`) of connections: past it the next connection is closed at once and reported, while another source's handshake completes |
| C1, C5 | `TestAuthenticatorShareOfOneSource` | over ws:// and wss://, one source with its share of connections waiting for the `Authenticator`: past it a connection is closed at accept without asking, another source is still asked, and the places return when the decisions do |
| C5 | `TestAuthenticatorBudget` | with the budget of pending authentications taken, the next station gets HTTP 503 at once and the `Authenticator` is not asked; an admitted session is served |
| C5 | `TestTLSHandshakeBudget` | at `WithMaxStations` handshakes in progress the next connection is closed at once; every refusal is reported, also while the report blocks |
| C4 | `TestShutdownEndsTLSHandshakes`, `TestAuthenticatorNotAskedAfterShutdown` | `Shutdown` ends the handshakes in progress and their callbacks' contexts, and does not wait for a callback that ignores it; after `Shutdown` began the `Authenticator` is not asked |
| C11 | `TestTLSHandshakeDeadlineClosesTheConnection` | the deadline closes the connection while `GetCertificate` ignores it; the callback keeps its place until it returns, and the place is free after |

### Connections and sources

Every connection of the server's own listener is counted from accept, and
one source has one share over a connection's whole life
(`server/source_test.go`, `server/source_api_test.go`; deterministic,
`testing/synctest` with in-memory connections).

| Row | Test | What it shows |
|---|---|---|
| C1, C5 | `TestOneSourceHoldsItsShareOfConnectionsWithoutHeaders` | 300 connections of one source that send no request: past its share they are closed at accept, the goroutines stay bounded, and a kept connection and another source are still served |
| C1, C5 | `TestOneSourceHoldsItsShareOfSessions` | with `Serve` and mounted, with and without an `Authenticator`: one source's sessions stop at its share; another source is admitted |
| C5 | `TestSourceShareByAddress`, `TestRemotesWithoutAnIPAddressShareOneSource` | the source is the IPv4 address (an IPv4-mapped address too) or the IPv6 /64; every remote address that is not an IP address is one source |
| C1, C5 | `TestSourceShareCountsEveryPhase` | with `Serve`, with TLS and mounted, connections in the TLS handshake, sending headers, waiting for the `Authenticator` and as sessions count against one share |
| C5, C11 | `TestSourceShareWhileAuthenticatorsOutliveTheirRequests` | an `Authenticator` that ignores its context: its calls keep their source's places until they return, so one source never holds more than its share of the budget, and another source is admitted meanwhile |
| C5 | `TestReplacementCountsAgainstItsOwnSource`, `TestReplacementFromTheSameSource` | a replacement takes a place of its own source; the replaced session keeps its source's place until it is released; with three or more stations a station reconnects from the address of its open session at once; with two, once the previous connection is detected closed, within `DeadPeerBound` and `ReplacedDrain` (detection simulated through the keep-alive seam) |
| C4, C5 | `TestReplacedSessionReleasedWithinDrain` | a replaced session whose station neither answers the closing handshake nor reads gives its source's place back at `ReplacedDrain`, not at the closing handshake's bound |
| C1, C5 | `TestSourceShareWhileReplacedHandlersBlock` | while the handlers of replaced sessions block, the source never holds more than its share; the reconnections past it are refused and leave no goroutine behind |
| C11 | `TestDeadPeerWithDataInFlight` | a station that stops reading while a CALL is written is noticed at the write deadline, and its reconnection admitted within `DeadPeerBound` and `ReplacedDrain`; a station that never answers a ping is noticed at the write timeout, however long the ping interval |
| C5 | `TestUserTimeoutOnTCPConnections` (Linux) | `Serve` on a real TCP listener sets `TCP_USER_TIMEOUT` (30000 ms, or the shortened bound of `WithTCPKeepAlive`) and the keep-alive values, read back with `getsockopt` |
| C5 | `TestKeepAliveOnAcceptedConnections`, `TestDeadPeerBoundOptions` | `Serve`, `Serve` with TLS and `ServeWith` set the TCP keep-alive (the default or a shorter one) on every connection, below TLS; a platform that cannot set every value keeps its own and is logged once; no option turns it off, lengthens it or the write timeout |
| C5 | `TestDefaultShareOfSmallTotals`, `TestMaxStationsPerSource`, `TestExplicitSourceShare` | the default share (1 for totals 1 and 2; 2 for 3 to 23; 3 for 24; 128 for 1024) admits that many stations of a source and refuses the next; `New` refuses a share that is negative or not below a total above one |
| C1, C5 | `TestSourceShareRefusalEndsTheConnection` | a request past the share gets HTTP 503 without the `Authenticator` being asked or its body read, and its connection is closed |
| C1, C5, C11 | `TestTotalOfConnectionsWithoutRequest`, `TestDeadlineFromAccept`, `TestIdleConnectionPastTheTotal`, `TestPendingConnectionCounts` | at most `WithMaxStations` connections wait for their request; one deadline from accept bounds the TLS handshake and the headers together, also when bytes trickle in; the counts in `Stats` |
| C4 | `TestCloseCountsPendingConnections` | `Close` and `Shutdown` close the pending connections without the clock moving, count them, and leave no goroutine of the library |
| C1, C5 | `TestServeWith`, `TestServeWithDefaults` | an application's `http.Server` with its own handler and `ConnState`: its callback is still called, a wrapping handler is still counted, an idle connection times out, and `Close` ends it |
| C6 | `TestAcceptRefusalsKeepSecurityFacts` | OBS-R03: with the ordinary consumer blocked and refusals at accept from many sources and from one, another station's authentication refusal and decision are admitted and delivered; the losses are counted apart |

### Application callbacks (C1-C12)

Every application callback runs where the library can bound it
(otfabric/engineering concurrency.md, CONC-R01/R02): observations (Metrics,
the frame and decision observers, log records) are delivered from one
bounded queue per client or server, dropped and counted when it is full;
the message authorizer is waited for at most the response timeout, within
a counted budget; `AfterResponse` functions are counted; a session whose
application code still runs after it ended is counted (`Stats().Lingering`);
`Close` and `Shutdown` wait for no application code. The tests of
`e2e/isolation_test.go`, `e2e/teardown_test.go`, `e2e/stats_test.go`,
`internal/engine/inbox_test.go`, `internal/engine/overflow_test.go` and
`internal/obsq` cover the rows. C9 (a store that commits and fails) does
not apply: the library keeps no store.

| Row | Callback | Test | What it shows |
|---|---|---|---|
| C1 | frame observer, Metrics, log handler shared by all stations | `TestSharedSinkFilledByOneStationStallsAnother`, `TestSharedSlogHandlerBlockedByOneStation`, `TestObserverBlockedForOneStationOnly` | a sink blocked by one station's observations delays no other station's calls, connect or end |
| C1 | `OnProtocolError`, log handler on a connection's reader | `TestProtocolErrorMetricDoesNotDelayResponses`, `TestReaderLogDoesNotDelayResponses` | the response to the server's own CALL is read while the observation of a malformed or unexpected frame blocks |
| C1 | log handler on the accept loop (`ErrorLog`) | `TestAcceptErrorLogDoesNotStopAccepting`, `TestOneStationsLogDoesNotStopAccepting` | a temporary accept error is logged off the accept loop: a blocked handler, also one blocked by one station's record, does not stop accepting |
| C1, C5 | message authorizer | `TestAuthorizerStallIsPerStationAndFailsClosed`, `TestAuthorizerDeadlineRefuses`, `TestClientAuthorizerDeadlineRefuses`, `TestIncomingAuthorizerHasDeadline` | a blocked decision stalls only its station, is refused at the response timeout (`DecisionTimedOut`, counted), and holds the station's share: the next message is refused at once without asking |
| C1 | handler calling the peer | `internal/engine` `TestResponseReadBehindFullIncomingQueue` | a response that arrives behind a full incoming queue is read and delivered, not reported as a timeout |
| C2, C3 | handlers, state handler | `internal/engine` `TestCallFromHandler`, `TestStateHandlerCallsTheClient` | the documented results; no deadlock |
| C4 | frame observer, state handler, supervisor's Metrics, dial transport, onDisconnect | `TestFrameObserverDoesNotHoldSessionClose`, `TestStateHandlerDoesNotHoldClientClose`, `TestReconnectMetricDoesNotHoldClientClose`, `TestClientCloseDoesNotWaitForDial`, `TestShutdownFromOnDisconnectReturns`, `TestCloseFromOnDisconnectReturns`, `TestSessionCloseFromHandler`, `TestClientCloseFromHandler` | `Close` returns without waiting for the callback, also when called from it; the server's `Shutdown` called from onDisconnect returns at its bound, the call counted as abandoned; a held onDisconnect counts as lingering until it returns |
| C5 | `AfterResponse` | `TestServerAfterResponseBounded`, `TestClientAfterResponseBounded`, `TestMaxAfterResponse` | at most the budget runs (the server's an eighth per station); past it `AfterResponse` returns false, counted |
| C5 | Metrics on refusals and failed TLS handshakes | `TestRefusalReportsBounded`, `TestFailedHandshakeReportsBounded` | a blocked `OnConnectFailed` holds no request or handshake goroutine per refusal |
| C5, C8 | observations | `TestObservationsDroppedAndAnnounced`; `internal/obsq` `TestPostDropsAndAnnounces`, `TestPostBoundedInBytes` | a full queue drops and counts without waiting; the next delivery announces the gap |
| C1, C5, C8 | security facts beside a blocked ordinary consumer (OBS-R03) | `TestRefusalFloodKeepsAuthenticationRefusals`; `internal/obsq` `TestSecurityFactsBesideBlockedOrdinaryConsumer`, `TestSecurityFactsInAdmissionOrder`, `TestReservedForSecurityFacts`, `TestRefusalReportsCoalesced`, `TestCoalesceWithoutOnCoalesceAndSettle`, `TestConnectFailed`, `TestLoggerClass` | with the ordinary consumer blocked and a flood of ordinary observations (requests without an identity), security facts (another station's authentication refusal) are still admitted and delivered; the flood's reports past their share are counted (`ObservationsCoalesced`) and announced with the source; security losses are counted apart (`SecurityObservationsDropped`); the security lane delivers in admission order |
| C11 | observations at `Close` | `TestCloseDeliversQueuedObservations`, `TestCloseDropsObservationsPastItsBound`, `TestServerCloseDropsQueuedObservations`, `TestReconnectStopsOnClose`; `internal/obsq` `TestSettle`, `TestBoundBy` | the client's `Close` delivers what was queued before it returns, or past its bound drops and counts it (`ObservationsDropped`) and counts the callback still running (`ObservationsAbandoned`); the server's `Close` does so at once; nothing queued before is delivered after; no reconnection attempt is made or reported after the client's `Close` returns |
| C6 | incoming queue while a CALL awaits its answer | `internal/engine` `TestIncomingOverflowWhileAwaiting`, `TestIncomingOverflowBoundedInBytes`; `TestSendStreamWhileAwaitingKeepsConnection`, `TestParallelSends` | the reader's overflow is bounded in messages and bytes; past it a CALL closes the connection with 1008, and a SEND is dropped and counted (`SendsDropped`) while the connection goes on |
| C6 | message authorizer, repeated timeouts | `TestClientAuthorizerDeadlineRefuses` | abandoned decisions stay at most 16; the next are refused at once |
| C7 | message authorizer | `TestAuthorizerStallIsPerStationAndFailsClosed`, `internal/engine` `TestAuthorizerLateDecision`, `TestDrainSendDecisionEndsWithConnection`, `TestSendAfterEndDecisionStands` | a decision pending at the end of its connection is refused at once (`DecisionEnded`), with its context cancelled, also for a SEND dispatched while draining; a late allow authorizes nothing; a SEND delivered after the end is decided with a context the end does not cancel |
| C8 | Metrics and frame observer during a session's end | `TestEndReportedWhileSharedSinkBlocked` | with the shared sink full, the session is removed, onDisconnect runs, and the station connects again |
| C8, C10 | observation that panics or calls `runtime.Goexit` | `TestObservationPanicLogged`; `internal/obsq` `TestPanicRecovered`, `TestGoexitContinues` | recovered and logged; the next observation is delivered |
| C10 | handler, state handler, session handler, `AfterResponse` | `internal/engine` `TestDispatcherGoexitAndPanic`, `TestAfterResponseGoexit`; `TestStateHandlerGoexit`, `TestSessionHandlerGoexit`, `TestPanickingOnDisconnectReleasesItsSession`, `TestOnDisconnectPanicLogged` | no lock left held; the connection goes on; an onDisconnect that panics releases its session and is recovered and logged by the library |
| C10 | methods of an error a handler, interceptor, authorizer or `Authenticator` returned | `TestErrorInspectionContained` | a panic or `runtime.Goexit` while the library reads the error is recovered: the CALL is answered with `InternalError`, its `AfterResponse` functions run and give back their units, the station is refused with HTTP 500 |
| C11 | handler, onConnect | `TestShutdownLeavesOnlyTheAbandonedHandler`, `TestBlockedHandlerDoesNotKeepSessionRegistered`, `TestBlockedOnConnectDoesNotKeepSessionRegistered` | `Shutdown` returns at its bound with only the abandoned callback's goroutine left; the ended session is removed, so the station reconnects under `RejectNew` |
| C11 | onConnect and onDisconnect at `Shutdown` and `Close` | `TestShutdownWaitsForOnDisconnect`, `TestShutdownBoundsTheWaitForOnDisconnect`, `TestShutdownWaitsForOnConnect`, `TestShutdownBoundsTheWaitForOnConnect`, `TestCloseCountsRunningOnDisconnect`, `TestCloseFromOnDisconnectReturns`; `server` `TestShutdownBoundsTheSessionHandlerWait` | the server's `Shutdown` returns nil once every session handler has returned, none lingering; past its context it returns an error matching `ocpp.ErrClosed` and the context's, and counts each call still running once (`SessionHandlersAbandoned`); `Close` counts the same way, without waiting for them; the calls run on and are released when they return; with the response timeout set to zero or less the wait still ends, at the default |
| C4, C11 | connections that never become a session | `server` `TestUnregisteredConnectionsBoundedByHandshakeTimeout`, `TestCloseEndsUnregisteredConnections` | in a `testing/synctest` bubble: silent connections, partial headers, a refused request whose body never comes, a request waiting for an `Authenticator` that ignores its context, no supported subprotocol with the close not answered, and TLS before and after the handshake are closed at `WithHandshakeTimeout`, or by `Close` without the clock moving; no goroutine of the library is left but the `Authenticator`'s |
| C4, C11 | connections at `Close` and `Shutdown` | `TestServerCloseWaitsForConnections`, `TestShutdownCountsConnectionsItStopsWaitingFor`; `internal/transport` `TestDialCloseBounded` | the server's `Close` returns once the connections have closed; a connection whose peer does not finish the closing handshake is counted (`ConnectionsAbandoned`) when `Shutdown` stops waiting; the client's closing handshake is bounded with a transport of the application too |
| C4, C11 | handler on a lost connection, client `Shutdown` | `TestLostConnectionNoticedWhileHandlerRuns`, `TestClientShutdownBoundedByResponseTimeout` | the client notices, reports and redials a lost connection while its handler runs; `Shutdown`, also from a handler and with a context that never ends, returns at the response timeout; the handler is counted (`HandlersAbandoned`) |
| C11 | abandoned work | `TestAbandonedWorkCounted`, `TestRepeatedCloseCountsObservationCallbackOnce`; `internal/obsq` `TestSettleCountsACallbackOnce` | each gauge of application code the library stops waiting for has a cumulative total: handlers, decisions, TLS handshakes; an observation callback is counted once however often `Close` or `Shutdown` finds it |
| C11 | handler | `TestLingeringSessionCounts`, `TestReplacedSessionLingers`, `TestClientDoneAfterAbandonedHandler` | the abandoned callback is counted against `WithMaxStations` until it returns, then released; the client's `Done` closes when it returns, with no library goroutine waiting |
| C12 | none configured | `TestRequestPathAllocationBudgetUnset` | the request path allocates no more than v0.5.0 |

## Ownership

Who owns a slice that crosses the API is stated where it crosses (the doc
comments of `ocpp.Caller`, `ocpp.Dispatcher`, `ocpp.FrameObserver`,
`ocppj.Frame` and the version packages), and tested by changing the memory
afterwards: `ocppj` `TestDecodeDoesNotAliasInput`, `TestEncodeDoesNotAliasFrame`;
`internal/engine` `TestDispatcherOwnsItsPayload` (a transport that reuses
its read buffer), `TestCallerMayReuseItsRequest`, `TestResponseIsACopy`;
`ocpp201` `TestMessagesAreNotShared`.

## Goroutines

`internal/leakcheck.Check(t)`, called first in a test, fails it for every
goroutine that started during the test and still runs after its cleanups,
with that goroutine's stack. It compares stacks, not counts, so goroutines
that end meanwhile hide nothing. `internal/engine`, `internal/transport` and
`e2e` use it (through `checkNoLeak` and `noLeak` in the first and the last);
its own tests are `TestCheckNamesTheGoroutine` and `TestCheckDoesNotCount`.

## When CI runs

| Event | Workflow | What runs |
|---|---|---|
| Pull request | `pr.yml` | `docs.yml` (docsync, otfabric-policy) always; `ci.yml`, `interop.yml` unless every changed file is documentation; then `OT Fabric Required Checks` |
| Push to a branch | none | nothing; dispatch `ci.yml`, `interop.yml` to test a branch without a pull request |
| Push to `main` | `docs.yml` | the light checks; the merged commit was tested as the pull request's merge commit |
| Schedule | `hardening.yml`, `spec-check.yml` | the scheduled runs, on `main`: long fuzzing, chaos and soak, the tests as `GOARCH=386`; the schema check |
| Release | `release.yml` | the release workflow tests the release commit again |

Documentation means an added or modified `*.md` file outside `.github/`, `testdata/` and `vendor/`, other than `AGENTS.md` and `CLAUDE.md`, and other than `API.md`, `API_CLIENT.md`, `API_SERVER.md`, `ERRORS.md`, which code reads. A deleted or renamed document, or any other file, runs everything. `OT Fabric Required Checks` fails unless every job that applies succeeded; its summary lists them.
