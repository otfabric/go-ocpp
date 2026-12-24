# Upgrading go-ocpp

Behaviour changes that a minor release makes, and what an application does
about them. Each release's full notes are in [RELEASE.md](../RELEASE.md).

## v0.10.0: one share per source, from accept

What changed:

- `ListenAndServe`, `Serve` and the new `ServeWith` count every
  connection from accept until its request reaches the handler: at most
  `WithMaxStations` at a time, TLS handshakes included; past it a
  connection is closed at once (`Stats().ConnectionsRefused`). One
  deadline, `WithHandshakeTimeout` from accept, bounds the TLS handshake
  and the request headers together (`Stats().ConnectionsTimedOut`).
- One source (an IPv4 address, an IPv6 /64; every remote address that is
  not an IP address is one source) has one share of everything it holds:
  connections from accept until they close (when the server listens
  itself), requests in `ServeHTTP`, waiting for the `Authenticator`
  included, and sessions, also those that ended or were replaced while
  their application code runs. Past it a connection is closed at accept,
  and a request is refused with HTTP 503 before the `Authenticator`, the
  replace policy and its body (`Stats().SourceShareRefused`). The share
  is `WithMaxStationsPerSource`: by default 1 with one or two stations,
  and with three or more max(2, `WithMaxStations`/8), always below the
  total; it must be below the total when that is above one. No option
  lets one source take every place.
- A connection that replaces a session counts against its own source; the
  replaced session is closed at once and gives its source's place back
  within `ReplacedDrain` (2 s), or, while its application code still runs,
  when that returns.
- Every TCP connection of the server's own listener has a TCP keep-alive
  (15 s, then 3 probes 5 s apart; on Linux also `TCP_USER_TIMEOUT`), so
  that a station that stopped answering is noticed within `DeadPeerBound`
  (30 s). `WithTCPKeepAlive` may only shorten it; `WithWriteTimeout` above
  30 s is refused; a pong is awaited at most the write timeout.
- `ErrStationLimit` texts changed; `server.Stats` gains fields.

What to do:

- Many stations behind one address (an OCPP 2.0.1 Local Controller, a
  NAT, a reverse proxy in front of the CSMS): set a larger share, below
  the total.

  ```go
  srv, err := server.New(
  	server.WithMaxStations(2000),
  	server.WithMaxStationsPerSource(1500),
  	// ...
  )
  ```

- An `http.Server` of the application in front of the `Server` (other
  routes, a check before `ServeHTTP`): serve it with `ServeWith` to have
  its connections counted from accept. Its `ConnState`, if set, is still
  called.

  ```go
  mux := http.NewServeMux()
  mux.Handle("/ocpp/", srv)
  mux.HandleFunc("/health", health)
  hs := &http.Server{Handler: mux, ReadHeaderTimeout: 20 * time.Second}
  go func() {
  	if err := srv.ServeWith(hs, ln); !errors.Is(err, ocpp.ErrClosed) {
  		log.Print(err)
  	}
  }()
  ```

  A `Server` mounted in an `http.Server` that serves its listener itself
  counts from `ServeHTTP` on; the header phase before it is the
  application's to bound (`ReadHeaderTimeout`, a limit on connections).
- A `Server` behind a transport without IP remote addresses (a Unix
  socket, an in-memory listener): all its stations are one source; size
  the share for them, below the total.
- With one or two stations, a station that reconnects from the same
  address is admitted once its previous connection is detected closed
  (within about 30 s, or sooner with a ping interval):

  ```go
  srv, err := server.New(
  	server.WithMaxStations(2),
  	server.WithPingInterval(10*time.Second), // notices a lost connection sooner
  	// ...
  )
  ```

- `WithWriteTimeout` above 30 s: lower it to `DeadPeerBound` or below.
- A `Server` on a listener whose connections are not TCP, on OpenBSD or
  on Windows before 10 version 1709, or one that must notice a station
  with unacknowledged data outside Linux within a bound: set
  `WithPingInterval(d)`, which notices a station that stopped answering
  within about 2d on any platform.
- Tests and tools that connect many stations from the loopback address:
  give them a share, or distinct addresses.
- Code that matches the text of `ErrStationLimit`: use `errors.Is`.

## v0.9.0: nothing waits for application code

What changed:

- The client's supervisor notices, reports and redials a lost connection
  while a handler of that connection still runs. The handler runs on;
  `Done` stays open until it returns, and `Stats().HandlersAbandoned`
  counts it. Its `Call`s go to the new connection, or fail with
  `ocpp.ErrNotConnected`.
- The client's state handler never holds the supervisor. Past 16 waiting
  changes the oldest is dropped, logged and counted
  (`Stats().StateChangesDropped`); the handler gets the latest ones.
