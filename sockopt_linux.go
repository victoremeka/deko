//go:build linux

package main

import (
	"crypto/tls"
	"net"

	"golang.org/x/sys/unix"
)

const (
	dscpAF41            = 0x88
	tcpLowatBytes       = 16 * 1024
	minPacingBytesPerSc = 500 * 1000
)

func tuneUDPSocket(conn *net.UDPConn, initialBitrateKbps int) {
	if conn == nil {
		return
	}
	rawConn, err := conn.SyscallConn()
	if err != nil {
		return
	}
	pacingBytesPerSec := max((initialBitrateKbps*1000/8)*5/2, minPacingBytesPerSc)
	_ = rawConn.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_TOS, dscpAF41)
		_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MAX_PACING_RATE, pacingBytesPerSec)
	})
}

func tuneTCPSocket(c net.Conn) {
	var tc *net.TCPConn
	switch conn := c.(type) {
	case *net.TCPConn:
		tc = conn
	case *tls.Conn:
		if inner, ok := conn.NetConn().(*net.TCPConn); ok {
			tc = inner
		}
	}
	if tc == nil {
		return
	}
	_ = tc.SetNoDelay(true)
	raw, err := tc.SyscallConn()
	if err != nil {
		return
	}
	_ = raw.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT, tcpLowatBytes)
		_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_TOS, dscpAF41)
	})
}
