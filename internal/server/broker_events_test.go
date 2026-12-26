package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"nhooyr.io/websocket"

	"github.com/fgjcarlos/mcm/internal/auth"
	"github.com/fgjcarlos/mcm/internal/config"
	"github.com/fgjcarlos/mcm/internal/logging"
	"github.com/fgjcarlos/mcm/internal/storage"
)

// captureHandler is a minimal slog.Handler that records every Record so a
// test can assert on the status/method/path that withRequestLogging
// ultimately observed. MarshalAttrs is left to the default JSON shape so
// Attr values come through as their native Go types (ints stay ints).
type captureHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r.Clone())
	return nil
}
func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureHandler) findAttr(r slog.Record, key string) (slog.Attr, bool) {
	found := false
	var attr slog.Attr
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == key {
			attr = a
			found = true
			return false
		}
		return true
	})
	return attr, found
}

// TestBrokerEventsWebSocketUpgradeWorksThroughWithRequestLogging reproduces the
// regression where withRequestLogging wraps the handler with a *statusRecorder
// that does not implement http.Hijacker and exposes no Unwrap() escape hatch.
// As a result, websocket.Accept cannot complete the upgrade through the
// production middleware chain and the client never sees 101 Switching Protocols.
//
// Acceptance criteria (issue #273):
//   - 101 Switching Protocols is returned for an authorized handshake.
//   - The client receives the initial broker_status frame and a subsequent event.
//   - The handler under test is the FULL production chain (withRequestLogging).
//   - WriteTimeout survival is covered separately by
//     TestBrokerEventsWebSocketSurvivesServerWriteTimeout; this test focuses on
//     the upgrade through the middleware, so httptest.NewServer (WriteTimeout=0)
//     is the right tool here.
func TestBrokerEventsWebSocketUpgradeWorksThroughWithRequestLogging(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	// Build the FULL production middleware chain used by server.Run.
	handler := withRequestLogging(app.Handler(), logging.Discard(), app.metrics, nil)

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Dial directly so the HTTP handshake response is captured and asserted.
	// The WebSocket handler now revalidates the admin user before upgrade (issue #276),
	// so seed one whose ID matches the JWT's user_id claim.
	wsUser := seedAdminUser(t, store, "ws-test", "ws-test-password", false)
	token, _, err := app.tokens.Issue(wsUser.ID, wsUser.Username, auth.RoleAdmin, 0, app.now().UTC())
	if err != nil {
		t.Fatalf("Issue token returned error: %v", err)
	}

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/v1/broker/events"
	conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{webSocketSubprotocol},
		HTTPHeader: http.Header{
			"Sec-WebSocket-Protocol": []string{"mcm.v1, Bearer." + token},
		},
	})
	if err != nil {
		t.Fatalf("websocket.Dial returned error: %v", err)
	}
	defer conn.CloseNow()

	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("websocket status = %d, want %d (101 Switching Protocols)", resp.StatusCode, http.StatusSwitchingProtocols)
	}
	if got := conn.Subprotocol(); got != webSocketSubprotocol {
		t.Fatalf("negotiated subprotocol = %q, want %q", got, webSocketSubprotocol)
	}

	// Stream round-trip — proves the recorder wraps the hijacked connection
	// without breaking the broker event pipeline.
	initialFrame := readTestWebSocketFrame(t, ctx, conn)
	if !strings.Contains(initialFrame, `"type":"broker_status"`) {
		t.Fatalf("initial websocket frame = %s, want broker_status", initialFrame)
	}

	app.brokerEvents.Publish(TopicEvent("factory/through-logging", []byte(`{"v":1}`), 256))
	topicFrame := readTestWebSocketFrame(t, ctx, conn)
	if !strings.Contains(topicFrame, `"type":"topic_message"`) || !strings.Contains(topicFrame, `"topic":"factory/through-logging"`) {
		t.Fatalf("topic frame through withRequestLogging = %s, want topic_message event", topicFrame)
	}
}

