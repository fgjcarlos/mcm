package diagnostics

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/fgjcarlos/mcm/internal/config"
	"github.com/fgjcarlos/mcm/internal/tlsutil"
)

// PositiveOK reports whether the positive test (subscribe+publish round
// trip) succeeded. Kept as a method to mirror how callers inspect the
// verifier result.
func (r VerifyActiveResult) PositiveOK() bool {
	return r.OK || r.PositiveMessage != "" && (r.Stage == "ok" || r.Stage == "negative" || r.Stage == "positive")
}

// TestVerifyActive covers issue #293 acceptance criteria 2-4. Each
// scenario runs against an in-process mochi MQTT broker with explicit
// per-user ACLs so we can prove the verifier detects "broker reachable
// but serving the OLD configuration".
func TestVerifyActive(t *testing.T) {
	t.Parallel()

	t.Run("positive and negative both pass when broker serves new config", func(t *testing.T) {
		t.Parallel()
		_, addr := startVerifyBroker(t, verifyBrokerACL{
			users: map[string]verifyUserACL{
				"alice": {
					allowed: []string{"sensors/temperature", "sensors/humidity"},
					denied:  []string{"sensors/forbidden"},
				},
			},
		})
		host, port := splitHostPort(t, addr)

		opts := VerifyActiveOptions{
			Config:           cfgWithCreds(host, port, "", ""),
			Username:         "alice",
			Password:         "test-pass-alice",
			AllowedTopic:     "sensors/temperature",
			DeniedTopic:      "sensors/forbidden",
			DialTimeout:      2 * time.Second,
			RoundTripTimeout: 2 * time.Second,
			SubTimeout:       2 * time.Second,
		}
		result := VerifyActive(context.Background(), opts)
		if !result.OK {
			t.Fatalf("VerifyActive OK=false, want true; stage=%s message=%s positive=%q negative=%q",
				result.Stage, result.Message, result.PositiveMessage, result.NegativeMessage)
		}
		if !strings.Contains(result.PositiveMessage, "OK") {
			t.Errorf("PositiveMessage missing 'OK': %s", result.PositiveMessage)
		}
		if !strings.Contains(result.NegativeMessage, "rejected") {
			t.Errorf("NegativeMessage missing 'rejected': %s", result.NegativeMessage)
		}
		if !strings.Contains(result.DeniedTopicMessage, "refused") {
			t.Errorf("DeniedTopicMessage missing 'refused': %s", result.DeniedTopicMessage)
		}
	})

	t.Run("positive fails when broker still serves old config", func(t *testing.T) {
		t.Parallel()
		// Broker does not know the new test user (only the bootstrap admin) — the
		// positive test's subscribe+publish will be rejected.
		_, addr := startVerifyBroker(t, verifyBrokerACL{
			users: map[string]verifyUserACL{
				"old-user": {
					allowed: []string{"old/topic"},
				},
			},
		})
		host, port := splitHostPort(t, addr)

		opts := VerifyActiveOptions{
			Config:           cfgWithCreds(host, port, "", ""),
			Username:         "alice",
			Password:         "test-pass-alice",
			AllowedTopic:     "sensors/temperature",
			DeniedTopic:      "another/old/topic",
			DialTimeout:      2 * time.Second,
			RoundTripTimeout: 2 * time.Second,
			SubTimeout:       2 * time.Second,
		}
		result := VerifyActive(context.Background(), opts)
		if result.OK {
			t.Fatalf("VerifyActive OK=true, want false (broker serves OLD config — alice does not exist); result: %+v", result)
		}
	})

	t.Run("negative fails when broker accepts unknown user", func(t *testing.T) {
		t.Parallel()
		// Broker has NO ACL file (anonymous-style allow-all): an unknown
		// user can connect. The verifier must flag this — the broker is
		// using the OLD config (no auth check).
		_, addr := startNoACLBroker(t)
		host, port := splitHostPort(t, addr)

		opts := VerifyActiveOptions{
			Config:           cfgWithCreds(host, port, "", ""),
			Username:         "alice",
			Password:         "test-pass-alice",
			AllowedTopic:     "sensors/temperature",
			DeniedTopic:      "sensors/forbidden",
			DialTimeout:      2 * time.Second,
			RoundTripTimeout: 2 * time.Second,
			SubTimeout:       2 * time.Second,
		}
		result := VerifyActive(context.Background(), opts)
		if result.OK {
			t.Fatalf("VerifyActive OK=true, want false (unknown user was accepted); result: %+v", result)
		}
	})

	t.Run("auth failure surfaces as failed verification", func(t *testing.T) {
		t.Parallel()
		_, addr := startVerifyBroker(t, verifyBrokerACL{
			users: map[string]verifyUserACL{
				"alice": {
					allowed: []string{"sensors/temperature"},
				},
			},
		})
		host, port := splitHostPort(t, addr)

		opts := VerifyActiveOptions{
			Config:           cfgWithCreds(host, port, "", ""),
			Username:         "alice",
			Password:         "wrong-password",
			AllowedTopic:     "sensors/temperature",
			DeniedTopic:      "sensors/forbidden",
			DialTimeout:      2 * time.Second,
			RoundTripTimeout: 2 * time.Second,
			SubTimeout:       2 * time.Second,
		}
		result := VerifyActive(context.Background(), opts)
		if result.OK {
			t.Fatalf("VerifyActive OK=true, want false (wrong password); result: %+v", result)
		}
	})

	t.Run("negative permission stage fails when the broker grants the denied topic", func(t *testing.T) {
		t.Parallel()
		// The broker denies nothing for alice, so the denied topic is in
		// fact allowed. The verification must fail: the rendered denial
		// is not in effect, so the broker is not serving the policy MCM
		// wrote.
		_, addr := startVerifyBroker(t, verifyBrokerACL{
			users: map[string]verifyUserACL{
				"alice": {
					allowed: []string{"sensors/temperature"},
				},
			},
		})
		host, port := splitHostPort(t, addr)

		opts := VerifyActiveOptions{
			Config:           cfgWithCreds(host, port, "", ""),
			Username:         "alice",
			Password:         "test-pass-alice",
			AllowedTopic:     "sensors/temperature",
			DeniedTopic:      "sensors/forbidden",
			DialTimeout:      2 * time.Second,
			RoundTripTimeout: 2 * time.Second,
			SubTimeout:       2 * time.Second,
		}
		result := VerifyActive(context.Background(), opts)
		if result.OK {
			t.Fatalf("VerifyActive OK=true, want false (the broker granted the denied topic); result: %+v", result)
		}
		if result.Stage != "negative_permission" {
			t.Errorf("Stage = %q, want %q", result.Stage, "negative_permission")
		}
		if !strings.Contains(result.DeniedTopicMessage, "granted") {
			t.Errorf("DeniedTopicMessage missing 'granted': %s", result.DeniedTopicMessage)
		}
	})

	t.Run("negative permission stage is skipped when the policy denies nothing", func(t *testing.T) {
		t.Parallel()
		// The rendered policy denies nothing for alice, so there is no
		// expected denial to prove: the stage reports a skip and the
		// verification stays successful.
		_, addr := startVerifyBroker(t, verifyBrokerACL{
			users: map[string]verifyUserACL{
				"alice": {
					allowed: []string{"sensors/temperature"},
				},
			},
		})
		host, port := splitHostPort(t, addr)

		opts := VerifyActiveOptions{
			Config:           cfgWithCreds(host, port, "", ""),
			Username:         "alice",
			Password:         "test-pass-alice",
			AllowedTopic:     "sensors/temperature",
			DialTimeout:      2 * time.Second,
			RoundTripTimeout: 2 * time.Second,
			SubTimeout:       2 * time.Second,
		}
		result := VerifyActive(context.Background(), opts)
		if !result.OK {
			t.Fatalf("VerifyActive OK=false, want true (the denial stage is skipped); stage=%s message=%s",
				result.Stage, result.Message)
		}
		if !strings.Contains(result.DeniedTopicMessage, "skipped") {
			t.Errorf("DeniedTopicMessage missing 'skipped': %s", result.DeniedTopicMessage)
		}
	})
}

