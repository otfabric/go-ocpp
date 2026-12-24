# API Reference: package server (CSMS)

`github.com/otfabric/go-ocpp/server` is the CSMS role (OCPP 1.6: Central
System): it accepts station connections, authenticates them before the
WebSocket upgrade, answers their CALLs through a dispatcher per version, and
gives the application a `Session` per station to call it. Shared types are
in [API.md](API.md), the station role in [API_CLIENT.md](API_CLIENT.md),
errors in [ERRORS.md](ERRORS.md).

## Contents

- [Quick start](#quick-start)
- [Server](#server)
- [Sessions](#sessions)
- [The connection handshake](#the-connection-handshake)
- [Authentication](#authentication)
- [Options](#options)
- [Shutdown](#shutdown)
- [Scaling out](#scaling-out)
- [Errors by method](#errors-by-method)

## Quick start

```go
srv, err := server.New(
    server.WithHandler(ocpp.V16, ocpp16.CentralSystem(my16)),   // one endpoint,
    server.WithHandler(ocpp.V201, ocpp201.CSMS(my201)),         // three versions
    server.WithHandler(ocpp.V21, ocpp21.CSMS(my21)),
    server.WithAuthenticator(server.BasicAuth(passwordOf)),      // profile 1/2
    server.WithTLS(tlsConfig),
    server.WithSessionHandler(onConnect, onDisconnect),
)
if err != nil { ... }
go srv.ListenAndServe(":8443") // or mount srv (an http.Handler) in your own server

// Later, from anywhere: call a station.
if s, ok := srv.Station("CS001"); ok {
    resp, err := ocpp201.GetVariables(ctx, s, &ocpp201.GetVariablesRequest{...})
}
```

Handlers embed `ocpp201.UnimplementedCSMSHandler` (1.6:
`UnimplementedCentralSystemHandler`) and implement what they support.
A handler may call the station back through its `p ocpp.Peer` while it
handles a CALL (GetConfiguration while handling BootNotification).
Runnable programs: [examples/csms](examples/csms) and the
[examples index](examples/README.md).

## Server

```go
func New(opts ...Option) (*Server, error)

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) // mount anywhere; identity = last path segment
func (s *Server) ListenAndServe(addr string) error                // returns ocpp.ErrClosed after Shutdown/Close
func (s *Server) Serve(ln net.Listener) error
func (s *Server) ServeWith(hs *http.Server, ln net.Listener) error // the application's http.Server, with Serve's accounting
func (s *Server) Shutdown(ctx context.Context) error
func (s *Server) Close() error
func (s *Server) Station(id string) (*Session, bool) // registered just after the handshake: see WithSessionHandler
func (s *Server) Stations() []*Session
func (s *Server) Versions() []ocpp.Version
func (s *Server) Stats() Stats // the server's own counts; calls no application code

type Stats struct {
    Sessions, Lingering                    int    // registered; ended with application code still running
    HandlersAbandoned                      uint64 // connections that closed while a handler or the interceptor ran
    ConnectionsAbandoned                   uint64 // connections not closed when Shutdown or Close stopped waiting
    ObservationsDropped                    uint64 // observations the bounded queue could not hold, or left queued at Shutdown or Close
    SecurityObservationsDropped            uint64 // the security facts among them
    ObservationsCoalesced                  uint64 // reports of refusals before the Authenticator counted, not queued
    ObservationsAbandoned                  uint64 // observation callbacks still running when Shutdown or Close stopped waiting
    SessionHandlersAbandoned               uint64 // onConnect and onDisconnect calls still running when Shutdown or Close stopped waiting
    AfterResponseRunning                   int
    AfterResponseStarted                   uint64 // registered in all
    AfterResponseRefused                   uint64 // AfterResponse returned false (WithMaxAfterResponse)
    DecisionsRunning                       int    // the message authorizer's, abandoned ones included
    DecisionsRefused, DecisionsTimedOut    uint64 // refused without asking; not decided in time
    DecisionsAbandoned                     uint64 // not decided when the connection ended
    AuthenticationsRunning                 int    // Authenticator calls that have not returned
    AuthenticationsAbandoned               uint64 // stations refused without the Authenticator's decision
    TLSHandshakesRunning                   int
    TLSHandshakesAbandoned                 uint64 // closed at the handshake timeout, Shutdown or Close
    SendsDropped                           uint64 // incoming SENDs past the queue while a CALL awaited its answer
    ConnectionsPending                     int    // own listener: accepted, request not yet at the handler (TLS handshakes included)
    ConnectionsRefused                     uint64 // own listener: closed at accept (WithMaxStations pending, or the source's share)
    ConnectionsTimedOut                    uint64 // own listener: request not at the handler within the handshake timeout of accept
    PendingConnectionsClosed               uint64 // own listener: pending connections closed by Shutdown or Close
    SourceShareRefused                     uint64 // requests refused with 503: the source held its share
}

type ReplacePolicy uint8 // ReplaceExisting (default), RejectNew

const (
    DefaultHandshakeTimeout = 10 * time.Second
    DefaultResponseTimeout  = 30 * time.Second
    DefaultMaxQueuedCalls   = 64
    DefaultMaxMessageSize   = 64 << 10
    DefaultMaxStations      = 10000
    DefaultMaxAfterResponse = 1024

    DefaultKeepAliveIdle     = 15 * time.Second // TCP keep-alive of the own listener's connections
    DefaultKeepAliveInterval = 5 * time.Second
    DefaultKeepAliveCount    = 3
    DeadPeerBound            = DefaultKeepAliveIdle + DefaultKeepAliveCount*DefaultKeepAliveInterval // 30 s
    ReplacedDrain            = 2 * time.Second // a replaced session's connection is closed within it
)

func WithTCPKeepAlive(cfg net.KeepAliveConfig) Option // only shorter than the default
```

- A `Server` is an `http.Handler`: mount it under any path (`/ocpp/`) in an
  application's `http.Server`, behind its middleware. It then counts a
  connection from `ServeHTTP` on: its source's share
  (`WithMaxStationsPerSource`) covers the request and the session, but the
  TLS handshake and the request headers are the application's to bound
  (`ReadHeaderTimeout`, and nothing counts them), as are the callbacks of
  the application's `tls.Config` and the TCP keep-alive of its
  connections. To have them counted and bounded too, serve the
  application's `http.Server` with `ServeWith`.
- The cipher suites are the `tls.Config`'s. OCPP 2.0.1 and 2.1 require a
  CSMS to support `TLS_RSA_WITH_AES_128_GCM_SHA256` and
  `TLS_RSA_WITH_AES_256_GCM_SHA384` beside the two ECDHE-ECDSA AES-GCM
  suites (A00.FR.318, as the OCA *Security Operations Guide* v1.0
  reproduces it), and Go has left the `TLS_RSA` suites out of its default
  list since Go 1.22: a CSMS that must offer them names them in
  `CipherSuites`. TLS 1.3 suites are not configurable.
- `ListenAndServe`, `Serve` and `ServeWith` accept the connections
  themselves. Each connection counts from accept until its request reaches
  the handler: at most `WithMaxStations` such connections at a time, TLS
  handshakes included (`Stats().ConnectionsPending`). For as long as it is
  open, whatever it is doing (TLS handshake, request headers, the
  `Authenticator`, a session, a session that ended while its application
  code runs), it also counts against its source's share
  (`WithMaxStationsPerSource`). A connection past either is closed at once,
  counted (`Stats().ConnectionsRefused`) and reported to
  `Metrics.OnConnectFailed` (`ErrStationLimit`) and the log, as a refusal
  before the `Authenticator` ([OBSERVABILITY.md](OBSERVABILITY.md#what-can-be-lost)).
  One deadline, `WithHandshakeTimeout` from accept, bounds the TLS
  handshake and the request headers together, however slowly their bytes
  arrive: a connection whose request has not reached the handler then is
  closed and counted (`Stats().ConnectionsTimedOut`). A connection that
  waits for its next request (keep-alive) is counted again, with a
  deadline from then. With `WithTLS` (at least TLS 1.2) each handshake
  runs on a goroutine of its own; its context ends at the deadline,
  `Shutdown` or `Close`, and its connection is closed then, also while a
  `tls.Config` callback (`GetCertificate`, `VerifyPeerCertificate`, …)
  ignores the context; that callback keeps its place until it returns. A
  handshake that fails is reported the same way. `Serve` and
  `ListenAndServe` run an `http.Server` of their own, with `IdleTimeout`
  at the handshake timeout; they log `listening`. Several listeners may
  serve one `Server`. A refused handshake is answered with
  `Connection: close`, mounted or not.
- Every connection they accept from a TCP listener gets a TCP keep-alive
  below TLS (15 s idle, then 3 probes 5 s apart; `WithTCPKeepAlive` may
  only shorten it) and, on Linux, a `TCP_USER_TIMEOUT` of the same 30 s:
  a station that stopped answering is noticed within `DeadPeerBound`, also
  while data to it is unacknowledged. Writes (`WithWriteTimeout`, at most
  `DeadPeerBound`) and pongs (at most the write timeout) have deadlines
  too. With one or two stations (a share of one), a station that
  reconnects from the same address is admitted once its previous
  connection is detected closed (within about 30 s, or sooner with a ping
  interval). OpenBSD sets no keep-alive value per connection (its
  system-wide values apply: about 2 h 10 min by default) and Windows
  before 10 version 1709 cannot set the count (10 probes: 65 s); the
  first such connection is logged at Warn. There, and for data a station
  does not acknowledge outside Linux, `WithPingInterval(d)` bounds the
  detection at about 2d ([LIMITATIONS.md](LIMITATIONS.md)). A listener
  whose connections are not TCP relies on its own transport to notice a station that stopped answering; its connections
  count against their source's share all the same.
- `ServeWith(hs, ln)` serves the application's `http.Server` on `ln` with
  that accounting. `hs.Handler` may be the application's own (a mux, a
  check before it passes requests to the `Server`; nil means the
  `Server`): its connections count against their source's share until they
  close, whichever handler answered them. `ServeWith` sets `hs.ConnState`
  to a function that follows the connections and then calls the
  `ConnState` `hs` had; with `WithTLS` it runs the TLS handshake itself
  (`hs.TLSConfig` is not used). `Shutdown` and `Close` close `hs` and the
  pending connections (`Stats().PendingConnectionsClosed`); `ServeWith`
  then returns `ocpp.ErrClosed`. A nil `hs` is `ocpp.ErrInvalidOption`.
- `New` needs at least one `WithHandler` and exactly one of
  `WithAuthenticator` and `WithoutAuthentication`; refusals wrap
  `ocpp.ErrInvalidOption`.

## Sessions

```go
func (s *Session) ID() string
func (s *Session) Role() ocpp.Role // ocpp.CSMS
func (s *Session) Version() ocpp.Version
func (s *Session) Call(ctx context.Context, action string, req, resp any) error
func (s *Session) Send(ctx context.Context, action string, req any) error // OCPP 2.1
func (s *Session) Close() error
func (s *Session) Shutdown(ctx context.Context) error // graceful Close
func (s *Session) Done() <-chan struct{}
func (s *Session) Err() error // ocpp.ErrClosed, server.ErrReplaced, or wraps ocpp.ErrConnectionLost
func (s *Session) SessionID() string     // unique per connection (a UUID), in logs as session_id
func (s *Session) RemoteAddr() string
func (s *Session) ConnectedAt() time.Time
func (s *Session) TLS() *tls.ConnectionState // nil without TLS; the client certificate for profile 3
func (s *Session) Compression() bool         // permessage-deflate negotiated (the station offered it)
```

- A `Session` is an `ocpp.Peer`: pass it to the typed call functions. It
  belongs to one connection; after a reconnect, `Station(id)` returns the
  new one.
- `Call` behaves as the client's: one outstanding CALL per station, up to
  `WithMaxQueuedCalls` waiting, `ErrBusy` beyond.
- `Done` is closed when the connection has ended and the session's reader,
  writer, pinger and dispatcher have returned, the dispatcher with the
  handler it was running; `Err` then says why. Functions registered with
  `ocpp.AfterResponse` are not waited for: they may still run, and what
  they call on the session then fails.
- `Close` is safe to call more than once and from multiple goroutines:
  every call returns nil, once the connection is closed and the reader,
  writer and pinger have returned (within the bound of the closing
  handshake), and the dispatcher too unless a handler is running: `Close`
  does not wait for a handler, from a handler or not. The session is
  removed, and its end reported, when its connection has closed, also
  while a handler of it still runs.

## The connection handshake

For each upgrade request, in this order:

| Step | Refusal |
|---|---|
| Step | Refusal | `OnConnectFailed` error wraps |
|---|---|---|
| Identity: the last path segment, percent-decoded | none or empty: HTTP 404 | `ErrInvalidIdentity` |
| Version: the first subprotocol of the station's offer that has a handler | (decided here, refused below) | |
| 2.x identity rules: identifierString, at most 48 characters, no ":" (2.x Part 4 §3.1.1) | HTTP 400 | `ErrInvalidIdentity` |
| Origin header of another host (browsers), unless `WithOriginPatterns` | HTTP 403 | `ErrOriginRefused` |
| Authentication (`Authenticator`) | `ErrUnknownStation`: HTTP 404; a `*StatusError`: its code; any other error: HTTP 401 with `WWW-Authenticate`; a panic or `runtime.Goexit` (also of the refusal's error while the server reads it): HTTP 500; no decision within the handshake timeout, before `Shutdown` or `Close` began, or before the station's request ended: HTTP 503 at once (the call runs on and is counted, `Stats().AuthenticationsAbandoned`) | `ErrNotAuthenticated` and the authenticator's error (and `ocpp.ErrHandlerPanic`); for the 503, `ocpp.ErrTimeout` (`ocpp.DecisionTimedOut`) at the handshake timeout, `ocpp.ErrDecisionEnded` (`ocpp.DecisionEnded`) otherwise |
| No subprotocol in common | the handshake completes without a subprotocol and the connection is closed (OCPP-J 1.6 §3.1.2; 2.x Part 4 §3.2) | `ocpp.ErrUnsupportedVersion` |
| Shutting down | HTTP 503 | `ocpp.ErrClosed` |
| Same identity connected, `RejectNew` | HTTP 409 | `ErrAlreadyConnected` |
| The request's source holds its share of requests and sessions (`WithMaxStationsPerSource`), checked before the `Authenticator`; on its own listener the connection is closed at accept instead once the source holds its share of connections | HTTP 503, `Connection: close`, the body not read | `ErrStationLimit` |
| `WithMaxStations` reached, by sessions or by requests waiting for the `Authenticator` | HTTP 503 | `ErrStationLimit` |
| WebSocket upgrade, compression accepted when offered | — | the upgrade's error |

Every refusal is logged at Warn (a failed authenticator at Error, with
its stack) and reported to `Metrics.OnConnectFailed` with the
`ConnInfo` known at that step: `StationID` and `RemoteAddr` always (no
`StationID` for a URL without one), `Version` once it is decided (the
zero `Version` when the station offered no supported subprotocol). With `ReplaceExisting` (the default) a station
that connects again replaces its session: the new one is registered first,
then the old one closed with `ErrReplaced`.

## Authentication

```go
type Authenticator interface {
    Authenticate(ctx context.Context, r ConnectRequest) error
}
type AuthenticatorFunc func(ctx context.Context, r ConnectRequest) error

type ConnectRequest struct {
    StationID    string
    Username     string
    Password     Secret // prints, marshals and logs as [redacted]; string(p) for the value
    HasBasicAuth bool
    TLS          *tls.ConnectionState // client certificates: profile 3
    RemoteAddr   string
    Request      *http.Request // headers, e.g. from client.WithHeader
}
type Secret string // fmt, encoding/json, encoding/xml and log/slog write "[redacted]"
func (s Secret) String() string
func (s Secret) GoString() string
func (s Secret) MarshalJSON() ([]byte, error) // the JSON string "[redacted]"
func (s Secret) MarshalText() ([]byte, error) // "[redacted]"
func (s Secret) LogValue() slog.Value          // "[redacted]"

func BasicAuth(lookup func(ctx context.Context, stationID string) (password string, ok bool)) Authenticator

func CertificateAuth() Authenticator          // profile 3: a verified client certificate whose CommonName is the identity
func AnyOf(auths ...Authenticator) Authenticator // accepts when one accepts: AnyOf(CertificateAuth(), BasicAuth(lookup))

// Refuse with a status of the authenticator's choice (400–599; others: 401).
type StatusError struct{ Code int; Err error }
func (e *StatusError) Error() string
func (e *StatusError) Unwrap() error

var ErrUnknownStation error // an authenticator's error for an unknown identity: HTTP 404
var ErrUnauthorized error   // BasicAuth's error for refused credentials: HTTP 401

// What OnConnectFailed's error wraps, by the step that refused.
var ErrInvalidIdentity error  // HTTP 404 (no identity) or 400 (not a 2.x identity)
var ErrOriginRefused error    // HTTP 403
var ErrNotAuthenticated error // the Authenticator refused or failed
var ErrAlreadyConnected error // RejectNew: HTTP 409
var ErrStationLimit error     // WithMaxStations or WithMaxStationsPerSource: HTTP 503, or closed at accept
```

- `BasicAuth` requires the user name to equal the station identity and
  compares passwords in constant time; an identity `lookup` does not know
  gets 404 (OCPP-J §3.2), wrong credentials 401.
- For profile 3, `CertificateAuth` admits a station whose verified client
  certificate's CommonName is its identity (the TLS handshake only proves
  the certificate is trusted). That comparison is an implementation choice
  of go-ocpp, not a rule traced to the OCA text
  ([ARCHITECTURE.md](ARCHITECTURE.md#implementation-choices)). For another
  mapping, a serial number in the CommonName for one, check
  `r.TLS.PeerCertificates[0]` in an `AuthenticatorFunc`.
- The `Authenticator` is the server's admission decision point, delegated:
  the application decides who a station is, the library applies the
  decision before the upgrade. It runs on a goroutine of its own for each
  station's HTTP request, for several stations at once, holding nothing of the
  server's (no lock), within a budget and a deadline: at most
  `WithMaxStations` requests wait for it at a time, and one source holds no
  more than its share (`WithMaxStationsPerSource`) of requests and
  sessions together; the next is refused with HTTP 503 (`ErrStationLimit`)
  without asking it. Behind a reverse proxy `RemoteAddr` is the proxy's, so the
  share is the proxy's: put a limit per client in front. Its context ends when
  the station leaves or `WithHandshakeTimeout` after it is called. One that
  does not return keeps its place in that budget, and in its source's share,
  until it does. `ConnectRequest` is the station's claim: `StationID` from
  the URL, the Basic credentials, the TLS state and the request.
- When it does not return normally it refuses: a panic is recovered, logged
  at Error with its stack, and answered with HTTP 500; a `runtime.Goexit`
  refuses the same way and ends the request's goroutine (the HTTP server
  closes the connection). An allow returned after its context ended (the
  station's request, or the handshake timeout), or after `Shutdown` or
  `Close` began, refuses with 503
  (`ocpp.ErrDecisionEnded`). Each decision is reported to
  `WithDecisionObserver` with `Info.StationID` and `Info.RemoteAddr`.
- What it grants: one session for the identity, which lasts until the
  connection ends. It is not asked again on that connection; to end a
  grant, close the session (`Station(id).Close()`). A message authorizer
  (`WithMessageAuthorizer`) decides per message on top of it.
- `AnyOf` combines them for a CSMS with stations on several profiles. It
  answers 404 only when every authenticator says the station is unknown.
- Handlers see how a station connected with `p.(*server.Session).TLS()`.
- Authentication runs before the upgrade, so a refused station never gets a
  session and cannot replace one.

## Options

| Option | Default | Meaning |
|---|---|---|
| `WithHandler(v, d)` | required | Dispatcher for stations' CALLs on version `v`; the versions accepted are those with one. For 2.1 SENDs it also implements `ocpp.SendDispatcher` (the ocpp21 dispatchers do) |
| `WithAuthenticator(a)` | required, or `WithoutAuthentication()` | Decides before the upgrade |
| `WithoutAuthentication()` | — | Accepts every identity: closed networks and tests only |
| `WithTLS(cfg)` | none | TLS for `ListenAndServe`, `Serve` and `ServeWith` (profiles 2 and 3; `ClientAuth`, `ClientCAs` for 3), with handshakes counted and bounded in time; a mounted `Server`'s TLS is the application's |
| `WithSessionHandler(onConnect, onDisconnect)` | none | Session start; session end with nil (local Close or Shutdown), `ErrReplaced`, or the cause. Both run on the goroutine of the station's HTTP request, onDisconnect after onConnect has returned and the connection has closed. Neither holds up the server: the session is removed, and its end observed, when its connection closes. `Shutdown` waits for both within its context and the response timeout, and counts a call it stops waiting for (`Stats().SessionHandlersAbandoned`); a session whose onConnect or onDisconnect still runs after it ended counts against `WithMaxStations` (`Stats().Lingering`). An onConnect that does not return normally (a panic or `runtime.Goexit`) is recovered and logged (Error), and the session goes on; so is onDisconnect, and the session is already removed then |
| `WithReplacePolicy(p)` | `ReplaceExisting` | Or `RejectNew` (HTTP 409) |
| `WithMaxStations(n)` | 10 000 | Simultaneous sessions, lingering ones included (ended, application code still running), and requests waiting for the `Authenticator`; then HTTP 503. On its own listener (`ListenAndServe`, `Serve`, `ServeWith`), also the connections whose request has not reached the handler, TLS handshakes included; past it the connection is closed. Also the message authorizer's decisions in progress on incoming messages (an eighth per station); past it a message is refused at once (`DecisionTimedOut`) |
| `WithMaxStationsPerSource(n)` | 1 with one or two stations; with three or more max(2, `WithMaxStations`/8), below the total | What one source (an IPv4 address, an IPv6 /64; every `RemoteAddr` that is not an IP address is one source) holds at once: its requests (waiting for the `Authenticator` included) and sessions, lingering ones and the replaced one of a replacement included, and on its own listener its connections from accept until they close. Past it a request is refused with HTTP 503 before the `Authenticator` is asked (`Stats().SourceShareRefused`), and a connection is closed at accept (`Stats().ConnectionsRefused`). A replacement counts against its own source; the replaced session is closed at once and gives its place back within `ReplacedDrain` (2 s), or when its application code returns. Must be below `WithMaxStations` when that is above 1, and not negative (`ocpp.ErrInvalidOption`) |
| `WithMaxAfterResponse(n)` | 1024 (`DefaultMaxAfterResponse`) | Functions registered with `ocpp.AfterResponse` running at once, an eighth per station; past it `AfterResponse` returns false and the function does not run |
| `WithOriginPatterns(p...)` | none | Hosts besides the server's own that a browser's Origin may name |
| `WithHandshakeTimeout(d)` | 10 s | The wait for the `Authenticator` (the station is refused with 503 then) and its context; the closing handshake with a station that offered no supported subprotocol; on its own listener, the TLS handshake and the request headers together, from accept, and an idle connection that was not upgraded: a connection that does not become a session is closed within it. Zero or negative is the default: no value makes it unbounded |
| `WithResponseTimeout(d)` | 30 s | Wait for a station's response |
| `WithWriteTimeout(d)` | 10 s | Writing one message to a station, and waiting for a pong; then its connection is lost. At most `DeadPeerBound` (30 s), or `ocpp.ErrInvalidOption` |
| `WithTCPKeepAlive(cfg)` | 15 s, 5 s, 3 probes | TCP keep-alive of the connections of `ListenAndServe`, `Serve` and `ServeWith` from a TCP listener; may only be shorter, enabled, with every value above zero (`ocpp.ErrInvalidOption`) |
| `WithPingInterval(d)` | off | WebSocket ping to every station every `d`; no pong within `d` or the write timeout, whichever is shorter, loses the connection. A ping is not counted while reading waits for room in the station's incoming queue (16 messages behind a slow handler or the rate limit; reading does not wait while a CALL of the server awaits its answer) |
| `WithMaxQueuedCalls(n)` | 64 | Calls per session waiting for the outgoing slot before `ErrBusy` |
| `WithMaxMessageSize(n)` | 64 KiB | Largest message accepted, after decompression; larger closes with 1009 |
| `WithMaxBadMessages(n)` | off | Close a station's connection with 1008 after `n` malformed frames |
| `WithIncomingRateLimit(perSecond, burst)` | off | Dispatch at most this many of a station's CALLs and SENDs a second; the rest wait (none is refused), and once 16 are queued reading waits too, unless a CALL of the server awaits its answer: then reading goes on, and up to 256 messages (or 16 times the message size limit) more are queued; past that a SEND is dropped, logged and counted (`Stats().SendsDropped`), and a CALL closes the connection with 1008. `perSecond` must be finite and not negative, or `New` returns `ErrInvalidOption` |
| `WithLogger(l)` | silent | `*slog.Logger`; entries carry `component=ocpp.server`. Its handler is called from the bounded queue of observations (see `WithMetrics`), the `http.Server`'s `ErrorLog` included |
| `WithMetrics(m)` | none | `ocpp.Metrics`, called on a goroutine of the server from a bounded queue of observations (1024 entries, 4 MiB), never on a connection's goroutines, the accept loop or an HTTP request's; what does not fit is dropped and counted (`Stats().ObservationsDropped`), and the next delivery logs how many at Warn; security facts have a lane and a delivering goroutine of their own and the last 32 places (their losses: `Stats().SecurityObservationsDropped`), and the reports of refusals before the `Authenticator` are counted, not queued, past an eighth of the queue per source and reason (`Stats().ObservationsCoalesced`; [OBSERVABILITY.md](OBSERVABILITY.md#what-can-be-lost)). A method that panics is recovered and logged |
| `WithCallInterceptor(i)`, `WithHandlerInterceptor(i)` | none | Wrap outgoing and incoming calls (tracing); not decision points. A handler interceptor runs on the session's dispatcher goroutine and is recovered like a handler when it does not return normally (`InternalError`, `ErrHandlerPanic`) |
| `WithFrameObserver(f)` | none | Sees a copy of every frame of every station, from the bounded queue of observations (see `WithMetrics`). A panic is recovered and logged |
| `WithMessageAuthorizer(a)` | none (every message goes on) | Decision point for every CALL and SEND of a station, before its handler, and of the server, before it is sent ([API.md](API.md#decision-points)); nil makes `New` fail |
| `WithDecisionObserver(f)` | none | Receives every decision of the `Authenticator` and the message authorizer (`ocpp.Decision`), from the bounded queue of observations (see `WithMetrics`); recovered when it panics |

## Shutdown

- `Shutdown(ctx)` stops accepting connections (new upgrades get 503) and
  drains every session: new CALLs and SENDs to stations fail with
  `ocpp.ErrClosed`, CALLs from stations that have not started are no longer
  dispatched (nor are malformed ones answered), SENDs from stations are
  still delivered but do not hold the drain, and what is in flight (a CALL
  awaiting its answer, a handler that started before the drain, a frame
  queued or being written) is finished, ctx ends, or the response timeout
  passes. It then closes every session with status 1001 (going away) and
  waits until their connections have closed (within the bound of the
  closing handshake) or ctx ends; a connection it stops waiting for is
  counted (`Stats().ConnectionsAbandoned`). The requests that wait for the
  `Authenticator` are refused with 503 when it begins. It then waits for the calls of the
  session handlers that run (onConnect, and onDisconnect, those of the
  sessions it closed included), until they have returned, ctx ends, or
  the response timeout passes (`WithResponseTimeout`; zero or negative
  means the default, 30 s, so the wait is never unbounded); each call
  still running then is counted once as abandoned
  (`Stats().SessionHandlersAbandoned`) and runs on. The library cannot
  tell the call it runs in: `Shutdown` called from a session handler waits
  for that call too, until ctx ends or the response timeout passes, and
  counts it (`Close` from a session handler returns at once). It does not
  wait for other application code: a handler still running. What still
  runs is counted
  (`Stats().Lingering`), and no goroutine of the library waits for it.
  The observations queued before it returns are delivered before it
  returns, within what remains of ctx and at most 500 ms; what is still
  queued then is dropped and counted (`Stats().ObservationsDropped`), and
  a callback still running is not waited for (counted,
  `Stats().ObservationsAbandoned`). Observations of what
  happens afterwards (a refusal, a session that ends later) are delivered
  as before. It returns nil when the connections have closed and no call
  of a session handler runs, and otherwise an error that matches
  `ocpp.ErrClosed` and ctx's error (`context.DeadlineExceeded` when the
  response timeout passed first); the server is closed either way.
  `ListenAndServe`, `Serve` and `ServeWith` then return `ocpp.ErrClosed`.
- `Close` closes without draining: frames still queued or being written
  are dropped, the requests waiting for the `Authenticator` are refused
  (503), the TLS handshakes in progress ended, and every other connection
  that is not a session closed (with `ListenAndServe`, `Serve` and
  `ServeWith`; those whose request had not reached the handler are counted,
  `Stats().PendingConnectionsClosed`, as by `Shutdown`), and it
  returns once the sessions' connections have closed, within the bound of the closing
  handshake (10 s); a connection that has not closed by then is counted
  (`Stats().ConnectionsAbandoned`). It does not wait for a handler still
  running (counted, `Stats().HandlersAbandoned`; each session's `Done`
  says when its dispatcher has returned). Each
  call of onConnect or onDisconnect that runs when it returns, the one it
  is called from included, is counted as abandoned
  (`Stats().SessionHandlersAbandoned`); the onDisconnect calls of the
  sessions it closes start later. Observations still queued when it returns are dropped and counted
  (`Stats().ObservationsDropped`), a callback that runs is counted as
  abandoned (`Stats().ObservationsAbandoned`); those of the sessions' ends,
  later, are delivered. It is
  safe to call more than once and from multiple goroutines, and returns
  nil.
- `Session.Shutdown(ctx)` is the same for one session: it drains it
  (within ctx and the response timeout), then closes it like
  `Session.Close`.
- Calls in flight on a closed session fail with `ocpp.ErrClosed`.

## Scaling out

A `Server` holds the sessions of its own process: `Station(id)` finds only
stations connected to it. To run several CSMS instances:

- Route each station to one instance at a time. A WebSocket stays on the
  instance that accepted it; a load balancer that balances connections
  (not requests) is enough, and stations reconnect elsewhere when an
  instance stops (`Shutdown` closes with 1001).
- Record where each station is connected in a shared store from the
  session handler (`WithSessionHandler`): the instance on connect, removed
  on disconnect unless the error is `ErrReplaced` (the station moved). Send
  a CALL to a station through the instance that holds it, for example over
  a message broker the application already runs.
- With `ReplaceExisting`, a station that reconnects to the same instance
  replaces its session there; one that reconnects to another instance
  leaves the old session to end by the TCP keep-alive (within
  `DeadPeerBound` on the server's own listener), `WithPingInterval`, or its
  next failed write.

The library itself needs no shared state, so instances are independent.

## Errors by method

| Method | Errors |
|---|---|
| `New` | `ocpp.ErrInvalidOption` (also for a nil `AuthenticatorFunc` or a nil message authorizer) |
| `ListenAndServe`, `Serve` | `ocpp.ErrClosed` after `Shutdown` or `Close`; listener errors |
| `Shutdown` | `ctx.Err()` |
| `Session.Call` | `*ocpp.CallError`, `ocpp.ErrTimeout` (it also matches `context.DeadlineExceeded`), `ocpp.ErrConnectionLost`, `ocpp.ErrClosed` (also `server.ErrReplaced`), `ocpp.ErrBusy`, `ctx.Err()` (the caller's own deadline does not match `ocpp.ErrTimeout`), `ocpp.ErrProtocol`, `ocpp.ErrNotAuthorized` (the message authorizer refused) |
| typed call functions on a session | as `Session.Call`, and `*ocpp.ValidationError`, `ocpp.ErrWrongDirection`, `ocpp.ErrUnsupportedVersion` |
| `Session.Send` | `ocpp.ErrUnsupportedVersion`, `ocpp.ErrClosed`, `ocpp.ErrConnectionLost`, `ctx.Err()`, `ocpp.ErrNotAuthorized` |
| `Session.Err` | nil while connected; `ocpp.ErrClosed`, `server.ErrReplaced`, or an error wrapping `ocpp.ErrConnectionLost` (and an `*ocpp.CloseError` when the station sent a close frame: `Normal()` when it closed on purpose) |
| `Authenticator` results | `ErrUnknownStation` → 404, `*StatusError` → its code, any other error → 401, a panic or `runtime.Goexit` → 500, no decision within the handshake timeout, or before the request ended or `Shutdown` or `Close` began → 503 at once; `OnConnectFailed` gets `ErrNotAuthenticated` wrapping the error |
