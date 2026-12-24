package server

import (
	"testing"

	"github.com/fgjcarlos/mcm/internal/acl"
	"github.com/fgjcarlos/mcm/internal/mosquitto"
	"github.com/fgjcarlos/mcm/internal/storage"
)

// TestSyncKeepsTheOperatorACLFile pins issue #455: MCM only sets and removes
// the acl_file options it owns.
func TestSyncKeepsTheOperatorACLFile(t *testing.T) {
	t.Parallel()

	_, store, aclPath := newScopedTestApp(t)
	row := func(id string, port int, aclFile string) storage.ListenerSpecRow {
		options := map[string]string{"max_connections": "5"}
		if aclFile != "" {
			options["acl_file"] = aclFile
		}
		return storage.ListenerSpecRow{ID: id, Port: port, Bind: "0.0.0.0", Protocols: []string{"mqtt"}, Options: options}
	}
	if err := store.ReplaceAllListenerSpecs(t.Context(), []storage.ListenerSpecRow{
		row("operator", 1883, "/etc/mosquitto/custom.acl"),
		row("operator-scoped", 1884, "/etc/mosquitto/other.acl"),
		row("retired", 1885, mosquitto.ListenerACLPath(aclPath, "retired")),
		row("scoped", 1886, ""),
		// MCM writes the broker-wide file into the listeners without their
		// own, and reads it back when it imports them from mosquitto.conf.
		row("global", 1887, "/mosquitto/config/acl"),
		row("global-scoped", 1888, "/mosquitto/config/acl"),
	}); err != nil {
		t.Fatal(err)
	}
	for _, listenerID := range []string{"operator-scoped", "scoped", "global-scoped"} {
		if _, err := store.ACLStore().CreateRule(t.Context(), acl.Rule{
			Principal: "alice", TopicFilter: "sensors/#", Permission: acl.PermissionRead,
			Scope: acl.ScopeListener, ListenerID: listenerID,
		}); err != nil {
			t.Fatal(err)
		}
	}

	sync := &aclScopeSync{store: store, rules: store.ACLStore(), aclPath: aclPath}
	if err := sync.Sync(t.Context()); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}

	specs, err := store.ListListenerSpecs(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"operator":        "/etc/mosquitto/custom.acl",
		"operator-scoped": "/etc/mosquitto/other.acl",
		"retired":         "",
		"scoped":          mosquitto.ListenerACLPath(aclPath, "scoped"),
		"global":          "/mosquitto/config/acl",
		"global-scoped":   mosquitto.ListenerACLPath(aclPath, "global-scoped"),
	}
	if len(specs) != len(want) {
		t.Fatalf("listeners = %d, want %d", len(specs), len(want))
	}
	for _, spec := range specs {
		if got := spec.Options["acl_file"]; got != want[spec.ID] {
			t.Errorf("listener %q acl_file = %q, want %q", spec.ID, got, want[spec.ID])
		}
		if spec.Options["max_connections"] != "5" {
			t.Errorf("listener %q lost its other options: %v", spec.ID, spec.Options)
		}
	}
}
