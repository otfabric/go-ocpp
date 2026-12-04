// SPDX-License-Identifier: MIT

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
)

// While a CALL awaits its response the reader keeps what it reads beyond
// the incoming queue, but not without bound: a peer that sends more than
// the overflow allows has its connection closed with 1008, and the CALL
// fails at once instead of at its timeout.
func TestIncomingOverflowWhileAwaitingClosesConnection(t *testing.T) {
	entered := make(chan struct{})
	callErr := make(chan error, 1)
	d := ocpp.DispatcherFunc(func(ctx context.Context, p ocpp.Peer, action string, _ json.RawMessage) (json.RawMessage, error) {
		if action != "BootNotification" {
			return json.RawMessage(`{}`), nil
		}
		close(entered)
		callErr <- p.Call(ctx, "GetVariables", nil, nil)
		return json.RawMessage(`{}`), nil
	})
	e, r := rawPeer(t, ocpp.V21, d, func(c *Config) { c.ResponseTimeout = time.Minute })
	writeRaw(t, r, `[2,"b1","BootNotification",{}]`)
	<-entered
	_ = readFrame(t, r, ocpp.V21) // the handler's CALL, not answered
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for i := range incomingQueue + maxOverflow + 8 {
			if r.conn.WriteMessage(ctx, fmt.Appendf(nil, `[6,"s%d","NotifyPeriodicEventStream",{}]`, i)) != nil {
				return
			}
		}
	}()
	overflowEnds(t, e, callErr)
}

// The overflow is bounded in bytes too: 16 times the frame size limit.
func TestIncomingOverflowBoundedInBytes(t *testing.T) {
	entered := make(chan struct{})
	callErr := make(chan error, 1)
	d := ocpp.DispatcherFunc(func(ctx context.Context, p ocpp.Peer, action string, _ json.RawMessage) (json.RawMessage, error) {
		if action != "BootNotification" {
			return json.RawMessage(`{}`), nil
		}
		close(entered)
		callErr <- p.Call(ctx, "GetVariables", nil, nil)
		return json.RawMessage(`{}`), nil
	})
	const limit = 1 << 10
	e, r := rawPeer(t, ocpp.V21, d, func(c *Config) { c.ResponseTimeout = time.Minute; c.Limits.MaxFrameSize = limit })
	writeRaw(t, r, `[2,"b1","BootNotification",{}]`)
	<-entered
	_ = readFrame(t, r, ocpp.V21)
	pad := make([]byte, limit-100)
	for i := range pad {
		pad[i] = 'x'
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for i := range incomingQueue + maxOverflowFrames + 8 {
			if r.conn.WriteMessage(ctx, fmt.Appendf(nil, `[6,"s%d","NotifyPeriodicEventStream",{"p":"%s"}]`, i, pad)) != nil {
				return
			}
		}
	}()
	overflowEnds(t, e, callErr)
}

// overflowEnds waits until the handler's Call fails at once, long before its
// timeout, and checks that the connection ended for the overflow.
func overflowEnds(t *testing.T, e *Endpoint, callErr <-chan error) {
	t.Helper()
	select {
	case err := <-callErr:
		if err == nil {
			t.Fatal("the handler's Call succeeded without a response")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the overflow did not end the connection")
	}
	<-e.Done()
	if err := e.Err(); !errors.Is(err, ocpp.ErrConnectionLost) || !errors.Is(err, ocpp.ErrProtocol) {
		t.Fatalf("Err: %v, want ErrConnectionLost and ErrProtocol", err)
	}
}
