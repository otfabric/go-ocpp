// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/client"
	"github.com/otfabric/go-ocpp/server"
)

// refusalRecorder records the stations whose authentication refusal
// Metrics.OnConnectFailed was told of; its first report of another refusal
// blocks until the test releases it (an ordinary consumer that is stuck).
type refusalRecorder struct {
	ocpp.NopMetrics
	blocked atomic.Bool
	gate    chan struct{}
	mu      sync.Mutex
	refused []string
}

func (m *refusalRecorder) OnConnectFailed(info ocpp.ConnInfo, err error) {
	if errors.Is(err, server.ErrNotAuthenticated) {
		m.mu.Lock()
		m.refused = append(m.refused, info.StationID)
		m.mu.Unlock()
		return
	}
	if m.blocked.CompareAndSwap(false, true) {
		<-m.gate
	}
}

func (m *refusalRecorder) stations() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.refused...)
}

// OBS-R03: while the consumer of the ordinary observations is blocked, a
// flood of requests without a station identity from one source does not
// crowd out or hold up another station's authentication refusal: the
// reports of refusals made before the Authenticator are counted, not
// queued, past an eighth of the observation queue per source and reason
// (Stats.ObservationsCoalesced), and security facts have places, and a
// delivering goroutine, of their own. The refusal is delivered while the
// ordinary consumer is still blocked; nothing is dropped, and once it is
// released a Warn record says how many reports were coalesced.
func TestRefusalFloodKeepsAuthenticationRefusals(t *testing.T) {
	m := &refusalRecorder{gate: make(chan struct{})}
	var released sync.Once
	release := func() { released.Do(func() { close(m.gate) }) }
	t.Cleanup(release)
	logs := &syncBuffer{}
	srv, base := csms(t, nil, server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithMetrics(m),
		server.WithLogger(slog.New(slog.NewTextHandler(logs, nil))),
		server.WithAuthenticator(server.AuthenticatorFunc(func(context.Context, server.ConnectRequest) error {
			return errors.New("bad password")
		})))
	httpBase := "http://" + strings.TrimPrefix(base, "ws://")
	get := func(hc *http.Client) {
		if resp, err := hc.Get(httpBase); err == nil {
			_ = resp.Body.Close()
		}
	}
	get(http.DefaultClient) // the first refusal holds the observer
	const flood = 1100
	var wg sync.WaitGroup
	var sent atomic.Int64
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hc := &http.Client{Timeout: 5 * time.Second}
			for sent.Add(1) <= flood {
				get(hc)
			}
		}()
	}
	wg.Wait()
	c := station(t, base+"VICTIM", client.WithInsecureTransport(), client.WithVersions(ocpp.V201), client.WithBasicAuth("VICTIM", "wrong-password-0000"))
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	err := c.Connect(ctx)
	cancel()
	var he *client.HandshakeError
	if !errors.As(err, &he) || he.StatusCode != http.StatusUnauthorized {
		t.Fatalf("Connect: %v, want HTTP 401", err)
	}
	eventually(t, "the station's authentication refusal to be delivered while the ordinary consumer is blocked", func() bool {
		got := m.stations()
		return len(got) > 0 && got[len(got)-1] == "VICTIM"
	})
	if !m.blocked.Load() {
		t.Fatal("the ordinary consumer was never blocked")
	}
	if st := srv.Stats(); st.ObservationsDropped != 0 || st.SecurityObservationsDropped != 0 || st.ObservationsCoalesced == 0 {
		t.Fatalf("ObservationsDropped %d, SecurityObservationsDropped %d, ObservationsCoalesced %d; want 0, 0 and more",
			st.ObservationsDropped, st.SecurityObservationsDropped, st.ObservationsCoalesced)
	}
	release()
	eventually(t, "the coalesced reports to be announced", func() bool {
		return strings.Contains(logs.String(), "connection refusals not reported one by one") && strings.Contains(logs.String(), "source=127.0.0.1")
	})
}
