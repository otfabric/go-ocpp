# Security Policy

## Reporting a Vulnerability

If you find a security vulnerability in `go-ocpp`, please report it
responsibly.

**Do not open a public GitHub issue for security vulnerabilities.**

Instead, email **security@otfabric.io**, or open a private advisory on
GitHub: on the [Security](https://github.com/otfabric/go-ocpp/security) tab,
choose **Advisories**, then **Report a vulnerability**. Include a
description, the steps to reproduce, and the affected version.

## Supported Versions

| Version | Supported |
|---------|-----------|
| Latest release | Yes |
| Older releases | No |

Releases are listed in [RELEASE.md](RELEASE.md).

## Security Considerations

Implemented in the client and server (Phase 2); see
[ARCHITECTURE.md](ARCHITECTURE.md#security). In summary:

| Profile | Transport | Authentication |
|---|---|---|
| 1 | `ws://` | HTTP Basic. Needs an explicitly insecure option, and is for closed networks and tests only |
| 2 | `wss://` | HTTP Basic, and the server certificate |
| 3 | `wss://` | Client certificate (mutual TLS) |

- go-ocpp has no option of its own that turns TLS verification off, and
  never sets `InsecureSkipVerify`. The `tls.Config` an application passes
  with `client.WithTLS`, or on the transport of `client.WithHTTPClient`, is
  used as given, with TLS 1.2 as its minimum: verification is what that
  configuration says.
- The client refuses an HTTP redirect from `wss://` to `ws://` during the
  handshake, so that a CSMS (or what answers in its name) cannot move the
  station, and its Basic credentials, onto clear text. Redirects that keep
  TLS are followed; Go's HTTP client drops the Authorization header when
  one leads to another host, and the client drops the `WithHeader` headers
  in the same case.
- A server needs an authenticator, or an explicitly named option that turns
  authentication off. Authentication runs before the WebSocket upgrade.
- Credentials and authorization tokens are never logged, and never appear in
  error strings or metric labels. The password an `Authenticator` is given
  is a `server.Secret`: `fmt`, `encoding/json`, `encoding/xml` and the text
  and JSON handlers of `log/slog` write `[redacted]` for it, also inside a
  `ConnectRequest`; `string(r.Password)` gives the value.
- Frame size, station count, queue lengths and handshake time are bounded by
  default. With compression, the size limit applies after decompression, so
  a small compressed message cannot inflate past it.
- Every incoming payload is validated against its OCA schema before a
  handler sees it; unknown properties are refused where the schema closes
  the object, and so are `null` array elements and property names that
  appear twice in one object.
- Text is checked before it is decoded. A WebSocket text message that is
  not valid UTF-8 closes the connection with status 1007 (RFC 6455 §8.1),
  and a frame or payload that holds the `\u` escape of a surrogate without
  its pair is refused as malformed: a CALLERROR for a CALL, with its message
  ID when that is readable, and the format code for a payload that is
  validated on its own (`ValidateRequest`, `ValidateResponse`, a dispatcher
  called directly). `encoding/json` decodes both to U+FFFD; go-ocpp does
  not, so the strings a handler or a caller receives are the text that was
  sent. Strings of outgoing typed messages are written by `encoding/json`,
  which writes U+FFFD for bytes of a Go string that are not UTF-8
  ([API.md](API.md#packages-ocpp16-ocpp201-and-ocpp21)).
- On 2.x connections the server refuses station identities that are not
  identifierStrings of at most 48 characters without ":" (HTTP 400).
- The server refuses WebSocket upgrades whose browser Origin names another
  host (403), unless `WithOriginPatterns` allows it: a web page cannot
  open a station session in a user's browser.
- A handshake the server refuses (path, identity, authentication, limits)
  closes its connection, and on the server's own listener an idle
  connection that was not upgraded is closed after the handshake timeout:
  refused requests cannot hold idle keep-alive connections.
- `WithIncomingRateLimit` bounds how fast one station's CALLs reach the
  handlers.
- `WithWriteTimeout` (default 10 s) bounds a peer that stops reading;
  `WithPingInterval` detects half-open connections; `WithMaxBadMessages`
  closes a peer that keeps sending malformed frames. A ping is not counted
  while the connection's own reader waits for room in its incoming queue,
  and responses that match no CALL are not counted by `WithMaxBadMessages`
  ([LIMITATIONS.md](LIMITATIONS.md#bounds-left-to-the-application)).
- Application code that the library calls on a connection's goroutines
  (message authorizers, handlers, handler interceptors, functions
  registered with `ocpp.AfterResponse`) is recovered when it does not
  return normally (a panic, or `runtime.Goexit`) and logged with its stack;
  the connection goes on, and so do the other sessions. It is bounded and
  counted: an incoming message's decision is waited for at most the
  response timeout, within a budget per station; `AfterResponse` functions
  within `WithMaxAfterResponse`; a session whose application code still
  runs after it ended counts against `WithMaxStations`.
- No application code runs on a connection's reader, writer or pinger, on
  the accept loop, on the refusal of a connection or on `Shutdown`'s path:
  observations (metrics, frame observer, decision observer, log records)
  are delivered from a bounded queue by a goroutine of the library, and
  dropped and counted when it is full, so that one sink shared by every
  station cannot let one station's traffic stall another, the accepting
  of connections or `Shutdown` ([API.md](API.md#concurrency)). `Shutdown`
  waits for the server's session handlers, within its context and the
  response timeout (never unbounded), and counts a call it stops waiting
  for.
- Hardening tests cover slow handshakes, station floods, oversized
  messages, compression bombs, call floods, slow readers, half-open links
  and TLS refusals (expired, foreign-CA and missing client certificates,
  TLS below 1.2); the handshake, the engine and every dispatcher are
  fuzzed nightly.

### Decision points

The places where application code decides what a peer may do, and what
each decision grants (SEC-R02 of the otfabric engineering policy):

| Decision point | Layer | Kind | Asked about | Grants |
|---|---|---|---|---|
| `server.WithAuthenticator` (`Authenticator`) | WebSocket upgrade, before it | delegated: the library has no identity of its own | each upgrade request that passed the identity and Origin checks | one session for the identity, until its connection ends; not asked again on it |
| `server.WithMessageAuthorizer`, `client.WithMessageAuthorizer` (`ocpp.MessageAuthorizer`) | OCPP-J message: an incoming one after the frame is decoded, before the version package validates it and before the handler interceptor and the handler; an outgoing one after it is checked and encoded, before it is queued | supplemental: what it allows is still checked and handled as without it | each incoming CALL and SEND, each outgoing CALL and SEND | that one message; nothing beyond it |

Without them: the server needs an `Authenticator` or
`WithoutAuthentication()`, named as such; without a message authorizer
every message goes on as the protocol says, and authorization in OCPP
terms (an idToken's, through `Authorize`) is the handlers' business. The
handler interceptor and the call interceptor are for tracing; they are
not decision points.

For both:

- Set means in force: a nil `AuthenticatorFunc` or a nil message
  authorizer makes `New` fail; there is no option that sets one and
  leaves it off.
- Failure never grants. An error refuses. A panic or `runtime.Goexit`
  refuses, is logged at Error and reported as `DecisionFailed`. A decision
  that allows after the event that ends it refuses
  (`ocpp.ErrDecisionEnded`, `DecisionEnded`): for the authenticator the
  end of the station's request or the start of `Shutdown` or `Close`, for
  the message authorizer the end of the connection; either refuses a
  pending decision at once. A refusal whose error panics or calls
  `runtime.Goexit` while the library reads it still refuses: the
  authenticator's with HTTP 500, a CALL's with `InternalError`. `Drain` and `Shutdown` of a session do not end a
  pending message decision: what was received before the drain is decided
  and handled, the SENDs received before the end of the connection
  included, which are still delivered, and still decided, after it.
- Bounded in time: the message authorizer's decision about an incoming
  message is waited for at most the response timeout and then refused
  (`DecisionTimedOut`, counted in `Stats().DecisionsTimedOut`); the
  abandoned callback holds a unit of a budget (the server's
  `WithMaxStations`, an eighth per station; the client's 16) until it
  returns, and with none free a message is refused at once without asking
  (`Stats().DecisionsRefused`). The `Authenticator` is waited for at most
  the handshake timeout and then refused with HTTP 503
  (`DecisionTimedOut`, counted in `Stats().AuthenticationsAbandoned`);
  the abandoned call holds its place in `WithMaxStations` until it
  returns (`Stats().AuthenticationsRunning`), and its decision is
  ignored.
- Before the effect, on every path: an incoming message is decided before
  its handler on every version and for every action, including the 2.1
  SENDs and actions without a handler; an outgoing one before it is
  queued, for typed call functions and for `Call` and `Send` alike.
  Responses (CALLRESULT, CALLERROR, CALLRESULTERROR), malformed frames and
  the library's own answers (a CALLERROR for a malformed or invalid
  message, `NotImplemented`) are not decided: they answer something
  already decided, or grant nothing ([LIMITATIONS.md](LIMITATIONS.md#decision-points)).
- Refused as OCPP-J says: an upgrade with an HTTP status
  ([ERRORS.md](ERRORS.md#refused-connections)); a CALL with a CALLERROR
  (`SecurityError`, or the authorizer's `*ocpp.CallError`), whose text
  stays in the local log; a SEND by dropping it, since it has no answer; an
  outgoing message by not sending it.
- Identity: the authenticator gets the station's claim (the identity in
  the URL, Basic credentials, the TLS state) and decides what it proves;
  `BasicAuth` and `CertificateAuth` bind the identity to a credential,
  `WithoutAuthentication` to nothing. The message authorizer gets
  `ConnInfo` as established at admission: `StationID` is the admitted
  identity, `SessionID` is the library's, `RemoteAddr` is the network
  peer's (a proxy's, behind one) and proves nothing.
- Admission budget: at most `WithMaxStations` requests wait for the
  authenticator. One source (an IPv4 address, or an IPv6 /64, of the
  network peer; every peer address that is not an IP address is one
  source) holds at most its share (`WithMaxStationsPerSource`; by default
  1 with one or two stations and max(2, `WithMaxStations`/8) with more,
  always below the total when it is above one)
  of the requests and sessions together, whether its stations are
  authenticated or not (`WithoutAuthentication` included); past either the
  request is refused with HTTP 503 without asking. A connection that
  replaces a session counts against its own source; a call of the
  authenticator that outlives its request keeps its source's place until it
  returns; the replaced session
  is closed at once and keeps its place for at most `ReplacedDrain` (2 s)
  after it, whatever its station does, or for as long as its application
  code runs. Every TCP connection of the server's own listener has a TCP
  keep-alive (and, on Linux, `TCP_USER_TIMEOUT`) that notices a station
  that stopped answering within `DeadPeerBound` (30 s) on most platforms
  (see [LIMITATIONS.md](LIMITATIONS.md); `WithPingInterval` bounds it
  where that is not met); writes and pongs have deadlines within it. On the server's own
  listener (`ListenAndServe`, `Serve`, `ServeWith`) the share covers every
  connection from accept until it closes, TLS handshake and request
  headers included, and at most `WithMaxStations` connections wait for
  their request, within one deadline from accept. Behind a reverse proxy
  the source is the proxy, so the share then limits all stations behind it
  together: the application should limit per client in the proxy, in
  front of the server, and configure a share for the proxy.
- Goroutine and holds: the authenticator runs on a goroutine of its own,
  with a context derived from the request's that also ends at the
  handshake timeout and at `Shutdown` or `Close`, holding no lock of the
  server's; the station's request waits for it within those bounds. The
  message authorizer runs for an incoming message on the connection's
  dispatcher goroutine (one at a time: while it runs, the
  connection's next incoming message waits, outgoing calls do not), with
  the connection's context, and for an outgoing one on the caller's
  goroutine with the caller's context; it holds no lock either. It may
  call `Close` or `Shutdown` on its peer; the message is then refused.
- Every decision is reported to `WithDecisionObserver` (`ocpp.Decision`)
  and logged ([OBSERVABILITY.md](OBSERVABILITY.md#security-relevant-facts)),
  through the bounded queue of observations, in places that ordinary
  observations and floods of early refusals cannot take, by a goroutine
  that a blocked ordinary consumer does not hold up (OBS-R03); what is
  lost anyway is counted apart (`Stats().SecurityObservationsDropped`) ([OBSERVABILITY.md](OBSERVABILITY.md#what-can-be-lost)).

To end a grant: close the session (`Server.Station(id).Close()`); the
station must then be admitted again. A message authorizer that consults
state the application changes (a revoked station) applies the change from
the next message on.

### Deployment

- Use profile 2 or 3. Profile 1 sends the password in clear text.
- With `server.BasicAuth`, the user name must equal the station identity in
  the URL, and passwords are compared in constant time. For profile 3, check
  in the authenticator that the client certificate belongs to the identity
  in the URL (`ConnectRequest.TLS.PeerCertificates`); the TLS handshake only
  proves that the certificate is trusted.
- When the server is mounted in an application's `http.Server` that serves
  its listener itself, that server does the TLS: set its `TLSConfig`
  (`ClientAuth`, `ClientCAs` for profile 3) and `ReadHeaderTimeout`, and
  nothing of the library counts its connections before `ServeHTTP`. Serve
  it with `Server.ServeWith` instead to have them counted and bounded as on
  the server's own listener.
- Certificate rotation: supply a `tls.Config` with `GetCertificate`
  (server), `GetClientCertificate` (client) or `GetConfigForClient`. The
  library keeps no certificates of its own.
- Limits and their defaults: 10 000 stations, 64 KiB per message, 64 queued
  calls per connection, 30 s response timeout, 10 s for request headers on
  the server's own listener. Refusals are HTTP errors before the upgrade.
- An identity the authenticator does not know (`server.ErrUnknownStation`,
  which `server.BasicAuth` returns) is refused with HTTP 404, as OCPP-J
  recommends; wrong credentials with 401.
- Session replacement (`ReplaceExisting`, the default) happens only after
  authentication succeeds, so an unauthenticated client cannot evict a
  station.
- Origin checks: browsers send an `Origin` header; a WebSocket upgrade whose
  origin differs from the host is refused with 403, before the
  authenticator runs (the rules of coder/websocket). Stations do not send
  one.
- Every WebSocket closing handshake is bounded (10 s): a peer that does not
  complete it has its connection closed.