// TestWithRequestLoggingRecordsStatus101AfterWebSocketUpgrade is a regression
// guard for the metrics/log half of issue #273: a successful WebSocket upgrade
// through withRequestLogging must NOT be logged as HTTP 200. The client sees
// 101, the access log records 101, and the mcm_http_requests_total counter
// increments the 101 series.
//
// Implementation note: nhooyr.io/websocket v1.8.17 calls
// w.WriteHeader(http.StatusSwitchingProtocols) at accept.go:135 BEFORE the
// hijack, so the recorder's status is updated via the existing WriteHeader
// path. statusRecorder does not need a special-case in Hijack() to learn the
// real status — the test exercises that path end-to-end so any future change
// that breaks it (e.g. moving the WriteHeader behind the hijack, or wrapping
// the writer with a layer that swallows the status) is caught here.
func TestWithRequestLoggingRecordsStatus101AfterWebSocketUpgrade(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	cap := &captureHandler{}
	logger := slog.New(cap)

	handler := withRequestLogging(app.Handler(), logger, app.metrics, nil)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Dial directly so the HTTP handshake response is captured and asserted.
	// The WebSocket handler revalidates the admin user before upgrade (issue #276),
	// so seed one whose ID matches the JWT's user_id claim.
	wsMetricUser := seedAdminUser(t, store, "ws-metric-test", "ws-metric-test-password", false)
	token, _, err := app.tokens.Issue(wsMetricUser.ID, wsMetricUser.Username, auth.RoleAdmin, 0, app.now().UTC())
	if err != nil {
		t.Fatalf("Issue token returned error: %v", err)
	}

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/v1/broker/events"
	conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{webSocketSubprotocol},
		HTTPHeader: http.Header{
			"Sec-WebSocket-Protocol": []string{"mcm.v1, Bearer." + token},
		},
	})
	if err != nil {
		t.Fatalf("websocket.Dial returned error: %v", err)
	}
	defer conn.CloseNow()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("websocket status = %d, want %d", resp.StatusCode, http.StatusSwitchingProtocols)
	}

	// Read the initial broker_status frame so the handler returns and
	// withRequestLogging writes the access log + bumps the metrics.
	_, _, _ = conn.Reader(ctx)                    // drain initial frame; ignore errors
	conn.Close(websocket.StatusNormalClosure, "") //nolint:errcheck
	// Wait briefly for the server-side goroutine to flush the log + counter.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cap.mu.Lock()
		n := len(cap.records)
		cap.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// --- Log assertion -----------------------------------------------------
	cap.mu.Lock()
	records := append([]slog.Record(nil), cap.records...)
	cap.mu.Unlock()
	if len(records) == 0 {
		t.Fatalf("withRequestLogging emitted no access log records for the WebSocket upgrade")
	}
	var lastStatus int
	var foundHTTPRequest bool
	for _, r := range records {
		if r.Message != "http_request" {
			continue
		}
		foundHTTPRequest = true
		if attr, ok := cap.findAttr(r, "status"); ok {
			if v, ok := attr.Value.Any().(int64); ok {
				lastStatus = int(v)
			}
		}
	}
	if !foundHTTPRequest {
		t.Fatalf("no http_request log record among captured records: %d", len(records))
	}
	if lastStatus != http.StatusSwitchingProtocols {
		t.Fatalf("access log status = %d, want %d (101)", lastStatus, http.StatusSwitchingProtocols)
	}

	// --- Prometheus counter assertion -------------------------------------
	// Counter for status=101 should have observed exactly one increment.
	got101 := testutil.ToFloat64(app.metrics.HTTPRequests.WithLabelValues("GET", "/api/v1/broker/events", "101"))
	if got101 != 1 {
		t.Fatalf("mcm_http_requests_total{GET,/api/v1/broker/events,101} = %v, want 1", got101)
	}
	// Counter for status=200 must NOT have been bumped by the upgrade.
	got200 := testutil.ToFloat64(app.metrics.HTTPRequests.WithLabelValues("GET", "/api/v1/broker/events", "200"))
	if got200 != 0 {
		t.Fatalf("mcm_http_requests_total{GET,/api/v1/broker/events,200} = %v, want 0 (upgrade must not be logged as 200)", got200)
	}
}

// TestBrokerEventsWebSocketSurvivesServerWriteTimeout verifies that a long-lived
// WebSocket subscriber is NOT forcibly closed by the http.Server WriteTimeout.
//
// Empirical finding (issue #161): the WebSocket connection survives the server
// WriteTimeout because http.Hijacker.Hijack() clears connection deadlines via an
// internal SetDeadline(time.Time{}) call (see net/http/server.go hijackLocked).
// No production code change is required — this test exists to guard that contract
// for future Go / library upgrades and middleware changes that might reintroduce
// a deadline on the hijacked connection.
//
// This test uses a real http.Server with a short WriteTimeout (not httptest.NewServer
// whose WriteTimeout is 0) and asserts the WebSocket connection stays alive for
// > 3× that WriteTimeout.
func TestBrokerEventsWebSocketSurvivesServerWriteTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping: test requires real timing (not short)")
	}

	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	// Very short WriteTimeout makes the problem manifest quickly.
	// Production uses 30 s; we shrink it here so the test runs in < 2 s.
	const writeTimeout = 300 * time.Millisecond
	// Hold the connection for > 3× the WriteTimeout to prove no server-side
	// deadline is ending the connection prematurely.
	const holdDuration = 3 * writeTimeout

	// Use a real http.Server (not httptest.NewServer whose WriteTimeout is 0).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen returned error: %v", err)
	}
	srv := &http.Server{
		Handler:      app.Handler(),
		WriteTimeout: writeTimeout,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	serverURL := "http://" + ln.Addr().String()

	ctx, cancel := context.WithTimeout(context.Background(), holdDuration+2*time.Second)
	defer cancel()

	conn := openAuthorizedTestWebSocket(t, ctx, app, serverURL, "/api/v1/broker/events")
	defer conn.CloseNow()

	// Read the initial broker_status frame (always sent on subscribe).
	initialFrame := readTestWebSocketFrame(t, ctx, conn)
	if !strings.Contains(initialFrame, `"type":"broker_status"`) {
		t.Fatalf("initial websocket frame = %s, want broker_status", initialFrame)
	}

	// Publish events and read them continuously for holdDuration (> 3× WriteTimeout).
	// If the server's WriteTimeout deadline were still active on the hijacked
	// connection, writes would fail and the server would close the conn.
	deadline := time.Now().Add(holdDuration)
	for time.Now().Before(deadline) {
		app.brokerEvents.Publish(TopicEvent("test/heartbeat", []byte(`"ping"`), 64))
		readCtx, readCancel := context.WithTimeout(ctx, writeTimeout+100*time.Millisecond)
		_, _, readErr := conn.Read(readCtx)
		readCancel()
		if readErr != nil {
			t.Fatalf(
				"WebSocket connection dropped after %s hold (WriteTimeout=%s): %v",
				time.Since(deadline.Add(-holdDuration)), writeTimeout, readErr,
			)
		}
	}

	// One final event to confirm the connection is still healthy at the end.
	app.brokerEvents.Publish(TopicEvent("test/final", []byte(`"done"`), 64))
	finalCtx, finalCancel := context.WithTimeout(ctx, writeTimeout+100*time.Millisecond)
	defer finalCancel()
	_, _, finalErr := conn.Read(finalCtx)
	if finalErr != nil {
		t.Fatalf("WebSocket connection not alive after %s hold: %v", holdDuration, finalErr)
	}
}