- `Client.Shutdown` drains for at most the response timeout, also with a
  context that never ends, then returns `context.DeadlineExceeded` and
  closes.
- The server waits for the `Authenticator` at most the handshake timeout,
  and not past the start of `Shutdown` or `Close` or the end of the
  station's request. Then the station gets HTTP 503, the decision is
  `ocpp.DecisionTimedOut` (handshake timeout) or `ocpp.DecisionEnded`,
  and `Stats().AuthenticationsAbandoned` counts the call. The
  `Authenticator` runs on and keeps its place in `WithMaxStations` until
  it returns; its late decision is ignored.
- While a CALL of this end awaits its answer, a SEND past the bound of the
  incoming queue is dropped and counted (`Stats().SendsDropped`) instead
  of closing the connection; a CALL past it still closes with 1008.
- `Server.Close` returns once the connections have closed, within the
  closing handshake's bound (10 s).
- Reports of refusals made before the `Authenticator` are counted
  (`Stats().ObservationsCoalesced`) instead of queued past an eighth of
  the observation queue per source and reason; security facts have 32
  places, a delivering goroutine and a loss counter
  (`Stats().SecurityObservationsDropped`) of their own (OBSERVABILITY.md,
  What can be lost). A `Metrics` implementation may be called on two
  goroutines at once.
- `client.Stats` and `server.Stats` gain fields.

What to do:

- Build `Stats` values with field names, if at all; most code only reads
  them:

  ```go
  st := srv.Stats()
  if st.AuthenticationsAbandoned > 0 || st.HandlersAbandoned > 0 {
  	slog.Warn("application code outlived its connection",
  		"authentications", st.AuthenticationsAbandoned,
  		"handlers", st.HandlersAbandoned)
  }
  ```

- A handler that may block (hardware, a slow backend) and must not act
  for a connection that is gone: watch its context, which ends with the
  connection, and check the result of what it sends:

  ```go
  func (h *handler) Dispatch(ctx context.Context, p ocpp.Peer, action string, payload json.RawMessage) (json.RawMessage, error) {
  	select {
  	case res := <-h.hardware:
  		return res, nil
  	case <-ctx.Done():
  		return nil, ctx.Err() // the connection ended; a new one may be up
  	}
  }
  ```

- A state handler that counted every change: count losses from
  `Stats().StateChangesDropped` as well, or keep the handler short:

  ```go
  client.WithStateHandler(func(s ocpp.State, err error) {
  	select {
  	case states <- s: // a consumer of its own does the slow work
  	default:
  	}
  })
  ```

- Code that called `Client.Shutdown(context.Background())` to wait as
  long as a handler takes: wait for `Done` after it instead.

  ```go
  if err := c.Shutdown(context.Background()); errors.Is(err, context.DeadlineExceeded) {
  	<-c.Done() // the handlers still running return here
  }
  ```

- An `Authenticator` that may take longer than the handshake timeout
  (a remote directory): raise `WithHandshakeTimeout`, or answer from a
  cache; watch its context, which ends at the timeout. A decision
  observer or `Metrics.OnConnectFailed` that looked for `DecisionEnded`
  after a slow `Authenticator`: handle `DecisionTimedOut` as well.

  ```go
  server.WithDecisionObserver(func(d ocpp.Decision) {
  	switch d.Outcome {
  	case ocpp.DecisionTimedOut, ocpp.DecisionEnded:
  		slowDecisions.Add(1)
  	}
  })
  ```

  Do not use the `ConnectRequest`'s `Request` after the `Authenticator`
  returns, or after its context ends.
- A SEND handler that may fall behind a peer's SEND stream while this end
  awaits an answer: watch `Stats().SendsDropped`, and make the handler
  hand the work off instead of doing it inline.
- A `Metrics` implementation that relied on being called one call at a
  time (v0.8.x): make it safe for concurrent use, as before v0.8.0.

  ```go
  type counts struct {
  	ocpp.NopMetrics
  	refused atomic.Uint64
  }

  func (c *counts) OnConnectFailed(ocpp.ConnInfo, error) { c.refused.Add(1) }
  ```

- A consumer of `Metrics.OnConnectFailed` that counted every refused
  request: add `Stats().ObservationsCoalesced`, and read the Warn record
  "connection refusals not reported one by one" for the source.
- Code that called `Server.Close` on a hot path expecting it to return at
  once: call it from a goroutine of its own.

## v0.8.0: application code off the library's goroutines

What changed: no goroutine of a connection, of the server's accept loop
or of `Shutdown` waits for application code. (Corrected in v0.9.0: the
client's supervisor still did, after a lost connection for that
connection's handler, and past 16 waiting changes for the state handler;
v0.9.0 removes both waits.)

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
