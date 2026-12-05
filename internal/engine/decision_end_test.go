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

// An authorizer that allows a CALL after the connection has ended does not
// get it handled: the decision is DecisionEnded, whichever the dispatcher
// sees first, the end or the decision.
func TestAllowAfterEndRefused(t *testing.T) {
	checkNoLeak(t)
	d := &countingDispatcher{}
	obs := &decisions{}
	var e *Endpoint
	e, r := rawPeer(t, ocpp.V201, d, func(c *Config) {
		c.ResponseTimeout = time.Minute
		c.DecisionObserver = obs.observe
		c.Authorizer = ocpp.MessageAuthorizerFunc(func(ctx context.Context, _ ocpp.MessageRequest) error {
			// End the connection, then allow once the end has cancelled the
			// decision's context.
			go e.CloseWith(ocpp.ErrClosed, transport.StatusGoingAway, "bye")
			<-ctx.Done()
			return nil
		})
	})
	writeRaw(t, r, `[2,"m1","Heartbeat",{}]`)
	got := obs.wait(t, 1)
	if got[0].Outcome != ocpp.DecisionEnded || !errors.Is(got[0].Err, ocpp.ErrDecisionEnded) {
		t.Fatalf("decision %+v, want DecisionEnded", got[0])
	}
	<-e.Done()
	if n := d.calls.Load(); n != 0 {
		t.Fatalf("%d handler calls after an allow on an ended connection", n)
	}
}