func TestBrokerEventsWebSocketRejectsMissingBearerToken(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	server := httptest.NewServer(app.Handler())
	t.Cleanup(server.Close)

	response := dialTestWebSocketRaw(t, server.URL, "/api/v1/broker/events", "")

	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("websocket status = %d, want %d", response.StatusCode, http.StatusUnauthorized)
	}

	assertLatestSecurityEvent(t, store, storage.SecurityEvent{
		Category: "protected_websocket_access_failed",
		Reason:   "missing_bearer_token",
		Method:   http.MethodGet,
		Path:     "/api/v1/broker/events",
	})
}

func TestBrokerEventsWebSocketRejectsInvalidBearerToken(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	server := httptest.NewServer(app.Handler())
	t.Cleanup(server.Close)

	response := dialTestWebSocketRaw(t, server.URL, "/api/v1/broker/events", "mcm.v1, Bearer.not-a-valid-token")

	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("websocket status = %d, want %d", response.StatusCode, http.StatusUnauthorized)
	}

	assertLatestSecurityEvent(t, store, storage.SecurityEvent{
		Category: "protected_websocket_access_failed",
		Reason:   "invalid_bearer_token",
		Method:   http.MethodGet,
		Path:     "/api/v1/broker/events",
	})
}

func TestExtractWebSocketBearer(t *testing.T) {
	cases := []struct {
		name   string
		header string
		want   string
		ok     bool
	}{
		{"empty", "", "", false},
		{"only subprotocol", "mcm.v1", "", false},
		{"empty bearer", "mcm.v1, Bearer.", "", false},
		{"valid", "mcm.v1, Bearer.abc.def.ghi", "abc.def.ghi", true},
		{"case insensitive prefix", "MCM.v1, bearer.abc", "abc", true},
		{"token with padding stripped", " mcm.v1 , Bearer.abc ", "abc", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := extractWebSocketBearer(tc.header)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("extractWebSocketBearer(%q) = (%q,%v), want (%q,%v)", tc.header, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestBrokerEventsWebSocketSendsStatusAndTopicEvents(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	server := httptest.NewServer(app.Handler())
	t.Cleanup(server.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn := openAuthorizedTestWebSocket(t, ctx, app, server.URL, "/api/v1/broker/events")
	defer conn.CloseNow()

	initialFrame := readTestWebSocketFrame(t, ctx, conn)
	if !strings.Contains(initialFrame, `"type":"broker_status"`) || !strings.Contains(initialFrame, `"status":"disconnected"`) {
		t.Fatalf("initial websocket frame = %s, want disconnected broker status", initialFrame)
	}

	app.brokerEvents.Publish(TopicEvent("factory/line1/temperature", []byte(`{"temperature":21.5,"unit":"c"}`), 256))

	topicFrame := readTestWebSocketFrame(t, ctx, conn)
	if !strings.Contains(topicFrame, `"type":"topic_message"`) {
		t.Fatalf("topic websocket frame = %s, want topic message event", topicFrame)
	}
	if !strings.Contains(topicFrame, `"topic":"factory/line1/temperature"`) {
		t.Fatalf("topic websocket frame missing topic: %s", topicFrame)
	}
	if !strings.Contains(topicFrame, `"payload_format":"json"`) || !strings.Contains(topicFrame, "temperature") {
		t.Fatalf("topic websocket frame missing formatted JSON payload: %s", topicFrame)
	}
}

func TestBrokerEventsWebSocketSendsRecentTopicBacklogOnConnect(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })
	app.brokerEvents.Publish(TopicEvent("factory/line1/temperature", []byte(`{"temperature":21.5}`), 256))

	server := httptest.NewServer(app.Handler())
	t.Cleanup(server.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn := openAuthorizedTestWebSocket(t, ctx, app, server.URL, "/api/v1/broker/events")
	defer conn.CloseNow()

	initialFrame := readTestWebSocketFrame(t, ctx, conn)
	if !strings.Contains(initialFrame, `"type":"broker_status"`) {
		t.Fatalf("initial websocket frame = %s, want broker status", initialFrame)
	}

	topicFrame := readTestWebSocketFrame(t, ctx, conn)
	if !strings.Contains(topicFrame, `"type":"topic_message"`) || !strings.Contains(topicFrame, `"topic":"factory/line1/temperature"`) {
		t.Fatalf("topic backlog frame = %s, want recent topic event", topicFrame)
	}
}

func TestTopicEventTruncatesLargePayloads(t *testing.T) {
	event := TopicEvent("factory/large", []byte("1234567890"), 6)
	if !event.Truncated {
		t.Fatal("TopicEvent truncated=false, want true")
	}
	if event.PayloadPreview != "123456" {
		t.Fatalf("PayloadPreview = %q, want %q", event.PayloadPreview, "123456")
	}
	if event.PayloadBytes != 10 {
		t.Fatalf("PayloadBytes = %d, want 10", event.PayloadBytes)
	}
	if event.Payload == nil || !event.Payload.Truncated || event.Payload.ByteLength != 10 {
		t.Fatalf("Payload inspection = %+v, want truncated metadata for 10 bytes", event.Payload)
	}
	if event.Sparkplug != nil {
		t.Fatalf("Sparkplug = %+v, want nil for generic MQTT topic", event.Sparkplug)
	}
}

func TestTopicEventInspectsJSONObject(t *testing.T) {
	event := TopicEvent("factory/json", []byte(`{"unit":"c","temperature":21.5,"line":"one"}`), 256)
	if event.PayloadFormat != "json" || event.Payload == nil {
		t.Fatalf("event payload metadata = format %q inspection %+v, want json inspection", event.PayloadFormat, event.Payload)
	}
	if event.Payload.DetectedType != "json_object" || !event.Payload.JSONValid {
		t.Fatalf("inspection = %+v, want valid json object", event.Payload)
	}
	wantKeys := []string{"line", "temperature", "unit"}
	if fmt.Sprint(event.Payload.JSONTopLevelKeys) != fmt.Sprint(wantKeys) {
		t.Fatalf("top-level keys = %v, want %v", event.Payload.JSONTopLevelKeys, wantKeys)
	}
	if !strings.Contains(event.PayloadPreview, "temperature") {
		t.Fatalf("PayloadPreview = %q, want formatted JSON preview", event.PayloadPreview)
	}
}

func TestTopicEventInspectsJSONArray(t *testing.T) {
	event := TopicEvent("factory/array", []byte(`[1,{"ok":true},3]`), 256)
	if event.Payload == nil || event.Payload.DetectedType != "json_array" || event.Payload.JSONElementCount != 3 {
		t.Fatalf("inspection = %+v, want json array element count 3", event.Payload)
	}
}

func TestTopicEventInspectsJSONScalar(t *testing.T) {
	event := TopicEvent("factory/scalar", []byte(`"active"`), 256)
	if event.Payload == nil || event.Payload.DetectedType != "json_scalar" || !strings.Contains(event.Payload.JSONScalarSummary, "active") {
		t.Fatalf("inspection = %+v, want json scalar summary", event.Payload)
	}
}

func TestTopicEventKeepsInvalidJSONAsSafeTextPreview(t *testing.T) {
	event := TopicEvent("factory/invalid-json", []byte(`{"unit":"c"`), 256)
	if event.PayloadFormat != "text" || event.Payload == nil || event.Payload.JSONValid {
		t.Fatalf("event = %+v inspection %+v, want invalid JSON treated as text", event, event.Payload)
	}
	if event.PayloadPreview != `{"unit":"c"` {
		t.Fatalf("PayloadPreview = %q, want existing text preview", event.PayloadPreview)
	}
}

func TestTopicEventClassifiesPlainText(t *testing.T) {
	event := TopicEvent("factory/text", []byte("pump started"), 256)
	if event.PayloadFormat != "text" || event.Payload == nil || event.Payload.DetectedType != "text" || event.Payload.JSONValid {
		t.Fatalf("event = %+v inspection %+v, want text metadata", event, event.Payload)
	}
}

func TestTopicEventOmitsBinaryLikeRawPayload(t *testing.T) {
	event := TopicEvent("factory/binary", []byte{0x00, 0xff, 's', 'e', 'c', 'r', 'e', 't'}, 256)
	if event.PayloadFormat != "binary" || event.Payload == nil || event.Payload.DetectedType != "binary" {
		t.Fatalf("event = %+v inspection %+v, want binary metadata", event, event.Payload)
	}
	if strings.Contains(event.PayloadPreview, "secret") || !strings.Contains(event.PayloadPreview, "binary payload omitted") {
		t.Fatalf("PayloadPreview = %q, want bounded binary omission without raw bytes", event.PayloadPreview)
	}
}

func TestTopicEventAddsSparkplugMetadataForSparkplugTopics(t *testing.T) {
	event := TopicEvent("spBv1.0/PlantA/DDATA/Line1/Motor7", []byte("protobuf bytes"), 256)
	if event.Sparkplug == nil {
		t.Fatal("Sparkplug = nil, want metadata")
	}
	if event.Sparkplug.Namespace != "spBv1.0" || event.Sparkplug.GroupID != "PlantA" || event.Sparkplug.MessageType != "DDATA" || event.Sparkplug.EdgeNodeID != "Line1" || event.Sparkplug.DeviceID != "Motor7" {
		t.Fatalf("Sparkplug metadata = %+v, want parsed DDATA metadata", event.Sparkplug)
	}
	if event.PayloadPreview == "" || event.PayloadBytes == 0 || event.Payload == nil {
		t.Fatalf("TopicEvent lost payload preview/inspection metadata: %+v", event)
	}
}

func TestBrokerEventHubPersistsBrokerMetrics(t *testing.T) {
	app, store := newTestApp(t)
	defer store.Close()

	app.brokerEvents.Publish(TopicEvent("factory/line1", []byte("hello"), 256))

	events, err := store.ListBrokerMetricEvents(context.Background(), storage.BrokerMetricQuery{Limit: 10})
	if err != nil {
		t.Fatalf("ListBrokerMetricEvents returned error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d persisted broker metric events, want 1", len(events))
	}
	if events[0].Topic != "factory/line1" || events[0].PayloadBytes != 5 || events[0].PayloadFormat != "text" {
		t.Fatalf("unexpected persisted broker metric event: %#v", events[0])
	}
	if events[0].PayloadFormat == "hello" {
		t.Fatal("raw payload was persisted")
	}
}

// The persisted broker metric events feed the observed-traffic window, and
// that window is read back with a bounded query. The broker-sourced events
// ($SYS metrics and broker log lines) are not observed traffic: persisting
// them would spend the budget of the window on events the traffic never
// counts, and the observed traffic would silently lose application
// messages.
func TestBrokerEventHubDoesNotPersistBrokerSourcedEvents(t *testing.T) {
	app, store := newTestApp(t)
	defer store.Close()

	app.brokerEvents.Publish(BrokerEvent{Type: "broker_sys_metric", Source: "mosquitto_sys", Topic: "$SYS/broker/clients/connected", ObservedAt: time.Now().UTC()})
	app.brokerEvents.Publish(BrokerEvent{Type: "broker_log_entry", Source: "mosquitto_log", Message: "New client connected", ObservedAt: time.Now().UTC()})
	app.brokerEvents.Publish(TopicEvent("factory/line1", []byte("hello"), 256))

	events, err := store.ListBrokerMetricEvents(context.Background(), storage.BrokerMetricQuery{Limit: 10})
	if err != nil {
		t.Fatalf("ListBrokerMetricEvents returned error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d persisted broker metric events, want 1 (the observed traffic only)", len(events))
	}
	if events[0].Type != "topic_message" || events[0].Topic != "factory/line1" {
		t.Fatalf("unexpected persisted broker metric event: %#v", events[0])
	}
}

// The broker log entries carry the client identifiers and topics the broker
// itself wrote. The diagnostics route that serves them requires the auditor
// role, so the event stream must not hand them to a lower role.
func TestBrokerEventHubKeepsBrokerLogEntriesFromLowerRoles(t *testing.T) {
	hub := NewBrokerEventHub()

	viewer, unsubscribeViewer := hub.Subscribe(1, auth.RoleViewer)
	defer unsubscribeViewer()
	auditor, unsubscribeAuditor := hub.Subscribe(2, auth.RoleAuditor)
	defer unsubscribeAuditor()

	// A new subscriber receives the status backlog first; drain it so the
	// assertions below look at the broker log entry and nothing else.
	drain := func(ch <-chan BrokerEvent) {
		for {
			select {
			case <-ch:
				continue
			default:
			}
			return
		}
	}
	drain(viewer)
	drain(auditor)

	hub.Publish(BrokerEvent{Type: "broker_log_entry", Source: "mosquitto_log", Message: "New client connected as probe", ObservedAt: time.Now().UTC()})

	select {
	case event := <-viewer:
		t.Fatalf("viewer subscriber received a broker log entry: %#v", event)
	case <-time.After(100 * time.Millisecond):
	}

	select {
	case event := <-auditor:
		if event.Type != "broker_log_entry" {
			t.Fatalf("auditor subscriber event type = %q, want broker_log_entry", event.Type)
		}
	case <-time.After(time.Second):
		t.Fatal("auditor subscriber did not receive the broker log entry")
	}
}

// The onboarding connection test (#353) observes the new account through
// the broker log stream: the event of a connection line names the account
// Mosquitto authenticated, not only the client id the client chose.
func TestBrokerLogPollerPublishesTheConnectedUsername(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "mosquitto.log")
	// The source keeps a bounded age window, so the line carries the current
	// broker timestamp.
	line := fmt.Sprintf("%d: New client connected from 172.18.0.1:52344 as auto-1F2E (p2, c1, k60, u'device-sensor-01').\n", time.Now().Unix())
	if err := os.WriteFile(logPath, []byte(line), 0o600); err != nil {
		t.Fatalf("write log: %v", err)
	}
	app, store := newTestApp(t, func(cfg *config.Config) { cfg.Mosquitto.LogPath = logPath })
	defer store.Close()

	events, unsubscribe := app.brokerEvents.Subscribe(1, auth.RoleAuditor)
	defer unsubscribe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go app.StartBrokerLogPoller(ctx)

	deadline := time.After(3 * time.Second)
	for {
		select {
		case event := <-events:
			if event.Type != "broker_log_entry" {
				continue
			}
			if event.Kind != "client_connected" || event.ClientID != "auto-1F2E" || event.Username != "device-sensor-01" {
				t.Fatalf("broker log event = %#v; want client_connected auto-1F2E as device-sensor-01", event)
			}
			encoded, err := json.Marshal(event)
			if err != nil {
				t.Fatalf("marshal event: %v", err)
			}
			if !strings.Contains(string(encoded), `"username":"device-sensor-01"`) {
				t.Fatalf("event JSON lacks the username field: %s", encoded)
			}
			return
		case <-deadline:
			t.Fatal("the log poller published no broker_log_entry event")
		}
	}
}

// A broker refusal of a subscription (the 0x80 SUBACK code Mosquitto
// answers when the account may not read the filter) reaches Paho only in the
// result map of the token. Treating it as a success would report the $SYS
// subscription as available while the broker dropped it.
func TestSubscriptionRefusalReportsTheRefusedFilter(t *testing.T) {
	if err := subscriptionRefusal(map[string]byte{"$SYS/#": 0x80}, "$SYS/#"); err == nil {
		t.Fatal("subscriptionRefusal accepted a refused subscription")
	}
	if err := subscriptionRefusal(map[string]byte{"#": 0x00, "$SYS/#": 0x01}, "$SYS/#"); err != nil {
		t.Fatalf("subscriptionRefusal rejected a granted subscription: %v", err)
	}
	if err := subscriptionRefusal(map[string]byte{"#": 0x00}, "$SYS/#"); err != nil {
		t.Fatalf("subscriptionRefusal rejected an unreported filter: %v", err)
	}
}

func TestComputeBrokerTrafficMetricsAggregatesRecentTopicHotspots(t *testing.T) {
	now := time.Date(2026, 5, 21, 14, 5, 30, 0, time.UTC)
	events := []BrokerEvent{
		{Type: "topic_message", Topic: "factory/line1/temp", ObservedAt: now.Add(-30 * time.Second)},
		{Type: "topic_message", Topic: "factory/line1/temp", ObservedAt: now.Add(-90 * time.Second)},
		{Type: "topic_message", Topic: "factory/line2/temp", ObservedAt: now.Add(-2 * time.Minute)},
		{Type: "topic_message", Topic: "factory/old", ObservedAt: now.Add(-10 * time.Minute)},
		{Type: "broker_log", Message: "ignored", ObservedAt: now.Add(-time.Minute)},
	}

	metrics := computeBrokerTrafficMetrics(events, now, 5*time.Minute, 5)

	if metrics.MessageCount != 3 {
		t.Fatalf("MessageCount = %d, want 3", metrics.MessageCount)
	}
	if metrics.MessageRatePerMinute != 0.6 {
		t.Fatalf("MessageRatePerMinute = %v, want 0.6", metrics.MessageRatePerMinute)
	}
	if len(metrics.TopTopics) != 2 {
		t.Fatalf("TopTopics length = %d, want 2", len(metrics.TopTopics))
	}
	if metrics.TopTopics[0].Name != "factory/line1/temp" || metrics.TopTopics[0].Count != 2 {
		t.Fatalf("top topic = %+v, want factory/line1/temp count 2", metrics.TopTopics[0])
	}
	if metrics.TopClientsAvailable || metrics.TopClientsNote == "" {
		t.Fatalf("top client availability = %v note %q, want unavailable with note", metrics.TopClientsAvailable, metrics.TopClientsNote)
	}
	if len(metrics.RatePoints) == 0 {
		t.Fatal("RatePoints is empty")
	}
}

func TestBrokerEventHubSnapshotIncludesPersistedTrafficMetrics(t *testing.T) {
	app, store := newTestApp(t)
	defer store.Close()

	now := time.Now().UTC()
	app.brokerEvents.Publish(BrokerEvent{Type: "topic_message", Topic: "factory/persisted", ObservedAt: now.Add(-time.Minute)})

	restarted := NewBrokerEventHub()
	restarted.SetPersistence(store, time.Hour)
	snapshot := restarted.Snapshot()

	if snapshot.Traffic.MessageCount != 1 {
		t.Fatalf("persisted traffic message count = %d, want 1", snapshot.Traffic.MessageCount)
	}
	if len(snapshot.Traffic.TopTopics) != 1 || snapshot.Traffic.TopTopics[0].Name != "factory/persisted" {
		t.Fatalf("persisted traffic top topics = %+v, want factory/persisted", snapshot.Traffic.TopTopics)
	}
	if !strings.Contains(snapshot.Traffic.Persistence, "persisted") {
		t.Fatalf("traffic persistence note = %q, want persisted note", snapshot.Traffic.Persistence)
	}
}

func TestBrokerEventHubFansOutLogEvents(t *testing.T) {
	hub := NewBrokerEventHub()
	first, unsubscribeFirst := hub.Subscribe(0, auth.RoleAuditor)
	defer unsubscribeFirst()
	second, unsubscribeSecond := hub.Subscribe(0, auth.RoleAuditor)
	defer unsubscribeSecond()

	drainInitialStatus(t, first)
	drainInitialStatus(t, second)

	hub.Publish(BrokerLogEvent("info", "Broker connected"))

	for name, ch := range map[string]<-chan BrokerEvent{"first": first, "second": second} {
		event := readBrokerEvent(t, ch)
		if event.Type != "broker_log" {
			t.Fatalf("%s subscriber event type = %q, want broker_log", name, event.Type)
		}
		if event.Source != "mcm" || event.Severity != "info" || event.Message != "Broker connected" {
			t.Fatalf("%s subscriber log event = %+v, want mcm/info/Broker connected", name, event)
		}
	}
}

func TestBrokerEventHubReplaysBoundedLogBuffer(t *testing.T) {
	hub := NewBrokerEventHub()
	for i := 0; i < maxBrokerLogBuffer+5; i++ {
		hub.Publish(BrokerLogEvent("debug", fmt.Sprintf("log-%03d", i)))
	}

	events, unsubscribe := hub.Subscribe(0, auth.RoleAuditor)
	defer unsubscribe()
	drainInitialStatus(t, events)

	count := 0
	var firstLog BrokerEvent
	for {
		select {
		case event := <-events:
			if event.Type != "broker_log" {
				t.Fatalf("replayed event type = %q, want broker_log", event.Type)
			}
			if count == 0 {
				firstLog = event
			}
			count++
		case <-time.After(25 * time.Millisecond):
			if count != maxBrokerLogBuffer {
				t.Fatalf("replayed log count = %d, want %d", count, maxBrokerLogBuffer)
			}
			if firstLog.Message != "log-005" {
				t.Fatalf("first replayed log = %q, want oldest retained log-005", firstLog.Message)
			}
			return
		}
	}
}

func drainInitialStatus(t *testing.T, ch <-chan BrokerEvent) {
	t.Helper()
	event := readBrokerEvent(t, ch)
	if event.Type != "broker_status" || event.Status != "disconnected" {
		t.Fatalf("initial event = %+v, want disconnected broker status", event)
	}
}

func readBrokerEvent(t *testing.T, ch <-chan BrokerEvent) BrokerEvent {
	t.Helper()
	select {
	case event := <-ch:
		return event
	case <-time.After(250 * time.Millisecond):
		t.Fatal("timed out waiting for broker event")
	}
	return BrokerEvent{}
}

// dialTestWebSocketRaw performs a raw HTTP WebSocket upgrade request and returns the
// HTTP response without completing the WebSocket handshake. This is used for auth
// rejection tests where the server returns a non-101 response before any upgrade.
func dialTestWebSocketRaw(t *testing.T, serverURL string, path string, protocolHeader string) *http.Response {
	t.Helper()

	addr := strings.TrimPrefix(serverURL, "http://")
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("Dial returned error: %v", err)
	}
	defer conn.Close()

	request := "GET " + path + " HTTP/1.1\r\n" +
		"Host: " + addr + "\r\n" +
		"Connection: Upgrade\r\n" +
		"Upgrade: websocket\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n"
	if protocolHeader != "" {
		request += "Sec-WebSocket-Protocol: " + protocolHeader + "\r\n"
	}
	request += "\r\n"
	if _, err := conn.Write([]byte(request)); err != nil {
		t.Fatalf("Write handshake returned error: %v", err)
	}

	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatalf("ReadResponse returned error: %v", err)
	}
	return response
}

// openAuthorizedTestWebSocket dials a WebSocket using nhooyr.io/websocket with a valid
// bearer token in the Sec-WebSocket-Protocol header. It asserts the handshake succeeds
// and the negotiated subprotocol matches webSocketSubprotocol.
func openAuthorizedTestWebSocket(t *testing.T, ctx context.Context, app *App, serverURL string, path string) *websocket.Conn {
	t.Helper()

	// The WebSocket handler now calls loadCurrentUser before upgrade (issue #276),
	// so the admin user referenced by the JWT must exist and not be disabled.
	// Create it once per test app and reuse the real ID when issuing the token.
	ctx = app.contextOrBackground(ctx)
	user, err := app.store.GetAdminUserByUsername(ctx, "ws-test")
	if err != nil {
		hash, hashErr := auth.HashPassword("ws-test-password")
		if hashErr != nil {
			t.Fatalf("HashPassword returned error: %v", hashErr)
		}
		user, err = app.store.CreateAdminUser(ctx, storage.CreateAdminUserParams{
			Username:     "ws-test",
			PasswordHash: hash,
		})
		if err != nil {
			t.Fatalf("CreateAdminUser returned error: %v", err)
		}
	}

	token, _, err := app.tokens.Issue(user.ID, user.Username, auth.RoleAdmin, 0, app.now().UTC())
	if err != nil {
		t.Fatalf("Issue token returned error: %v", err)
	}

	wsURL := "ws" + strings.TrimPrefix(serverURL, "http") + path
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{webSocketSubprotocol},
		HTTPHeader: http.Header{
			"Sec-WebSocket-Protocol": []string{"mcm.v1, Bearer." + token},
		},
	})
	if err != nil {
		t.Fatalf("websocket.Dial returned error: %v", err)
	}
	if got := conn.Subprotocol(); got != webSocketSubprotocol {
		conn.CloseNow()
		t.Fatalf("negotiated subprotocol = %q, want %q", got, webSocketSubprotocol)
	}
	return conn
}

