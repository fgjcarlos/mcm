package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fgjcarlos/mcm/internal/auth"
	"github.com/fgjcarlos/mcm/internal/config"
	"github.com/fgjcarlos/mcm/internal/storage"
)

// withBrokerControl configures what MCM needs to change the broker: the
// directory of mosquitto.conf and a command that restarts the broker.
func withBrokerControl(t *testing.T) func(*config.Config) {
	t.Helper()
	return func(cfg *config.Config) {
		cfg.Mosquitto.ConfigDir = t.TempDir()
		cfg.Mosquitto.Deploy.Mode = "file"
		cfg.Mosquitto.Deploy.RestartCommand = []string{"true"}
	}
}

// TestListenerApplyIsRefusedWithoutBrokerControl pins that MCM never reports
// a listener change as applied when it cannot write mosquitto.conf or cannot
// restart the broker, which is how both bundled stacks start.
func TestListenerApplyIsRefusedWithoutBrokerControl(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(t *testing.T, cfg *config.Config)
		reason string
	}{
		{name: "quickstart: no configuration directory", reason: "MCM_MOSQUITTO_CONFIG_DIR", mutate: func(_ *testing.T, cfg *config.Config) {
			cfg.Mosquitto.Deploy.Mode = "docker"
			cfg.Mosquitto.Deploy.ContainerName = "mcm-mosquitto"
		}},
		{name: "no way to restart the broker", reason: "MCM_MOSQUITTO_DEPLOY_RESTART_COMMAND", mutate: func(t *testing.T, cfg *config.Config) {
			cfg.Mosquitto.ConfigDir = t.TempDir()
			cfg.Mosquitto.Deploy.Mode = "file"
			cfg.Mosquitto.Deploy.ReloadCommand = []string{"true"}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var configDir string
			app, store := newTestApp(t, func(cfg *config.Config) {
				tt.mutate(t, cfg)
				configDir = cfg.Mosquitto.ConfigDir
			})
			t.Cleanup(func() { _ = store.Close() })
			seedAdminUserWithRole(t, store, "admin", "secret", auth.RoleAdmin)
			token := loginAs(t, app, "admin", "secret")

			list := httptest.NewRecorder()
			app.Handler().ServeHTTP(list, authedRequest(http.MethodGet, "/api/v1/listeners", "", token))
			var listed struct {
				Reason string `json:"apply_unavailable_reason"`
			}
			if err := json.NewDecoder(list.Body).Decode(&listed); err != nil {
				t.Fatalf("decode list: %v", err)
			}
			if !strings.Contains(listed.Reason, tt.reason) {
				t.Errorf("apply_unavailable_reason = %q, want it to name %s", listed.Reason, tt.reason)
			}

			preview := listenerPreview(t, app, token)
			rec := httptest.NewRecorder()
			app.Handler().ServeHTTP(rec, withRecentMFATest(t, app, authedRequest(http.MethodPost, "/api/v1/listeners/apply", `{"revision_id":"`+preview.RevisionID+`","confirm":true}`, token)))
			if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), tt.reason) {
				t.Fatalf("apply = %d %s, want 503 naming %s", rec.Code, rec.Body.String(), tt.reason)
			}

			rows, err := store.ListListenerSpecs(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 0 {
				t.Errorf("a refused apply stored the listeners: %#v", rows)
			}
			if configDir != "" {
				if _, err := os.Stat(filepath.Join(configDir, "mosquitto.conf")); !os.IsNotExist(err) {
					t.Errorf("a refused apply touched mosquitto.conf: %v", err)
				}
			}
			events, err := store.ListAuditEvents(context.Background(), storage.AuditEventQuery{Limit: 50})
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range events {
				if event.Action == "listener.apply" && event.Result == "applied" {
					t.Error("a refused apply was audited as applied")
				}
			}
		})
	}
}

func TestListenerListOmitsTheReasonWhenApplyIsAvailable(t *testing.T) {
	app, store := newTestApp(t, withBrokerControl(t))
	t.Cleanup(func() { _ = store.Close() })
	seedAdminUserWithRole(t, store, "viewer", "secret", auth.RoleViewer)
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, authedRequest(http.MethodGet, "/api/v1/listeners", "", loginAs(t, app, "viewer", "secret")))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "apply_unavailable_reason") {
		t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
	}
}

// TestCertificateApplyIsRefusedWithoutARestart pins that a certificate is not
// reported as activated, nor activated on disk, when MCM cannot restart the
// broker that has to serve it.
func TestCertificateApplyIsRefusedWithoutARestart(t *testing.T) {
	app, store := newTestApp(t, func(cfg *config.Config) { cfg.Mosquitto.ConfigDir = t.TempDir() })
	t.Cleanup(func() { _ = store.Close() })
	seedAdminUserWithRole(t, store, "admin", "secret", auth.RoleAdmin)
	token := loginAs(t, app, "admin", "secret")

	material := newCertificateMaterial(t, "broker.example.com", time.Now().UTC().Add(-time.Hour), time.Now().UTC().Add(90*24*time.Hour))
	upload := httptest.NewRecorder()
	app.Handler().ServeHTTP(upload, authedRequest(http.MethodPost, "/api/v1/broker/certificates/profiles/production/revisions", material.uploadBody(t, "production"), token))
	var revision struct {
		RevisionID string `json:"revision_id"`
	}
	if err := json.NewDecoder(upload.Body).Decode(&revision); err != nil || revision.RevisionID == "" {
		t.Fatalf("upload = %d, revision %q, err %v", upload.Code, revision.RevisionID, err)
	}

	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, withRecentMFATest(t, app, authedRequest(http.MethodPost, "/api/v1/broker/certificates/apply", `{"profile":"production","revision_id":"`+revision.RevisionID+`"}`, token)))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "MCM_MOSQUITTO_DEPLOY_RESTART_COMMAND") {
		t.Fatalf("apply = %d %s, want 503 naming the missing setting", rec.Code, rec.Body.String())
	}
	if _, err := app.certificateSvc.ResolveProfile(context.Background(), "production"); err == nil {
		t.Fatal("a refused apply left the certificate active")
	}
}
