// SPDX-License-Identifier: MIT

package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
)

type panics struct{}

func (panics) OnConnect(ocpp.ConnInfo)                                   { panic("x") }
func (panics) OnConnectFailed(ocpp.ConnInfo, error)                      { panic("x") }
func (panics) OnDisconnect(ocpp.ConnInfo, error)                         { panic("x") }
func (panics) OnReconnectAttempt(ocpp.ConnInfo, int)                     { panic("x") }
func (panics) OnCallDone(ocpp.ConnInfo, string, time.Duration, error)    { panic("x") }
func (panics) OnCallHandled(ocpp.ConnInfo, string, time.Duration, error) { panic("x") }
func (panics) OnProtocolError(ocpp.ConnInfo, error)                      { panic("x") }

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// Every wrapped callback that panics is recovered and logged with the
// callback's name and its stack; the caller goes on.
func TestRecovered(t *testing.T) {
	var buf lockedBuffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	m := Metrics(panics{}, log)
	info := ocpp.ConnInfo{}
	m.OnConnect(info)
	m.OnConnectFailed(info, nil)
	m.OnDisconnect(info, nil)
	m.OnReconnectAttempt(info, 1)
	m.OnCallDone(info, "a", 0, nil)
	m.OnCallHandled(info, "a", 0, nil)
	m.OnProtocolError(info, nil)
	FrameObserver(func(ocpp.ConnInfo, ocpp.Direction, []byte) { panic("x") }, log)(info, ocpp.Incoming, nil)
	DecisionObserver(func(ocpp.Decision) { panic("x") }, log)(ocpp.Decision{})
	Call(log, "state handler", func() { panic("x") })
	out := buf.b.String()
	for _, name := range []string{"Metrics.OnConnect", "Metrics.OnConnectFailed", "Metrics.OnDisconnect", "Metrics.OnReconnectAttempt",
		"Metrics.OnCallDone", "Metrics.OnCallHandled", "Metrics.OnProtocolError", "frame observer", "decision observer", "state handler"} {
		if !strings.Contains(out, "callback="+name+" ") && !strings.Contains(out, `callback="`+name+`"`) {
			t.Errorf("no log entry for %s", name)
		}
	}
	if !strings.Contains(out, "stack=") {
		t.Error("no stack logged")
	}
}

// Nothing configured is wrapped in nothing: the unset path costs nothing.
func TestUnsetIsNotWrapped(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	if _, ok := Metrics(nil, log).(ocpp.NopMetrics); !ok {
		t.Error("nil metrics not NopMetrics")
	}
	if _, ok := Metrics(ocpp.NopMetrics{}, log).(ocpp.NopMetrics); !ok {
		t.Error("NopMetrics wrapped")
	}
	w := Metrics(panics{}, log)
	if Metrics(w, log) != w {
		t.Error("wrapped twice")
	}
	if FrameObserver(nil, log) != nil || DecisionObserver(nil, log) != nil {
		t.Error("nil observer wrapped")
	}
	called := false
	Call(log, "f", func() { called = true })
	if !called {
		t.Error("Call did not call")
	}
}

type callOnly struct{}

func (callOnly) Dispatch(context.Context, ocpp.Peer, string, json.RawMessage) (json.RawMessage, error) {
	return nil, nil
}

type withSend struct{ callOnly }

func (withSend) DispatchSend(context.Context, ocpp.Peer, string, json.RawMessage) error { return nil }

// A 2.1 dispatcher without DispatchSend (a wrapper that does not forward
// it) is reported once, at construction; one with it is not.
func TestCheckSendDispatcher(t *testing.T) {
	var buf lockedBuffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	if CheckSendDispatcher(nil, log) || buf.b.Len() != 0 {
		t.Error("nil dispatcher reported")
	}
	if !CheckSendDispatcher(withSend{}, log) || buf.b.Len() != 0 {
		t.Error("SendDispatcher reported")
	}
	if CheckSendDispatcher(callOnly{}, log) || !strings.Contains(buf.b.String(), "does not implement ocpp.SendDispatcher") {
		t.Errorf("wrapper not reported: %q", buf.b.String())
	}
}
