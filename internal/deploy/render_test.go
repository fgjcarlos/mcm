package deploy

import (
	"context"

	"github.com/fgjcarlos/mcm/internal/storage"
)

// render renders the broker configuration and returns the ACL body, the
// passwd body and the orphan rules.
//
// The service user block (MCM_MOSQUITTO_USERNAME) and its ACL grants are
// always emitted so the deploy healthcheck and the broker events feed
// keep working after every apply. The service user's existing hash on
// disk is reused when present — re-hashing on every render would make
// has_changes non-idempotent (salt is random), forcing the applier to
// rewrite the file and SIGHUP the broker on every preview/apply cycle
// even when nothing changed.
//
// render is the four-value view of renderConfig: the adopted ACL source and
// the composition warnings of the render live on renderConfig.
func (s *Service) render(ctx context.Context) (aclBody, passwdBody string, orphanRules []storage.ACLRuleRow, err error) {
	rendered, err := s.renderConfig(ctx, "")
	if err != nil {
		return "", "", nil, err
	}
	return rendered.ACLBody, rendered.PasswdBody, rendered.OrphanRules, nil
}