// splitHostPort returns (host, port) for the given "host:port" string.
func splitHostPort(t *testing.T, addr string) (string, int) {
	t.Helper()
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	var port int
	if _, err := fmt.Sscanf(portStr, "%d", &port); err != nil {
		t.Fatalf("parse port %q: %v", portStr, err)
	}
	return host, port
}

// cfgWithCreds builds a MosquittoConfig that points at host:port with
// the given credentials.
func cfgWithCreds(host string, port int, username, password string) config.MosquittoConfig {
	cfg := config.Default().Mosquitto
	cfg.Host = host
	cfg.Port = port
	cfg.Username = username
	cfg.Password = password
	return cfg
}

func TestBuildTLSConfigReportsMissingClientKeyPairFile(t *testing.T) {
	cfg := config.Default().Mosquitto
	cfg.TLS.Enabled = true
	cfg.TLS.ClientCertFile = "client.crt"

	_, err := tlsutil.BuildMosquittoTLSConfig(cfg)
	if err == nil {
		t.Fatal("BuildMosquittoTLSConfig returned nil error, want missing key pair error")
	}
	if !strings.Contains(err.Error(), "client_cert_file") || !strings.Contains(err.Error(), "client_key_file") {
		t.Fatalf("error = %q, want actionable client cert/key message", err.Error())
	}
}

