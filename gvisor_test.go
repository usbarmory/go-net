// Copyright (c) The go-net authors. All Rights Reserved.
//
// Use of this source code is governed by the license
// that can be found in the LICENSE file.

package gnet

import (
	"context"
	"net"
	"syscall"
	"testing"
)

// TestGVisorListenUnspecified listens on 0.0.0.0, as net.Listen("tcp4",
// ":port") callers that name the address do, and connects through loopback.
func TestGVisorListenUnspecified(t *testing.T) {
	g := NewGVisorStack(NICID)

	if err := g.EnableLoopback(); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	laddr := &net.TCPAddr{IP: net.IPv4zero, Port: 7777}

	c, err := g.Socket(ctx, "tcp4", syscall.AF_INET, syscall.SOCK_STREAM, laddr, nil)

	if err != nil {
		t.Fatalf("listen on %v: %v", laddr, err)
	}

	l := c.(net.Listener)
	defer l.Close()

	accepted := make(chan error, 1)

	go func() {
		conn, err := l.Accept()

		if err == nil {
			conn.Close()
		}

		accepted <- err
	}()

	raddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7777}
	c, err = g.Socket(ctx, "tcp4", syscall.AF_INET, syscall.SOCK_STREAM, nil, raddr)

	if err != nil {
		t.Fatalf("dial %v: %v", raddr, err)
	}

	c.(net.Conn).Close()

	if err := <-accepted; err != nil {
		t.Fatalf("accept: %v", err)
	}
}
