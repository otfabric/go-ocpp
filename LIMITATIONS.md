# Limitations

What go-ocpp does not do, and what has not been verified. The per-action
status is in [COMPATIBILITY.md](COMPATIBILITY.md) and
[docs/compatibility](docs/compatibility), the test evidence in
[INTEROPERABILITY.md](INTEROPERABILITY.md), and planned features in
[FEATURES.md](FEATURES.md).

## Scope not implemented

- OCPP 1.6 SOAP, and OCPP 1.5 and older: out of scope.
- BootNotification, Heartbeat and StatusNotification are not sent by the
  library. They are application messages.
- No charging logic: the library does not start or stop charging, download
  firmware, store configuration or the device model, or keep local
  authorization lists ([ARCHITECTURE.md](ARCHITECTURE.md#what-the-library-does-not-do)).
- Nothing is persisted and nothing is queued while offline: `Call` fails at
  once with `ErrNotConnected` or `ErrConnectionLost`, and the application
  queues. An offline queue is planned and needs an ADR (FEATURES.md, item 13).
- No translation between OCPP versions.
- After SetNetworkProfile, the client does not switch URL or security profile
  or fall back along NetworkConfigurationPriority: the application creates a
  new `Client` (planned, FEATURES.md, item 5).
- No Local Controller role (planned, FEATURES.md, item 11). ocpp-interop
  v0.10.4 has one reference Local Controller (ocpp-kit's) to test against.
- Validation cannot be exempted per peer: an application that must accept a
  station that does not conform handles that action with a raw dispatcher.
- Operating a certificate store is left to the application: OCPP-level
  security messages are ordinary messages, and the library holds no
  certificates. `ocppcert` covers CertificateHashData only.

## Bounds left to the application

What a hostile or broken peer can still make cost, because the library does
not bound it. Each is a design choice not yet made, listed here so that an
application can bound it itself.

- **Peer-chosen metric and span labels.** The `action` of `OnCallHandled`
  and `CallInfo.Action` of an incoming CALL or SEND is the action name the
  peer sent, also when it is unknown and answered with `NotImplemented`.
  Likewise `ConnInfo.StationID` of `OnConnectFailed` is the identity a
  refused connection asked for, before any authentication. A peer that
  sends random action names, or connects with random identities, creates
  one series (or span name) per name. Applications that label by them
  should map names outside the version's action set (`ocpp16.Actions`,
  `ocpp201.Actions`, `ocpp21.Actions`) to a fixed value such as `unknown`, and label failed connections
  without the identity ([OBSERVABILITY.md](OBSERVABILITY.md#metrics)).
- **`WithMaxStations` does not count refused upgrades.** It counts the
  registered sessions and the ended or replaced ones whose connection is
  still closing or whose application code still runs (`Stats().Lingering`).
  A connection refused after the WebSocket upgrade because it offered no
  supported subprotocol is not counted: a peer that does not answer the
  close frame holds it for at most `WithHandshakeTimeout` (and the
  closing-handshake bound, 10 s), so the number of open connections can
  exceed `WithMaxStations` by what arrives in that time. `Shutdown` and
  `Close` end these connections at once. Rate-limit connection attempts in
  front of the server (a reverse proxy, or a listener wrapper) when that
  matters.
- **No length bound on an OCPP 1.6 identity.** For 2.x the server refuses an
  identity that is not an identifierString of at most 48 characters (Part 4
  §3.1.1). For 1.6 it applies no bound of its own: the request line is
  bounded only by the HTTP server's header limit (`http.Server`
  `MaxHeaderBytes`, 1 MiB by default, which `Serve` uses; the
  application's own server when it mounts the `Server` as an
  `http.Handler`). The identity is in `ConnInfo`, the `Authenticator`'s
  `ConnectRequest` and every log entry of the connection. An `Authenticator`
  that refuses identities it does not know (`ErrUnknownStation`, 404)
  keeps such a connection from being registered, but not from being logged
  once.

- **Responses that match no CALL are not counted.** `WithMaxBadMessages`
  counts the frames that do not decode. A well-formed CALLRESULT or
  CALLERROR whose message ID matches no pending CALL (late, repeated or
  never asked for), and a CALLRESULTERROR (2.1), each produce one Warn log
  entry and one `Metrics.OnProtocolError` call, and count towards no limit:
  a connected peer can make the log grow at the rate at which it sends
  small frames. `WithIncomingRateLimit` does not slow them, since it
  applies to CALLs and SENDs. An application that needs a bound counts
  `OnProtocolError` per station (the errors wrap `ErrUnexpectedResponse`,
  or `ErrProtocol` with a `*CallError` for a CALLRESULTERROR) and closes
  the session, or limits the rate in its log handler.
- **Functions registered with `ocpp.AfterResponse` are counted, not
  waited for.** Each handled CALL whose handler registers any gets one
  goroutine, which runs them and ends when they return. How many run at a
  time is bounded (`WithMaxAfterResponse`: the server's 1024, an eighth
  per station; the client's 64): over it `AfterResponse` returns false and
  the function does not run. `Close`, `Shutdown` and a session's `Done` do
  not wait for them (such a function may call them), so they can still run
  after the session has ended, when everything they send fails at once.
  How long they run is the application's: a function that waits should
  watch the session (`Done`) or a context of its own.
- **A timeout does not say the CALL was not executed.** `ErrTimeout` means
  no response arrived in time (a response that arrived is never reported
  as a timeout); the peer may have executed the CALL and its response been
  lost or late. The library does not retry. Retry only what is idempotent
  (a status query, a `TriggerMessage`) or what carries an identity the peer
  deduplicates (a transaction ID, a request ID); for the rest, reconcile
  (read the peer's state) before acting again.
- **Pings say nothing while a connection's incoming queue is full.** A pong
  is read only while the connection is read, and reading waits while 16
  incoming CALLs and SENDs are queued behind a slow handler or
  `WithIncomingRateLimit`, unless a CALL of this end awaits its response
  (then reading goes on: past 256 messages more, or 16 times the message
  size limit, a SEND is dropped and counted, `Stats().SendsDropped`, and a
  CALL closes the connection with 1008). Pings sent in that time are not counted as
  lost, so a connection that goes half open then is noticed only when
  reading goes on, or by `WithWriteTimeout` when something is written. The
  peer's own pings are not answered in that time either, and a peer that
  pings may close the connection from its side.

- **The client's closing handshake ends at the body of the 101 response
  with a transport of the application.** The client closes a connection
  whose closing handshake does not end within 10 s through the connection
  its HTTP client dialed. With `WithHTTPClient` and a transport that is not
  an `*http.Transport` (or one that dials with the deprecated `Dial` or
  `DialTLS` functions), the library has no handle on that connection: it
  closes the body of the 101 response instead, which ends it only when the
  transport closes the connection with the body (as the transports of
  `net/http` do). `Close` returns at the bound either way.

## Decision points

What the decision points ([SECURITY.md](SECURITY.md#decision-points)) do
not decide, and what they leave to the application:

- **Not decided by the message authorizer:** CALLRESULT, CALLERROR and
  CALLRESULTERROR frames (they answer a CALL this end sent, which was
  decided), malformed frames (answered or dropped by the codec, see
  [ERRORS.md](ERRORS.md#malformed-frames)), and the library's own answers
  (`NotImplemented` for a connection without a handler). The authorizer
  is asked before validation, so it also sees CALLs that validation then
  refuses.
- **No decision point for the client's admission of the CSMS.** Whom the
  client trusts is the TLS configuration (`WithTLS`, `WithHTTPClient`);
  there is no callback after the handshake that can refuse the CSMS.
- **No decision point for what an allowed message leads to.** Functions
  registered with `ocpp.AfterResponse`, and later actions of the
  application, are not asked about.
- **A grant is not withdrawn by the library.** Neither the `Authenticator`
  nor the message authorizer is asked again during a connection; the
  application ends a session to end its admission.
- **An `Authenticator` that ignores its context holds its place.** Its
  context ends at `WithHandshakeTimeout`, `Shutdown`, `Close` or the end of
  the station's request, and the station is refused then with HTTP 503,
  but Go cannot stop the call: its goroutine and its place in the
  `WithMaxStations` budget, and in its source's share, stay taken
  until it returns (`Stats().AuthenticationsRunning`; each such call is
  counted in `Stats().AuthenticationsAbandoned`); while the places are
  taken new stations, or new stations of that source, are refused with
  HTTP 503. It must not use the `ConnectRequest`'s `Request` after its
  context ends: the request has been answered.
- **Behind a reverse proxy, a source is the proxy.** The share of one
  source (an IPv4 address, or an IPv6 /64; `WithMaxStationsPerSource`) is
  counted by the network peer: behind a proxy, an OCPP 2.0.1 Local
  Controller or a NAT every station has the same address, so the share
  limits them as a whole. Configure a share for them (it must stay below
  `WithMaxStations`), and put a limit per client in the proxy. Every peer
  address that is not an IP address (a Unix socket, an in-memory
  connection) is one source.
- **A mounted `Server` counts from `ServeHTTP` on.** Mounted in an
  `http.Server` of the application that serves its listener itself, the
  `Server` counts a connection's request and session against its source's
  share, but not its TLS handshake or request headers: those are that
  server's to bound, as is the TCP keep-alive of its connections.
  `Server.ServeWith` serves the application's `http.Server` with the
  accounting and the keep-alive of the server's own listener.
- **A station that stopped answering is noticed within 30 s on TCP, on
  most platforms.** The server's own listener sets a TCP keep-alive of
  15 s, then 3 probes 5 s apart, on every TCP connection, and on Linux a
  `TCP_USER_TIMEOUT` of the same 30 s (`DeadPeerBound`). OpenBSD sets no
  keep-alive value per connection, so its system-wide
  `net.inet.tcp.keepidle` and `keepintvl` apply: by default 2 hours
  before the first probe, then 8 probes 75 s apart, about 2 h 10 min
  (`TCPTV_KEEPIDLE`, `TCPTV_KEEPINTVL`, `TCPTV_KEEPCNT` in OpenBSD's
  `sys/netinet/tcp_timer.h`, revision 1.28). Windows before 10 version
  1709 cannot set the count, so 10 probes apply (65 s). On every platform
  but Linux, data the station does not acknowledge is bounded by the
  write deadline (`WithWriteTimeout`, at most 30 s) only while it is
  written; data the kernel has taken is otherwise retransmitted for the
  kernel's time. A listener whose connections are not TCP relies on its
  own transport. Where the 30 s bound is not met (OpenBSD, Windows before
  10 version 1709, data the station does not acknowledge outside Linux,
  a listener that is not TCP), set `WithPingInterval(d)`: a station that
  stopped answering is then noticed within about 2d (the next ping, then
  its pong deadline of at most `d`) on any platform.
  With one or two stations (a share of one), a station that reconnects
  from the same address is admitted once its previous connection is
  detected closed (within about 30 s, or sooner with a ping interval).
- **A `tls.Config` callback that ignores its context holds its place.**
  With `WithTLS` on its own listener the server counts the TLS handshakes
  (`WithMaxStations`, and the source's share) and closes the connection at
  `WithHandshakeTimeout` from accept, but Go cannot stop a `GetCertificate` or
  `VerifyPeerCertificate` that does not return: its goroutine and its
  place stay taken until it returns. A `Server` mounted in an
  `http.Server` of the application leaves the TLS handshake to that
  server.
- **A decision that blocks holds its connection's dispatcher for the
  response timeout.** An incoming message's decision is waited for at most
  the response timeout, then refused (`DecisionTimedOut`); Go cannot stop
  the callback, which keeps a unit of the bounded decisions until it
  returns (the server's `WithMaxStations`, an eighth per station; the
  client's 16). While a station's share is taken, its messages are refused
  at once. An outgoing message's decision runs on the caller's goroutine,
  with the caller's context, and is not bounded by the library.
- **A SEND delivered after the connection ended is still decided.** The
  SENDs received before the end are delivered after it (`Drain`), and the
  message authorizer is asked about each first, with a context the end
  does not cancel; an authorizer that wants to refuse them after the end
  checks the peer (`Done`, `Err`).
- **A client state handler that blocks loses the oldest changes.** It
  holds no lock of the client, and the supervisor does not wait for it: a
  lost connection is recorded and redialled while it runs. The changes
  after it wait; past 16 the oldest is dropped, logged at Warn and counted
  (`Stats().StateChangesDropped`), and `Connect` fails with `ErrBusy`.
  When it runs on the goroutine of `Connect`, that `Connect` returns once
  it does; `Close` reports `Closed` from a goroutine of the library, and
  neither `Close` nor `Done` waits for it: a state handler still running
  then is counted (`Stats().StateHandlersAbandoned`).
- **Observations are dropped when their delivery falls behind.** Metrics,
  frame and decision observers and log records are delivered from one
  bounded queue per client or server (1024 entries, 4 MiB); a callback or
  log handler slower than what is observed loses what does not fit. The
  loss is counted (`Stats().ObservationsDropped`) and logged at Warn
  before the next delivery, but the facts themselves are gone. So is what
  is still queued when the client's `Close` or the server's `Shutdown`
  reaches its bound (500 ms), or when the server's `Close` returns:
  counted, not announced. Security facts are delivered apart, and the
  last 32 places are kept for them, but they can still be lost to each
  other (counted in `Stats().SecurityObservationsDropped`); the reports of refusals made
  before the `Authenticator` are counted, not delivered, past an eighth of
  the queue per source and reason (`Stats().ObservationsCoalesced`).
  [OBSERVABILITY.md](OBSERVABILITY.md#what-can-be-lost) lists the
  classes.
- **A message over `WithMaxMessageSize` is not a typed fact.** The
  WebSocket library closes the connection with 1009 and returns an error
  of no exported type; the connection's end is reported
  (`OnDisconnect`, wrapping `ErrConnectionLost`), but not as a size limit
  reached, since telling it apart would mean matching the error's text.
- **A wrapped dispatcher hides the SENDs.** 2.1 SENDs reach a dispatcher
  only when it implements `ocpp.SendDispatcher`; a dispatcher wrapped in
  an application type that does not forward `DispatchSend` has its SENDs
  dropped after the authorizer allowed them, logged at Warn; `New` warns
  when the 2.1 dispatcher lacks it
  ([OBSERVABILITY.md](OBSERVABILITY.md#security-relevant-facts)).

## Platform differences

- **The range of an integer field is that of the platform's `int`.** The
  generated types hold every schema `integer` in a Go `int`: 64 bits on
  64-bit builds, 32 bits on 32-bit builds (`386`, `arm`, `mips`, `mipsle`).
  A number above 2,147,483,647 or below −2,147,483,648 decodes on a 64-bit
  build and is refused with `TypeConstraintViolation` on a 32-bit build, so
  a 64-bit and a 32-bit build can answer the same message differently. A
  number beyond 64 bits is refused on every build, and so is one beyond
  ±2^53 written with a zero fractional part (`9223372036854775807.0`).
  Outgoing values are not checked against a range: an application on a
  64-bit build can send a value that a peer holding integers in 32 bits
  refuses. What the OCA specification text defines for integers is to be
  checked ([ARCHITECTURE.md](ARCHITECTURE.md#implementation-choices)). An
  application that wants 32 bits on every build checks its integer fields
  in its handlers and before it sends them. The tests run with a 32-bit
  `int` as `386` only (nightly, `TestIntegerRange` pins the boundaries);
  the other 32-bit architectures are not tested.

## Verification

- Independently tested against the reference builds of
  [otfabric/ocpp-interop](https://github.com/otfabric/ocpp-interop), pinned by
  digest, as listed in [INTEROPERABILITY.md](INTEROPERABILITY.md#status).
  Interoperability does not establish conformance: implementations can share a
  misreading.
- Not covered by any independent implementation:
  - The station-initiated 2.1 messages that CitrineOS refuses have no second
    CSMS, and CitrineOS's answers to the others are checked only against the
    schema.
- Not tested against commercial charging stations or CSMS products.
- Certification: none. OCA certification has not been attempted, and go-ocpp
  does not claim it.

## Known deviations

Deviations of peers, not of go-ocpp, are listed with their upstream sources in
[INTEROPERABILITY.md](INTEROPERABILITY.md).