// contextOrBackground returns ctx when non-nil, context.Background() otherwise.
// Helper for callers that pass a derived ctx (dial timeout) but want a
// background for the storage layer.
func (a *App) contextOrBackground(ctx context.Context) context.Context {
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

// readTestWebSocketFrame reads a single text message from the WebSocket connection and
// asserts it is valid JSON. It returns the payload as a string.
func readTestWebSocketFrame(t *testing.T, ctx context.Context, conn *websocket.Conn) string {
	t.Helper()

	msgType, payload, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("conn.Read returned error: %v", err)
	}
	if msgType != websocket.MessageText {
		t.Fatalf("message type = %v, want text frame", msgType)
	}
	if !json.Valid(payload) {
		t.Fatalf("websocket frame payload is not JSON: %s", string(payload))
	}
	return string(payload)
}

// TestBrokerEventsWebSocketRejectsDisabledUserOnUpgrade is a regression guard
// for issue #276: a JWT whose admin user was disabled between token issuance
// and the WebSocket upgrade must be rejected with 401, not allowed to start
// streaming events.
func TestBrokerEventsWebSocketRejectsDisabledUserOnUpgrade(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	// Seed a disabled admin user and issue a valid JWT for it.
	user := seedAdminUser(t, store, "ws-disabled", "ws-disabled-password", true)
	token, _, err := app.tokens.Issue(user.ID, user.Username, auth.RoleAdmin, 0, app.now().UTC())
	if err != nil {
		t.Fatalf("Issue token returned error: %v", err)
	}

	server := httptest.NewServer(app.Handler())
	t.Cleanup(server.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/v1/broker/events"
	conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{webSocketSubprotocol},
		HTTPHeader: http.Header{
			"Sec-WebSocket-Protocol": []string{"mcm.v1, Bearer." + token},
		},
	})
	if err == nil {
		conn.CloseNow()
		t.Fatalf("websocket.Dial succeeded for disabled user; expected 401 rejection")
	}
	if resp == nil {
		t.Fatalf("websocket.Dial returned no response (err=%v); expected 401", err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("ws status for disabled user = %d, want 401", resp.StatusCode)
	}
}

