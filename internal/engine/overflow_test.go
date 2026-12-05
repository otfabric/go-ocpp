// SPDX-License-Identifier: MIT

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/internal/transport"
)

// While a CALL awaits its response the reader keeps what it reads beyond
// the incoming queue, but not without bound. Past it, a CALL closes the
// connection with 1008 (the peer has more CALLs waiting for an answer than
// OCPP lets it have), and the awaited CALL fails at once instead of at its
// timeout; a SEND, which a peer may send at any time, is dropped and
// counted, and the connection goes on: the awaited response is still read.
func TestIncomingOverflowWhileAwaiting(t *testing.T) {
	for _, kind := range []string{"CALL", "SEND"} {
		t.Run(kind, func(t *testing.T) {
			overflow(t, kind, 0, func(i int) string {
				if kind == "CALL" {
					return fmt.Sprintf(`[2,"c%d","Heartbeat",{}]`, i)
				}
				return fmt.Sprintf(`[6,"s%d","NotifyPeriodicEventStream",{}]`, i)
			}, incomingQueue+maxOverflow+8)
		})
	}
}

// The overflow is bounded in bytes too: 16 times the frame size limit.
func TestIncomingOverflowBoundedInBytes(t *testing.T) {
	const limit = 1 << 10
	pad := strings.Repeat("x", limit-100)
	for _, kind := range []string{"CALL", "SEND"} {
		t.Run(kind, func(t *testing.T) {
			overflow(t, kind, limit, func(i int) string {
				if kind == "CALL" {
					return fmt.Sprintf(`[2,"c%d","Heartbeat",{"p":"%s"}]`, i, pad)
				}
				return fmt.Sprintf(`[6,"s%d","NotifyPeriodicEventStream",{"p":"%s"}]`, i, pad)
			}, incomingQueue+maxOverflowFrames+8)
		})
	}
}

