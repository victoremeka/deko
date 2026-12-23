//go:build !linux

package main

import (
	"crypto/tls"
	"net"
)

func tuneUDPSocket(_ *net.UDPConn, _ int) {}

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
	if tc != nil {
		_ = tc.SetNoDelay(true)
	}
}
