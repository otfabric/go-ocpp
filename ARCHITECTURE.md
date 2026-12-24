# Architecture

Status: **Phase 6**. The root package, `ocppj`, the engine, the transport,
`client`, `server`, and the version packages `ocpp16` (OCPP 1.6J with the
Security Whitepaper extensions), `ocpp201` (OCPP 2.0.1) and `ocpp21` (OCPP
2.1, with SEND and CALLRESULTERROR) are implemented as described here.
Decisions that are hard to reverse are
recorded as ADRs in [docs/adr](docs/adr). Choices this document makes where
the specifications are silent are collected in
[Implementation choices](#implementation-choices).

## Contents

- [Layers](#layers)
- [Packages and import rules](#packages-and-import-rules)
- [Versions](#versions)
- [The OCPP-J codec](#the-ocpp-j-codec)
- [The engine](#the-engine)
- [Messages, handlers and calls](#messages-handlers-and-calls)
- [Client: the Charging Station role](#client-the-charging-station-role)
- [Server: the CSMS role](#server-the-csms-role)
- [Security](#security)
- [Observability](#observability)
- [Testing](#testing)
- [What the library does not do](#what-the-library-does-not-do)
- [Normative state transitions](#normative-state-transitions)
- [Implementation choices](#implementation-choices)

## Layers

```text
 application handlers and calls           (charging policy: not in this module)
──────────────────────────────────────────
 ocpp16 / ocpp201 / ocpp21                typed messages, validation,
                                          handler interfaces, call functions
──────────────────────────────────────────
 client            server                 the two roles: connecting, accepting,
                                          authentication, reconnect, sessions
──────────────────────────────────────────
 internal/engine                          one RPC endpoint per connection:
                                          correlation, scheduling, timeouts,
                                          dispatch, lifecycle
──────────────────────────────────────────
 ocppj                                    OCPP-J frames: encode, decode, limits
──────────────────────────────────────────
 internal/transport                       WebSocket messages (ADR 0002)
```

Both roles are built from the same engine. The only difference between a
client connection and a server session is which side opened the WebSocket.
After the handshake, both sides can send CALLs and both must answer them.

```text
Charging Station                      CSMS
  client.Client                         server.Session
       │──── WebSocket upgrade ───────────▶│
       │──── CALL BootNotification ───────▶│  handler: CSMS role
       │◀─── CALLRESULT ───────────────────│
       │◀─── CALL GetVariables ────────────│  session.Call
       │──── CALLRESULT ──────────────────▶│  handler: station role
```

## Packages and import rules

```text
go-ocpp/
├── *.go               package ocpp: Version, Peer, Caller, Dispatcher, CallError,
│                      sentinel errors, Metrics, interceptors, State,
│                      MessageAuthorizer, Decision
├── ocppj/             OCPP-J frame codec; error codes per version
├── ocpp16/            OCPP 1.6J messages, enums, validation, handlers (generated)
├── ocpp201/           OCPP 2.0.1, same shape
├── ocpp21/            OCPP 2.1, same shape (Phase 6); reuses nothing from ocpp201 at the type level (ADR 0001)
├── schemas/           the OCA JSON schemas, unmodified (CC BY-ND 4.0, ADR 0007)
├── client/            Charging Station role
├── server/            CSMS role
├── internal/
│   ├── engine/        the RPC endpoint shared by client and server
│   ├── hooks/         recovery of the callbacks reported in order (state handler, client OnConnect/OnDisconnect)
│   ├── obsq/          bounded asynchronous delivery of the observations (metrics, observers, log records)
│   ├── after/         the AfterResponse list of a handler, with its budget
│   ├── transport/     the WebSocket adapter (ADR 0002)
│   ├── gen/           the schema-to-Go generator (go generate in each version package)
│   ├── wire/          the runtime of the generated code
│   ├── jsontext/      the text check of frames and payloads (UTF-8, surrogate escapes)
│   ├── specsync/      refreshes schemas/ from the OCA download page (weekly check)
│   ├── schematest/    the schema conformance suite (tests only)
│   └── leakcheck/      the goroutine leak check of the tests (tests only)
├── e2e/               this module's client against this module's server
├── interop/           against otfabric/ocpp-interop images (build tag interop)
├── examples/          station16, csms16, station201, csms201, ...
└── docs/adr/          architecture decision records
```

The import rules are checked by a test (`imports_test.go`):

- The root package `ocpp` imports only the standard library.
- `ocppj` imports only `ocpp`, `internal/jsontext` and the standard library.
- `ocpp16`, `ocpp201` and `ocpp21` import `ocpp` and `internal/wire` (which
  imports `ocppj` and `internal/jsontext`), and never `client`, `server` or
  each other.
- `internal/jsontext` imports the standard library only.
- `internal/schematest`, the only importer of the reference JSON Schema
  validator, and `internal/leakcheck` are imported by tests only.
- `internal/hooks` imports `ocpp` and the standard library only.
- `client` and `server` import `ocpp`, `ocppj` and `internal/...`. They do not
  import any version package. A version is plugged in as an
  `ocpp.Dispatcher` (see below).
- Nothing imports `e2e`, `interop` or `examples`.

The version packages are named `ocpp16`, `ocpp201` and `ocpp21`, not `v16`,
`v201` and `v21`. A path element of the form `vN` looks like a Go module
major version suffix (`github.com/otfabric/go-ocpp/v16` would be a valid
path for major version 16 of this module), which confuses `go get` and
readers. See [ADR 0001](docs/adr/0001-package-layout.md). Each version is a
single package. Splitting messages and types into subpackages would only add
an import, because every message refers to the types.

## Versions

```go
package ocpp

type Version uint8

const (
    V16  Version = iota + 1 // subprotocol "ocpp1.6"
    V201                    // "ocpp2.0.1"
    V21                     // "ocpp2.1"
)

func (v Version) Subprotocol() string
func ParseSubprotocol(s string) (Version, bool)
```

A client offers a list of versions in order of preference. A server accepts
the versions it has handlers for and picks the first of the client's
offers that it supports. The chosen version is fixed for the life of the
connection and can be read from both ends (`Client.Version`,
`Session.Version`).

OCPP 1.6 and 2.x have different application models: connectors versus
EVSEs and connectors, Start/StopTransaction versus TransactionEvent,
configuration keys versus the component/variable device model. Each version
package uses its own specification's terms and types. Nothing translates one
version into another.

## The OCPP-J codec

Package `ocppj` is the frame codec. It does no I/O and can be fuzzed on its
own.

```go
package ocppj

type MessageType uint8 // Call=2, CallResult=3, CallError=4, CallResultError=5, Send=6

type Frame struct {
    Type        MessageType
    ID          string          // message ID
    Action      string          // Call, Send
    Payload     json.RawMessage // Call, CallResult, Send
    ErrorCode   ocpp.ErrorCode  // CallError, CallResultError
    Description string
    Details     json.RawMessage
}

type Limits struct{ MaxFrameSize int } // checked before parsing

func Decode(data []byte, v ocpp.Version, l Limits) (Frame, error)
func Encode(f Frame) ([]byte, error)
```

Decoding enforces what the version allows. For example, types 5 and 6 are
errors on a 1.6 or 2.0.1 connection, and message IDs are limited to 36
characters. A decode error says whether the message ID could still be
recovered, because that decides whether the engine can answer with a
CALLERROR or can only log and drop the frame (SPECIFICATIONS.md T9). The
error codes are constants of type `ocpp.ErrorCode` in the root package;
`ocppj.ErrorCodes(v)` and `ocppj.ValidErrorCode(v, code)` say which ones a
version defines, because 1.6 and 2.x differ: `FormationViolation` in 1.6 is
`FormatViolation` in 2.x, 1.6 spells `OccurenceConstraintViolation` with one
"r", and 2.x adds `MessageTypeNotSupported` and `RpcFrameworkError`.

The payload stays `json.RawMessage` at this layer. Typed decoding and
validation belong to the version packages.

`Decode` also checks the text of the whole frame, payload included
(`internal/jsontext`): it must be valid UTF-8, and a `\u` escape of a
surrogate must be half of a pair. `encoding/json` accepts both and decodes
them to U+FFFD, so that the message ID, the action or a string of the
payload would not be the text that was received; such a frame is malformed
instead, and is answered or dropped like any other malformed frame
([Implementation choices](#implementation-choices)). The transport refuses a
text message that is not UTF-8 before that, with WebSocket status 1007, and
`internal/wire` applies the same check to a payload that is validated on
its own. A `Frame` owns its memory: `Decode` copies what it keeps, and
`Encode` copies what it writes.

## The engine

`internal/engine` implements one RPC endpoint over one WebSocket connection.
`client.Client` owns one engine at a time (a new one after each reconnect:
the supervisor redials once the old one's reader, writer and pinger have
returned, `IODone`, without waiting for a handler its dispatcher still
runs). `server.Session` owns exactly one.

```text
             ┌──────────── engine.Endpoint ──────────────┐
 transport ─▶│ reader ──▶ responses ──▶ pending call (≤1) │──▶ Call returns
             │    │                                       │
             │    └────▶ incoming CALLs ──▶ dispatcher ───│──▶ ocpp.Dispatcher
 transport ◀─│ writer ◀── outbound queue (bounded) ◀──────│◀── Call / results
             └───────────────────────────────────────────┘
```

- **Reader.** One goroutine reads frames. It checks the size limit, decodes
  the frame, then routes it. Responses go to the pending call. Incoming CALLs
  and SENDs go to the dispatcher. Malformed frames get a CALLERROR or are
  dropped, as the version requires. When the dispatcher's queue is full (16
  messages) the reader waits for room and reads nothing meanwhile (no
  pong), unless a CALL of this end awaits its response: then it goes on
  reading, so that the response is never reported as a timeout, and queues
  what it reads beyond the 16, up to 256 messages or 16 times the frame
  size limit. Past that a SEND is dropped, logged and counted
  (`Stats().SendsDropped`; a SEND may be sent at any time, also while a
  CALL is outstanding), and a CALL closes the connection with 1008 (a
  peer has at most one outstanding) (`internal/engine/loops.go`
  `enqueue`).
- **Pinger.** With `WithPingInterval`, one goroutine sends a WebSocket ping
  every interval and gives the connection up when the pong does not arrive
  within it. A pong is read by the reader only, so a ping whose interval the
  reader spent, in whole or in part, waiting for room in the queue is not
  counted: the next one goes out an interval later.
- **Writer.** One goroutine writes, so the transport is never written
  concurrently. Its queue is bounded. Results of incoming CALLs take priority
  over new outgoing CALLs.
- **Outgoing CALLs.** At most one CALL is outstanding at a time (T6). Other
  callers wait in a bounded queue, in FIFO order, until the slot is free,
  their context ends, or the endpoint closes. A full queue returns `ErrBusy`.
  SEND frames (2.1) do not take the slot (T5): they have their own bounded
  queue and are written as soon as the writer is free. The slot is released
  when the response arrives, the request times out, or the connection
  closes.
- **Timeouts.** Each CALL has a response timeout (default 30 s, configurable
  per client or server). A CALL that times out returns `ErrTimeout`, an
  error that also matches `context.DeadlineExceeded`, and the slot is free
  again. A response that arrives later is dropped with a log
  entry and a metric (R4.5). When the caller's context ends first, `Call`
  returns `ctx.Err()` at once, but the CALL already on the wire keeps the
  slot until its response or its response timeout, as T6 requires. A CALL
  whose `Call` returned (timeout or context) before the writer took it is
  not sent at all, and its slot is free at once.
- **Incoming CALLs.** Incoming CALLs are dispatched one at a time, in arrival
  order, on a goroutine separate from the reader. The reader therefore keeps
  delivering responses while a handler runs. This prevents deadlock when a
  handler sends a CALL of its own: for example, a CSMS that sends
  GetConfiguration from inside its BootNotification handler. The handler
  context is cancelled when the connection closes.
- **Application code on the engine's goroutines.** The message authorizer,
  a handler, the handler interceptor around it, and the functions a
  handler registers with `ocpp.AfterResponse` (which run on a goroutine of
  their own per handled CALL, after the response is queued) are recovered
  where the engine calls them when they do not return normally, and logged
  with their stack. `recover` does not see `runtime.Goexit`, so each call
  site also records whether the code returned, in a deferred function: a
  CALL is answered by deferred code, so it is answered also after a
  `Goexit`. The authorizer, a handler or interceptor is then reported as
  `ErrHandlerPanic` and its CALL answered with `InternalError`; of the
  registered functions the next one runs. The endpoint goes on in each
  case: after a `Goexit` on the dispatcher a new dispatcher goroutine takes
  the next message, and after one in a registered function a new goroutine
  runs the rest. The client and server give the engine the frame
  observer, the metrics callbacks, the decision observer and the logger
  wrapped by `internal/obsq`, which posts each observation to a bounded
  queue and returns: no application code runs on the reader, writer or
  pinger. (Given an observer that is not wrapped, as the engine's own tests
  do, a `Goexit` in one ends the goroutine it ran on, and the engine then
  closes the connection as lost, 1011, `ErrHandlerPanic`, rather than leave
  it half served.) Each `AfterResponse` function holds a unit of a budget
  owned by the client or server (`engine.Limit`) until it returns; with
  none free it is not registered.
- **The message authorizer.** Asked for each incoming CALL and SEND on the
  dispatcher before the handler interceptor, and for each outgoing one in
  `Call` and `Send` before the call interceptor and the outgoing slot
  (`internal/engine/authorize.go`). It gets a copy of the payload. A
  refused incoming CALL gets a CALLERROR (`SecurityError` unless it
  returned a `*CallError`); a refused SEND is dropped; a refused outgoing
  message is not sent. An incoming message is decided on a goroutine of
  its own, holding a unit of a budget owned by the client or server, and
  the dispatcher waits for it at most the response timeout: past it, or
  with no unit free, the message is refused (`DecisionTimedOut`). The end
  of the connection refuses a pending decision at once, and an allow after
  it (`ErrDecisionEnded`).
- **Results before CALLs.** The writer sends queued results (CALLRESULT,
  CALLERROR) before an outgoing CALL taken at the same time, so that a
  CALL a handler starts after its response is queued (`AfterResponse`) is
  written after that response.
- **Incoming SENDs (2.1).** SENDs are dispatched in the same queue as CALLs,
  so a handler sees them in arrival order, to the dispatcher's
  `ocpp.SendDispatcher` method. Nothing is sent back (T5): an invalid SEND,
  an unknown action or a handler error is logged and passed to
  `Metrics.OnCallHandled`. A dispatcher without `DispatchSend` drops SENDs
  with a log entry.
- **CALLRESULTERROR (2.1).** When the response to a CALL does not decode or
  fails `Validate`, the endpoint answers it with a CALLRESULTERROR carrying
  the CALL's message ID and the violation's error code (T4), and the CALL
  fails. On 1.6 and 2.0.1 the CALL just fails. A CALLRESULTERROR received
  is logged and counted with `OnProtocolError`; the CALL it refers to has
  already completed.
- **Lifecycle.** An endpoint is created, then started once its owner has
  made it reachable, so that a handler calling back during the first frame
  finds it. `Close` is safe to call more than once and from multiple
  goroutines. It runs the WebSocket closing handshake,
  bounded to 10 s after which the connection is closed, and returns after the reader, the writer and the pinger have returned (`IODone`), and after the
  dispatcher too unless a handler is running (a `Close` must not wait for
  application code); `Done` is closed when the dispatcher,
  with its handler, has returned as well. No goroutine waits for the
  others: the last I/O goroutine to return closes `IODone` (after the
  owner's `OnIOEnd`, which removes a server's session and observes its
  end), and the last of all closes `Done` (and calls `OnDone`). Neither waits for the functions
  registered with `ocpp.AfterResponse`: they may call `Close` or `Shutdown`
  themselves, so a wait for them could not end, and what they call on an
  ended endpoint fails at once. Pending and queued calls fail with
  `ErrClosed` after `Close`, and with `ErrConnectionLost` when the
  connection breaks. A frame observer or a metrics callback must not call
  `Close`.

The default 30 s timeout is an implementation choice. OCPP 2.x lets the
CSMS configure the station's message timeout through the device model
(`OCPPCommCtrlr.MessageTimeout`). The engine does not read the device model;
the application passes the value in as an option.

## Messages, handlers and calls

The root package defines the small, version-neutral contracts that connect
the layers:

```go
package ocpp

// Peer is the other end of one connection, as seen from a handler.
type Peer interface {
    ID() string            // station identity
    Version() Version
    Caller
}

// Caller sends a CALL and waits for its result. req and resp are values
// of a version package (or json.RawMessage for raw use).
type Caller interface {
    Call(ctx context.Context, action string, req, resp any) error
}

// Dispatcher handles incoming CALLs of one version.
type Dispatcher interface {
    Dispatch(ctx context.Context, p Peer, action string, payload json.RawMessage) (json.RawMessage, error)
}

// CallError is a CALLERROR received or to be sent.
type CallError struct {
    Code        string
    Description string
    Details     json.RawMessage
}
```

Each version package is generated from the OCA schemas in `schemas/` by
`internal/gen` (ADR 0003), and holds:

1. A type for every request and response, and for every object and
   enumeration they use. Required fields are values; optional ones are
   pointers (`ocpp.Ptr` helps), or slices with `omitempty`. Enumerations are
   named string types with constants and a `Valid` method. Date-times are
   `time.Time`. Integers are `int`, with the range of the platform's `int`
   ([Implementation choices](#implementation-choices)). `customData` (2.x)
   is a `CustomData` that keeps the vendor's properties as raw JSON. OCPP
   1.6 defines its objects and enumerations inline; the generator names
   them after chapter 7 of the 1.6 specification (`IDTagInfo`,
   `ChargePointStatus`, `Measurand`, …).
2. Strict decoding and validation. `UnmarshalJSON` refuses a missing
   required property and, where the schema says `additionalProperties:
   false`, an unknown one. `Validate` checks every constraint the schemas
   use: enumerations, string lengths in characters, minimum, maximum,
   multipleOf, array sizes and absolute URIs. Failures are
   `*ocpp.ValidationError`, which carry the CALLERROR code of the version.
3. One call function per action. It checks the connection's version and
   the role that may send the action, validates the request, calls, and
   validates the response:

   ```go
   resp, err := ocpp16.BootNotification(ctx, c, &ocpp16.BootNotificationRequest{
       ChargePointVendor: "OTFabric",
       ChargePointModel:  "TestStation",
   })
   ```

4. One handler interface per role, with a method per action the role
   receives, and an `Unimplemented…Handler` to embed, which answers
   `NotSupported` for the methods an application does not override and
   keeps it compiling when methods are added:

   ```go
   type CentralSystemHandler interface {
       BootNotification(ctx context.Context, p ocpp.Peer, req *BootNotificationRequest) (*BootNotificationResponse, error)
       // ... every Charge Point → Central System action
   }

   func CentralSystem(h CentralSystemHandler) ocpp.Dispatcher
   func ChargePoint(h ChargePointHandler) ocpp.Dispatcher
   ```

   For 2.x the roles are `CSMSHandler`/`CSMS` and
   `ChargingStationHandler`/`ChargingStation`.
5. `Actions` (every action and the role that sends it), `ValidateRequest`
   and `ValidateResponse` (for raw payloads, e.g. ocppctl), and
   `coverage.json`, the coverage manifest, with the SHA-256 of every schema
   it was generated from.

A dispatcher decodes and validates each incoming CALL before a handler sees
it, and answers an invalid one with the CALLERROR its violation calls for:
`FormationViolation`/`FormatViolation` for structure and unknown properties,
`OccurenceConstraintViolation`/`OccurrenceConstraintViolation` for a missing
property or a wrong number of elements, `TypeConstraintViolation` for a
value of the wrong type, and `PropertyConstraintViolation` for a value
outside its constraints. An action the version defines but this role does
not receive is answered with `NotSupported`; an action the version does not
define with `NotImplemented` (OCPP-J 1.6 §4.2.3, 2.x Part 4 §4.3).

A handler returns either a response or an error. A `*ocpp.CallError` is sent
as is. Any other error is sent as `InternalError` with an empty description,
so that internal details do not leak to the peer, and is logged with its
full text. So is a nil response, or one that fails validation: that is a bug
of the application, which the peer should not receive.

The direction of every action comes from the specifications
(`internal/gen/directions.go`). A call function refuses an action the
connection's role does not send, for example a station sending
`RemoteStartTransaction`, with `ErrWrongDirection`. Raw calls are not
checked.

Vendor extensions use what the protocol defines: DataTransfer in every
version, and `customData` in 2.x. Raw use (`json.RawMessage` request and
response, and a raw `Dispatcher`) remains available for tools like ocppctl,
a proxy, or an application handling DataTransfer itself.

Validation is generated code, not a schema interpreter at runtime, and is
always on in the call functions and dispatchers. A test suite
(`internal/schematest`) checks it for every message against the schemas
and an independent JSON Schema validator: complete and minimal messages
are accepted and survive a round trip; every constraint, broken one at a
time, is refused by both, with the expected code. Exempting actions from
validation for a non-conforming peer is not implemented; it would be added
only per action and logged, never globally.

## Client: the Charging Station role

```go
c, err := client.New("wss://csms.example.com/ocpp/STATION001",
    client.WithVersions(ocpp.V201, ocpp.V16),           // offered in this order
    client.WithHandler(ocpp.V201, ocpp201.ChargingStation(h201)),
    client.WithHandler(ocpp.V16, ocpp16.ChargePoint(h16)),
    client.WithBasicAuth("STATION001", password),       // profile 2 with wss
    client.WithReconnect(client.DefaultReconnect()),
    client.WithStateHandler(func(s ocpp.State, err error) { ... }),
    client.WithLogger(logger),
)
if err != nil { return err }
if err := c.Connect(ctx); err != nil { return err }
defer c.Close()

resp, err := ocpp201.BootNotification(ctx, c, &ocpp201.BootNotificationRequest{...})
```

- The station identity is the last path segment of the URL (T2), and is
  checked when `New` is called.
- `Connect` dials, negotiates and returns when the connection is open or
  `ctx` ends. With reconnect enabled, a dropped connection is re-dialled
  with the back-off of 2.x Part 4 §5.4: RetryBackOffWaitMinimum plus up to
  RetryBackOffRandomRange, doubled up to RetryBackOffRepeatTimes times
  (`client.Reconnect`; `client.DefaultReconnect()` when the CSMS has set none).
  `Close` stops this.
- While disconnected, `Call` fails immediately with `ErrNotConnected`. The
  library has no queue of its own. The state handler tells the application
  when to stop and resume sending, and when to send BootNotification again.
  A pluggable offline queue will be added only if the implementation phases
  show a design that is common to most applications.
- The client implements `ocpp.Caller` and `ocpp.Peer`, so call functions
  accept it directly.

## Server: the CSMS role

```go
srv, err := server.New(
    server.WithHandler(ocpp.V16, ocpp16.CentralSystem(h16)),
    server.WithHandler(ocpp.V201, ocpp201.CSMS(h201)),
    server.WithAuthenticator(auth),                     // runs before the upgrade
    server.WithSessionHandler(onConnect, onDisconnect),
    server.WithMaxStations(1000),
)
http.Handle("/ocpp/", srv)                             // srv is an http.Handler

station, ok := srv.Station("STATION001")
if ok {
    _, err := ocpp201.Reset(ctx, station, &ocpp201.ResetRequest{Type: ocpp201.ResetImmediate})
}
```

- `Server` implements `http.Handler`. It takes the station identity from the
  last path segment, so it can be mounted under any prefix. `ListenAndServe`
  and `Serve(net.Listener)` are provided for applications without an HTTP
  server, and `ServeWith(*http.Server, net.Listener)` for an application
  with an `http.Server` of its own. All three accept the connections
  through one acceptor of the library (`server/handshake.go`): it counts
  every connection from accept until its request reaches the handler
  (`WithMaxStations` at a time, TLS handshakes included), closes it at
  `WithHandshakeTimeout` from accept if its request has not reached the
  handler by then, and charges it to its source (an IPv4 address, an IPv6
  /64; every address that is not an IP address is one source) until it
  closes. The `http.Server`'s `ConnState` hook tells it when a request
  reaches the handler and when a kept-alive connection waits again. It
  sets a TCP keep-alive (15 s, 3 probes 5 s apart) on every TCP
  connection below TLS, and on Linux `TCP_USER_TIMEOUT`, so that a station
  that stopped answering is noticed within `DeadPeerBound` (30 s), and
  with it the places its connection held.
- One share per source (`WithMaxStationsPerSource`, below
  `WithMaxStations`) counts what a source holds over a connection's whole
  life: the acceptor's connections, and in `ServeHTTP` the requests, also
  those waiting for the `Authenticator`, a call of the `Authenticator`
  that outlives its request until it returns, and the sessions until they
  are released (their application code included). A replacement takes a place
  of its own source; the replaced session is closed at once, its closing
  handshake cut short at `ReplacedDrain` (2 s), and it keeps its source's
  place until then, or until its application code returns. The default
  share is 1 with one or two stations and max(2, total/8) with more, so
  that with three or more a station can reconnect from the address of its
  open session. A request past the share is refused with HTTP 503 before
  the `Authenticator` and the replace policy; a connection past it is
  closed at accept. A `Server` mounted in an `http.Server` that serves its
  listener itself counts from `ServeHTTP` on.
- The versions offered are those that have a handler. A station that offers
  no supported subprotocol gets a completed handshake without one, and the
  connection is closed at once with status 1008 (T1; see the refusals
  below).
- The authenticator receives the identity, the Basic credentials if present,
  and the TLS connection state. It decides before the upgrade. A server must
  be given an authenticator, or `WithoutAuthentication()` (which exists for
  tests and closed networks and has that name for that reason). This
  prevents an open CSMS by omission.
- Each session is a `*server.Session` that implements `ocpp.Peer`.
  `Station(id)` and `Stations()` look sessions up.
- Session replacement: when an authenticated connection arrives for an
  identity that already has a session, the default `ReplaceExisting` policy
  registers the new session and then closes the old one, with WebSocket
  status 1008 and `server.ErrReplaced` as its `Err`. From that moment
  `Station(id)` returns only the new session. The old one may take up to the
  WebSocket closing handshake to end, and nothing can look it up meanwhile.
  Stations commonly reconnect before the CSMS notices that the old TCP
  connection is dead, and because authentication runs first, an
  unauthenticated client cannot use this to evict a station. `RejectNew`
  refuses the new connection with HTTP 409 instead. Whether a newer edition
  specifies this behaviour is to be checked (SPECIFICATIONS.md S4).
- Limits: the maximum number of stations (default 10 000, then HTTP 503), the
  message size (default 64 KiB; a larger message closes the connection with
  1009), the time from accept to the request, TLS handshake included, when
  the server listens itself (default 10 s), the share of one source (an
  eighth of the maximum number of stations, below it), the response timeout (default 30 s) and the queue of calls
  waiting for the outgoing slot (default 64, then `ErrBusy`). When a limit is
  hit, the request is refused or the connection closed, never buffered
  without bound.
- Compression: the server accepts `permessage-deflate` (RFC 7692) when a
  station offers it, as a 2.x CSMS SHALL (2.0.1 Part 4 §3.3; 2.1 §3.4),
  without context takeover, so that idle connections hold no compression
  state. The message size limit applies after decompression. A client
  offers compression with `WithCompression`.
- Refusals before the upgrade are HTTP errors: 404 without an identity or
  for an identity the authenticator does not know (`ErrUnknownStation`),
  401 when authentication fails (with `WWW-Authenticate: Basic`), 409 and
  503 as above. A station that offers no supported subprotocol gets a
  completed handshake without one and an immediate close (T1).
- `Shutdown(ctx)` stops accepting connections, drains the sessions (within
  ctx and the response timeout) and closes them with status 1001 (going
  away). It returns when their connections have closed and the calls of
  the session handlers (onConnect, onDisconnect) have returned, or `ctx`
  ends; it waits for them at most the response timeout, and counts a call
  still running then (`Stats().SessionHandlersAbandoned`). It waits for no
  other application code (handlers, observations), which is counted
  instead (`Stats().Lingering`), and no goroutine of the library waits for
  it. `Close` does not wait, and counts the session handler calls that
  run. Both close the connections the acceptor holds whose request has not
  reached the handler (`Stats().PendingConnectionsClosed`). `Serve`,
  `ListenAndServe` and `ServeWith` then return `ocpp.ErrClosed`.

## Security

| Profile | Transport | Authentication | Configuration |
|---|---|---|---|
| 1 | `ws://` | HTTP Basic | client: `WithInsecureTransport()`; server: plain listener |
| 2 | `wss://` | HTTP Basic, server certificate | default |
| 3 | `wss://` | client certificate (mutual TLS) | `WithTLS(cfg)` with certificates |

- `ws://` URLs are refused unless `WithInsecureTransport()` is given.
- The library never sets `InsecureSkipVerify`, and has no option that turns
  verification off. A `tls.Config` supplied by the application is used as
  given, with a minimum of TLS 1.2: verification is what it says.
- Basic credentials are not logged and do not appear in `error` strings. The
  type holding the password, `server.Secret`, writes `[redacted]` through
  `fmt`, `encoding/json`, `encoding.TextMarshaler` and `log/slog`.
- For certificate rotation, `WithTLS` accepts a `tls.Config` whose
  `GetCertificate`, `GetClientCertificate` and `VerifyPeerCertificate`
  callbacks can change at runtime. The library holds no certificate store.
- OCPP-level security messages (SignCertificate, CertificateSigned,
  InstallCertificate, SecurityEventNotification and others) are ordinary
  actions. The library transports and validates them. Generating keys and
  storing certificates are left to the application.

[SECURITY.md](SECURITY.md) has the deployment guidance.

## Observability

- **Logging.** `WithLogger(*slog.Logger)`. A nil logger is silent. Log
  attributes include `station_id`, `ocpp_version`, `session_id`,
  `message_id`, `action`, `direction`, `duration` and `error_code`. Payloads
  are never logged; a frame observer can see them.
- **Metrics.** `WithMetrics(ocpp.Metrics)`, a callback interface. Embedding
  `ocpp.NopMetrics` lets an implementation compile when callbacks are added.
  Callbacks receive the station ID as an argument. Whether to label with it
  is the application's choice, which keeps cardinality under its control.
  The callbacks cover:
  - connections: established, failed, disconnected, reconnect attempts;
  - outgoing CALLs, with their result (including timeouts) and latency;
  - incoming CALLs, with the handler's result and duration;
  - protocol errors, including late and unknown responses.

  A request refused by validation shows as `OnCallHandled` with the
  CALLERROR it was answered with; a response refused by validation as
  `OnCallDone` with an error wrapping `ocpp.ErrInvalidMessage`. `OnCallDone`
  reports what `Call` returns, once the response is decoded and validated,
  and also a CALL that never had the outgoing slot (`ErrBusy`, the caller's
  context, a connection that has ended).
- **Interceptors.** `WithCallInterceptor` and `WithHandlerInterceptor` wrap
  outgoing and incoming calls with the call's metadata. This is where an
  application starts and ends OpenTelemetry spans, without the library
  depending on OpenTelemetry.
- **Frame observer.** `WithFrameObserver` sees every frame sent and received.
  ocppctl's trace and replay features need it (R13).
- **Decisions.** `WithDecisionObserver` receives every decision of the
  server's `Authenticator` and of the message authorizer, with its outcome
  (allowed, refused, failed, ended, timed out), error and duration.
- **Observations off the workers.** Metrics, frame observers, decision
  observers and the logger are wrapped in `internal/obsq` when set: each
  observation is posted to one bounded queue per client or server (1024
  entries, 4 MiB) in two lanes, security facts and the rest, each
  delivered in order by a goroutine of the library that exists only while
  there is something to deliver (OBS-R03: a blocked ordinary consumer
  does not hold up security facts). What does not fit
  is dropped and counted (`Stats().ObservationsDropped`), and the next
  delivery logs the gap. Each observation has a class: the last 32 places
  are kept for security facts (decisions, authentication results, refused
  messages), and the server's reports of refusals before the
  `Authenticator` hold at most an eighth of the queue per source and
  reason, past which they are counted (`Stats().ObservationsCoalesced`)
  and announced once none of them is queued. A panic is recovered and logged; a `Goexit` ends
  only the delivering goroutine. Nothing is wrapped when they are unset, so
  the unset path costs nothing. The client's state handler, `OnConnect`
  and `OnDisconnect` are reported in order through the delivery token
  below, recovered by `internal/hooks`.
- **Client state changes after the lock.** The client records each state
  change, `OnConnect`, `OnDisconnect` and its "connected" log line under its
  lock, as plain values in a queue, and reports them after the lock is
  released, in order, through a delivery token: whoever records a change
  and finds no delivery running reports the queue on its own goroutine
  (`Connect`), or on a goroutine of the library (the supervisor, `Close`);
  a change made from the state handler is only appended. The queue is
  bounded: at 16 waiting changes `Connect` fails with `ErrBusy`, and a
  change the supervisor or `Close` records drops the oldest one waiting
  (logged, `Stats().StateChangesDropped`): the supervisor never waits for
  the state handler. A `runtime.Goexit` in a callback passes the token to
  a new goroutine.

[OBSERVABILITY.md](OBSERVABILITY.md) has the details.

## Testing

| Layer | How |
|---|---|
| `ocppj` | table tests with byte-level vectors; fuzzing of `Decode` |
| version packages | generated round-trip tests per message; valid and invalid payloads; fuzzing of each dispatcher |
| `internal/engine` | in-memory transport; ordering, timeouts, late responses, cancellation, close during a call; goroutine-leak check by stack (`internal/leakcheck`, also in `internal/transport` and `e2e`); the lifecycle contract matrix of TESTING.md |
| `client`, `server` | `httptest` servers; handshake, auth, TLS, reconnect, session replacement, limits |
| `e2e` | every action of every version in both directions with full and minimal payloads (`TestMatrix`); the version-dependent protocol behaviours in every version, against go-ocpp and raw WebSocket peers (`TestProtocolPerVersion`: CALLERROR propagation with details in both directions, codes a version does not define, handler errors and panics, NotImplemented and NotSupported, the validation codes of each version, malformed and unknown frames, invalid and late responses with 2.1's CALLRESULTERROR, response timeouts, identity rules); custom authenticators and `StatusError` (`TestCustomAuthenticator`); `SetReconnect`; many concurrent stations; parallel calls, close and shutdown under load, replacement storms; resource exhaustion (slow handshakes, station floods, oversized messages, compression bombs, call floods, queue saturation, slow readers, half-open links); TLS and authentication refusals; all with `-race` |
| chaos | a seeded TCP proxy that fragments, delays and cuts connections while stations of every version call and SEND (`TestChaos`; `make chaos`, `make soak`, nightly in `hardening.yml`) |
| fuzzing | `ocppj.Decode`, the text check (`FuzzWellFormed`, against `encoding/json`), the engine (`FuzzEndpoint`: frame sequences), the server handshake, and each version's dispatchers seeded with every action's payloads; 10 s per target in CI, 10 min nightly; `make fuzz-check` compares the lists of targets with those found |
| 32-bit | every test as `GOARCH=386`, nightly (`hardening.yml`, job `test-386`), among them the integer boundary table of each version package (`TestIntegerRange`), which expects the result of the `int` it runs with |
| API | `TestAPI` compares the exported API of `ocpp`, `ocppj`, `client` and `server` with `testdata/api` |
| `interop` | build tag `interop`; images of `otfabric/ocpp-interop` pinned by digest; both roles |

The interop harness follows go-iec104's: images are consumed only as
published (Makefile, `interop/harness.go` and the workflow carry the same
digests), and the harness reads `print-capabilities` and skips only
scenarios that an adapter declares unsupported. A skipped scenario is
reported as skipped, never as passed.

## What the library does not do

- It does not send BootNotification, Heartbeat or StatusNotification by
  itself. They are application messages. A helper to schedule heartbeats
  may be added if every application needs one.
- It does not start or stop charging, download firmware, store
  configuration or the device model, or keep local authorization lists.
- It does not persist anything, and does not queue messages while offline.
- It does not translate between OCPP versions.

## Normative state transitions

Each entry names the state change, the versions, and the rule in
SPECIFICATIONS.md it follows. The rules are still marked "secondary" there
until checked against the OCA text (S4).

| Transition | Versions | Source | Code |
|---|---|---|---|
| A CALL takes the outgoing slot; the slot is freed by its response, its response timeout, or the end of the connection, and not by the caller's context | all | T6 | `internal/engine/call.go` |
| A response whose message ID matches no pending CALL is dropped | all | T6, T7 | `respond` |
| A malformed CALL whose message ID can be read is answered with a CALLERROR | all | T3 | `malformed` |
| A frame of an unknown message type is dropped without an answer | all | T9 (to confirm) | `malformed` |
| Subprotocol: the server selects the first of the station's offers it supports; no common one refuses the upgrade | all | T1 | `server.selectVersion` |
| SEND neither answered nor counted against the CALL slot | 2.1 | T5 | `engine.Send`, `handleSend` |
| A CALLRESULT that does not decode or validate is answered with a CALLRESULTERROR, and the CALL fails | 2.1 | T4 | `refuseResult` |
| An incoming CALLRESULTERROR fails nothing: it is logged and counted as a protocol error | 2.1 | T4 | `readLoop` |

## Implementation choices

Where the specifications leave a decision open, go-ocpp decides as follows.
Each choice can be revisited if an edition or erratum settles it.

| Choice | Reason |
|---|---|
| A malformed CALL on a 1.6 connection is answered with `FormationViolation`; on 2.x with `RpcFrameworkError` | 1.6 has no RPC-level code; `FormationViolation` ("not conform the PDU structure") is the closest |
| Frames of an unknown type are dropped, not answered with `MessageTypeNotSupported` | Reported errata (T9) remove that answer; dropping is also safe under the older text |
| A handler error other than `*ocpp.CallError` becomes `InternalError` with an empty description | Error texts can contain internal details; they are logged locally instead |
| A `*ocpp.CallError` with a code the version does not define becomes `InternalError` | The peer must only see codes its version knows |
| Message IDs are random UUIDs (36 characters) | Unique per connection without coordination, and within the 36-character limit |
| Default frame size limit 64 KiB, response timeout 30 s, write timeout 10 s, 64 queued calls | The specifications set none; OCPP 2.x lets the CSMS configure the station's message timeout, which the application passes in |
| Incoming CALLs are queued up to 16 before the reader waits | Bounds memory if a peer ignores T6; the reader keeps backpressure on the connection |
| Session replacement registers the new session first, then closes the old one | No moment without a session for a reconnecting station; never two that `Station` can return |
| Binary WebSocket messages close the connection with 1003 | OCPP-J uses text messages only |
| Compression without context takeover, accepted for every version | Lower memory per connection; supporting it on 1.6 connections is allowed and harmless |
| `client.DefaultReconnect()`: 5 s, plus up to 10 s, doubled up to 5 times | Part 4 §5.4 defines the algorithm, not default values |
| An action the version defines but the role does not receive is answered with `NotSupported`, an unhandled one too (Unimplemented handlers) | "Recognized but not supported", where `NotImplemented` means "not known" |
| No WebSocket pings unless `WithPingInterval` is set; a pong must arrive within the interval | 2.x and 1.6 configure WebSocketPingInterval on the station; the application passes the value in. A CSMS may ping too |
| A connection whose peer stopped responding (no pong, a write timed out) is aborted without the closing handshake | A peer that answers no ping answers no close frame; waiting for it would only delay noticing the loss |
| No limit on malformed frames unless `WithMaxBadMessages` is set; then the connection is closed with 1008 | The specifications answer each malformed frame and say nothing about repeated ones |
| On 2.x connections the server refuses (HTTP 400) a station identity that is not an identifierString of at most 48 characters without ":" | 2.x Part 4 §3.1.1 forbids such identities but does not say what the CSMS does; refusing keeps Basic authentication unambiguous. 1.6 sets no rule, so 1.6 identities are not checked |
| A session replaced by a new connection reports `server.ErrReplaced` to `OnDisconnect` and the session handler; a local `Close` or `Shutdown` reports nil | The application did not close it: it should be able to tell |
| SENDs are dispatched in the queue of incoming CALLs, in arrival order | Handlers see messages in the order the peer sent them; a SEND waits while a CALL's handler runs |
| Station identities are matched exactly, case included | identifierString is case-insensitive as a data type, but the identity is also a URL path segment and the Basic authentication user name, both case-sensitive; exact matching never merges two stations |
| A number with a zero fractional part (`20000.0`, `2e4`) is an integer in the messages of draft-06 schemas (1.6 Security Whitepaper, 2.0.1, 2.1) and is refused for an integer in those of draft-04 schemas (1.6 core) | It is what each schema's own `$schema` says: draft-06 defines an integer as a number with a zero fractional part, draft-04 as a number without fraction or exponent. EVerest libocpp writes integers so. The generated `UnmarshalJSON` of a draft-06 type retries a failed decode once with the integral numbers written as integers (`wire.Unmarshal`), so a payload that decodes as it is is never rewritten |
| While a session drains (`Shutdown`), a malformed CALL is dropped instead of answered with a CALLERROR | A valid CALL that has not started gets no answer while draining either; answering malformed ones would let a peer that does not read keep the drain from ever ending |
| While a session drains, SENDs are still delivered, but those dispatched after the drain began do not count as in flight | A peer that keeps sending must not keep `Shutdown` from ending; no SEND that arrived is lost |
| Whether a number is integral is decided on its decimal text, and only integers up to ±2^53 are rewritten | `0.99999999999999999999` and `1e-400` round to an integer in a float64 but are not integers, which the schema validator (`santhosh-tekuri/jsonschema`, arbitrary precision) agrees with; beyond 2^53 a float64 would change the value |
| A schema `integer` is a Go `int`, so its range is the platform's: −2^63 … 2^63−1 on 64-bit builds, −2^31 … 2^31−1 on 32-bit builds. A number outside it is refused with `TypeConstraintViolation`, naming the field; inside it, only the schema's `minimum` or `maximum` limits a value, where the field has one. A value beyond 32 bits therefore decodes on a 64-bit build and is refused on a 32-bit build. Outgoing values are not checked against a range | The OCA JSON schemas in `schemas/` give `integer` no range, and JSON Schema sets none. What the specification text defines for the integer data type is to be checked: the OCA documents are not in the repository. One range on every platform would either refuse on 64-bit builds values that decode there now (32 bits), or change the type of every integer field (`int64`). `TestIntegerRange` of each version package pins the boundaries of both widths; the nightly `test-386` job runs it with a 32-bit `int` ([LIMITATIONS.md](LIMITATIONS.md#platform-differences)) |
| A refused handshake is answered with `Connection: close`, also when the WebSocket upgrade itself refuses it (403, 426, 400, 405); `Serve`'s own `http.Server` closes idle keep-alive connections after the handshake timeout | Otherwise one refused request could hold a connection open indefinitely, past `WithMaxStations`, which counts sessions |
| The WebSocket closing handshake is bounded to 10 s, then the connection is closed | A peer that never completes the closing handshake must not hold a goroutine or a connection; the bound does not depend on the WebSocket library's own timers |
| `WithIncomingRateLimit` delays messages over the rate, never refuses them | OCPP has no CALLERROR for "too many"; delaying keeps backpressure on the connection without inventing protocol behaviour |
| A WebSocket text message that is not valid UTF-8 closes the connection with status 1007 | RFC 6455 §8.1 requires an endpoint that finds such a message to fail the connection, and coder/websocket does not check it. OCPP-J messages are JSON, which is UTF-8 (RFC 8259 §8.1) |
| A frame or payload with the `\u` escape of a surrogate that is not half of a pair is malformed: a CALL is answered with the CALLERROR of a malformed frame, a payload validated on its own with the format code | RFC 8259 §8.2 leaves such text to the receiver. `encoding/json` decodes it to U+FFFD, as it does bytes that are not UTF-8, so that different texts on the wire would become one string for a handler; refusing keeps what a handler receives equal to what was sent. The literal U+FFFD and its own escape are text like any other |
| `server.CertificateAuth` admits a station whose verified client certificate has the station identity (the last path segment of the URL) as its subject CommonName | The specifications define security profile 3 (2.x Part 2 A00; 1.6 Security Whitepaper); which field of the certificate names the station is not traced to the OCA text here (SPECIFICATIONS.md T10 covers the Basic user name only), so this comparison is go-ocpp's choice. A CSMS whose certificates carry something else in the CommonName, a serial number for one, uses an `Authenticator` of its own |
| A ping is not counted as lost while the connection's reader waits for room in the incoming queue | A pong is read only by the reader; while it waits, an unanswered ping says nothing about the peer. Counting it would end the session of a peer that answered at once, with the messages it had already sent. A connection that is half open is noticed when reading goes on |
| A response that matches no pending CALL, and a CALLRESULTERROR, are logged and reported to `OnProtocolError` but not counted by `WithMaxBadMessages` | They are well-formed frames: a late response after a timeout is expected traffic. The bound is left to the application (LIMITATIONS.md) |
| `Close` and `Done` do not wait for functions registered with `ocpp.AfterResponse` | They are application code that may itself call `Close` or `Shutdown` (a station that restarts after accepting a Reset); a wait for them from there could not end |
| Observations are delivered asynchronously, dropped and counted when the bounded queue is full | One sink shared by all stations (the normal configuration) would otherwise let one station's traffic, or a stuck exporter, stall every other station, the accept loop and `Shutdown` (otfabric/engineering concurrency.md, "Observational") |
| An incoming message's decision is waited for at most the response timeout | Its answer would come after the peer's own timeout; the abandoned decision stays counted until it returns |
| The response timeout's error matches `ocpp.ErrTimeout` and `context.DeadlineExceeded`; a `Call` that ends with its caller's deadline returns that context's error, which does not match `ErrTimeout` | Code that treats every passed deadline alike finds the response timeout too; code that asks which of the two it was still can |
| The wait of `WithIncomingRateLimit` for the next message is taken in steps of at most one hour | The time until the next token is computed as a floating-point number, which for a very low rate is beyond what a duration holds; bounding each step keeps the conversion defined on every platform and does not change when the message is dispatched |
| Without `WithOriginPatterns`, a request whose Origin names another host is refused (403), before the authenticator runs | Cross-site WebSocket hijacking by a browser; stations send no Origin |
