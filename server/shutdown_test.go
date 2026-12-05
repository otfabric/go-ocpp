// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-ocpp"
)

// The wait of Shutdown for a session handler is bounded also when the
// response timeout is set to zero or a negative value: it ends at the
// default response timeout, and the call is counted as abandoned.
func TestShutdownBoundsTheSessionHandlerWait(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second} {
		t.Run(d.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gate := make(chan struct{})
				srv, err := New(WithHandler(ocpp.V16, ocpp.DispatcherFunc(nil)), WithoutAuthentication(), WithResponseTimeout(d),
					WithSessionHandler(nil, func(*Session, error) { <-gate }))
				if err != nil {
					t.Fatal(err)
				}
				sess := &Session{srv: srv, holds: 1}
				srv.enter() // as ServeHTTP does
				go func() {
					srv.leaveFor(sess)
					srv.disconnected(srv.log, sess, nil)
				}()
				synctest.Wait()
				start := time.Now()
				err = srv.Shutdown(context.Background())
				if !errors.Is(err, ocpp.ErrClosed) || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("Shutdown = %v, want ocpp.ErrClosed and context.DeadlineExceeded", err)
				}
				if took := time.Since(start); took < DefaultResponseTimeout || took > DefaultResponseTimeout+time.Second {
					t.Fatalf("Shutdown returned after %v, want %v", took, DefaultResponseTimeout)
				}
				if n := srv.Stats().SessionHandlersAbandoned; n != 1 {
					t.Fatalf("abandoned %d, want 1", n)
				}
				close(gate)
				synctest.Wait()
				if err := srv.Shutdown(context.Background()); err != nil {
					t.Fatalf("Shutdown after the call returned: %v", err)
				}
			})
		})
	}
}
