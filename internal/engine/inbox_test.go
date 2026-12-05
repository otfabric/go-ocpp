// SPDX-License-Identifier: MIT

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
)

// A handler that calls the peer while the peer has filled the incoming
// queue still gets the response the peer sent: the reader goes on reading
// while a CALL awaits its response (a delivered answer is never reported as
// a timeout).
func TestResponseReadBehindFullIncomingQueue(t *testing.T) {
	const bound = 2 * time.Second
	entered := make(chan struct{})
	var callErr atomic.Value
	done := make(chan struct{})
	d := ocpp.DispatcherFunc(func(ctx context.Context, p ocpp.Peer, action string, _ json.RawMessage) (json.RawMessage, error) {
		if action != "BootNotification" {
			return json.RawMessage(`{}`), nil
		}
		close(entered)
		err := p.Call(ctx, "GetVariables", nil, nil)
		callErr.Store(fmt.Sprint(err))
		close(done)
		return json.RawMessage(`{}`), nil
	})
	_, r := rawPeer(t, ocpp.V21, d, func(c *Config) { c.ResponseTimeout = bound })
	writeRaw(t, r, `[2,"b1","BootNotification",{}]`)
	<-entered
	call := readFrame(t, r, ocpp.V21) // the handler's CALL
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*bound)
		defer cancel()
		for i := range 20 {
			if r.conn.WriteMessage(ctx, fmt.Appendf(nil, `[6,"s%d","NotifyPeriodicEventStream",{}]`, i)) != nil {
				return
			}
		}
		_ = r.conn.WriteMessage(ctx, fmt.Appendf(nil, `[3,%q,{}]`, call.ID))
	}()
	select {
	case <-done:
	case <-time.After(3 * bound):
		t.Fatal("the handler's Call did not return")
	}
	if got := callErr.Load().(string); got != "<nil>" {
		t.Fatalf("the handler's Call: %s, want the response the peer sent at once", got)
	}
}