// TestBrokerEventsRevokeOnDisableClosesLiveSubscription is a regression guard
// for issue #276: when an admin disables a user, the broker-event WebSocket
// already open for that user must be closed within the same request.
func TestBrokerEventsRevokeOnDisableClosesLiveSubscription(t *testing.T) {
	app, store := newTestApp(t)
	t.Cleanup(func() { _ = store.Close() })

	server := httptest.NewServer(app.Handler())
	t.Cleanup(server.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Open an authorized WebSocket for a freshly-seeded enabled user.
	conn := openAuthorizedTestWebSocket(t, ctx, app, server.URL, "/api/v1/broker/events")
	defer conn.CloseNow()
	// Drain the initial broker_status frame so the goroutine is parked on the events channel.
	_, _, _ = conn.Reader(ctx)

	// Disable the user via the HTTP API (same path a real admin would take).
	// The PUT /api/v1/admin-users/{id} handler now calls RevokeUser when the
	// transition is false→true, so the subscriber's channel closes and the
	// goroutine returns, which closes the WebSocket with StatusPolicyViolation.
	disableURL := server.URL + "/api/v1/admin-users/" + strconv.FormatInt(currentAdminUserID(t, app, store, "ws-test"), 10)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPut, disableURL, strings.NewReader(`{"username":"ws-test","disabled":true}`))
	authorization := "Bearer " + adminToken(t, app, store)
	req.Header.Set("Authorization", authorization)
	req.Header.Set("X-MCM-MFA", adminMFAProof(t, app, store, authorization))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("disable admin user request returned error: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("disable admin user status = %d, want 200", resp.StatusCode)
	}

	// The WebSocket must close. We assert by attempting to read with a short
	// deadline — a live subscription would block past it.
	readCtx, readCancel := context.WithTimeout(ctx, 2*time.Second)
	defer readCancel()
	_, _, readErr := conn.Reader(readCtx)
	if readErr == nil {
		t.Fatalf("WebSocket read succeeded after user disabled; expected closed connection")
	}
}

