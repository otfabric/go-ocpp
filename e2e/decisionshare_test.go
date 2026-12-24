// SPDX-License-Identifier: MIT

package e2e

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/server"
)

// heldAuthenticator says which station it is asked about on entered and
// holds every decision until release, then refuses.
type heldAuthenticator struct {
	entered chan string
	release chan struct{}
}

func (a *heldAuthenticator) Authenticate(ctx context.Context, r server.ConnectRequest) error {
	a.entered <- r.StationID
	select {
	case <-a.release:
	case <-ctx.Done():
	}
	return errors.New("refused")
}

// upgrade sends a station's WebSocket handshake on conn and returns its
// answer's status, or 0 when the connection ends without one.
func upgrade(conn net.Conn, id string) <-chan int {
	status := make(chan int, 1)
	go func() {
		req := "GET /ocpp/" + id + " HTTP/1.1\r\nHost: csms\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
			"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Protocol: ocpp2.0.1\r\n\r\n"
		if _, err := conn.Write([]byte(req)); err != nil {
			status <- 0
			return
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			status <- 0
			return
		}
		_ = resp.Body.Close()
		status <- resp.StatusCode
	}()
	return status
}

// One source holds at most its share (an eighth of WithMaxStations) of
// connections: with its share waiting for the Authenticator, its next
// connection is closed at accept, without asking, and a request from
// another source is still asked about. Over ws:// and over wss:// through
// the server's own TLS listener.
func TestAuthenticatorShareOfOneSource(t *testing.T) {
	for _, secure := range []bool{false, true} {
		t.Run(map[bool]string{false: "ws", true: "wss"}[secure], func(t *testing.T) {
			const maxStations, share = 16, 2
			auth := &heldAuthenticator{entered: make(chan string, maxStations), release: make(chan struct{})}
			failed := newRefusals()
			opts := []server.Option{server.WithHandler(ocpp.V201, ocpp.DispatcherFunc(echo)), server.WithAuthenticator(auth),
				server.WithMetrics(failed), server.WithMaxStations(maxStations), server.WithHandshakeTimeout(time.Hour)}
			p := newPKI(t)
			if secure {
				opts = append(opts, server.WithTLS(&tls.Config{Certificates: []tls.Certificate{p.issue(t, "csms", true)}}))
			}
			srv, err := server.New(opts...)
			if err != nil {
				t.Fatal(err)
			}
			ln := newPipeListener()
			served := make(chan error, 1)
			go func() { served <- srv.Serve(ln) }()
			var conns []net.Conn
			// dial returns nil when the server closed the connection
			// during the TLS handshake.
			dial := func(ip string) net.Conn {
				conn := ln.dial(t, ip)
				if secure {
					tc := tls.Client(conn, &tls.Config{ServerName: "localhost", RootCAs: p.caPool})
					if err := tc.Handshake(); err != nil {
						_ = conn.Close()
						return nil
					}
					conn = tc
				}
				conns = append(conns, conn)
				return conn
			}

			// The source opens as many connections as the whole budget:
			// its share is asked about, the others are closed at once.
			var held []<-chan int
			var heldConns []net.Conn
			refused := 0
			for i := range maxStations {
				id := fmt.Sprint("A", i)
				conn := dial("10.0.5.1")
				if conn == nil {
					if i < share {
						t.Fatalf("connection %d of one source closed in its TLS handshake", i+1)
					}
					refused++
					continue
				}
				status := upgrade(conn, id)
				select {
				case got := <-auth.entered:
					if i >= share {
						t.Errorf("request %d of one source reached the Authenticator (%s)", i+1, got)
					}
					held = append(held, status)
					heldConns = append(heldConns, conn)
				case code := <-status:
					if i < share || code != 0 {
						t.Fatalf("request %d of one source = %d, want the connection closed", i+1, code)
					}
					refused++
				}
			}
			if refused != maxStations-share {
				t.Errorf("%d of one source's %d connections refused, want %d", refused, maxStations, maxStations-share)
			} else if err := failed.next(t, server.ErrStationLimit); !strings.Contains(err.Error(), "2 connections from 10.0.5.1") {
				t.Errorf("the refusal reported: %v", err)
			}
			// Another source is still asked about.
			status := upgrade(dial("10.0.5.2"), "B")
			select {
			case got := <-auth.entered:
				if got != "B" {
					t.Errorf("asked about %s, want B", got)
				}
				held = append(held, status)
			case code := <-status:
				t.Fatalf("another source's request = %d while one source waits", code)
			}

			close(auth.release)
			for _, status := range held {
				if code := <-status; code != http.StatusUnauthorized {
					t.Errorf("a held request, refused by the Authenticator = %d", code)
				}
			}
			// The decisions returned and the server closed their
			// connections, which gave the source's places back (a place is
			// given back before the station sees the end of its
			// connection): the source is asked about again.
			for _, conn := range heldConns {
				_, _ = io.Copy(io.Discard, conn)
			}
			status = upgrade(dial("10.0.5.1"), "again")
			if got := <-auth.entered; got != "again" {
				t.Errorf("asked about %s, want again", got)
			}
			if code := <-status; code != http.StatusUnauthorized {
				t.Errorf("the source's request after its decisions returned = %d", code)
			}
			for _, conn := range conns {
				_ = conn.Close()
			}
			if err := srv.Shutdown(context.Background()); err != nil {
				t.Errorf("Shutdown: %v", err)
			}
			if err := <-served; !errors.Is(err, ocpp.ErrClosed) {
				t.Errorf("Serve: %v", err)
			}
		})
	}
}
