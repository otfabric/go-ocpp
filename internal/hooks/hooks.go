// SPDX-License-Identifier: MIT

// Package hooks wraps the observations an application configures (Metrics,
// a FrameObserver, a DecisionObserver) so that one that panics cannot
// change what the library does next (OBS-R02 of otfabric/engineering
// policy 1.7): the panic is recovered where the library calls it and
// logged with its stack, and the library goes on as if the callback had
// returned. Nothing is wrapped when nothing is configured, so the unset
// path costs nothing.
//
// A callback that calls runtime.Goexit is not recovered: Go runs the
// deferred functions of its goroutine and ends it. The goroutines of a
// connection handle that themselves (internal/engine).
package hooks

import (
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/otfabric/go-ocpp"
)

// Metrics returns m wrapped so that its callbacks are recovered, or
// ocpp.NopMetrics{} when m is nil. NopMetrics itself is not wrapped.
func Metrics(m ocpp.Metrics, log *slog.Logger) ocpp.Metrics {
	switch m.(type) {
	case nil:
		return ocpp.NopMetrics{}
	case ocpp.NopMetrics, *ocpp.NopMetrics, safeMetrics:
		return m
	}
	return safeMetrics{m: m, log: log}
}

// FrameObserver returns f wrapped so that it is recovered, or nil.
func FrameObserver(f ocpp.FrameObserver, log *slog.Logger) ocpp.FrameObserver {
	if f == nil {
		return nil
	}
	return func(info ocpp.ConnInfo, dir ocpp.Direction, frame []byte) {
		defer recovered(log, "frame observer")
		f(info, dir, frame)
	}
}

// DecisionObserver returns f wrapped so that it is recovered, or nil.
func DecisionObserver(f ocpp.DecisionObserver, log *slog.Logger) ocpp.DecisionObserver {
	if f == nil {
		return nil
	}
	return func(d ocpp.Decision) {
		defer recovered(log, "decision observer")
		f(d)
	}
}

// recovered recovers a panic of the application callback named what, and
// logs it with its stack. It must be deferred directly. It returns nothing:
// the callback's outcome is what the library had decided before it.
func recovered(log *slog.Logger, what string) {
	if r := recover(); r != nil {
		log.Error("observation callback panicked; recovered", "callback", what, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
	}
}

type safeMetrics struct {
	m   ocpp.Metrics
	log *slog.Logger
}

func (s safeMetrics) OnConnect(info ocpp.ConnInfo) {
	defer recovered(s.log, "Metrics.OnConnect")
	s.m.OnConnect(info)
}

func (s safeMetrics) OnConnectFailed(info ocpp.ConnInfo, err error) {
	defer recovered(s.log, "Metrics.OnConnectFailed")
	s.m.OnConnectFailed(info, err)
}

func (s safeMetrics) OnDisconnect(info ocpp.ConnInfo, err error) {
	defer recovered(s.log, "Metrics.OnDisconnect")
	s.m.OnDisconnect(info, err)
}

func (s safeMetrics) OnReconnectAttempt(info ocpp.ConnInfo, attempt int) {
	defer recovered(s.log, "Metrics.OnReconnectAttempt")
	s.m.OnReconnectAttempt(info, attempt)
}

func (s safeMetrics) OnCallDone(info ocpp.ConnInfo, action string, d time.Duration, err error) {
	defer recovered(s.log, "Metrics.OnCallDone")
	s.m.OnCallDone(info, action, d, err)
}

func (s safeMetrics) OnCallHandled(info ocpp.ConnInfo, action string, d time.Duration, err error) {
	defer recovered(s.log, "Metrics.OnCallHandled")
	s.m.OnCallHandled(info, action, d, err)
}

func (s safeMetrics) OnProtocolError(info ocpp.ConnInfo, err error) {
	defer recovered(s.log, "Metrics.OnProtocolError")
	s.m.OnProtocolError(info, err)
}

// Call runs f, a callback the library calls for an observation that has no
// type of its own (a state or session handler), and recovers it like the
// others.
func Call(log *slog.Logger, what string, f func()) {
	defer recovered(log, what)
	f()
}

// CheckSendDispatcher logs at Warn, once at construction, when the OCPP 2.1
// dispatcher d does not implement ocpp.SendDispatcher: the library finds
// DispatchSend by a type assertion, so a wrapper that does not forward it
// hides it, and the SENDs the peer sends are then dropped. It reports
// whether d implements it.
func CheckSendDispatcher(d ocpp.Dispatcher, log *slog.Logger) bool {
	if d == nil {
		return false
	}
	if _, ok := d.(ocpp.SendDispatcher); ok {
		return true
	}
	log.Warn("the OCPP 2.1 dispatcher does not implement ocpp.SendDispatcher; SEND messages will be dropped",
		"dispatcher", fmt.Sprintf("%T", d))
	return false
}