// currentAdminUserID looks up the seeded admin user by username and returns
// the ID — used to drive PUT /api/v1/admin-users/{id} from tests without
// hard-coding IDs.
func currentAdminUserID(t *testing.T, app *App, store *storage.Store, username string) int64 {
	t.Helper()
	user, err := store.GetAdminUserByUsername(context.Background(), username)
	if err != nil {
		t.Fatalf("GetAdminUserByUsername(%q) returned error: %v", username, err)
	}
	return user.ID
}

// adminToken issues a JWT for an admin user seeded in this test app.
// Used to authorize admin-side requests (disable / delete) inside other tests.
func adminToken(t *testing.T, app *App, store *storage.Store) string {
	t.Helper()
	// Use a separate seeded admin to avoid self-revocation when the test user is the one being disabled.
	admin := seedAdminUser(t, store, "ws-test-admin", "ws-test-admin-password", false)
	tok, _, err := app.tokens.Issue(admin.ID, admin.Username, auth.RoleAdmin, 0, app.now().UTC())
	if err != nil {
		t.Fatalf("Issue token returned error: %v", err)
	}
	return tok
}

// adminMFAProof enrolls MFA for the adminToken account and issues a proof
// directly: the step-up helper moves the app clock, which the live WebSocket
// goroutines of these tests read.
func adminMFAProof(t *testing.T, app *App, store *storage.Store, authorization string) string {
	t.Helper()
	const secret = "JBSWY3DPEHPK3PXP"
	id := currentAdminUserID(t, app, store, "ws-test-admin")
	if err := store.SetAdminUserMFA(context.Background(), id, secret, true); err != nil {
		t.Fatalf("SetAdminUserMFA returned error: %v", err)
	}
	proof, _, err := app.tokens.IssueActionMFA(id, authorization, secret, app.now().UTC())
	if err != nil {
		t.Fatalf("IssueActionMFA returned error: %v", err)
	}
	return proof
}

// The username of a broker log event is optional: an event without an
// account keeps the JSON earlier consumers of /broker/events read.
func TestBrokerEventOmitsAnEmptyUsername(t *testing.T) {
	body, err := json.Marshal(BrokerEvent{Type: "broker_log_entry", Kind: "client_connected", ClientID: "sensor-a"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), `"username"`) {
		t.Fatalf("event without an account serialized a username: %s", body)
	}
}
