// Package brokertest holds helpers for the tests that run a real Mosquitto.
package brokertest

import (
	"io"
	"net"
	"testing"
	"time"
)

// connectPacket is an anonymous MQTT 3.1.1 CONNECT with the client id "r".
var connectPacket = []byte{0x10, 13, 0, 4, 'M', 'Q', 'T', 'T', 4, 2, 0, 5, 0, 1, 'r'}

// WaitReady waits until the plain MQTT listener at addr answers a CONNECT.
//
// An accepted TCP connection is not enough: Docker accepts connections on a
// published port before the process in the container listens, and resets them.
// A refused login is an answer too, so the check needs no credentials.
func WaitReady(t testing.TB, addr string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if answers(addr) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("the broker at %s did not answer an MQTT CONNECT", addr)
}

func answers(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	defer conn.Close() //nolint:errcheck
	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		return false
	}
	if _, err := conn.Write(connectPacket); err != nil {
		return false
	}
	var connack [4]byte
	_, err = io.ReadFull(conn, connack[:])
	return err == nil && connack[0] == 0x20
}
