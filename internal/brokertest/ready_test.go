package brokertest

import (
	"io"
	"net"
	"sync/atomic"
	"testing"
)

// TestWaitReadyIgnoresConnectionsClosedBeforeTheAnswer reproduces a published
// Docker port: it accepts and drops connections until the broker is up.
func TestWaitReadyIgnoresConnectionsClosedBeforeTheAnswer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close() //nolint:errcheck

	const dropped = 3
	var accepted atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			if accepted.Add(1) > dropped {
				_, _ = io.ReadFull(conn, make([]byte, len(connectPacket)))
				// CONNACK, not authorized: the broker is up.
				_, _ = conn.Write([]byte{0x20, 2, 0, 5})
			}
			_ = conn.Close()
		}
	}()

	WaitReady(t, listener.Addr().String())
	if got := accepted.Load(); got != dropped+1 {
		t.Fatalf("connections = %d, want %d: ready before the broker answered", got, dropped+1)
	}
}
