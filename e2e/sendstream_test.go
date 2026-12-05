// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/client"
	"github.com/otfabric/go-ocpp/server"
)

// heldSends is a CSMS dispatcher whose SEND handler is held until the test
// releases it, and which counts the SENDs it handles.
type heldSends struct {
	gate chan struct{}
	once sync.Once
	n    atomic.Int64
}

func (s *heldSends) Dispatch(ctx context.Context, p ocpp.Peer, action string, payload json.RawMessage) (json.RawMessage, error) {
	return echo(ctx, p, action, payload)
}

func (s *heldSends) DispatchSend(context.Context, ocpp.Peer, string, json.RawMessage) error {
	<-s.gate
	s.n.Add(1)
	return nil
}

func (s *heldSends) release() { s.once.Do(func() { close(s.gate) }) }

// A station may send SENDs at any time, also while the CSMS awaits the
// answer to its own CALL (2.1 Part 4 §4.1.1, §4.2.4): a stream of them
// that the CSMS's SEND handler does not keep up with is no protocol error.
// The SENDs past the incoming queue are dropped and counted
// (Stats.SendsDropped); the connection stays, and the CALL gets its answer.
func TestSendStreamWhileAwaitingKeepsConnection(t *testing.T) {
	sink := &heldSends{gate: make(chan struct{})}
	t.Cleanup(sink.release)
	started, sessions := sessionsOf()
	srv, base := csms(t, nil, server.WithHandler(ocpp.V21, sink), server.WithoutAuthentication(), started)
	answer := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	c := station(t, base+"STREAM", client.WithInsecureTransport(), client.WithVersions(ocpp.V21),
		client.WithHandler(ocpp.V21, ocpp.DispatcherFunc(func(ctx context.Context, p ocpp.Peer, action string, payload json.RawMessage) (json.RawMessage, error) {
			once.Do(func() { close(entered) })
			<-answer // the station answers once its stream is sent
			return json.RawMessage(`{"getVariableResult":[]}`), nil
		})))
	connect(t, c)
	sess := nextSession(t, sessions)
	callErr := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), bound)
		defer cancel()
		callErr <- sess.Call(ctx, "GetVariables", json.RawMessage(`{"getVariableData":[{"component":{"name":"C"},"variable":{"name":"V"}}]}`), nil)
	}()
	<-entered
	const sends = 300
	for i := range sends {
		if err := c.Send(context.Background(), "NotifyPeriodicEventStream", map[string]any{"id": 1, "pending": 0, "basetime": "2026-12-05T00:00:00Z",
			"data": []map[string]any{{"t": i, "v": "1"}}}); err != nil {
			t.Fatalf("Send %d: %v", i, err)
		}
	}
	close(answer)
	if err := <-callErr; err != nil {
		t.Fatalf("the CSMS's CALL: %v", err)
	}
	if n := srv.Stats().SendsDropped; n == 0 {
		t.Fatal("no SEND dropped past the incoming queue")
	}
	sink.release()
	eventually(t, "every SEND handled or dropped", func() bool { return sink.n.Load()+int64(srv.Stats().SendsDropped) == sends })
	if err := sess.Err(); err != nil {
		t.Fatalf("the session ended: %v", err)
	}
	if err := c.Call(context.Background(), "Heartbeat", nil, nil); err != nil {
		t.Fatalf("Call after the stream: %v", err)
	}
}
