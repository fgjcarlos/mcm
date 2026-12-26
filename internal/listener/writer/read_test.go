package writer

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/fgjcarlos/mcm/internal/mosquitto/listeners"
)

func writerFor(t *testing.T, content string) *FileWriter {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mosquitto.conf")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("seed conf: %v", err)
	}
	return New(path)
}

func TestFileWriterRead(t *testing.T) {
	w := writerFor(t, `allow_anonymous false
listener 1883 0.0.0.0

listener 9001
protocol websockets

listener 8883 10.0.0.5
certfile /certs/server.crt
keyfile /certs/server.key
persistence true
max_connections 50
listener 0 /run/mosquitto.sock
listener 8884 broker.example
    allow_anonymous true
`)
	specs, skipped, err := w.Read()
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	want := []listeners.ListenerSpec{
		{ID: "listener-1", Port: 1883, Bind: "0.0.0.0", Protocols: []listeners.Protocol{listeners.ProtocolMQTT}},
		{ID: "listener-2", Port: 9001, Bind: "0.0.0.0", Protocols: []listeners.Protocol{listeners.ProtocolWebSocket}},
		{ID: "listener-3", Port: 8883, Bind: "10.0.0.5", Protocols: []listeners.Protocol{listeners.ProtocolMQTT}, Options: map[string]string{
			"certfile": "/certs/server.crt", "keyfile": "/certs/server.key", "max_connections": "50",
		}},
	}
	if !reflect.DeepEqual(specs, want) {
		t.Errorf("specs =\n%+v\nwant\n%+v", specs, want)
	}
	if len(skipped) != 2 || !strings.Contains(skipped[0], "/run/mosquitto.sock") || !strings.Contains(skipped[1], "broker.example") {
		t.Errorf("skipped = %q, want the Unix socket and the host name", skipped)
	}

	missing := New(filepath.Join(t.TempDir(), "mosquitto.conf"))
	if specs, skipped, err := missing.Read(); err != nil || len(specs) != 0 || len(skipped) != 0 {
		t.Errorf("Read of a missing file = %v, %v, %v; want nothing", specs, skipped, err)
	}
}

// TestFileWriterReadsWhatItWrites pins the round trip: saving the listeners
// just read changes nothing but the layout.
func TestFileWriterReadsWhatItWrites(t *testing.T) {
	w := writerFor(t, fixedConf)
	before, _, err := w.Read()
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if _, err := w.Write(before); err != nil {
		t.Fatalf("Write: %v", err)
	}
	after, skipped, err := w.Read()
	if err != nil {
		t.Fatalf("Read back: %v", err)
	}
	if len(before) != 2 || len(skipped) != 0 || !reflect.DeepEqual(before, after) {
		t.Errorf("listeners changed:\nbefore %+v\nafter  %+v (skipped %v)", before, after, skipped)
	}
}

// TestFileWriterRemovesUnindentedListenerOptions covers a file written by
// hand: a certfile left behind becomes an option of the default listener and
// the broker does not start.
func TestFileWriterRemovesUnindentedListenerOptions(t *testing.T) {
	w := writerFor(t, `listener 8883
certfile /certs/server.crt
keyfile /certs/server.key
persistence true
require_certificate true
`)
	rendered, err := w.Write([]listeners.ListenerSpec{{ID: "one", Port: 1883, Bind: "0.0.0.0", Protocols: []listeners.Protocol{listeners.ProtocolMQTT}}})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	for _, leftover := range []string{"certfile", "keyfile", "require_certificate"} {
		if strings.Contains(rendered.Full, leftover) {
			t.Errorf("%s of the removed listener is still in the file:\n%s", leftover, rendered.Full)
		}
	}
	mustContain(t, rendered.Full, "persistence true")
}
