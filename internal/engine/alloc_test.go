// SPDX-License-Identifier: MIT

//go:build !race

package engine

import (
	"context"
	"encoding/json"
	"runtime"
	"strings"
	"testing"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/internal/transport"
	"github.com/otfabric/go-ocpp/ocppj"
)

// allocDispatcher answers every CALL with the same payload and accepts
// every SEND, without allocating.
type allocDispatcher struct{}

var allocResult = json.RawMessage(`{"currentTime":"2026-11-29T00:00:00Z"}`)

func (allocDispatcher) Dispatch(context.Context, ocpp.Peer, string, json.RawMessage) (json.RawMessage, error) {
	return allocResult, nil
}

func (allocDispatcher) DispatchSend(context.Context, ocpp.Peer, string, json.RawMessage) error {
	return nil
}

// The allocations of the request path with nothing configured: no
// metrics, interceptor, frame observer, message authorizer or decision
// observer (OBS-R02 of otfabric/engineering policy 1.7, "cheap when
// unset"). The path is the dispatcher's, from a decoded incoming CALL to
// its CALLRESULT queued for the writer, and from a decoded SEND to its
// handler's return. The budgets are the counts of v0.10.0, in
// which the debug messages of the request path are built only when the
// logger records them: before, their arguments cost 3 allocations a CALL
// and 2.5 a SEND with the logger discarding them, and AllocsPerRun rounded
// the SEND's 3.5 to 3 on some platforms and 4 on linux/386. They are
// measured with the Go versions and on the platforms of the table, which
// CI runs again (linux/amd64, and linux/386 in the hardening workflow).
// A change that makes the unset path allocate more fails here; one
// that makes it allocate less lowers the budget. A Go version not in the
// table is held to the highest budget.
//
// The race detector changes allocation counts, so this file is built
// without it ("make test" runs with it; "make test-min" without).
var allocBudgets = map[string]struct{ call, send float64 }{
	"go1.26": {call: 7, send: 1}, // go1.26.0: linux/amd64, linux/386
	"go1.27": {call: 9, send: 1}, // go1.27.5: darwin/arm64, linux/amd64, linux/386
}

func allocBudget(send bool) float64 {
	v := runtime.Version()
	if i := strings.IndexByte(v[2:], '.'); i >= 0 {
		if j := strings.IndexByte(v[3+i:], '.'); j >= 0 {
			v = v[:3+i+j]
		}
	}
	b, ok := allocBudgets[v]
	if !ok {
		for _, x := range allocBudgets {
			b.call, b.send = max(b.call, x.call), max(b.send, x.send)
		}
	}
	if send {
		return b.send
	}
	return b.call
}

func TestRequestPathAllocationBudgetUnset(t *testing.T) {
	for _, tt := range []struct {
		name  string
		v     ocpp.Version
		frame ocppj.Frame
	}{
		{"CALL", ocpp.V201, ocppj.Frame{Type: ocppj.Call, ID: "19223201", Action: "Heartbeat", Payload: json.RawMessage(`{}`)}},
		{"SEND", ocpp.V21, ocppj.Frame{Type: ocppj.Send, ID: "19223202", Action: "NotifyPeriodicEventStream", Payload: json.RawMessage(`{}`)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, b := transport.Pipe(tt.v.Subprotocol())
			defer func() { _ = a.Close(1000, ""); _ = b.Close(1000, "") }()
			p := &peer{id: "CS1", v: tt.v}
			e := New(a, Config{Info: ocpp.ConnInfo{StationID: "CS1", Version: tt.v, Role: ocpp.CSMS, SessionID: "s"}, Peer: p, Dispatcher: allocDispatcher{}})
			p.e = e
			defer e.cancel()
			run := func() {
				if tt.frame.Type == ocppj.Send {
					e.handleSend(e.ctx, tt.frame)
					return
				}
				e.handle(tt.frame)
				<-e.results
				e.unwritten.Add(-1)
			}
			run() // warm up
			got := testing.AllocsPerRun(1000, run)
			t.Logf("%s: %.0f allocations per message (%s %s/%s)", tt.name, got, runtime.Version(), runtime.GOOS, runtime.GOARCH)
			if budget := allocBudget(tt.frame.Type == ocppj.Send); got > budget {
				t.Errorf("%s: %.0f allocations per message, budget %.0f", tt.name, got, budget)
			}
		})
	}
}