// overflow has the peer send n frames (frame(i)) while a handler's CALL
// awaits its response, and checks the outcome for kind.
func overflow(t *testing.T, kind string, limit int, frame func(int) string, n int) {
	t.Helper()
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
	var dropped atomic.Uint64
	e, r := rawPeer(t, ocpp.V21, d, func(c *Config) {
		c.ResponseTimeout = time.Minute
		c.SendsDropped = &dropped
		if limit > 0 {
			c.Limits.MaxFrameSize = limit
		}
	})
	writeRaw(t, r, `[2,"b1","BootNotification",{}]`)
	<-entered
	call := readFrame(t, r, ocpp.V21) // the handler's CALL, not answered yet
	written := make(chan struct{})
	go func() {
		defer close(written)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for i := range n {
			if r.conn.WriteMessage(ctx, []byte(frame(i))) != nil {
				return
			}
		}
	}()
	if kind == "CALL" {
		overflowEnds(t, e, callErr)
		return
	}
	<-written
	eventually(t, "every SEND to be queued or dropped", func() bool { return uint64(e.queued())+dropped.Load() == uint64(n) })
	if dropped.Load() == 0 {
		t.Fatal("no SEND dropped past the overflow")
	}
	writeRaw(t, r, fmt.Sprintf(`[3,%q,{}]`, call.ID))
	select {
	case err := <-callErr:
		if err != nil {
			t.Fatalf("the handler's Call: %v, want the response read past the dropped SENDs", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the handler's Call did not return")
	}
	if err := e.Err(); err != nil {
		t.Fatalf("the connection ended: %v", err)
	}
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

// A reader that waits for room in a full incoming queue reads on once the
// application sends a CALL, so that it reads the response.
func TestReaderWaitingForRoomReadsResponse(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	d := ocpp.DispatcherFunc(func(ctx context.Context, p ocpp.Peer, action string, _ json.RawMessage) (json.RawMessage, error) {
		if action == "BootNotification" {
			close(entered)
			<-release
		}
		return json.RawMessage(`{}`), nil
	})
	e, r := rawPeer(t, ocpp.V21, d, func(c *Config) { c.ResponseTimeout = time.Minute })
	t.Cleanup(func() { close(release) })
	writeRaw(t, r, `[2,"b1","BootNotification",{}]`)
	<-entered
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for i := range incomingQueue + 1 {
			if r.conn.WriteMessage(ctx, fmt.Appendf(nil, `[6,"s%d","NotifyPeriodicEventStream",{}]`, i)) != nil {
				return
			}
		}
	}()
	eventually(t, "the reader to wait for room in the queue", func() bool { return e.readerWaits.Load()%2 == 1 })
	callErr := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		callErr <- e.Call(ctx, "GetVariables", nil, nil)
	}()
	call := readFrame(t, r, ocpp.V21)
	writeRaw(t, r, fmt.Sprintf(`[3,%q,{}]`, call.ID))
	select {
	case err := <-callErr:
		if err != nil {
			t.Fatalf("Call while the reader waited for room: %v, want the response the peer sent", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Call while the reader waited for room did not return")
	}
}

// A CALL queued behind a SEND that waits for the incoming rate limit when
// the peer closes is dropped, since it can no longer be answered; the SENDs
// around it are delivered.
func TestCallBehindRateLimitedSendDropped(t *testing.T) {
	checkNoLeak(t)
	d := &callSendCounter{}
	e, r := rawPeer(t, ocpp.V21, d, func(c *Config) { c.IncomingRate, c.IncomingBurst = 0.01, 1 })
	writeRaw(t, r, sendFrame("r1"))           // uses the burst
	writeRaw(t, r, sendFrame("r2"))           // waits about 100 s for a token
	writeRaw(t, r, `[2,"c1","Heartbeat",{}]`) // queued behind it
	writeRaw(t, r, sendFrame("r3"))           // and another SEND
	eventually(t, "the frames to be queued", func() bool { return e.queued() == 2 })
	_ = r.conn.Close(transport.StatusNormal, "")
	select {
	case <-e.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the endpoint did not end")
	}
	if n := d.sends.Load(); n != 3 {
		t.Fatalf("%d of 3 SENDs delivered", n)
	}
	if n := d.calls.Load(); n != 0 {
		t.Fatalf("%d CALLs dispatched after the end, want 0", n)
	}
	if n := e.handling.Load(); n != 0 {
		t.Fatalf("%d incoming messages still counted as handled", n)
	}
}

type callSendCounter struct{ calls, sends atomic.Int64 }

func (s *callSendCounter) Dispatch(context.Context, ocpp.Peer, string, json.RawMessage) (json.RawMessage, error) {
	s.calls.Add(1)
	return json.RawMessage(`{}`), nil
}

func (s *callSendCounter) DispatchSend(context.Context, ocpp.Peer, string, json.RawMessage) error {
	s.sends.Add(1)
	return nil
}

// An outgoing authorizer that calls runtime.Goexit ends the caller's
// goroutine, as before, and the decision is still reported as failed.
func TestOutgoingAuthorizerGoexitObserved(t *testing.T) {
	checkNoLeak(t)
	obs := &decisions{}
	e, _ := rawPeer(t, ocpp.V201, &countingDispatcher{}, func(c *Config) {
		c.DecisionObserver = obs.observe
		c.Authorizer = ocpp.MessageAuthorizerFunc(func(context.Context, ocpp.MessageRequest) error {
			runtime.Goexit()
			return nil
		})
	})
	ended := make(chan struct{})
	returned := false
	go func() {
		defer close(ended)
		_ = e.Call(context.Background(), "GetVariables", nil, nil)
		returned = true
	}()
	<-ended
	if returned {
		t.Fatal("Call returned after its authorizer called runtime.Goexit")
	}
	got := obs.wait(t, 1)
	if got[0].Outcome != ocpp.DecisionFailed || got[0].Info.Direction != ocpp.Outgoing || got[0].Info.Action != "GetVariables" {
		t.Fatalf("decision %+v, want a failed outgoing GetVariables", got[0])
	}
}
