// SPDX-License-Identifier: MIT

package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/internal/transport"
)

// A SEND dispatched while draining is decided with a context that the end
// of the connection cancels: the end refuses it at once (DecisionEnded),
// while the authorizer has not returned, and its handler does not run.
func TestDrainSendDecisionEndsWithConnection(t *testing.T) {
	checkNoLeak(t)
	d := &countingDispatcher{}
	obs := &decisions{}
	entered, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	e, r := rawPeer(t, ocpp.V21, d, func(c *Config) {
		c.ResponseTimeout = time.Minute
		c.DecisionObserver = obs.observe
		c.Authorizer = ocpp.MessageAuthorizerFunc(func(ctx context.Context, _ ocpp.MessageRequest) error {
			close(entered)
			select {
			case <-ctx.Done():
				close(cancelled)
			case <-release:
			}
			<-release
			return nil
		})
	})
	t.Cleanup(func() { close(release) })
	e.Drain()
	writeRaw(t, r, sendFrame("s1"))
	<-entered
	_ = r.conn.Close(transport.StatusNormal, "") // the peer ends the connection
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("the end of the connection did not cancel the decision of a SEND dispatched while draining")
	}
	got := obs.wait(t, 1) // before the authorizer returns
	if got[0].Outcome != ocpp.DecisionEnded || !errors.Is(got[0].Err, ocpp.ErrDecisionEnded) {
		t.Fatalf("decision %+v, want DecisionEnded", got[0])
	}
	if n := d.sends.Load(); n != 0 {
		t.Fatalf("the SEND's handler ran %d times", n)
	}
}

// A SEND delivered after the end is decided with a context the end does not
// cancel, and its decision stands: allowed, its handler runs.
func TestSendAfterEndDecisionStands(t *testing.T) {
	checkNoLeak(t)
	b := &blockingCounter{entered: make(chan struct{}), release: make(chan struct{})}
	obs := &decisions{}
	var ctxErr error
	e, r := rawPeer(t, ocpp.V21, b, func(c *Config) {
		c.DecisionObserver = obs.observe
		c.Authorizer = ocpp.MessageAuthorizerFunc(func(ctx context.Context, req ocpp.MessageRequest) error {
			if req.Send {
				ctxErr = ctx.Err()
			}
			return nil
		})
	})
	writeRaw(t, r, `[2,"c1","Heartbeat",{}]`)
	<-b.entered
	writeRaw(t, r, sendFrame("q1"))
	_ = r.conn.Close(transport.StatusNormal, "")
	eventually(t, "the end of the connection", func() bool { return e.Err() != nil })
	close(b.release)
	<-e.Done()
	if n := b.n.Load(); n != 1 {
		t.Fatalf("%d of 1 SENDs delivered after the end", n)
	}
	if ctxErr != nil {
		t.Fatalf("the decision of a SEND delivered after the end had its context ended: %v", ctxErr)
	}
	got := obs.wait(t, 2)
	if x := got[1]; !x.Send || x.Outcome != ocpp.DecisionAllowed {
		t.Fatalf("decision %+v, want the SEND allowed", x)
	}
}
