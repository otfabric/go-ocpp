# API Reference: otfabric/go-ocpp

go-ocpp has one package per role and shared packages for everything both
roles use:

| Role or concern | Package | Reference |
|---|---|---|
| Charging Station (OCPP 1.6: Charge Point) | `client` | [API_CLIENT.md](API_CLIENT.md) |
| CSMS (OCPP 1.6: Central System) | `server` | [API_SERVER.md](API_SERVER.md) |
| Shared types: versions, calls, handlers, errors, observability | `ocpp` | [below](#package-ocpp) |
| Typed messages, validation, call functions, handlers | `ocpp16`, `ocpp201`, `ocpp21` | [below](#packages-ocpp16-ocpp201-and-ocpp21) |
| OCPP-J frame codec | `ocppj` | [below](#package-ocppj) |
| Testing an application's handlers | `ocpptest` | [below](#package-ocpptest) |
| Certificate hash data | `ocppcert` | [below](#package-ocppcert) |

Errors are in [ERRORS.md](ERRORS.md), logs and metrics in
[OBSERVABILITY.md](OBSERVABILITY.md), the design in
[ARCHITECTURE.md](ARCHITECTURE.md). pkg.go.dev has every generated type.
The exported API of `ocpp`, `ocppj`, `client`, `server`, `ocpptest` and
`ocppcert` is recorded in [testdata/api](testdata/api); `TestAPI` fails on
any change that is not recorded there, and every change is listed in
[RELEASE.md](RELEASE.md). Stability rules are in
[COMPATIBILITY.md](COMPATIBILITY.md#api-stability).

## Contents

- [Package ocpp](#package-ocpp)
- [Packages ocpp16, ocpp201 and ocpp21](#packages-ocpp16-ocpp201-and-ocpp21)
- [Package ocppj](#package-ocppj)
- [Package ocpptest](#package-ocpptest)
- [Package ocppcert](#package-ocppcert)
- [Concurrency](#concurrency)
- [Departures from other OT Fabric libraries](#departures-from-other-ot-fabric-libraries)

## Package ocpp

### Versions and roles

```go
type Version uint8 // V16 "1.6" (ocpp1.6), V201 "2.0.1" (ocpp2.0.1), V21 "2.1" (ocpp2.1)

func Versions() []Version
func (v Version) Valid() bool
func (v Version) String() string
func (v Version) Subprotocol() string
func ParseVersion(s string) (Version, bool)
func ParseSubprotocol(s string) (Version, bool) // exact: subprotocol tokens are case-sensitive

type Role uint8 // ChargingStation, CSMS
func (r Role) String() string
```

### Calls and handlers

```go
type Caller interface {
    Call(ctx context.Context, action string, req, resp any) error
}

type Peer interface {
    ID() string      // the station identity, on both ends
    Version() Version
    Caller
}

type Dispatcher interface {
    Dispatch(ctx context.Context, p Peer, action string, payload json.RawMessage) (json.RawMessage, error)
}
type DispatcherFunc func(ctx context.Context, p Peer, action string, payload json.RawMessage) (json.RawMessage, error)

// OCPP 2.1 SEND: implemented by *client.Client and *server.Session.
type Sender interface {
    Send(ctx context.Context, action string, req any) error
}
// Implemented by a Dispatcher that also receives SENDs (the ocpp21 dispatchers do).
type SendDispatcher interface {
    DispatchSend(ctx context.Context, p Peer, action string, payload json.RawMessage) error
}
```

- `req` is marshalled with `encoding/json`. A `json.RawMessage` is sent as
  is, and nil as `{}`. It is borrowed: read before `Call` (or `Send`)
  returns and not kept, so the caller may reuse it afterwards.
- `resp` receives the CALLRESULT payload. It must be a pointer, a
  `*json.RawMessage` (to receive the payload unchanged), or nil (to discard
  it). It is the caller's: a `*json.RawMessage` gets a copy.
- A `Dispatcher` owns the `payload` it is given, a copy made for that call,
  and may keep it. The payload it returns is borrowed: copied into the
  response before the next message is dispatched.
- A `Dispatcher` returns the CALLRESULT payload, which must be a JSON
  object. Errors become a CALLERROR: a `*CallError` with a code the version
  defines is sent as is. Anything else is sent as `InternalError` without
  its text.
- A handler's context ends when the connection closes. A handler may call
  the peer (`p.Call`) while it handles a CALL. A handler that does not
  return normally is recovered: logged with its stack, reported as
  `ErrHandlerPanic`, and answered with `InternalError`.
- `AfterResponse(ctx, f)` runs `f` once the handler's response is on its
  way: what a handler sends there goes out after the response. Use it for
  the messages a use case sends after answering (NotifyReport after
  GetBaseReport, status notifications after UpdateFirmware or GetLog, the
  triggered message after TriggerMessage, a reboot after Reset). The
  functions of one handler run in order on a goroutine of their own. The
  connection does not wait for them: `Close` returns and a session's `Done`
  is closed while they still run, and they may call `Close` or `Shutdown`
  themselves. One that does not return normally is recovered and logged
  with its stack; the next one runs.

```go
func AfterResponse(ctx context.Context, f func()) bool // false outside a CALL handler

func (h station) GetBaseReport(ctx context.Context, p ocpp.Peer, req *ocpp201.GetBaseReportRequest) (*ocpp201.GetBaseReportResponse, error) {
    ocpp.AfterResponse(ctx, func() { h.sendReport(p, req.RequestID) }) // NotifyReport after the response
    return &ocpp201.GetBaseReportResponse{Status: ocpp201.GenericDeviceModelStatusAccepted}, nil
}
```
- `Send` (OCPP 2.1 only; `ErrUnsupportedVersion` otherwise) queues a SEND
  and returns: nothing comes back. It does not wait for the outgoing CALL
  slot. `DispatchSend` is called for incoming SENDs, in arrival order with
  the CALLs; its error is logged and counted, never sent. A dispatcher
  without `DispatchSend` drops SENDs with a log entry, so a wrapper around
  an ocpp21 dispatcher implements `SendDispatcher` too and forwards to it.
- On 2.1 a CALLRESULT that fails decoding or `Validate` is answered with a
  CALLRESULTERROR, and the call returns the error.
- Raw calls (`Call` with `json.RawMessage`, a `DispatcherFunc`) bypass the
  typed validation: that is how vendor actions, and messages of stations
  that do not conform, are handled where an application chooses to.

### CALLERROR

```go
type ErrorCode string // ERRORS.md says which version defines each and when go-ocpp sends it
const (
    NotImplemented, NotSupported, InternalError, ProtocolError, SecurityError,
    PropertyConstraintViolation, TypeConstraintViolation, GenericError ErrorCode // all versions
    FormationViolation, OccurenceConstraintViolation ErrorCode                    // 1.6 spellings
    FormatViolation, OccurrenceConstraintViolation,
    MessageTypeNotSupported, RpcFrameworkError ErrorCode                          // 2.x
)

type CallError struct {
    Code        ErrorCode
    Description string
    Details     json.RawMessage // a JSON object, or nil for {}
}
func NewCallError(code ErrorCode, description string) *CallError
func (e *CallError) Error() string
```

### Validation

```go
type ValidationError struct {
    Code   ErrorCode // the CALLERROR code, spelt as the version spells it
    Field  string    // e.g. "meterValue[0].sampledValue[1].measurand"
    Reason string
}
func (e *ValidationError) CallError() *CallError
func (e *ValidationError) Error() string
func (e *ValidationError) Unwrap() error // ErrInvalidMessage
var ErrInvalidMessage error // wrapped by every *ValidationError

func Ptr[T any](v T) *T // for optional fields
```

### Observability

```go
type State uint8     // Disconnected, Connecting, Connected, Closed
type Direction uint8 // Outgoing, Incoming
type ConnInfo struct{ StationID string; Version Version; Role Role; SessionID string; Compression bool; RemoteAddr string }
type CallInfo struct{ ConnInfo; Action, MessageID string; Direction Direction }

type Interceptor func(ctx context.Context, info CallInfo, next func(context.Context) error) error
type FrameObserver func(info ConnInfo, dir Direction, frame []byte)
type Metrics interface { /* OnConnect, OnConnectFailed, OnDisconnect, OnReconnectAttempt,
                            OnCallDone, OnCallHandled, OnProtocolError: see OBSERVABILITY.md */ }
type NopMetrics struct{} // embed it

type DecisionOutcome uint8 // DecisionAllowed, DecisionRefused, DecisionFailed, DecisionEnded, DecisionTimedOut
func (o DecisionOutcome) String() string
type Decision struct {
    Info     CallInfo // the connection and the message; for a connection decision, StationID and RemoteAddr only
    Send     bool
    Outcome  DecisionOutcome
    Err      error // nil when allowed
    Duration time.Duration
}
type DecisionObserver func(Decision)
```

How each `ConnInfo` field was established: `StationID` is what the station
claims in the URL, checked against a credential only as far as the
server's `Authenticator` checks it (`BasicAuth` and `CertificateAuth` do;
`WithoutAuthentication` does not), and the client's own identity on the
client. `RemoteAddr` is the network address of the station's HTTP request
on the server (a proxy's behind one), empty on the client. `SessionID` is
random per connection on both ends, the key that joins a connection's
facts; empty before the handshake completes. The callbacks are recovered
when they panic, and a `Decision` reports the stage "decided" and no later
one ([OBSERVABILITY.md](OBSERVABILITY.md#security-relevant-facts)).

### Decision points

```go
type MessageRequest struct {
    CallInfo                // connection, action, message ID, Direction (Incoming or Outgoing)
    Send    bool            // a SEND (2.1)
    Payload json.RawMessage // a copy: changing it changes nothing
    Peer    Peer            // *server.Session or *client.Client
}
type MessageAuthorizer interface {
    AuthorizeMessage(ctx context.Context, r MessageRequest) error
}
type MessageAuthorizerFunc func(ctx context.Context, r MessageRequest) error
func (f MessageAuthorizerFunc) AuthorizeMessage(ctx context.Context, r MessageRequest) error

var ErrNotAuthorized error // a refused outgoing message; wrapped in OnCallHandled's error for a refused incoming one
var ErrDecisionEnded error // a decision ended by the end of its connection, or that allowed after it
```

`server.WithMessageAuthorizer` and `client.WithMessageAuthorizer` set the
decision point for messages: one function that is asked about every CALL
and SEND the peer sends, before its handler, and every one this end sends,
before it is sent. Nil allows; an error refuses. It is supplemental: what
it allows is still validated, checked for its direction and handled as
without it, so it can only refuse more. How it refuses, as OCPP-J
defines it:

| Message | Refusal |
|---|---|
| Incoming CALL | CALLERROR: the code of a `*CallError` the authorizer returned (with its description and details) when the version defines it, otherwise `SecurityError` with no description; the error text stays local; the handler does not run |
| Incoming SEND (2.1) | dropped: a SEND has no answer; the handler does not run |
| Outgoing CALL or SEND | not sent; `Call` or `Send` returns an error wrapping `ErrNotAuthorized` and the authorizer's |
| Any, when the authorizer panics or calls `runtime.Goexit` | refused: an incoming CALL with `InternalError` (the connection goes on), an outgoing one with `ErrNotAuthorized` and `ErrHandlerPanic` |
| Incoming, pending when the connection ends, or allowed after | refused at once with `ErrDecisionEnded` (`DecisionEnded`); the handler does not run |
| Incoming, not decided within the response timeout | refused as by an error (`DecisionTimedOut`, an error wrapping `ErrTimeout`); the abandoned callback keeps a unit of the bounded decisions until it returns |
| Incoming, no unit of the bounded decisions free (server: `WithMaxStations`, an eighth per station; client: 16) | refused at once without asking (`DecisionTimedOut`, an error wrapping `ErrBusy`) |

Where it runs and what waits, its context, what it grants and how a
request in flight behaves when it calls `Close` or `Shutdown` are in the
doc comment of `MessageAuthorizer` and in
[SECURITY.md](SECURITY.md#decision-points). The server's admission decision
point is its `Authenticator` ([API_SERVER.md](API_SERVER.md#authentication)).

### Errors

```go
// How the peer closed the connection, wrapped next to ErrConnectionLost.
type CloseError struct{ Code int; Reason string }
func (e *CloseError) Error() string
func (e *CloseError) Normal() bool // 1000 or 1001: closed on purpose
```

The sentinels (`ErrClosed`, `ErrNotConnected`, `ErrConnectFailed`,
`ErrConnectionLost`, `ErrTimeout`, `ErrBusy`, `ErrWrongDirection`,
`ErrUnsupportedVersion`, `ErrProtocol`, `ErrInvalidOption`,
`ErrHandlerPanic`, `ErrUnexpectedResponse`, `ErrInvalidMessage`,
`ErrNotAuthorized`, `ErrDecisionEnded`) are described in
[ERRORS.md](ERRORS.md).

## Packages ocpp16, ocpp201 and ocpp21

Generated from the OCA schemas (`schemas/`). Each holds, for every action
`X` of its version:

```go
type XRequest struct{ ... }  // and every object and enumeration it uses
type XResponse struct{ ... }
func (x *XRequest) Validate() error
func X(ctx context.Context, c ocpp.Caller, req *XRequest) (*XResponse, error)
```

and for the version as a whole:

| | ocpp16 | ocpp201 | ocpp21 |
|---|---|---|---|
| Charging station handlers | `ChargePointHandler`, `UnimplementedChargePointHandler`, `ChargePoint(h) ocpp.Dispatcher` | `ChargingStationHandler`, `UnimplementedChargingStationHandler`, `ChargingStation(h)` | as ocpp201 |
| CSMS handlers | `CentralSystemHandler`, `UnimplementedCentralSystemHandler`, `CentralSystem(h)` | `CSMSHandler`, `UnimplementedCSMSHandler`, `CSMS(h)` | as ocpp201; the dispatchers also implement `ocpp.SendDispatcher` |
| Actions | 39 (28 core, 11 security) | 64 | 91, one of them a SEND |

```go
type Action struct{ Name string; From ocpp.Role; Send bool } // From zero for DataTransfer
var Actions []Action
func ValidateRequest(action string, payload json.RawMessage) error
func ValidateResponse(action string, payload json.RawMessage) error
```

The SEND action of 2.1, NotifyPeriodicEventStream, has no response:

```go
func NotifyPeriodicEventStream(ctx context.Context, s ocpp.Sender, req *NotifyPeriodicEventStreamRequest) error

type CSMSHandler interface {
    // ... the other actions ...
    NotifyPeriodicEventStream(ctx context.Context, p ocpp.Peer, req *NotifyPeriodicEventStreamRequest) error
}
```

- Call functions check, before sending, that the connection is of their
  version (`ErrUnsupportedVersion`), that the role sends the action
  (`ErrWrongDirection`) and that the request is valid
  (`*ocpp.ValidationError`); the response is validated on arrival.
- Handler methods are `X(ctx, p ocpp.Peer, req *XRequest) (*XResponse, error)`.
  `p` is the other end: call it to send a CALL back while handling.
- Field names follow Go's initialisms: `idTag` is `IDTag`, `evseId` is
  `EVSEID`. Enumeration constants are the type name without "EnumType" or
  "Type", then the value: `ocpp201.RegistrationStatusAccepted`,
  `ocpp16.ResetSoft`, `ocpp16.MeasurandEnergyActiveImportRegister`.
- Optional fields are pointers (`ocpp.Ptr`); required arrays must not be
  nil (an empty array is `[]T{}`).
- `CustomData{VendorID, Fields}` (2.x) keeps vendor properties as raw JSON.
- A message belongs to whoever holds it: a request a handler receives and a
  response a call function returns are decoded for that call, slices and
  `CustomData.Fields` included, and the library keeps no reference; a
  request given to a call function and a response returned by a handler
  are encoded before that call returns, and not kept either.
- Text: an incoming payload whose text is not well-formed (a byte sequence
  that is not UTF-8, the `\u` escape of a surrogate without its pair) is
  refused, as a frame by the connection and with the format code by
  `ValidateRequest`, `ValidateResponse` and the dispatchers. Outgoing typed
  messages are written by `encoding/json`, which writes U+FFFD for every
  byte of a Go string that is not UTF-8, without an error: keep the strings
  of a message valid UTF-8. A raw payload (`json.RawMessage`) is sent as it
  is given.
- `coverage.json` in each package lists every action with its schemas and
  their SHA-256.

## Package ocppj

The frame codec, with no I/O.

```go
type MessageType uint8 // Call=2, CallResult=3, CallError=4, CallResultError=5 (2.1), Send=6 (2.1)
func (t MessageType) Allowed(v ocpp.Version) bool
func (t MessageType) String() string

type Frame struct {
    Type        MessageType
    ID          string
    Action      string          // Call, Send
    Payload     json.RawMessage // Call, CallResult, Send
    ErrorCode   ocpp.ErrorCode  // CallError, CallResultError
    Description string
    Details     json.RawMessage
}
type Limits struct{ MaxFrameSize int } // 0: DefaultMaxFrameSize (64 KiB)
const MaxMessageIDLength = 36

func Decode(data []byte, v ocpp.Version, l Limits) (Frame, error) // errors are *DecodeError, wrapping ErrMalformed
func Encode(f Frame) ([]byte, error)
// Decode refuses text that is not well-formed (not UTF-8, a surrogate escape without its pair).
// The Frame of Decode owns its memory; Encode copies what it writes.

type DecodeError struct{ Type MessageType; ID string; IDKnown, UnknownType bool; Reason string }
func (e *DecodeError) Error() string
func (e *DecodeError) Unwrap() error // ErrMalformed
var ErrMalformed error

func ErrorCodes(v ocpp.Version) []ocpp.ErrorCode
func ValidErrorCode(v ocpp.Version, code ocpp.ErrorCode) bool
func FormatErrorCode(v ocpp.Version) ocpp.ErrorCode     // FormationViolation / FormatViolation
func OccurrenceErrorCode(v ocpp.Version) ocpp.ErrorCode // spelt per version
func RPCErrorCode(v ocpp.Version) ocpp.ErrorCode        // FormationViolation / RpcFrameworkError
```

## Package ocpptest

Testing an application's handlers against a real go-ocpp peer over a
loopback WebSocket, as `net/http/httptest` does for HTTP handlers.
Everything it starts stops when the test ends.

```go
func CSMS(t testing.TB, opts ...server.Option) (*server.Server, string) // base URL "ws://127.0.0.1:port/ocpp/"
func Station(t testing.TB, url string, opts ...client.Option) *client.Client // connected
func Session(t testing.TB, srv *server.Server, id string) *server.Session  // waits for it
const Timeout = 10 * time.Second

type Recorder struct{ ... } // ocpp.Dispatcher and ocpp.SendDispatcher
func NewRecorder() *Recorder
func (r *Recorder) Answer(action, payload string) *Recorder        // CALLRESULT payload
func (r *Recorder) AnswerError(action string, err *ocpp.CallError) *Recorder
func (r *Recorder) Received(action string) []json.RawMessage
func (r *Recorder) Wait(t testing.TB, action string) json.RawMessage
```

```go
func TestMyCSMS(t *testing.T) {
    stationSide := ocpptest.NewRecorder().Answer("Reset", `{"status":"Accepted"}`)
    srv, url := ocpptest.CSMS(t, server.WithHandler(ocpp.V201, ocpp201.CSMS(myCSMS{})))
    c := ocpptest.Station(t, url+"CS1", client.WithHandler(ocpp.V201, stationSide))
    boot, err := ocpp201.BootNotification(ctx, c, &ocpp201.BootNotificationRequest{...})
    ...
    reset, err := ocpp201.Reset(ctx, ocpptest.Session(t, srv, "CS1"), &ocpp201.ResetRequest{...})
}
```

`CSMS` adds `server.WithoutAuthentication` when no authentication option
is given, and `Station` adds `client.WithInsecureTransport`: the test
server is plain WebSocket on loopback. A `Recorder` does not validate;
wrap it in a version package's dispatcher where validation matters.

## Package ocppcert

Certificate identifiers, with the standard library only; the library
keeps no certificates.

```go
type HashData struct{ HashAlgorithm, IssuerNameHash, IssuerKeyHash, SerialNumber string }
func Hash(cert, issuer *x509.Certificate, alg crypto.Hash) (HashData, error) // SHA-256, -384, -512
var ErrUnsupportedHash error
```

`HashData` is CertificateHashDataType (2.x Part 2 §2.6; 1.6 Security
Whitepaper): the issuer name hash over the DER of the certificate's issuer
field, the issuer key hash over the issuer's subject public key (as in
OCSP), the serial number in hexadecimal without leading zeroes. Copy the
fields into `ocpp201.CertificateHashDataType` and its siblings.

## Concurrency

- `Client`, `Server`, `Session` and `Recorder` are safe for concurrent use.
  Any number of goroutines may call `Call` at the same time. Their CALLs are
  sent one at a time, because OCPP allows one outstanding CALL per
  direction. SENDs do not wait for the slot.
- Handlers of one connection run one at a time, in arrival order, on a
  goroutine of their own. Handlers of different connections run
  concurrently.
- No goroutine of a connection (reader, writer, pinger), of the client's
  supervisor, of the server's accept loop or of the admission of a
  connection waits for application code. Observations (metrics callbacks,
  frame observers, decision observers, log records) are delivered by one
  goroutine of the client or server from a bounded queue, in order; what
  does not fit is dropped and counted (`Stats().ObservationsDropped`), and
  the next delivery logs how many. A callback that blocks holds up only
  that delivery. The client's `Close` and the server's `Shutdown` deliver
  what is queued before they return, within their bound, and drop and
  count the rest ([OBSERVABILITY.md](OBSERVABILITY.md#after-close)). The client's `OnConnect` and `OnDisconnect` are reported
  in order with its state changes, like the state handler.
- Application code that may run long is bounded by the library, counted
  and given its own goroutine: a message authorizer deciding an incoming
  message is waited for at most the response timeout (then refused,
  `DecisionTimedOut`), functions registered with `AfterResponse` are
  limited (`WithMaxAfterResponse`), and a session whose handler,
  onConnect or onDisconnect still runs after it ended counts against
  `WithMaxStations` (`Stats().Lingering`). `Close` and `Shutdown` do not
  wait for application code, except the server's `Shutdown` for the
  session handlers (onConnect, onDisconnect), within its context and the
  response timeout
  (`Stats().SessionHandlersAbandoned` counts the calls it stops waiting
  for); see [API_CLIENT.md](API_CLIENT.md#methods)
  and [API_SERVER.md](API_SERVER.md#sessions).
- What happens when application code does not return normally (a panic,
  or `runtime.Goexit`, which `recover` does not see), by where it runs:
  - On a connection's dispatcher, recovered and logged with its stack, and
    the connection goes on: handlers and handler interceptors (the CALL is
    answered with `InternalError`, `OnCallHandled` gets
    `ErrHandlerPanic`; after a `Goexit` a new dispatcher goroutine takes
    the next message). A message authorizer deciding an incoming message
    runs on a goroutine of its own and refuses the same way; functions
    registered with `AfterResponse` too (the next one runs, after a
    `Goexit` on a new goroutine).
  - Observations: a panic is recovered and logged, and what the library
    was doing goes on unchanged; a `Goexit` ends only the delivering
    goroutine, and another delivers the rest. The client's state handler
    is recovered the same way; after a `Goexit` the next changes are
    reported from another goroutine.
  - On the goroutine of a station's HTTP request: the `Authenticator` is
    recovered by the server and the station refused (HTTP 500), and so is
    the onConnect of `WithSessionHandler` (the session goes on, and is
    removed when its connection closes). The server's onDisconnect is not
    recovered by the server; the HTTP server does that, and the session is
    already removed.
  - On the caller's own goroutine, where it reaches the caller: a call
    interceptor, and a message authorizer deciding an outgoing message is
    recovered and refuses.
- `Close` of a `Client`, a `Server` and a `Session` is safe to call more
  than once and from multiple goroutines; what each waits for is in
  [API_CLIENT.md](API_CLIENT.md#methods) and
  [API_SERVER.md](API_SERVER.md#sessions).

## Departures from other OT Fabric libraries

- Logging takes a `*slog.Logger` instead of a library-specific `Logger`
  interface ([ADR 0005](docs/adr/0005-observability.md)).
- Version packages are named `ocpp16`, `ocpp201` and `ocpp21`
  ([ADR 0001](docs/adr/0001-package-layout.md)).
- `Client.Connect` does not retry. With `WithReconnect`, redialling starts
  only after an open connection is lost.
