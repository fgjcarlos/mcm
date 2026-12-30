package deploy

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/fgjcarlos/mcm/internal/mosquitto/conf"
	"github.com/fgjcarlos/mcm/internal/storage"
)

// lockMutations takes the mutation lock, when one is wired, and returns the
// function that releases it.
func (s *Service) lockMutations() (unlock func()) {
	if s.mutationCoordinator == nil {
		return func() {}
	}
	s.mutationCoordinator.LockMutations()
	return s.mutationCoordinator.UnlockMutations
}

// finishPreview records the audit entry of a preview that succeeded.
func (s *Service) finishPreview(ctx context.Context, actor, resource string, preview PreviewResult, err error) (PreviewResult, error) {
	if err != nil {
		return PreviewResult{}, err
	}
	if s.auditFn != nil {
		s.auditFn(ctx, actor, "deployment.preview", resource, "", "success", nil)
	}
	return preview, nil
}

// storeFormRevision renders the configuration a form edited, diffs it against
// the bytes it was read from and stores the immutable preview revision. label
// names the surface in the storage error.
func (s *Service) storeFormRevision(ctx context.Context, actor, kind, label string, base []byte, updated *conf.File, changed []string) (PreviewResult, error) {
	renderedBytes, err := updated.Render()
	if err != nil {
		return PreviewResult{}, fmt.Errorf("render broker config: %w", err)
	}
	rendered := string(renderedBytes)

	diffStr, err := conf.Diff(s.confPath, s.confPath, base, renderedBytes)
	if err != nil {
		return PreviewResult{}, fmt.Errorf("generate conf diff: %w", err)
	}

	// Only the directives that changed decide between a SIGHUP and a
	// restart: a restart-required directive that the operator did not
	// touch must not block the apply.
	reloadKind, requiresRestart := classifyChangedDirectives(changed, s.confCatalog)

	baseHash := contentHash(string(base))
	renderedHash := contentHash(rendered)

	revisionID, err := newRevisionID()
	if err != nil {
		return PreviewResult{}, err
	}
	changedList := strings.Join(changed, ",")
	rev := &storage.BrokerConfigRevision{
		ID:                revisionID,
		Actor:             actor,
		BaseConfHash:      baseHash,
		RenderedConfHash:  renderedHash,
		BasePath:          s.confPath,
		ConfRendered:      rendered,
		ChangedDirectives: &changedList,
		CreatedAt:         time.Now().UTC(),
	}
	if err := s.brokerCfgStore.InsertBrokerConfigRevision(ctx, rev); err != nil {
		return PreviewResult{}, fmt.Errorf("store %s preview revision: %w", label, err)
	}

	// The rendered file may hold bridge passwords. The API never returns
	// them, so the diff and the body the operator reviews are redacted.
	return PreviewResult{
		RevisionID:        revisionID,
		Kind:              kind,
		BaseConfHash:      baseHash,
		RenderedConfHash:  renderedHash,
		ConfDiff:          conf.RedactSecrets(diffStr),
		ConfBody:          conf.RedactSecrets(rendered),
		ReloadKind:        reloadKind,
		RequiresRestart:   requiresRestart,
		ChangedDirectives: changed,
		HasChanges:        baseHash != renderedHash,
	}, nil
}
