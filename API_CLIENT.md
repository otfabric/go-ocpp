# API Reference: package client (Charging Station)

`github.com/otfabric/go-ocpp/client` is the Charging Station role (OCPP 1.6:
Charge Point): it connects to a CSMS, sends CALLs, and answers the CSMS's
CALLs through a dispatcher. Shared types are in [API.md](API.md), the CSMS
role in [API_SERVER.md](API_SERVER.md), errors in [ERRORS.md](ERRORS.md).

## Contents

- [Quick start](#quick-start)
- [Constructor and URL](#constructor-and-url)
- [Methods](#methods)
- [Options](#options)
- [States and reconnection](#states-and-reconnection)
- [Security profiles](#security-profiles)
- [Errors by method](#errors-by-method)

## Quick start

```go
c, err := client.New("wss://csms.example.com/ocpp/CS001",
    client.WithHandler(ocpp.V201, ocpp201.ChargingStation(myHandler)), // answers the CSMS
    client.WithBasicAuth("CS001", password),                           // security profile 2
    client.WithCompression(),
    client.WithReconnect(client.DefaultReconnect()),
    client.WithPingInterval(30*time.Second),
)
if err != nil { ... }
if err := c.Connect(ctx); err != nil { ... }
defer c.Close()

boot, err := ocpp201.BootNotification(ctx, c, &ocpp201.BootNotificationRequest{
    Reason:          ocpp201.BootReasonPowerUp,
    ChargingStation: ocpp201.ChargingStationType{VendorName: "OTFabric", Model: "TestStation"},
})
```

The handler embeds `ocpp201.UnimplementedChargingStationHandler` and
implements the actions it supports; the others are answered `NotSupported`.
With handlers for several versions, the client offers all of them and the
CSMS picks one (`c.Version()` after `Connect`). Runnable programs are in
[examples](examples/README.md).

## Constructor and URL

```go
func New(rawURL string, opts ...Option) (*Client, error)
```

- `rawURL` is the CSMS's OCPP-J endpoint followed by `/` and the station
  identity, percent-encoded (`wss://host/ocpp/RDAM%7C123`). The identity
  is the last path segment.
- `wss://` is required; `ws://` needs `WithInsecureTransport` (security
  profile 1 on closed networks and tests).
- Credentials in the URL are refused; use `WithBasicAuth`.
- At least one version: `WithVersions` or `WithHandler`.
- Every refusal wraps `ocpp.ErrInvalidOption`. New does no I/O.

## Methods

```go
func (c *Client) Connect(ctx context.Context) error
func (c *Client) Call(ctx context.Context, action string, req, resp any) error
func (c *Client) Send(ctx context.Context, action string, req any) error // OCPP 2.1
func (c *Client) Close() error
func (c *Client) Shutdown(ctx context.Context) error
func (c *Client) SetReconnect(r *Reconnect) error
func (c *Client) ID() string            // the identity from the URL
func (c *Client) Role() ocpp.Role       // ocpp.ChargingStation
func (c *Client) Version() ocpp.Version // negotiated; zero before the first connection
func (c *Client) State() ocpp.State
func (c *Client) Done() <-chan struct{} // closed once the client is closed and its goroutines have returned
func (c *Client) Err() error            // the error of the last state change; ocpp.ErrClosed once closed
func (c *Client) Stats() Stats          // the client's own counts; calls no application code

type Stats struct {
    HandlersAbandoned                   uint64 // connections that ended while a handler or the interceptor ran
    StateHandlersAbandoned              uint64 // state handler calls running when Close closed the client
    StateChangesDropped                 uint64 // oldest state changes dropped past 16 waiting
    ObservationsDropped                 uint64 // observations the bounded queue could not hold, or left queued at Close
    SecurityObservationsDropped         uint64 // the security facts among them
    ObservationsAbandoned               uint64 // observation callbacks still running when Close stopped waiting
    AfterResponseRunning                int
    AfterResponseStarted                uint64 // registered in all
    AfterResponseRefused                uint64 // AfterResponse returned false (WithMaxAfterResponse)
    DecisionsRunning                    int    // the message authorizer's, abandoned ones included (at most 16)
    DecisionsRefused, DecisionsTimedOut uint64 // refused without asking; not decided in time
    DecisionsAbandoned                  uint64 // not decided when the connection ended
    SendsDropped                        uint64 // incoming SENDs past the queue while a CALL awaited its answer
}

const DefaultMaxAfterResponse = 64

func DefaultReconnect() Reconnect // 5 s + up to 10 s, doubled up to 5 times
type Reconnect struct{ WaitMinimum, RandomRange time.Duration; RepeatTimes int }

const (
    DefaultHandshakeTimeout = 30 * time.Second
    DefaultResponseTimeout  = 30 * time.Second
    DefaultMaxQueuedCalls   = 64
    DefaultMaxMessageSize   = 64 << 10
)
```

| Method | Behaviour |
|---|---|
| `Connect` | Dials once: TCP, TLS, the WebSocket handshake with the offered subprotocols. Returns nil when the connection is open. It does not retry; `WithReconnect` redials only after an open connection is lost. On a connected client it does nothing; while another `Connect` or a redial is in progress it waits for that one (until ctx ends) and returns its outcome. `Close` ends a `Connect` in progress with `ErrClosed`. A redirect from `wss://` to `ws://` is refused (the `*HandshakeError` carries the redirect's status); other redirects are followed as the HTTP client's policy allows. |
| `Call` | Sends a CALL and waits for its result. Calls from many goroutines are sent one at a time (one outstanding CALL per direction); up to `WithMaxQueuedCalls` wait, more get `ErrBusy`. Fails at once with `ErrNotConnected` while disconnected: nothing is queued. The typed call functions (`ocpp201.BootNotification(ctx, c, …)`) use it. |
| `Send` | OCPP 2.1 SEND: queued and returned at once, never answered, does not wait for the CALL slot. `ErrUnsupportedVersion` on other versions. |
| `Close` | Closes now: pending calls fail with `ErrClosed`, frames still queued or being written are dropped, reconnection stops. Final: a closed client does not connect again (make a new one, as a restarting station would). Safe to call more than once and from multiple goroutines: every call returns nil, and the one that closes returns once the connection's reader, writer and pinger have returned (within the bound of the closing handshake) and the redialling supervisor too, unless it is dialing (the dial runs the application's transport and TLS callbacks). It never waits for application code: a handler that runs (from a handler or not; counted, `Stats().HandlersAbandoned`), functions registered with `ocpp.AfterResponse`, the state handler (`Closed` is reported from a goroutine of the library; a call still running is counted, `Stats().StateHandlersAbandoned`). The observations queued before it returns (metrics, frame and decision observers, log records; not `OnConnect` and `OnDisconnect`, which go with the state handler) are delivered before it returns, within 500 ms: what is still queued then is dropped and counted (`Stats().ObservationsDropped`), and a callback still running is not waited for (counted, `Stats().ObservationsAbandoned`). None is delivered after it returns but that one; the supervisor reports no reconnection attempt after it. |
| `Shutdown` | Graceful close: new calls fail with `ErrClosed` and CALLs from the CSMS that have not started are no longer dispatched; it waits until what is in flight is done (calls already made have their answers, handlers that have started have answered, every queued frame, SENDs and answers included, is written), until ctx ends, or until the response timeout passes (the wait is never unbounded), then `Close`, delivering the observations within what remains of ctx (at most 500 ms). Returns `ctx.Err()` if ctx ends first, `context.DeadlineExceeded` if the response timeout passes (closed either way; a handler still running is counted, `Stats().HandlersAbandoned`). Called from a handler it waits for that handler, so until ctx ends or the response timeout passes: from a handler, use `Close`, or `Shutdown` in `ocpp.AfterResponse` (a station that accepts a Reset and restarts). |
| `SetReconnect` | Changes the back-off from the next attempt on, for a CSMS that sets the RetryBackOff variables (2.x OCPPCommCtrlr); nil stops reconnecting after the next loss. |
| `Done` | Closed when the client has ended: `Close` or `Shutdown` has closed it and the connection's reader, writer, pinger and dispatcher (with the handler it runs) and the redialling supervisor (with the dial it runs) have returned: when the `Close` that closes returns, or later, by the last of them to return; no goroutine of the library waits for them. Not for functions registered with `ocpp.AfterResponse`, the state handler or the observations. A lost connection does not close it: the client can connect again. |
| `Err` | The error of the last state change (the state handler is given each change's error): nil before the first `Connect` and while connecting or connected; while `Disconnected`, an error wrapping `ocpp.ErrConnectionLost` (and an `*ocpp.CloseError` when the CSMS sent a close frame) or the failed `Connect`'s error (wrapping `ocpp.ErrConnectFailed`); `ocpp.ErrClosed` from the moment `Close` sets `Closed`, and so after `Done` is closed. It does not take the client's lock: the state handler may call it. |

## Options

| Option | Default | Meaning |
|---|---|---|
| `WithVersions(v...)` | versions with a handler, newest first | Versions offered, in order of preference |
| `WithHandler(v, d)` | none: the CSMS's CALLs get `NotImplemented` | Dispatcher for the CSMS's CALLs on version `v`; for 2.1 SENDs it also implements `ocpp.SendDispatcher` (the ocpp21 dispatchers do) |
| `WithBasicAuth(user, pass)` | none | HTTP Basic credentials (security profiles 1 and 2); the user name must be the identity in the URL (2.x Part 2 A00) and contain no colon (RFC 7617 §2), or `New` refuses it |
| `WithTLS(cfg)` | system roots | Trust roots and client certificate (profile 3); MinVersion raised to TLS 1.2; rotation via `GetClientCertificate` |
| `WithHTTPClient(c)` | `http.DefaultClient` | Handshake HTTP client (proxies); not with `WithTLS`. Used through a copy that also refuses redirects from `wss://` to `ws://`; its own `CheckRedirect` applies to the rest. A handshake stalled after its response is bounded by the timeout and ctx only with an `*http.Transport` |
| `WithHeader(name, value)` | none | Extra handshake header (an API key for a proxy, a tenant); Authorization, Host, Connection, Upgrade and Sec-WebSocket-* are refused; not sent after a redirect to another host that is not a subdomain, as for Authorization |
| `WithInsecureTransport()` | off | Allow `ws://` |
| `WithCompression()` | off | Offer RFC 7692 compression (2.x CSMSs must support it); `ConnInfo.Compression` says whether the CSMS accepted it |
| `WithReconnect(Reconnect{…})` | off | Redial after a lost connection with the back-off of 2.x Part 4 §5.4; see `DefaultReconnect()` |
| `WithStateHandler(f)` | none | Called on every state change with its cause, after the change and without the client's lock, in order, one call at a time: on the goroutine of `Connect` unless a call is running, or on a goroutine of the library for the supervisor's changes and `Closed`. `State` and `Err` are current, possibly later than the change reported. May call `Call`, `Send`, `SetReconnect`, `Connect` (`ErrBusy` while a `Connect` reports Connecting) and `Close`. The supervisor never waits for it: at most 16 changes wait while it blocks; past that the oldest is dropped, logged at Warn and counted (`Stats().StateChangesDropped`), and `Connect` fails with `ErrBusy`. A panic is recovered and logged; a `runtime.Goexit` ends only its goroutine |
| `WithHandshakeTimeout(d)` | 30 s | Dial, TLS and WebSocket handshakes |
| `WithResponseTimeout(d)` | 30 s | Wait for a CALL's response (2.x: MessageTimeout of OCPPCommCtrlr) |
| `WithWriteTimeout(d)` | 10 s | Writing one message; then the connection is lost |
| `WithPingInterval(d)` | off | WebSocket ping every `d`; no pong within `d` loses the connection (WebSocketPingInterval). A ping is not counted while reading waits for room in the incoming queue (16 messages behind a slow handler or the rate limit; reading does not wait while a CALL of the client awaits its answer) |
| `WithMaxQueuedCalls(n)` | 64 | Calls waiting for the outgoing slot before `ErrBusy` |
| `WithMaxMessageSize(n)` | 64 KiB | Largest message accepted, after decompression; larger closes with 1009 |
| `WithMaxBadMessages(n)` | off | Close with 1008 after `n` malformed frames |
| `WithIncomingRateLimit(perSecond, burst)` | off | Dispatch at most this many of the CSMS's CALLs and SENDs a second; the rest wait, and once 16 are queued reading waits too, unless a CALL of the client awaits its answer: then reading goes on, and up to 256 messages (or 16 times the message size limit) more are queued; past that a SEND is dropped, logged and counted (`Stats().SendsDropped`), and a CALL closes the connection with 1008. `perSecond` must be finite and not negative, or `New` returns `ErrInvalidOption` |
| `WithMaxAfterResponse(n)` | 64 (`DefaultMaxAfterResponse`) | Functions registered with `ocpp.AfterResponse` running at once; past it `AfterResponse` returns false and the function does not run |
| `WithLogger(l)` | silent | `*slog.Logger`; entries carry `component=ocpp.client`. Its handler is called from the bounded queue of observations (see `WithMetrics`) |
| `WithMetrics(m)` | none | `ocpp.Metrics`. `OnConnect` and `OnDisconnect` are reported in order with the state changes (as `WithStateHandler`); the others are called on a goroutine of the client from a bounded queue of observations (1024 entries, 4 MiB), never on the connection's goroutines or the supervisor; what does not fit is dropped and counted (`Stats().ObservationsDropped`), and the next delivery logs how many at Warn; decision observations and the log records of refused messages have a lane and a delivering goroutine of their own and the last 32 places (their losses: `Stats().SecurityObservationsDropped`) ([OBSERVABILITY.md](OBSERVABILITY.md#what-can-be-lost)). A method that panics is recovered and logged |
| `WithCallInterceptor(i)` | none | Wraps every outgoing CALL and SEND (tracing); not a decision point |
| `WithHandlerInterceptor(i)` | none | Wraps every incoming CALL and SEND, on the connection's dispatcher goroutine; recovered like a handler when it does not return normally (`InternalError`, `ErrHandlerPanic`) |
| `WithFrameObserver(f)` | none | Sees a copy of every frame, from the bounded queue of observations (see `WithMetrics`). A panic is recovered and logged |
| `WithMessageAuthorizer(a)` | none (every message goes on) | Decision point for every CALL and SEND of the CSMS, before its handler, and of the station, before it is sent ([API.md](API.md#decision-points)); nil makes `New` fail |
| `WithDecisionObserver(f)` | none | Receives every decision of the message authorizer (`ocpp.Decision`), from the bounded queue of observations (see `WithMetrics`); recovered when it panics |

## States and reconnection

```
Disconnected ──Connect──▶ Connecting ──▶ Connected ──lost──▶ Disconnected
                                   ▲                              │
                                   └──── WithReconnect: back-off ─┘
any ──Close / Shutdown──▶ Closed
```

- A lost connection is noticed, reported and redialled once its reader,
  writer and pinger have returned, also while a handler of that
  connection still runs: the handler runs on (counted,
  `Stats().HandlersAbandoned`; `Done` waits for it), and a handler of the
  new connection may run at the same time.
- On a lost connection, pending and queued calls fail with
  `ErrConnectionLost`; when the CSMS sent a close frame, the error also
  wraps an `*ocpp.CloseError` with its status (`Normal()` for 1000 and
  1001). Nothing is resent: the application decides what to
  send again (for transactions, 1.6 §4.3 / 2.x E04: the station's queue).
- The back-off before attempt n is
  `WaitMinimum · 2^min(n-1, RepeatTimes) + rand[0, RandomRange]`
  (2.x Part 4 §5.4).
- While reconnecting, `Call` fails with `ErrNotConnected`; the state
  handler and `Metrics.OnReconnectAttempt` report each attempt.
- `State` and `Err` can be read at any time, the state handler included,
  where they are the current values, possibly later than the change
  reported;
  `Done` is closed only in `Closed`, the final state.

## Security profiles

| Profile | Options |
|---|---|
| 1: Basic over `ws://` | `WithInsecureTransport()`, `WithBasicAuth(id, password)` |
| 2: TLS + Basic | `WithBasicAuth(id, password)`, `WithTLS(&tls.Config{RootCAs: …})` when the CSMS's CA is not in the system roots |
| 3: mutual TLS | `WithTLS(&tls.Config{RootCAs: …, Certificates: […]})` or `GetClientCertificate` |

The client has no option that turns TLS verification off; the
`tls.Config` given to `WithTLS` is used as given, so verification is what
that configuration says. See
[examples/security-profiles](examples/security-profiles) and
[SECURITY.md](SECURITY.md).

## Errors by method

```go
// The HTTP status of a refused handshake, wrapped next to ocpp.ErrConnectFailed.
type HandshakeError struct{ StatusCode int }
func (e *HandshakeError) Error() string // "HTTP 401 Unauthorized"
```

| Method | Errors (test with `errors.Is` / `errors.As`) |
|---|---|
| `New` | `ocpp.ErrInvalidOption` (also for a nil message authorizer) |
| `Connect` | `ocpp.ErrConnectFailed`, with a `*HandshakeError` (`StatusCode`) when the CSMS refused the handshake with an HTTP status other than 101 (a 101 whose upgrade is broken has none), and `ocpp.ErrUnsupportedVersion` when no subprotocol was agreed; `ocpp.ErrClosed` |
| `Call` | `*ocpp.CallError` (the CSMS answered with a CALLERROR), `ocpp.ErrTimeout` (no response within the response timeout; it also matches `context.DeadlineExceeded`), `ocpp.ErrNotConnected`, `ocpp.ErrConnectionLost`, `ocpp.ErrClosed`, `ocpp.ErrBusy`, `ctx.Err()` (the caller's own deadline does not match `ocpp.ErrTimeout`), `ocpp.ErrProtocol` (a response that does not decode), `ocpp.ErrNotAuthorized` (the message authorizer refused it; not sent) |
| typed call functions | as `Call`, and `*ocpp.ValidationError` (wraps `ocpp.ErrInvalidMessage`; a response failing validation also wraps `ocpp.ErrProtocol`), `ocpp.ErrWrongDirection`, `ocpp.ErrUnsupportedVersion` |
| `Send` | `ocpp.ErrUnsupportedVersion` (not 2.1), `ocpp.ErrNotConnected`, `ocpp.ErrClosed`, `ctx.Err()`, `ocpp.ErrNotAuthorized` |
| `Shutdown` | `ctx.Err()` |
| `SetReconnect` | `ocpp.ErrInvalidOption` |
| `Err` | nil while connecting or connected; while disconnected, an error wrapping `ocpp.ErrConnectionLost` (and an `*ocpp.CloseError` when the CSMS sent a close frame) or `ocpp.ErrConnectFailed`; `ocpp.ErrClosed` once closed |
