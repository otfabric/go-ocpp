// SPDX-License-Identifier: MIT

//go:build !linux

package server

import (
	"net"
	"time"
)

// setUserTimeout sets nothing on this platform: data a station does not
// acknowledge is bounded by the write deadline (WithWriteTimeout) while it
// is written, and by the pong deadline with WithPingInterval.
func setUserTimeout(net.Conn, time.Duration) {}
