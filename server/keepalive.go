// SPDX-License-Identifier: MIT

package server

import (
	"fmt"
	"net"
	"time"

	"github.com/otfabric/go-ocpp"
)

// The bounds within which the server notices a station that stopped
// answering, and gives back what its connection held.
const (
	// DefaultKeepAliveIdle, DefaultKeepAliveInterval and
	// DefaultKeepAliveCount are the TCP keep-alive of every connection that
	// ListenAndServe, Serve and ServeWith accept from a TCP listener: the
	// first probe after 15 s without traffic, then one every 5 s, and the
	// connection is closed after 3 unanswered (WithTCPKeepAlive may shorten
	// them).
	DefaultKeepAliveIdle     = 15 * time.Second
	DefaultKeepAliveInterval = 5 * time.Second
	DefaultKeepAliveCount    = 3
	// DeadPeerBound is the time within which the server notices that a
	// station on a TCP connection of its own listener stopped answering:
	// the keep-alive above while the connection is idle, and the write
	// deadline (WithWriteTimeout, at most DeadPeerBound) and the pong
	// deadline (WithPingInterval) while the server writes to it. On Linux
	// the connection's TCP_USER_TIMEOUT is set to the same keep-alive
	// bound, so that data the station does not acknowledge is bounded too.
	// Where the platform cannot set every keep-alive value (OpenBSD,
	// Windows before 10 version 1709), and for unacknowledged data outside
	// Linux, the bound is not met: WithPingInterval(d) bounds the detection
	// at about 2d there.
	DeadPeerBound = DefaultKeepAliveIdle + DefaultKeepAliveCount*DefaultKeepAliveInterval
	// ReplacedDrain bounds the closing of the connection of a session that
	// a new connection of its station replaced: the closing handshake is
	// cut short, and the connection closed, once it has passed, whatever
	// the station does. The session's place in its source's share is given
	// back then, unless application code of the session (a handler,
	// onConnect, onDisconnect) still runs: it keeps the place until it
	// returns.
	ReplacedDrain = 2 * time.Second
)

// keepAliver is a connection whose TCP keep-alive can be set (*net.TCPConn).
type keepAliver interface {
	SetKeepAliveConfig(net.KeepAliveConfig) error
}

// WithTCPKeepAlive sets the TCP keep-alive of the connections that
// ListenAndServe, Serve and ServeWith accept from a TCP listener. It may
// only shorten the default: cfg must have Enable set, and Idle, Interval
// and Count above zero and at most DefaultKeepAliveIdle,
// DefaultKeepAliveInterval and DefaultKeepAliveCount, or New returns
// ocpp.ErrInvalidOption; no value turns the keep-alive off or makes the
// detection slower than DeadPeerBound.
func WithTCPKeepAlive(cfg net.KeepAliveConfig) Option {
	return func(o *options) { o.keepAlive, o.keepAliveSet = cfg, true }
}

// keepAliveOption returns the keep-alive of the options, or an error when
// WithTCPKeepAlive gave one that is not allowed.
func keepAliveOption(o *options) (net.KeepAliveConfig, error) {
	def := net.KeepAliveConfig{Enable: true, Idle: DefaultKeepAliveIdle, Interval: DefaultKeepAliveInterval, Count: DefaultKeepAliveCount}
	if !o.keepAliveSet {
		return def, nil
	}
	c := o.keepAlive
	if !c.Enable || c.Idle <= 0 || c.Idle > def.Idle || c.Interval <= 0 || c.Interval > def.Interval || c.Count <= 0 || c.Count > def.Count {
		return def, fmt.Errorf("%w: WithTCPKeepAlive(%+v) must be enabled, with Idle, Interval and Count above zero and at most %s, %s and %d",
			ocpp.ErrInvalidOption, c, def.Idle, def.Interval, def.Count)
	}
	return c, nil
}

// keepAlive sets the keep-alive of conn, below TLS, when it is a TCP
// connection, and on Linux its TCP_USER_TIMEOUT. A platform that cannot
// set every value (OpenBSD sets none per connection; Windows before 10
// version 1709 cannot set Count) keeps its own for those, and the first
// such connection is logged at Warn.
func (a *acceptor) keepAlive(conn net.Conn) {
	k, ok := conn.(keepAliver)
	if !ok {
		return // not TCP: the application's transport notices a lost peer
	}
	cfg := a.keepAliveCfg
	err := k.SetKeepAliveConfig(cfg)
	if err != nil {
		partial := cfg
		partial.Count = -1
		if k.SetKeepAliveConfig(partial) != nil {
			_ = k.SetKeepAliveConfig(net.KeepAliveConfig{Enable: true, Idle: -1, Interval: -1, Count: -1})
		}
		a.keepAliveWarn.Do(func() {
			a.log.Warn("the TCP keep-alive could not be set in full: the platform's own values apply to what it cannot set", "error", err)
		})
	}
	setUserTimeout(conn, cfg.Idle+time.Duration(cfg.Count)*cfg.Interval)
}
