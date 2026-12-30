package deploy

import (
	"context"
	"testing"

	"github.com/fgjcarlos/mcm/internal/mosquitto/settings"
)

type countingCoordinator struct{ held int }

func (c *countingCoordinator) LockMutations()   { c.held++ }
func (c *countingCoordinator) UnlockMutations() { c.held-- }

func TestPreviewBrokerSettingsAuditsUnderTheMutationLock(t *testing.T) {
	svc, _, _ := settingsService(t, "persistence true\n")
	lock := &countingCoordinator{}
	svc.mutationCoordinator = lock
	heldAtAudit := -1
	svc.auditFn = func(context.Context, string, string, string, string, string, []byte) { heldAtAudit = lock.held }

	doc := settings.Document{Entries: []settings.Entry{{Directive: "max_connections", Values: []string{"5"}}}}
	if _, err := svc.PreviewBrokerSettings(context.Background(), "admin", doc); err != nil {
		t.Fatal(err)
	}
	if heldAtAudit != 1 || lock.held != 0 {
		t.Fatalf("lock held at audit = %d, after = %d; want 1 and 0", heldAtAudit, lock.held)
	}
}