func TestBuildTLSConfigIPHostYieldsEmptyServerName(t *testing.T) {
	cfg := config.Default().Mosquitto
	cfg.Host = "127.0.0.1"
	cfg.TLS.Enabled = true

	tlsCfg, err := tlsutil.BuildMosquittoTLSConfig(cfg)
	if err != nil {
		t.Fatalf("BuildMosquittoTLSConfig returned error: %v", err)
	}
	if tlsCfg.ServerName != "" {
		t.Fatalf("ServerName = %q, want empty string for IP host", tlsCfg.ServerName)
	}
}

// A broker that accepts the connection and never answers must be reported
// with a reason: a pending token has no error of its own.
func TestVerifyActiveSaysWhyWhenTheBrokerDoesNotAnswer(t *testing.T) {
	t.Parallel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	host, port := splitHostPort(t, listener.Addr().String())

	result := VerifyActive(context.Background(), VerifyActiveOptions{
		Config:           cfgWithCreds(host, port, "", ""),
		Username:         "alice",
		Password:         "test-pass-alice",
		AllowedTopic:     "sensors/temperature",
		DialTimeout:      300 * time.Millisecond,
		RoundTripTimeout: 300 * time.Millisecond,
		SubTimeout:       300 * time.Millisecond,
	})
	if result.OK {
		t.Fatal("VerifyActive OK=true against a broker that does not answer")
	}
	if strings.Contains(result.Message, "<nil>") || !strings.Contains(result.Message, "no answer from the broker within 300ms") {
		t.Errorf("Message does not say why: %s", result.Message)
	}
}

// With TLS on, the credentials must never leave over a plain connection, even
// when the TLS one fails.
func TestVerifyActiveNeverSendsPlaintextWhenTLSIsOn(t *testing.T) {
	t.Parallel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	first := make(chan byte, 16)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buffer := make([]byte, 1)
			if _, err := io.ReadFull(conn, buffer); err == nil {
				first <- buffer[0]
			}
			_ = conn.Close()
		}
	}()
	host, port := splitHostPort(t, listener.Addr().String())

	result := VerifyActive(context.Background(), VerifyActiveOptions{
		Config:           cfgWithCreds(host, port, "", ""),
		TLS:              &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12},
		Username:         "alice",
		Password:         "test-pass-alice",
		AllowedTopic:     "sensors/temperature",
		DialTimeout:      time.Second,
		RoundTripTimeout: time.Second,
		SubTimeout:       time.Second,
	})
	if result.OK {
		t.Fatal("VerifyActive OK=true against a listener that closes every connection")
	}
	if len(first) == 0 {
		t.Fatal("the probe did not connect")
	}
	for len(first) > 0 {
		if got := <-first; got != 0x16 { // a TLS handshake record
			t.Errorf("a connection started with 0x%02x, not with a TLS handshake", got)
		}
	}
}
