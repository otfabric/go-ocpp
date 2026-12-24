// SPDX-License-Identifier: MIT

package server

import (
	"net"
	"syscall"
	"time"
)

// tcpUserTimeout is TCP_USER_TIMEOUT (linux/tcp.h), the same on every
// architecture.
const tcpUserTimeout = 0x12

// setUserTimeout bounds, on a TCP connection, how long data the peer does
// not acknowledge keeps the connection open (TCP_USER_TIMEOUT), so that a
// write to a station that stopped answering is noticed within d too, not
// after the kernel's retransmissions (about 15 minutes by default).
func setUserTimeout(conn net.Conn, d time.Duration) {
	sc, ok := conn.(syscall.Conn)
	if !ok {
		return
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return
	}
	_ = raw.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, tcpUserTimeout, int(d.Milliseconds()))
	})
}
