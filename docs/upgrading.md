# Upgrading go-ocpp

Behaviour changes that a minor release makes, and what an application does
about them. Each release's full notes are in [RELEASE.md](../RELEASE.md).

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
