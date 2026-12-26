// Package deploy orchestrates the deploy preview, apply, and rollback lifecycle
// for Mosquitto ACL and password configuration.
package deploy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pmezard/go-difflib/difflib"

	"github.com/fgjcarlos/mcm/internal/acl"
	"github.com/fgjcarlos/mcm/internal/config"
	"github.com/fgjcarlos/mcm/internal/diagnostics"
	"github.com/fgjcarlos/mcm/internal/mosquitto"
	"github.com/fgjcarlos/mcm/internal/mosquitto/bridges"
	"github.com/fgjcarlos/mcm/internal/mosquitto/catalog"
	"github.com/fgjcarlos/mcm/internal/mosquitto/conf"
	"github.com/fgjcarlos/mcm/internal/mosquitto/plugins"
	"github.com/fgjcarlos/mcm/internal/storage"
	"github.com/fgjcarlos/mcm/internal/tlsutil"
)

// ErrDeployDisabled is returned when the deploy mode is not configured.
var ErrDeployDisabled = errors.New("deploy mode is not configured")

// ErrDeployInProgress is returned when a deploy is already running.
var ErrDeployInProgress = errors.New("deploy already in progress")

// ErrBrokerConfigDisabled is returned when broker-config previews/applies
// are requested but the broker config path is not configured (issue #298).
var ErrBrokerConfigDisabled = errors.New("broker config is not configured")

// ErrRequiresRestart is returned when an apply would change a
// restart-required directive and the caller did not pass force=true.
// The handler maps this to HTTP 409 with the list of offending
// directives in the body. Issue #298 acceptance criterion 3.
var ErrRequiresRestart = errors.New("apply requires broker restart")

// ErrAdoptionRequired is returned when an apply targets a base path that
// has not been adopted by an operator. The importer requires an explicit
// /adopt call (or an `adopt: true` flag on the apply request) before
// the importer-supplied tree can replace the managed config. Issue #298
// acceptance criterion 4.
var ErrAdoptionRequired = errors.New("broker config adoption required")

// ErrUnmanagedACLContent is returned when an apply would drop ACL access
// that MCM can neither reproduce nor attribute to a managed MQTT user.
//
// The access is reported by the preview as an at-risk entry; the apply
// refuses so a destructive render never lands silently. The operator can
// resolve the refusal by adopting the current ACL file as an ACL source
// (which preserves the content) or by removing the entries.
var ErrUnmanagedACLContent = errors.New("unmanaged acl content would be dropped")

// ErrACLScopeNotWired is returned when an apply would leave the
// listener-scoped rules without effect.
//
// Mosquitto only applies the ACL file of a listener when the listener
// declares it and the broker resolves the access control options per
// listener. An apply that ignored this would report success while the
// broker kept serving the broker-wide access, so the apply is refused.
var ErrACLScopeNotWired = errors.New("acl scope is not wired to the broker configuration")

// ACLScopeNotWiredError carries the configuration problems that block an
// apply.
type ACLScopeNotWiredError struct {
	Issues []string
}

func (e *ACLScopeNotWiredError) Error() string {
	return fmt.Sprintf("%s: %s", ErrACLScopeNotWired, strings.Join(e.Issues, "; "))
}

// Unwrap exposes ErrACLScopeNotWired to errors.Is.
func (e *ACLScopeNotWiredError) Unwrap() error {
	return ErrACLScopeNotWired
}

// UnmanagedACLContentError carries the ACL entries that block an apply.
type UnmanagedACLContentError struct {
	// Entries are the semantic keys of the blocking ACL entries.
	Entries []string
}

func (e *UnmanagedACLContentError) Error() string {
	return fmt.Sprintf("%s: %s", ErrUnmanagedACLContent, strings.Join(e.Entries, ", "))
}

// Unwrap makes errors.Is(err, ErrUnmanagedACLContent) match.
func (e *UnmanagedACLContentError) Unwrap() error {
	return ErrUnmanagedACLContent
}

// Revision errors are mapped to HTTP 400/409 by the deploy handler.
var (
	ErrRevisionMissing  = errors.New("preview revision is required")
	ErrRevisionMismatch = errors.New("preview revision base no longer matches")
	ErrRevisionExpired  = errors.New("preview revision expired")
	ErrRevisionConsumed = errors.New("preview revision already consumed")

	// ErrDeploymentPersistence reports a lifecycle persistence failure after
	// the broker side effect. The service still completes verification and
	// rollback before returning this error whenever possible.
	ErrDeploymentPersistence = errors.New("deployment lifecycle persistence failed")
	// ErrDeploymentStateIndeterminate reports that the broker or its lifecycle
	// record could not be brought to a known, persisted state.
	ErrDeploymentStateIndeterminate = errors.New("deployment state is indeterminate")

	// ErrServiceUserShadowed reports that a stored MQTT user shares the
	// configured broker service username. The rendered passwd would carry
	// that username twice (store row + injected service entry), so the
	// deploy is refused until the operator renames the stored user — the
	// one mutation the service-account protection rules allow.
	ErrServiceUserShadowed = errors.New("stored MQTT user shadows the configured broker service account")
)

// maxDiffLines is the maximum number of lines in a returned unified diff.
const maxDiffLines = 500

const previewRevisionTTL = time.Hour

// rollbackTimeout bounds the time the deploy service spends restoring
// the broker's configuration from snapshot after a failed apply or
// verification. The deploy service derives a fresh context from
// context.Background() with this timeout so a cancelled HTTP request
// context does NOT abort the rollback — the broker must be brought back
// to a known state regardless of whether the operator's request is still
// alive (issue #292, acceptance criterion 3).
const rollbackTimeout = 10 * time.Second

// persistenceTimeout bounds lifecycle bookkeeping after an external broker
// operation. It is deliberately detached from the HTTP request so a client
// disconnect cannot make a successful broker operation look untracked.
const persistenceTimeout = 5 * time.Second

// verifyAttempts and verifyBackoff schedule the bounded retry loop for
// the post-apply active verification (issue #293, acceptance criterion 4).
//
//	attempt 1: immediate after reloadSettleDelay
//	attempt 2: after verifyBackoff (1s)
//	attempt 3: after 2*verifyBackoff (2s)
//
// reloadSettleDelay is a short pause between applier.Apply returning and
// the verifier starting. Mosquitto processes SIGHUP asynchronously in its
// event loop; without a settle, the verifier can race the reload and
// observe the previous ACL (default-deny for unknown users, but full
// allow for any user without a matching rule — which is what the new
// config has during the race window). 1s is enough on a quiet broker;
// the bounded retries handle longer reload delays.
const (
	verifyAttempts    = 3
	verifyBackoff     = 1 * time.Second
	reloadSettleDelay = 1 * time.Second
)

// ActiveVerifier is the post-apply check that proves the broker is
// serving the freshly-applied configuration (issue #293). Implementations
// must run a positive test (subscribe + publish round-trip on a granted
// topic), a negative authentication test (an unknown user is rejected) and
// a negative permission test (a subscription to the topic the rendered
// policy denies is refused), and return OK=true only when all of them
// pass. The deploy service invokes this with bounded retries and
// backoff.
type ActiveVerifier interface {
	VerifyActive(ctx context.Context, opts diagnostics.VerifyActiveOptions) diagnostics.VerifyActiveResult
}

// CleartextPasswordLookup returns the cleartext password for a username
// known to the API. The deploy service uses this to authenticate as a
// non-service user during the post-apply verification. Cleartexts are
// stored in memory only (never persisted) and populated at user
// creation time by the API handler.
type CleartextPasswordLookup interface {
	CleartextPassword(username string) (string, bool)
}

// DeploymentStore abstracts deployment record persistence.
type DeploymentStore interface {
	InsertDeployment(ctx context.Context, d *storage.Deployment) error
	GetDeployment(ctx context.Context, id int64) (storage.Deployment, error)
	UpdateDeploymentStatus(ctx context.Context, id int64, status string, message string) error
	ListDeployments(ctx context.Context, limit, offset int) ([]storage.Deployment, error)
	ListDeploymentsPage(ctx context.Context, status string, limit, offset int) ([]storage.Deployment, int, error)
}

// previewRevisionStore is kept separate from DeploymentStore because preview
// revisions are immutable, short-lived inputs to an apply, not deployment
// lifecycle records.
type previewRevisionStore interface {
	InsertPreviewRevision(ctx context.Context, revision *storage.PreviewRevision) error
	GetPreviewRevision(ctx context.Context, id string) (storage.PreviewRevision, error)
	ConsumePreviewRevision(ctx context.Context, id string, appliedAt time.Time) error
}

// BrokerConfigRevisionStore abstracts persistence for the broker-config
// preview revisions introduced by issue #298. Production storage.Store
// implements it; tests can substitute an in-memory fake.
type BrokerConfigRevisionStore interface {
	InsertBrokerConfigRevision(ctx context.Context, r *storage.BrokerConfigRevision) error
	GetBrokerConfigRevision(ctx context.Context, id string) (storage.BrokerConfigRevision, error)
	ConsumeBrokerConfigRevision(ctx context.Context, id string, appliedAt time.Time) error
	InsertBrokerConfigAdoption(ctx context.Context, sourcePath, adoptedBy string) (storage.BrokerConfigAdoption, error)
	LatestBrokerConfigAdoption(ctx context.Context, sourcePath string) (storage.BrokerConfigAdoption, error)
}

// ConfCatalog is the subset of the directive catalog needed by the
// deploy service's broker-config path. Production wires catalog.LoadAll;
// tests can pass an in-memory Catalog.
type ConfCatalog interface {
	VersionName() string
	Lookup(name string) (catalog.DirectiveSpec, bool)
	Specs() []catalog.DirectiveSpec
}

// MQTTUserLister is the subset of storage.Store needed to list MQTT users.
type MQTTUserLister interface {
	ListMQTTUsers(ctx context.Context) ([]storage.MQTTUser, error)
}

// OrphanRuleLister is the optional storage capability used to identify ACL
// rules that would otherwise be rendered for disabled or deleted users. The
// production storage.Store implements both MQTTUserLister and this interface;
// keeping it optional preserves the small in-memory fakes used by older
// callers.
type OrphanRuleLister interface {
	FindOrphanRules(ctx context.Context) ([]storage.ACLRuleRow, error)
}

// ACLSourceStore is the optional durable store of an adopted ACL source.
//
// The production *storage.Store implements it; the deploy service resolves
// it with a type assertion on the deployment store, exactly like the
// broker-config store. When the store does not implement it, the deploy
// service renders the managed-only ACL.
type ACLSourceStore interface {
	GetACLSource(ctx context.Context, path string) (storage.ACLSourceRow, error)
}

// MutationCoordinator serializes managed MQTT/ACL mutations with the
// validation-to-apply window. Production storage implements this so a
// revision cannot become stale after it has been validated for apply.
type MutationCoordinator interface {
	LockMutations()
	UnlockMutations()
}

// FileReader abstracts reading current on-disk config files (injectable for testing).
type FileReader func(path string) (string, error)

// AuditFunc is a function that records an audit event.
type AuditFunc func(ctx context.Context, actor, action, resourceType, resourceID, result string, metadata []byte)

// PreviewResult contains the diff output and rendered content for a deploy preview.
type PreviewResult struct {
	RevisionID         string `json:"revision_id"`
	Kind               string `json:"kind"` // "passwd_acl" or "broker_config"
	BaseACLHash        string `json:"base_acl_hash"`
	BasePasswdHash     string `json:"base_passwd_hash"`
	RenderedACLHash    string `json:"rendered_acl_hash"`
	RenderedPasswdHash string `json:"rendered_passwd_hash"`

	// Broker-config preview fields (issue #298). Empty for passwd/ACL previews.
	BaseConfHash     string                 `json:"base_conf_hash,omitempty"`
	RenderedConfHash string                 `json:"rendered_conf_hash,omitempty"`
	ConfDiff         string                 `json:"conf_diff,omitempty"`
	ConfBody         string                 `json:"conf_body,omitempty"`
	ReloadKind       string                 `json:"reload_kind,omitempty"`
	RequiresRestart  bool                   `json:"requires_restart,omitempty"`
	ValidationIssues []conf.ValidationIssue `json:"validation_issues,omitempty"`
	IncludeSnapshot  conf.IncludeSnapshot   `json:"include_snapshot,omitempty"`

	// ChangedDirectives lists the directives the revision changes
	// (issue #302). It is empty for the importer, which rewrites the
	// whole file.
	ChangedDirectives []string `json:"changed_directives,omitempty"`

	// BridgeIssues carries the findings of a bridge document that passed
	// validation (issue #303). Only the warnings reach this field; an
	// error refuses the preview.
	BridgeIssues []bridges.Issue `json:"bridge_issues,omitempty"`

	OrphanRules []storage.ACLRuleRow `json:"orphan_rules"`
	ACLDiff     string               `json:"acl_diff"`
	PasswdDiff  string               `json:"passwd_diff"`
	ACLBody     string               `json:"acl_body"`
	PasswdBody  string               `json:"-"`

	// AtRiskEntries are the semantic ACL keys the current on-disk file
	// grants and the rendered file does not. They are the access the
	// deploy would drop. An entry that belongs to a managed MQTT user is
	// reported here only; an entry MCM can neither reproduce nor
	// attribute to a managed MQTT user blocks the apply.
	AtRiskEntries []string `json:"at_risk_entries,omitempty"`
	// PreservedEntries are the verbatim lines of the adopted ACL source
	// that survive into the rendered ACL.
	PreservedEntries []string `json:"preserved_entries,omitempty"`
	// CompositionWarnings name the managed rules the composition inserted
	// into the adopted source and the duplicates it skipped.
	CompositionWarnings []string `json:"composition_warnings,omitempty"`

	// ListenerACLFiles are the per-listener ACL files the deploy would
	// write. A listener that owns scoped rules uses only its own file, so
	// the preview has to show it separately from the broker-wide file.
	ListenerACLFiles []ListenerACLPreview `json:"listener_acl_files,omitempty"`
	// RemovedACLFiles are the per-listener ACL files the deploy would
	// delete because their listener no longer owns any scoped rule.
	RemovedACLFiles []string `json:"removed_acl_files,omitempty"`
	// ScopeIssues name the configuration problems that would leave the
	// listener-scoped rules without effect. They block the apply.
	ScopeIssues []string `json:"scope_issues,omitempty"`
	// ScopePendingActivation names the scoped rules that the apply writes
	// but that the broker does not read yet. The broker reads the file of
	// a listener once the broker configuration declares it, and the
	// configuration is applied after the deploy: the rules are active once
	// the operator applies the listener configuration.
	ScopePendingActivation []string `json:"scope_pending_activation,omitempty"`

	Summary    ChangeSummary `json:"summary"`
	HasChanges bool          `json:"has_changes"`
}

// ListenerACLPreview describes one per-listener ACL file in a preview.
type ListenerACLPreview struct {
	// ListenerID names the listener whose file this is.
	ListenerID string `json:"listener_id"`
	// Path is the absolute path of the file.
	Path string `json:"path"`
	// Body is the rendered content of the file.
	Body string `json:"body,omitempty"`
	// Diff is the unified diff between the on-disk file and the render.
	Diff string `json:"diff,omitempty"`
	// AtRiskEntries are the semantic ACL keys the on-disk file grants and
	// the rendered file does not.
	AtRiskEntries []string `json:"at_risk_entries,omitempty"`
	// PreservedEntries are the verbatim lines of the adopted source that
	// survive into the rendered file.
	PreservedEntries []string `json:"preserved_entries,omitempty"`
}

// Service orchestrates deploy preview, apply, and history.
type Service struct {
	mu                  sync.Mutex
	applier             mosquitto.Applier
	aclStore            acl.Store
	mqttStore           MQTTUserLister
	orphanRuleLister    OrphanRuleLister
	mutationCoordinator MutationCoordinator
	deployStore         DeploymentStore
	revisionStore       previewRevisionStore
	brokerCfgStore      BrokerConfigRevisionStore
	aclSourceStore      ACLSourceStore
	managedACLFileStore ManagedACLFileStore
	listenerLister      ListenerScopeLister
	confCatalog         ConfCatalog
	pluginCatalog       *plugins.Catalog
	dynsecFactory       DynSecTransportFactory
	dynsecStore         DynSecPlanStore
	confPath            string // broker config absolute path; empty disables the broker-config path
	verifier            ActiveVerifier
	passwordLookup      CleartextPasswordLookup
	readFile            FileReader
	mosquittoCfg        config.MosquittoConfig
	deployCfg           config.DeployConfig
	auditFn             AuditFunc
}

// NewService constructs a deploy Service.
//
// Issue #293: the legacy HealthChecker field is replaced by an
// ActiveVerifier (positive+negative MQTT round-trip) plus a
// CleartextPasswordLookup (so the verifier can authenticate as a
// non-service user that was created in this process lifetime).
func NewService(
	applier mosquitto.Applier,
	aclStore acl.Store,
	mqttStore MQTTUserLister,
	deployStore DeploymentStore,
	verifier ActiveVerifier,
	passwordLookup CleartextPasswordLookup,
	mosquittoCfg config.MosquittoConfig,
	deployCfg config.DeployConfig,
	auditFn AuditFunc,
) *Service {
	revisionStore, ok := deployStore.(previewRevisionStore)
	if !ok {
		revisionStore = newMemoryPreviewRevisionStore()
	}
	orphanRuleLister, _ := mqttStore.(OrphanRuleLister)
	mutationCoordinator, _ := mqttStore.(MutationCoordinator)
	brokerCfgStore, _ := deployStore.(BrokerConfigRevisionStore)
	dynsecStore, _ := deployStore.(DynSecPlanStore)
	aclSourceStore, _ := deployStore.(ACLSourceStore)
	managedACLFileStore, _ := deployStore.(ManagedACLFileStore)
	listenerLister, _ := deployStore.(ListenerScopeLister)
	return &Service{
		applier:             applier,
		aclStore:            aclStore,
		mqttStore:           mqttStore,
		orphanRuleLister:    orphanRuleLister,
		mutationCoordinator: mutationCoordinator,
		deployStore:         deployStore,
		revisionStore:       revisionStore,
		brokerCfgStore:      brokerCfgStore,
		dynsecStore:         dynsecStore,
		aclSourceStore:      aclSourceStore,
		managedACLFileStore: managedACLFileStore,
		listenerLister:      listenerLister,
		verifier:            verifier,
		passwordLookup:      passwordLookup,
		readFile:            defaultFileReader,
		mosquittoCfg:        mosquittoCfg,
		deployCfg:           deployCfg,
		auditFn:             auditFn,
	}
}

// WithBrokerConfig wires the optional broker-config path (issue #298).
// confPath is the absolute path of the mosquitto.conf that the importer
// reads from and the applier writes back to; pass "" to keep the
// broker-config surface disabled. catalog supplies the version-aware
// directive metadata used by Preview / Validate.
func (s *Service) WithBrokerConfig(confPath string, catalog ConfCatalog) *Service {
	s.confPath = confPath
	s.confCatalog = catalog
	return s
}

// defaultFileReader reads a file from disk; returns empty string when file does not exist.
func defaultFileReader(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("read file %q: %w", path, err)
	}
	return string(data), nil
}

// memoryPreviewRevisionStore keeps the existing service fakes useful while
// production uses the SQLite-backed storage.Store implementation.
type memoryPreviewRevisionStore struct {
	mu        sync.Mutex
	revisions map[string]storage.PreviewRevision
}

func newMemoryPreviewRevisionStore() *memoryPreviewRevisionStore {
	return &memoryPreviewRevisionStore{revisions: make(map[string]storage.PreviewRevision)}
}

func (s *memoryPreviewRevisionStore) InsertPreviewRevision(_ context.Context, revision *storage.PreviewRevision) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.revisions[revision.ID]; exists {
		return fmt.Errorf("preview revision %q already exists", revision.ID)
	}
	s.revisions[revision.ID] = *revision
	return nil
}

func (s *memoryPreviewRevisionStore) GetPreviewRevision(_ context.Context, id string) (storage.PreviewRevision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	revision, ok := s.revisions[id]
	if !ok {
		return storage.PreviewRevision{}, storage.ErrPreviewRevisionNotFound
	}
	return revision, nil
}

func (s *memoryPreviewRevisionStore) ConsumePreviewRevision(_ context.Context, id string, appliedAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	revision, ok := s.revisions[id]
	if !ok {
		return storage.ErrPreviewRevisionNotFound
	}
	if !revision.AppliedAt.IsZero() {
		return storage.ErrPreviewRevisionConsumed
	}
	revision.AppliedAt = appliedAt
	s.revisions[id] = revision
	return nil
}

func newRevisionID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate preview revision id: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func contentHash(body string) string {
	hash := sha256.Sum256([]byte(body))
	return hex.EncodeToString(hash[:])
}

// renderedConfig is the outcome of one render: the bodies the deploy would
// write plus the impact information the preview reports.
type renderedConfig struct {
	// ACLBody is the rendered ACL file body.
	ACLBody string
	// ACLFiles lists every ACL file the deploy would write: the
	// broker-wide file first, then one file per listener that owns a
	// scoped rule.
	ACLFiles []ACLFileRender
	// PasswdBody is the rendered passwd file body.
	PasswdBody string
	// OrphanRules are the managed rules excluded from the render because
	// their MQTT user is disabled or absent.
	OrphanRules []storage.ACLRuleRow
	// CompositionWarnings name the managed rules the composition inserted
	// into the adopted ACL source and the duplicates it skipped.
	CompositionWarnings []string
	// AdoptedSource is the adopted ACL source of the configured ACL path,
	// or nil when no source was adopted.
	AdoptedSource *storage.ACLSourceRow
}

// ACLFileRender is one rendered ACL file.
//
// Mosquitto resolves `acl_file` per listener once
// `per_listener_settings true` is set: the broker-wide file applies to
// every listener that does not declare its own file, and a listener that
// declares one uses only that file. MCM renders one file per scope so the
// two behaviours stay distinguishable.
type ACLFileRender struct {
	// Scope is the scope the file serves.
	Scope acl.Scope `json:"scope"`
	// ListenerID names the listener whose file this is. It is empty for
	// the broker-wide file.
	ListenerID string `json:"listener_id,omitempty"`
	// Path is the absolute path of the file.
	Path string `json:"path"`
	// Body is the rendered content of the file.
	Body string `json:"body,omitempty"`
}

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

// renderConfig renders the broker configuration.
//
// Without an adopted ACL source the rendered ACL is byte-identical to the
// managed-only renderer output. With an adopted source the managed rules are
// composed into the source document, so the content MCM does not model
// (comments, blank lines, unrecognised directives) survives the deploy.
//
// previewedPasswd is the passwd body of the revision an apply validates, empty
// for a preview. A new service password gets a random salt, so the apply has to
// reuse the hash its preview generated to reproduce the same body.
func (s *Service) renderConfig(ctx context.Context, previewedPasswd string) (renderedConfig, error) {
	rules, err := s.aclStore.ListRules(ctx)
	if err != nil {
		return renderedConfig{}, fmt.Errorf("list acl rules: %w", err)
	}

	orphanRules := make([]storage.ACLRuleRow, 0)
	if s.orphanRuleLister != nil {
		orphanRules, err = s.orphanRuleLister.FindOrphanRules(ctx)
		if err != nil {
			return renderedConfig{}, fmt.Errorf("find orphan acl rules: %w", err)
		}
		if orphanRules == nil {
			orphanRules = make([]storage.ACLRuleRow, 0)
		}
	}

	users, err := s.mqttStore.ListMQTTUsers(ctx)
	if err != nil {
		return renderedConfig{}, fmt.Errorf("list mqtt users: %w", err)
	}
	// A stored user sharing the configured service username would render
	// the same username twice (store row + injected service entry).
	// Refuse with the one action the protection rules allow instead of
	// failing later with a generic duplicate-entry error the operator
	// cannot act on (issue #297).
	if s.mosquittoCfg.Username != "" && s.mosquittoCfg.Password != "" {
		for _, u := range users {
			if !u.Disabled && u.Username == s.mosquittoCfg.Username {
				return renderedConfig{}, fmt.Errorf("%w: rename stored MQTT user %q or change MCM_MOSQUITTO_USERNAME, then preview again", ErrServiceUserShadowed, u.Username)
			}
		}
	}

	// Read the on-disk passwd so we can preserve the service user's
	// existing hash. Preview/Apply already read it for the diff, but
	// render() must not depend on those callers. If the file is absent
	// (first boot) we recompute the hash.
	existingPasswd, err := s.readFile(s.deployCfg.PasswdPath)
	if err != nil {
		return renderedConfig{}, fmt.Errorf("read current passwd file: %w", err)
	}
	existingEntries, err := mosquitto.ParsePasswdFile(existingPasswd)
	if err != nil {
		return renderedConfig{}, fmt.Errorf("validate current passwd file: %w", err)
	}
	previewedEntries, err := mosquitto.ParsePasswdFile(previewedPasswd)
	if err != nil {
		return renderedConfig{}, fmt.Errorf("validate previewed passwd file: %w", err)
	}

	// Orphan rules are surfaced in the preview but excluded from the rendered
	// broker configuration. They cannot authenticate because their user is
	// disabled or absent, and retaining them would make the rendered state
	// disagree with the active user set.
	//
	// Only user-scoped rules reference an MQTT username. An anonymous or
	// pattern rule carries no username, so it is never an orphan.
	orphanPrincipals := make(map[string]struct{}, len(orphanRules))
	for _, rule := range orphanRules {
		orphanPrincipals[rule.Principal] = struct{}{}
	}
	activeRules := make([]acl.Rule, 0, len(rules))
	for _, rule := range rules {
		if rule.IsUserScoped() {
			if _, orphan := orphanPrincipals[rule.Principal]; orphan {
				continue
			}
		}
		activeRules = append(activeRules, rule)
	}

	// Split the active rules by scope. The global rules go into the
	// broker-wide ACL file; every listener that owns scoped rules gets its
	// own file.
	globalRules, listenerRules := splitRulesByScope(activeRules)

	// Build the ACL body: active managed rules + service user block.
	allRules := make([]acl.Rule, 0, len(globalRules)+1)
	allRules = append(allRules, globalRules...)
	if s.mosquittoCfg.Username != "" {
		allRules = append(allRules, serviceUserACL(s.mosquittoCfg.Username)...)
	}
	aclBody, err := mosquitto.RenderACLFile(allRules)
	if err != nil {
		return renderedConfig{}, fmt.Errorf("render acl file: %w", err)
	}
	rendered := renderedConfig{
		ACLBody:     aclBody,
		OrphanRules: orphanRules,
	}

	// An adopted ACL source owns the on-disk file: the managed rules are
	// composed into it so the content MCM does not model is preserved.
	source, err := s.adoptedACLSource(ctx)
	if err != nil {
		return renderedConfig{}, err
	}
	if source != nil {
		document := mosquitto.ParseACLDocument(source.Body)
		composed, warnings, err := mosquitto.ComposeACLDocument(document, allRules)
		if err != nil {
			return renderedConfig{}, fmt.Errorf("compose acl source: %w", err)
		}
		rendered.ACLBody = composed.Render()
		rendered.CompositionWarnings = warnings
		rendered.AdoptedSource = source
	}

	// The broker-wide ACL file is always part of the file set, even when
	// every managed rule belongs to a listener: a listener that declares
	// no file of its own falls back to the broker-wide one.
	files := []ACLFileRender{{
		Scope: acl.ScopeGlobal,
		Path:  s.deployCfg.ACLPath,
		Body:  rendered.ACLBody,
	}}

	// One file per listener that owns scoped rules. The service user block
	// is emitted in every file: a listener with its own ACL file no longer
	// inherits the broker-wide one, so MCM's own account would lose the
	// access it needs to keep the runtime working there.
	for _, listenerID := range sortedListenerIDs(listenerRules) {
		scoped := make([]acl.Rule, 0, len(listenerRules[listenerID])+1)
		scoped = append(scoped, listenerRules[listenerID]...)
		if s.mosquittoCfg.Username != "" {
			scoped = append(scoped, serviceUserACL(s.mosquittoCfg.Username)...)
		}
		path := mosquitto.ListenerACLPath(s.deployCfg.ACLPath, listenerID)
		body, err := mosquitto.RenderACLFile(scoped)
		if err != nil {
			return renderedConfig{}, fmt.Errorf("render acl file for listener %q: %w", listenerID, err)
		}
		scopedSource, err := s.adoptedACLSourceForPath(ctx, path)
		if err != nil {
			return renderedConfig{}, err
		}
		if scopedSource != nil {
			document := mosquitto.ParseACLDocument(scopedSource.Body)
			composed, warnings, err := mosquitto.ComposeACLDocument(document, scoped)
			if err != nil {
				return renderedConfig{}, fmt.Errorf("compose acl source for listener %q: %w", listenerID, err)
			}
			body = composed.Render()
			rendered.CompositionWarnings = append(rendered.CompositionWarnings, warnings...)
		}
		files = append(files, ACLFileRender{
			Scope:      acl.ScopeListener,
			ListenerID: listenerID,
			Path:       path,
			Body:       body,
		})
	}
	rendered.ACLFiles = files

	entries := make([]mosquitto.PasswdEntry, 0, len(users)+1)
	for _, u := range users {
		if !u.Disabled {
			entries = append(entries, mosquitto.PasswdEntry{
				Username: u.Username,
				Hash:     u.PasswordHash,
			})
		}
	}
	// Include the broker service user (MCM_MOSQUITTO_USERNAME /
	// MCM_MOSQUITTO_PASSWORD) in the rendered passwd so the deploy
	// healthcheck — which authenticates as that user — keeps working
	// after the broker reloads. Without this the apply would always
	// roll back because the user MCM connects with would be missing
	// from the freshly-rendered file. The hash is reused from the
	// on-disk file when present so the rendered output is stable across
	// idempotent applies; only the first render (or a password change
	// in the MCM_MOSQUITTO_PASSWORD env var) produces a new hash.
	if s.mosquittoCfg.Username != "" && s.mosquittoCfg.Password != "" {
		hash := ""
		for _, e := range append(existingEntries, previewedEntries...) {
			if e.Username != s.mosquittoCfg.Username {
				continue
			}
			if ok, _ := mosquitto.VerifyPassword(e.Hash, s.mosquittoCfg.Password); ok {
				hash = e.Hash
				break
			}
		}
		if hash == "" {
			var hashErr error
			hash, hashErr = mosquitto.HashPassword(s.mosquittoCfg.Password, mosquitto.DefaultIterations)
			if hashErr != nil {
				return renderedConfig{}, fmt.Errorf("hash service user password: %w", hashErr)
			}
		}
		entries = append(entries, mosquitto.PasswdEntry{
			Username: s.mosquittoCfg.Username,
			Hash:     hash,
		})
	}
	rendered.PasswdBody, err = mosquitto.RenderPasswdFile(entries)
	if err != nil {
		return renderedConfig{}, fmt.Errorf("render passwd file: %w", err)
	}

	return rendered, nil
}

// splitRulesByScope partitions rules into the global rules and the rules
// of every listener. The returned map is keyed by listener id.
func splitRulesByScope(rules []acl.Rule) ([]acl.Rule, map[string][]acl.Rule) {
	global := make([]acl.Rule, 0, len(rules))
	byListener := make(map[string][]acl.Rule)
	for _, rule := range rules {
		if !rule.IsListenerScoped() {
			global = append(global, rule)
			continue
		}
		byListener[rule.ListenerID] = append(byListener[rule.ListenerID], rule)
	}
	return global, byListener
}

// sortedListenerIDs returns the listener ids in a stable order so the
// rendered file set and every hash over it are deterministic.
func sortedListenerIDs(byListener map[string][]acl.Rule) []string {
	ids := make([]string, 0, len(byListener))
	for id := range byListener {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// adoptedACLSource returns the adopted ACL source of the configured ACL
// path. It returns nil when no source was adopted for that path.
func (s *Service) adoptedACLSource(ctx context.Context) (*storage.ACLSourceRow, error) {
	return s.adoptedACLSourceForPath(ctx, s.deployCfg.ACLPath)
}

// adoptedACLSourceForPath returns the adopted ACL source of one ACL path.
// Every ACL file MCM writes can own an adopted source: the broker-wide
// file and each per-listener file are addressed by their own path, so
// adopting a listener's existing ACL file preserves its content the same
// way adopting the broker-wide file does.
func (s *Service) adoptedACLSourceForPath(ctx context.Context, path string) (*storage.ACLSourceRow, error) {
	if s.aclSourceStore == nil || path == "" {
		return nil, nil
	}
	row, err := s.aclSourceStore.GetACLSource(ctx, path)
	if err != nil {
		if errors.Is(err, storage.ErrACLSourceNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("read adopted acl source: %w", err)
	}
	return &row, nil
}

// blockingACLEntries returns the at-risk ACL entries that block an apply.
//
// The refusal protects access MCM can neither reproduce nor attribute to a
// managed MQTT user:
//
//   - a user-scoped grant for a principal MCM does not know blocks, because
//     MCM cannot reproduce it and cannot tell whether the access is
//     intentional;
//   - an unknown directive blocks when the on-disk file is an ACL document
//     MCM recognizes (it carries at least one user, topic or pattern
//     directive). Such a directive carries access MCM does not model, so
//     dropping it silently would be destructive. A file with no recognizable
//     ACL directive grants nothing: the deploy keeps its replace-the-file
//     behavior for it and the preview still reports the at-risk entries.
//
// A grant for a known MQTT user is only reported as at risk: MCM reproduces
// it from the managed rules. An anonymous or a pattern grant is report-only
// as well — MCM cannot attribute it to an MQTT identity, but blocking it
// would make a deliberate removal of a managed anonymous or pattern rule
// impossible.
func (s *Service) blockingACLEntries(ctx context.Context, base mosquitto.ACLDocument, atRisk []string) ([]string, error) {
	if len(atRisk) == 0 {
		return nil, nil
	}
	known, err := s.knownPrincipals(ctx)
	if err != nil {
		return nil, err
	}
	carriesACLContent := baseCarriesACLContent(base)
	var blocking []string
	for _, key := range atRisk {
		if strings.HasPrefix(key, "unknown | ") {
			if !carriesACLContent {
				continue
			}
			blocking = append(blocking, key)
			continue
		}
		principal, ok := aclKeyPrincipal(key)
		if !ok {
			continue
		}
		if _, ok := known[principal]; !ok {
			blocking = append(blocking, key)
		}
	}
	return blocking, nil
}

// baseCarriesACLContent reports whether the document carries at least one
// directive MCM recognizes.
func baseCarriesACLContent(doc mosquitto.ACLDocument) bool {
	for _, entry := range doc.Entries {
		switch entry.Kind {
		case mosquitto.ACLEntryUser, mosquitto.ACLEntryTopic, mosquitto.ACLEntryPattern:
			return true
		}
	}
	return false
}

// knownPrincipals returns the principals MCM knows:
//
//   - every stored MQTT user, enabled or disabled — the identity exists in
//     MCM even when it is temporarily disabled;
//   - the broker service account;
//   - every principal of a managed ACL rule, including an orphan rule. A
//     rule whose user was deleted is excluded from the render on purpose;
//     blocking that render would make the deletion of an MQTT user
//     impossible.
func (s *Service) knownPrincipals(ctx context.Context) (map[string]struct{}, error) {
	known := make(map[string]struct{})
	users, err := s.mqttStore.ListMQTTUsers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list mqtt users: %w", err)
	}
	for _, user := range users {
		known[user.Username] = struct{}{}
	}
	if s.mosquittoCfg.Username != "" {
		known[s.mosquittoCfg.Username] = struct{}{}
	}
	rules, err := s.aclStore.ListRules(ctx)
	if err != nil {
		return nil, fmt.Errorf("list acl rules: %w", err)
	}
	for _, rule := range rules {
		if rule.IsUserScoped() && rule.Principal != "" {
			known[rule.Principal] = struct{}{}
		}
	}
	if s.orphanRuleLister != nil {
		orphans, err := s.orphanRuleLister.FindOrphanRules(ctx)
		if err != nil {
			return nil, fmt.Errorf("find orphan acl rules: %w", err)
		}
		for _, rule := range orphans {
			if rule.Principal != "" {
				known[rule.Principal] = struct{}{}
			}
		}
	}
	return known, nil
}

// aclKeyPrincipal returns the principal named by a semantic ACL key. It
// returns false for a key that names no principal (anonymous, pattern or
// unknown).
func aclKeyPrincipal(key string) (string, bool) {
	const prefix = "user "
	if !strings.HasPrefix(key, prefix) {
		return "", false
	}
	rest := strings.TrimPrefix(key, prefix)
	index := strings.Index(rest, " | ")
	if index < 0 {
		return "", false
	}
	return rest[:index], true
}

// serviceHealthcheckTopic is the topic of the grant MCM always emits for
// the managed broker service account. The deploy healthcheck authenticates
// with that account and uses this grant.
const serviceHealthcheckTopic = "mcm/healthcheck"

// serviceUserACL returns the set of ACL rules MCM always emits for the
// broker service user (MCM_MOSQUITTO_USERNAME). The list is the minimum
// the runtime needs to keep working after every apply:
//   - read # — MCM subscribes to application topics for the broker events feed.
//   - read $SYS/# — system topics do not match #, so the monitor needs this
//     explicit grant before it can subscribe to broker metrics.
//   - readwrite mcm/healthcheck — the deploy healthcheck publishes here
//     and (depending on the test) verifies the round-trip.
//
// These are intentional baseline permissions for the service user; they
// are not user-managed rules and are NEVER exposed in the ACL HTTP API.
// Operators who want the service user to have more/fewer permissions
// must use a non-dev deploy mode (e.g. file mode with the service user
// removed from MCM entirely) and authenticate via an admin ACL rule.
func serviceUserACL(username string) []acl.Rule {
	return []acl.Rule{
		{
			Principal:   username,
			TopicFilter: "#",
			Permission:  acl.PermissionRead,
		},
		{
			Principal:   username,
			TopicFilter: "$SYS/#",
			Permission:  acl.PermissionRead,
		},
		{
			Principal:   username,
			TopicFilter: serviceHealthcheckTopic,
			Permission:  acl.PermissionReadWrite,
		},
	}
}

// unifiedDiff generates a unified diff between current and rendered content, clamped to maxDiffLines.
func unifiedDiff(fromFile, toFile, current, rendered string) (string, error) {
	diff, err := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
		A:        difflib.SplitLines(current),
		B:        difflib.SplitLines(rendered),
		FromFile: fromFile,
		ToFile:   toFile,
		Context:  3,
	})
	if err != nil {
		return "", fmt.Errorf("generate unified diff: %w", err)
	}

	lines := strings.SplitAfter(diff, "\n")
	if len(lines) > maxDiffLines {
		lines = lines[:maxDiffLines]
		lines = append(lines, fmt.Sprintf("\n[... diff truncated at %d lines ...]\n", maxDiffLines))
	}

	return strings.Join(lines, ""), nil
}

// supportedPasswdHashRe matches the password formats supported by this
// project: Mosquitto's $7$ PBKDF2-SHA512 format and the bcrypt formats
// emitted by mosquitto_passwd ($2a$, $2b$, $2y$, $2x$, or legacy $2$).
var supportedPasswdHashRe = regexp.MustCompile(`^([^:\s]+):((?:\$7\$|\$2[abxy\$])[^\s]+)\s*$`)

// redactPasswdHashes replaces every supported password hash in a passwd file body
// with a redacted marker that shows the algorithm + prefix + length.
// This is required by issue #296 (acceptance criterion 3): the deploy
// API must NEVER leak the broker's password hashes back to the
// operator or the UI — only the metadata needed to recognise the
// change set.
//
// Output format per user line:
//
//	user:REDACTED  algo=$2a$  hash_len=60  prefix=$2a$10$
//
// Comments (lines starting with `#`) and blank lines are preserved
// as-is. The trailing newline (if any) is preserved too.
func redactPasswdHashes(body string) string {
	lines := strings.Split(body, "\n")
	trailingNL := false
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		trailingNL = true
		lines = lines[:len(lines)-1]
	}
	redacted := make([]string, 0, len(lines))
	for _, line := range lines {
		m := supportedPasswdHashRe.FindStringSubmatch(line)
		if m == nil {
			redacted = append(redacted, line)
		} else {
			username, hash := m[1], m[2]
			algorithm, prefix := passwdHashMetadata(hash)
			redacted = append(redacted, fmt.Sprintf("%s:REDACTED  algo=%s  hash_len=%d  prefix=%s",
				username, algorithm, len(hash), prefix))
		}
	}
	out := strings.Join(redacted, "\n")
	if trailingNL {
		out += "\n"
	}
	return out
}

func passwdHashMetadata(hash string) (algorithm, prefix string) {
	if strings.HasPrefix(hash, "$7$") {
		algorithm = "$7$"
		prefix = algorithm
		if end := strings.IndexByte(hash[3:], '$'); end >= 0 {
			prefix = hash[:4+end]
		}
		return algorithm, prefix
	}

	algorithm = hash[:4]
	if strings.HasPrefix(hash, "$2$") {
		algorithm = "$2$"
	}
	prefix = algorithm
	if end := strings.IndexByte(hash[len(algorithm):], '$'); end >= 0 {
		prefix = hash[:len(algorithm)+end+1]
	}
	return algorithm, prefix
}

// ChangeSummary is the per-preview summary of what would change if
// the operator applied the rendered configuration. It is designed to
// be safe to return over the API: only counts and rotation flags,
// never the actual hash values.
type ChangeSummary struct {
	UsersAdded       int  `json:"users_added"`   // new username not in current
	UsersRemoved     int  `json:"users_removed"` // username in current, not in rendered
	UsersRotated     int  `json:"users_rotated"` // same username, different hash
	HasPasswdChanges bool `json:"has_passwd_changes"`

	TopicsAdded   int  `json:"topics_added"`
	TopicsRemoved int  `json:"topics_removed"`
	HasACLChanges bool `json:"has_acl_changes"`
}

// summarizeChanges diffs the passwd and ACL files and produces a
// summary that does NOT leak hashes.
func summarizeChanges(currentPasswd, renderedPasswd, currentACL, renderedACL string) ChangeSummary {
	var s ChangeSummary

	currentUsers := parsePasswdUsers(currentPasswd)
	renderedUsers := parsePasswdUsers(renderedPasswd)
	for u, curHash := range currentUsers {
		newHash, ok := renderedUsers[u]
		if !ok {
			s.UsersRemoved++
			continue
		}
		if newHash != curHash {
			s.UsersRotated++
		}
		delete(renderedUsers, u)
	}
	for range renderedUsers {
		s.UsersAdded++
	}
	if s.UsersAdded+s.UsersRemoved+s.UsersRotated > 0 {
		s.HasPasswdChanges = true
	}

	currentTopics := parseACLTopics(currentACL)
	renderedTopics := parseACLTopics(renderedACL)
	for t := range currentTopics {
		if _, ok := renderedTopics[t]; !ok {
			s.TopicsRemoved++
		}
		delete(renderedTopics, t)
	}
	for range renderedTopics {
		s.TopicsAdded++
	}
	if s.TopicsAdded+s.TopicsRemoved > 0 {
		s.HasACLChanges = true
	}
	return s
}

// parsePasswdUsers returns username -> hash for each non-comment
// non-blank line.
func parsePasswdUsers(body string) map[string]string {
	out := make(map[string]string)
	for _, line := range strings.Split(body, "\n") {
		m := supportedPasswdHashRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		out[m[1]] = m[2]
	}
	return out
}

// parseACLTopics returns a set of "<principal> <topic> <perm>" tuples
// that appear in the rendered ACL body. Anonymous topic lines and pattern
// lines are counted too: they are ACL entries the operator can add or
// remove.
func parseACLTopics(body string) map[string]struct{} {
	out := make(map[string]struct{})
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || (fields[0] != "topic" && fields[0] != "pattern") {
			continue
		}
		out[strings.Join(fields, " ")] = struct{}{}
	}
	return out
}

// Preview returns unified diffs between on-disk files and the rendered configuration.
// Preview acquires the managed mutation lock for the complete render/read/revision
// operation so its revision represents one coherent configuration snapshot.
func (s *Service) Preview(ctx context.Context, actor string) (PreviewResult, error) {
	if s.deployCfg.Mode == "" {
		return PreviewResult{}, ErrDeployDisabled
	}
	var (
		preview PreviewResult
		err     error
	)
	if s.mutationCoordinator != nil {
		s.mutationCoordinator.LockMutations()
		preview, err = s.previewLocked(ctx, actor)
		s.mutationCoordinator.UnlockMutations()
	} else {
		preview, err = s.previewLocked(ctx, actor)
	}
	if err != nil {
		return PreviewResult{}, err
	}
	if s.auditFn != nil {
		s.auditFn(ctx, actor, "deployment.preview", "deployment", "", "success", nil)
	}
	return preview, nil
}

func (s *Service) previewLocked(ctx context.Context, actor string) (PreviewResult, error) {
	rendered, err := s.renderConfig(ctx, "")
	if err != nil {
		return PreviewResult{}, fmt.Errorf("render config: %w", err)
	}
	aclBody, passwdBody, orphanRules := rendered.ACLBody, rendered.PasswdBody, rendered.OrphanRules

	currentACL, err := s.readFile(s.deployCfg.ACLPath)
	if err != nil {
		return PreviewResult{}, fmt.Errorf("read on-disk acl file: %w", err)
	}

	currentPasswd, err := s.readFile(s.deployCfg.PasswdPath)
	if err != nil {
		return PreviewResult{}, fmt.Errorf("read on-disk passwd file: %w", err)
	}

	aclDiff, err := unifiedDiff("current", "rendered", currentACL, aclBody)
	if err != nil {
		return PreviewResult{}, err
	}

	passwdDiff, err := unifiedDiff("current", "rendered",
		redactPasswdHashes(currentPasswd), redactPasswdHashes(passwdBody))
	if err != nil {
		return PreviewResult{}, err
	}

	hasChanges := aclDiff != "" || passwdDiff != ""
	revisionID, err := newRevisionID()
	if err != nil {
		return PreviewResult{}, err
	}
	revision := &storage.PreviewRevision{
		ID:                 revisionID,
		Actor:              actor,
		BaseACLHash:        contentHash(currentACL),
		BasePasswdHash:     contentHash(currentPasswd),
		RenderedACLHash:    contentHash(aclBody),
		RenderedPasswdHash: contentHash(passwdBody),
		ACLRendered:        aclBody,
		PasswdRendered:     passwdBody,
		CreatedAt:          time.Now().UTC(),
	}
	listenerRendered, renderErr := listenerACLRenderedJSON(rendered.ACLFiles)
	if renderErr != nil {
		return PreviewResult{}, renderErr
	}
	revision.ListenerACLRendered = listenerRendered
	revision.RenderedACLFilesHash = aclFilesHash(rendered.ACLFiles)
	if err := s.revisionStore.InsertPreviewRevision(ctx, revision); err != nil {
		return PreviewResult{}, fmt.Errorf("store preview revision: %w", err)
	}
	summary := summarizeChanges(currentPasswd, passwdBody, currentACL, aclBody)
	hasChanges = hasChanges || summary.HasPasswdChanges || summary.HasACLChanges

	// Report the access the render would drop. The base document is the
	// on-disk ACL file, the next document is the rendered one: an entry the
	// base grants and the render does not is at risk.
	base := mosquitto.ParseACLDocument(currentACL)
	next := mosquitto.ParseACLDocument(aclBody)
	atRisk := mosquitto.MissingSemanticEntries(base, next)
	preserved := preservedACLEntries(rendered.AdoptedSource, next)

	// The per-listener ACL files are previewed separately: a listener that
	// owns scoped rules uses only its own file, so the broker-wide diff
	// says nothing about the access that listener keeps or loses.
	listenerPreviews, removedFiles, listenerChanged, err := s.previewListenerACLFiles(ctx, rendered)
	if err != nil {
		return PreviewResult{}, err
	}
	hasChanges = hasChanges || listenerChanged

	// Report the configuration problems that would leave the scoped rules
	// without effect. They are blocking: the apply refuses them.
	scopeIssues, err := s.scopeWiringIssues(ctx, rendered)
	if err != nil {
		return PreviewResult{}, err
	}

	// Report the scoped rules that are written by the apply but that the
	// broker reads only once the listener configuration is applied.
	scopePending, err := s.scopeActivationPending(ctx, rendered)
	if err != nil {
		return PreviewResult{}, err
	}

	return PreviewResult{
		RevisionID:             revisionID,
		Kind:                   "passwd_acl",
		BaseACLHash:            revision.BaseACLHash,
		BasePasswdHash:         revision.BasePasswdHash,
		RenderedACLHash:        revision.RenderedACLHash,
		RenderedPasswdHash:     revision.RenderedPasswdHash,
		OrphanRules:            orphanRules,
		ACLDiff:                aclDiff,
		PasswdDiff:             passwdDiff,
		ACLBody:                aclBody,
		PasswdBody:             passwdBody,
		AtRiskEntries:          atRisk,
		PreservedEntries:       preserved,
		CompositionWarnings:    rendered.CompositionWarnings,
		ListenerACLFiles:       listenerPreviews,
		RemovedACLFiles:        removedFiles,
		ScopeIssues:            scopeIssues,
		ScopePendingActivation: scopePending,
		Summary:                summary,
		HasChanges:             hasChanges,
	}, nil
}

// previewListenerACLFiles renders the preview of the per-listener ACL
// files. It returns the preview of every file the deploy would write, the
// paths of the files it would delete, and whether any of them changes.
func (s *Service) previewListenerACLFiles(ctx context.Context, rendered renderedConfig) ([]ListenerACLPreview, []string, bool, error) {
	var (
		previews []ListenerACLPreview
		removed  []string
		changed  bool
	)

	for _, file := range rendered.ACLFiles {
		if file.Scope != acl.ScopeListener {
			continue
		}
		current, err := s.readFile(file.Path)
		if err != nil {
			return nil, nil, false, fmt.Errorf("read on-disk listener acl file %q: %w", file.Path, err)
		}
		diff, err := unifiedDiff("current", "rendered", current, file.Body)
		if err != nil {
			return nil, nil, false, err
		}
		if diff != "" {
			changed = true
		}
		atRisk := mosquitto.MissingSemanticEntries(
			mosquitto.ParseACLDocument(current),
			mosquitto.ParseACLDocument(file.Body),
		)
		source, err := s.adoptedACLSourceForPath(ctx, file.Path)
		if err != nil {
			return nil, nil, false, err
		}
		preserved := preservedACLEntries(source, mosquitto.ParseACLDocument(file.Body))
		previews = append(previews, ListenerACLPreview{
			ListenerID:       file.ListenerID,
			Path:             file.Path,
			Body:             file.Body,
			Diff:             diff,
			AtRiskEntries:    atRisk,
			PreservedEntries: preserved,
		})
	}

	// The files of listeners that no longer own a scoped rule are removed,
	// otherwise the listener would keep serving the access the operator
	// deleted.
	current := make(map[string]struct{}, len(rendered.ACLFiles))
	for _, file := range rendered.ACLFiles {
		current[file.Path] = struct{}{}
	}
	managed, err := s.managedACLFiles(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	for _, row := range managed {
		if _, stillUsed := current[row.Path]; stillUsed {
			continue
		}
		removed = append(removed, row.Path)
		changed = true
	}
	sort.Strings(removed)

	return previews, removed, changed, nil
}

// preservedACLEntries returns the verbatim lines of the adopted ACL source
// that survive into the rendered ACL document.
//
// A source line survives when the rendered document still carries it. The
// rendered document is composed from the source, so the lines that survive
// are the ones the composition kept. Only the directives MCM does not model
// are reported: a comment and a blank line also survive, but they carry no
// access.
func preservedACLEntries(source *storage.ACLSourceRow, rendered mosquitto.ACLDocument) []string {
	if source == nil {
		return nil
	}
	renderedLines := make(map[string]int)
	for _, entry := range rendered.Entries {
		renderedLines[entry.Raw]++
	}
	var preserved []string
	for _, entry := range mosquitto.ParseACLDocument(source.Body).Entries {
		if entry.Kind != mosquitto.ACLEntryUnknown {
			continue
		}
		if renderedLines[entry.Raw] == 0 {
			continue
		}
		renderedLines[entry.Raw]--
		preserved = append(preserved, entry.Raw)
	}
	return preserved
}

// Apply applies the supplied immutable preview revision, verifies the broker is
// serving it (positive + negative tests with bounded retries), and rolls back
// on any failure. Callers must preview first and pass the returned revision ID.
func (s *Service) Apply(ctx context.Context, actor, revisionID string) (storage.Deployment, error) {
	if s.deployCfg.Mode == "" {
		return storage.Deployment{}, ErrDeployDisabled
	}
	if revisionID == "" {
		return storage.Deployment{}, ErrRevisionMissing
	}
	return s.applyRevision(ctx, actor, revisionID)
}

func (s *Service) applyRevision(ctx context.Context, actor, revisionID string) (storage.Deployment, error) {
	if revisionID == "" {
		return storage.Deployment{}, ErrRevisionMissing
	}

	if !s.mu.TryLock() {
		return storage.Deployment{}, ErrDeployInProgress
	}
	defer s.mu.Unlock()
	if s.mutationCoordinator != nil {
		s.mutationCoordinator.LockMutations()
		defer s.mutationCoordinator.UnlockMutations()
	}

	revision, err := s.revisionStore.GetPreviewRevision(ctx, revisionID)
	if errors.Is(err, storage.ErrPreviewRevisionNotFound) {
		return storage.Deployment{}, fmt.Errorf("%w: %s", ErrRevisionMissing, revisionID)
	}
	if err != nil {
		return storage.Deployment{}, fmt.Errorf("get preview revision: %w", err)
	}
	if !revision.AppliedAt.IsZero() {
		return storage.Deployment{}, ErrRevisionConsumed
	}
	if time.Now().UTC().After(revision.CreatedAt.Add(previewRevisionTTL)) {
		return storage.Deployment{}, ErrRevisionExpired
	}

	// Snapshot current on-disk files.
	aclSnapshot, err := s.readFile(s.deployCfg.ACLPath)
	if err != nil {
		return storage.Deployment{}, fmt.Errorf("snapshot acl file: %w", err)
	}
	passwdSnapshot, err := s.readFile(s.deployCfg.PasswdPath)
	if err != nil {
		return storage.Deployment{}, fmt.Errorf("snapshot passwd file: %w", err)
	}
	if contentHash(aclSnapshot) != revision.BaseACLHash || contentHash(passwdSnapshot) != revision.BasePasswdHash {
		return storage.Deployment{}, ErrRevisionMismatch
	}
	currentRendered, err := s.renderConfig(ctx, revision.PasswdRendered)
	if err != nil {
		return storage.Deployment{}, fmt.Errorf("validate rendered revision: %w", err)
	}
	currentACLRendered, currentPasswdRendered := currentRendered.ACLBody, currentRendered.PasswdBody
	if contentHash(currentACLRendered) != revision.RenderedACLHash || contentHash(currentPasswdRendered) != revision.RenderedPasswdHash {
		return storage.Deployment{}, ErrRevisionMismatch
	}
	// The per-listener files drift independently of the broker-wide one,
	// so the file set is hashed as a whole.
	if aclFilesHash(currentRendered.ACLFiles) != revision.RenderedACLFilesHash {
		return storage.Deployment{}, ErrRevisionMismatch
	}
	aclRendered, passwdRendered := revision.ACLRendered, revision.PasswdRendered

	// The apply writes exactly the content the preview showed: the
	// broker-wide body and the per-listener bodies come from the revision.
	listenerBodies, err := decodeListenerACLRendered(revision.ListenerACLRendered)
	if err != nil {
		return storage.Deployment{}, err
	}
	bodies := map[string]string{s.deployCfg.ACLPath: aclRendered}
	for path, body := range listenerBodies {
		bodies[path] = body
	}
	plan, err := s.planACLFiles(ctx, currentRendered, bodies)
	if err != nil {
		return storage.Deployment{}, fmt.Errorf("plan acl files: %w", err)
	}

	// Refuse an apply whose listener-scoped rules would never reach the
	// broker: the configuration does not point the listener at the file MCM
	// writes, or Mosquitto does not resolve the access control options per
	// listener.
	scopeIssues, err := s.scopeWiringIssues(ctx, currentRendered)
	if err != nil {
		return storage.Deployment{}, fmt.Errorf("evaluate acl scope wiring: %w", err)
	}
	if len(scopeIssues) > 0 {
		return storage.Deployment{}, &ACLScopeNotWiredError{Issues: scopeIssues}
	}

	// Refuse a destructive apply: the render would drop ACL access that MCM
	// can neither reproduce nor attribute to a managed MQTT user. The
	// refusal happens before the deployment record is created and before any
	// file is written, so a refused apply leaves the broker untouched.
	base := mosquitto.ParseACLDocument(aclSnapshot)
	next := mosquitto.ParseACLDocument(currentACLRendered)
	blocking, err := s.blockingACLEntries(ctx, base, mosquitto.MissingSemanticEntries(base, next))
	if err != nil {
		return storage.Deployment{}, fmt.Errorf("evaluate unmanaged acl content: %w", err)
	}
	if len(blocking) > 0 {
		return storage.Deployment{}, &UnmanagedACLContentError{Entries: blocking}
	}

	// Issue #293: insert with status="saved" so the lifecycle starts
	// at "rendered content exists, not yet applied to disk".
	listenerSnapshots, err := listenerSnapshotJSON(plan)
	if err != nil {
		return storage.Deployment{}, err
	}
	listenerRendered, err := listenerRenderedJSON(plan)
	if err != nil {
		return storage.Deployment{}, err
	}
	d := &storage.Deployment{
		RevisionID:          revisionID,
		Actor:               actor,
		Status:              "saved",
		ACLSnapshot:         aclSnapshot,
		PasswdSnapshot:      passwdSnapshot,
		ACLRendered:         aclRendered,
		PasswdRendered:      passwdRendered,
		ListenerACLSnapshot: listenerSnapshots,
		ListenerACLRendered: listenerRendered,
	}
	if err := s.deployStore.InsertDeployment(ctx, d); err != nil {
		return storage.Deployment{}, fmt.Errorf("insert deployment: %w", err)
	}
	s.emitAudit(ctx, actor, "deployment.saved", d.ID, "success")

	// Move to "applying" before touching disk.
	if err := s.updateDeploymentStatus(d.ID, "applying", ""); err != nil {
		return storage.Deployment{}, fmt.Errorf("update deployment status to applying: %w", err)
	}
	s.emitAudit(ctx, actor, "deployment.applying", d.ID, "success")

	// Consume before the external side effect. This is the smallest durable
	// guard against a successful broker apply followed by a failed consume:
	// no revision that reaches the applier can remain reusable. The tradeoff is
	// that a failed applier burns the revision and requires a fresh preview.
	if err := s.consumePreviewRevision(revisionID, time.Now().UTC()); err != nil {
		statusErr := s.updateDeploymentStatus(d.ID, "failed", fmt.Sprintf("consume preview revision: %s", err))
		if statusErr != nil {
			return storage.Deployment{}, fmt.Errorf("consume preview revision: %w; persist failed status: %v", err, statusErr)
		}
		return storage.Deployment{}, fmt.Errorf("consume preview revision: %w", err)
	}

	// The registry of the per-listener ACL files MCM owns follows the
	// apply: it is captured before the write so a rollback can restore it.
	previousManaged, err := s.managedACLFiles(ctx)
	if err != nil {
		return storage.Deployment{}, err
	}

	// Apply rendered configuration. The applier restores from snapshot
	// internally on partial failure (issue #292).
	applyErr := s.applier.Apply(ctx, mosquitto.ApplyRequest{
		ACLBody:          plan.Global.Body,
		ACLSnapshot:      plan.Global.Snapshot,
		ListenerACLFiles: plan.Listener,
		RemovedACLFiles:  plan.Remove,
		PasswdBody:       passwdRendered,
		PasswdSnapshot:   passwdSnapshot,
	})
	if applyErr != nil {
		return s.recordApplyFailure(ctx, actor, d, applyErr)
	}
	if err := s.recordManagedACLFiles(ctx, currentRendered); err != nil {
		return s.rollbackAfterVerifyFailure(ctx, actor, d, aclSnapshot, passwdSnapshot, err.Error(), previousManaged)
	}

	// Move to "pending_activation" — files on disk, reload signalled,
	// awaiting verification. A bookkeeping failure must not prevent the
	// verifier from determining whether the broker accepted the change.
	var pendingActivationErr error
	if err := s.updateDeploymentStatus(d.ID, "pending_activation", ""); err != nil {
		pendingActivationErr = fmt.Errorf("persist pending_activation status: %w", err)
	} else {
		s.emitAudit(ctx, actor, "deployment.pending_activation", d.ID, "success")
	}

	// Mosquitto processes SIGHUP asynchronously; wait a moment before
	// the verifier races the reload against the new config (issue #293).
	// The settle uses a fresh ctx derived from context.Background() so a
	// cancelled HTTP request does not abort it (the same principle as
	// the bounded rollback ctx — issue #292, acceptance criterion 3).
	select {
	case <-time.After(reloadSettleDelay):
	case <-ctx.Done():
		// Ignore — the reload settle must finish even when the request
		// ctx is cancelled; only the bounded ctx controls the total
		// verifier budget.
	}

	// Bounded-retry verification (issue #293, acceptance criterion 4).
	verifyResult, attempts, probe := s.runVerifier(ctx, aclRendered, passwdRendered)
	if verifyResult.OK {
		msg := activationProbeMessage(probe, attempts)
		if pendingActivationErr != nil {
			return s.rollbackAfterPersistenceFailure(ctx, actor, d, aclSnapshot, passwdSnapshot, pendingActivationErr, previousManaged)
		}
		if err := s.updateDeploymentStatus(d.ID, "active_verified", msg); err != nil {
			return s.rollbackAfterPersistenceFailure(
				ctx,
				actor,
				d,
				aclSnapshot,
				passwdSnapshot,
				fmt.Errorf("persist active_verified status: %w", err),
				previousManaged,
			)
		}
		s.emitAudit(ctx, actor, "deployment.active_verified", d.ID, "success")
		deployment, err := s.getDeployment(d.ID)
		if err != nil {
			return storage.Deployment{}, fmt.Errorf("get deployment after active verification: %w", err)
		}
		return deployment, nil
	}

	// Verification exhausted retries — rollback from snapshot.
	msg := verifyResult.Message
	if attempts > 0 {
		msg = fmt.Sprintf("verification failed after %d attempts: %s", attempts, verifyResult.Message)
	}
	if pendingActivationErr != nil {
		return s.rollbackAfterPersistenceFailure(ctx, actor, d, aclSnapshot, passwdSnapshot, fmt.Errorf("%s; %w", msg, pendingActivationErr), previousManaged)
	}
	return s.rollbackAfterVerifyFailure(ctx, actor, d, aclSnapshot, passwdSnapshot, msg, previousManaged)
}

// runVerifier invokes the ActiveVerifier with bounded retries and
// backoff. Returns the last result, the number of attempts made and the
// probe that was exercised.
// The verifier context is bounded by HealthcheckTimeout so the deploy
// respects the operator's overall budget.
func (s *Service) runVerifier(ctx context.Context, aclBody, passwdBody string) (diagnostics.VerifyActiveResult, int, verificationProbe) {
	// Pick the probe identity and topic from the rendered config. If no
	// usable probe exists the verifier is never invoked and the deploy is
	// rolled back.
	probe, ok := s.pickVerificationProbe(ctx, aclBody, passwdBody)
	if !ok {
		return diagnostics.VerifyActiveResult{
			OK:              false,
			Stage:           "setup",
			Message:         noActivationProbeMessage(probe.unverifiedUser),
			PositiveMessage: "skipped: no activation probe",
		}, 0, probe
	}

	timeout := s.deployCfg.HealthcheckTimeout
	if timeout == 0 {
		timeout = 5 * time.Second
	}

	var last diagnostics.VerifyActiveResult
	for attempt := 1; attempt <= verifyAttempts; attempt++ {
		verifyCtx, cancel := context.WithTimeout(ctx, timeout)
		result := s.verifier.VerifyActive(verifyCtx, diagnostics.VerifyActiveOptions{
			Config:           s.mosquittoCfg,
			Username:         probe.username,
			Password:         probe.password,
			AllowedTopic:     probe.allowedTopic,
			DeniedTopic:      probe.deniedTopic,
			DialTimeout:      2 * time.Second,
			RoundTripTimeout: 2 * time.Second,
			SubTimeout:       2 * time.Second,
		})
		cancel()
		last = result
		if result.OK {
			return result, attempt, probe
		}
		if attempt < verifyAttempts {
			select {
			case <-time.After(time.Duration(attempt) * verifyBackoff):
			case <-ctx.Done():
				last.Message = fmt.Sprintf("verification cancelled after %d attempts: %v", attempt, ctx.Err())
				return last, attempt, probe
			}
		}
	}
	last.Message = fmt.Sprintf("%s (activation probe: %s)", last.Message, probe.kind)
	return last, verifyAttempts, probe
}

// noActivationProbeMessage is the diagnostic a deployment carries when no
// activation probe could be built.
//
// The prefix is a contract: the broker-config activation classifies a
// missing probe with strings.HasPrefix(message, "no activation probe
// available"), so it must not change. When MCM knows which identity blocked
// the probe, the message names that identity, the cause and the remedy.
func noActivationProbeMessage(username string) string {
	const prefix = "no activation probe available (need a user readwrite grant, a pattern readwrite grant or the configured managed service account)"
	if username == "" {
		return prefix
	}
	return prefix + "; " + unknownCleartextPasswordCause(username)
}

// activationProbeMessage builds the operator-visible message of a
// successful activation probe.
//
// The cause and the remedy are named whenever MCM skipped an identity
// whose cleartext password it does not know, whatever probe was used: the
// skipped identity is the one the operator has to fix, so a probe on
// another identity must not hide it.
//
// The managed service account is an operational fallback, so its message
// also states what the probe does NOT prove: the client policy semantics
// of the affected user.
func activationProbeMessage(probe verificationProbe, attempts int) string {
	msg := fmt.Sprintf("activation probe: %s", probe.kind)
	if attempts > 1 {
		msg = fmt.Sprintf("%s; verified after %d attempts", msg, attempts)
	}
	if probe.unverifiedUser != "" {
		msg = fmt.Sprintf("%s; %s", msg, unknownCleartextPasswordCause(probe.unverifiedUser))
	}
	if probe.kind != probeKindServiceGrant {
		return msg
	}
	return fmt.Sprintf("%s; %s", msg, operationalFallbackNote(probe.unverifiedUser))
}

// unknownCleartextPasswordCause names the cause of a missing activation
// probe and the concrete remedy for it.
//
// The cleartext password of an MQTT user only lives in the process memory
// of MCM, so a restart of MCM loses it. Without it the verifier cannot
// authenticate as that user, so the deploy cannot prove that the policy of
// that user is active. Resetting the password of that user and applying
// again is the only action that restores the probe.
func unknownCleartextPasswordCause(username string) string {
	return fmt.Sprintf(
		"MCM does not know the cleartext password of user %q because it only lives in the process memory and is lost on restart; reset that user's password and apply again immediately",
		username,
	)
}

// operationalFallbackNote states what the operational fallback proves and
// what it does not prove.
//
// The fallback authenticates as the managed service account, so it proves
// that the broker serves the freshly rendered credentials and the generated
// service grant. The client policy semantics of the affected user are NOT
// proven by it.
func operationalFallbackNote(username string) string {
	if username == "" {
		return "this probe did not prove the client policy semantics"
	}
	return fmt.Sprintf("this probe did not prove the client policy semantics of user %q", username)
}

// verificationProbeKind labels how the deploy activation probe was built,
// so the deployment status can say what was actually exercised.
type verificationProbeKind string

const (
	// probeKindUserGrant probes a user-scoped readwrite grant as that user.
	probeKindUserGrant verificationProbeKind = "user grant"
	// probeKindPatternGrant probes a readwrite pattern grant with the
	// probe identity substituted into a whole-level %u.
	probeKindPatternGrant verificationProbeKind = "pattern grant"
	// probeKindServiceGrant probes the managed service account and the
	// grant MCM always emits for it. It is an operational fallback: it
	// proves the broker serves the freshly rendered credentials and the
	// service grant, not the client policy semantics.
	probeKindServiceGrant verificationProbeKind = "managed service healthcheck grant (operational fallback)"
)

// verificationProbe is the identity and the concrete topic the deploy
// verifier exercises after a deploy.
type verificationProbe struct {
	username     string
	password     string
	allowedTopic string
	deniedTopic  string
	kind         verificationProbeKind
	// unverifiedUser names the identity that owns a readwrite grant
	// (user-scoped or pattern) but whose cleartext password MCM does not
	// know. It is empty when every candidate identity had a known
	// password. The deployment uses it to name the real cause of a
	// missing or downgraded probe.
	unverifiedUser string
	// unverifiedGrantUser names the identity that owns a user-scoped
	// grant but whose cleartext password MCM does not know, whatever the
	// permission of that grant. It is empty when every candidate
	// identity had a known password. The broker-configuration surface
	// uses it to refuse an apply it could never verify, the way it
	// refused before the probe selection learned to skip an identity
	// instead of aborting (issue #340).
	unverifiedGrantUser string
}

// pickVerificationProbe picks the identity and the concrete topic the deploy
// verifier exercises.
//
// The probe is chosen in this order:
//
//  1. A user-scoped readwrite grant. It is the most specific evidence:
//     the probe identity publishes and subscribes on a topic the
//     operator granted to that identity.
//  2. A readwrite pattern grant. A pattern applies to every user inside
//     the ACL, so the probe identity is substituted into a whole-level
//     %u placeholder and the broker expands it the same way.
//  3. The managed service account and the grant MCM always emits for
//     it. This is an operational fallback: it proves the broker serves
//     the new credentials and the service grant, not the client policy
//     semantics.
//
// A deny rule is not a grant: it never activates an action, so it is never
// selected as the positive probe.
//
// A grant whose identity has no known cleartext password is skipped: the
// verifier must never invent credentials, but the identity that blocked
// the selection must not discard the valid candidates that come after it
// (issue #340). The first skipped identity of either phase is remembered,
// so the deployment can name the real cause of a missing or downgraded
// probe whatever probe it used.
//
// The lookup of the cleartext password of an identity that owns a
// user-scoped grant runs BEFORE the check for a readwrite grant: that is
// the information flow the broker-configuration surface relied on before
// this feature, and it is what tells that surface that MCM cannot
// authenticate as the identity. Two facts are remembered, because they
// answer two different questions: unverifiedUser names the identity that
// owns a readwrite grant and is not provable, and the deployment message
// names it; unverifiedGrantUser names the identity that owns any
// user-scoped grant and is not provable, and the broker-configuration
// surface refuses on it.
//
// A grant is only usable as a probe when it yields one concrete topic
// name: the verifier publishes to a topic, so a wildcard filter is
// replaced by a fixed probe segment and a %c placeholder is skipped
// (the verifier does not control the MQTT client id).
func (s *Service) pickVerificationProbe(_ context.Context, aclBody, passwdBody string) (verificationProbe, bool) {
	entries, err := mosquitto.ParsePasswdFile(passwdBody)
	if err != nil {
		return verificationProbe{}, false
	}
	rules := mosquitto.ParseACLFile(aclBody)
	if len(entries) == 0 {
		return verificationProbe{}, false
	}

	// unverifiedUser names the first identity that owns a readwrite grant
	// but whose cleartext password MCM does not know. In the pattern phase
	// the readwrite grant is the pattern one, which applies to every
	// identity inside the ACL.
	var unverifiedUser string
	// unverifiedGrantUser names the first identity that owns a
	// user-scoped grant but whose cleartext password MCM does not know,
	// whatever the permission of that grant.
	var unverifiedGrantUser string

	// 1. A user-scoped readwrite grant.
	for _, e := range entries {
		// Skip the service user — it has # access, so it is never the
		// probe subject. It is used only as the labelled fallback below.
		if s.isServiceAccount(e.Username) {
			continue
		}
		hasGrant, readwrite := userScopedGrants(rules, e.Username)
		if !hasGrant {
			continue
		}
		// The cleartext password is looked up before the narrower-grant
		// check: an identity that owns a user-scoped grant but whose
		// cleartext password is unknown is an identity MCM cannot
		// authenticate as, whatever the permission of that grant.
		password, hasPassword := s.lookupCleartextPassword(e.Username)
		if !hasPassword || password == "" {
			// The identity owns a user-scoped grant but MCM cannot
			// authenticate as it: its cleartext password only lived in
			// the process memory and a restart of MCM lost it. Skip this
			// identity instead of discarding the candidates that come
			// after it (issue #340), and remember the cause: the
			// deployment names it when the identity owns a readwrite
			// grant, and the broker-configuration surface refuses on it
			// because it could never verify the policy of that identity.
			if unverifiedGrantUser == "" {
				unverifiedGrantUser = e.Username
			}
			if readwrite != nil && unverifiedUser == "" {
				unverifiedUser = e.Username
			}
			continue
		}
		if readwrite == nil {
			// The identity only has narrower grants. A probe publishes and
			// subscribes, so it needs a readwrite grant.
			continue
		}
		topic, ok := concreteProbeTopic(readwrite.TopicFilter, e.Username, false)
		if !ok {
			continue
		}
		return verificationProbe{
			username:     e.Username,
			password:     password,
			allowedTopic: topic,
			deniedTopic:  deniedTopicFor(rules, e.Username),
			kind:         probeKindUserGrant,
			// The identity skipped above still has to reach the operator:
			// the probe on this identity does not prove the policy of the
			// skipped one.
			unverifiedUser:      unverifiedUser,
			unverifiedGrantUser: unverifiedGrantUser,
		}, true
	}

	// 2. A readwrite pattern grant.
	for _, r := range rules {
		if r.EffectiveSelector() != acl.SelectorPattern || r.Permission != acl.PermissionReadWrite {
			continue
		}
		for _, e := range entries {
			if s.isServiceAccount(e.Username) {
				continue
			}
			password, hasPassword := s.lookupCleartextPassword(e.Username)
			if !hasPassword || password == "" {
				// The pattern grant is a readwrite grant for this
				// identity, so the lost cleartext password is the reason
				// it cannot be the probe. Record it, so the deployment
				// names the identity, the cause and the remedy.
				if unverifiedUser == "" {
					unverifiedUser = e.Username
				}
				continue
			}
			topic, ok := concreteProbeTopic(r.TopicFilter, e.Username, true)
			if !ok {
				continue
			}
			return verificationProbe{
				username:     e.Username,
				password:     password,
				allowedTopic: topic,
				deniedTopic:  deniedTopicFor(rules, e.Username),
				kind:         probeKindPatternGrant,
				// The identity skipped above still has to reach the
				// operator: the probe on this identity does not prove the
				// policy of the skipped one.
				unverifiedUser:      unverifiedUser,
				unverifiedGrantUser: unverifiedGrantUser,
			}, true
		}
	}

	// 3. The managed service account.
	probe, ok := s.serviceVerificationProbe(entries, rules)
	if !ok {
		return verificationProbe{unverifiedUser: unverifiedUser, unverifiedGrantUser: unverifiedGrantUser}, false
	}
	probe.unverifiedUser = unverifiedUser
	probe.unverifiedGrantUser = unverifiedGrantUser
	return probe, true
}

// userScopedGrants reports the user-scoped grants of an identity: whether
// the identity has any grant at all and, separately, its first readwrite
// grant. Deny rules are grants in neither sense: a deny is not a grant.
func userScopedGrants(rules []acl.Rule, identity string) (bool, *acl.Rule) {
	var readwrite *acl.Rule
	for _, r := range rules {
		if r.EffectiveSelector() != acl.SelectorUser || r.Principal != identity {
			continue
		}
		if r.Permission == acl.PermissionDeny {
			continue
		}
		if r.Permission == acl.PermissionReadWrite && readwrite == nil {
			grant := r
			readwrite = &grant
		}
	}
	return readwrite != nil || hasNonDenyGrant(rules, identity), readwrite
}

// hasNonDenyGrant reports whether the identity owns at least one grant
// that is not a deny.
func hasNonDenyGrant(rules []acl.Rule, identity string) bool {
	for _, r := range rules {
		if r.EffectiveSelector() != acl.SelectorUser || r.Principal != identity {
			continue
		}
		if r.Permission != acl.PermissionDeny {
			return true
		}
	}
	return false
}

// serviceVerificationProbe builds the operational fallback probe: the
// managed service account and the healthcheck grant MCM always emits
// for it.
//
// It is an operational fallback, not a proof of the client policy: it
// shows that the broker serves the freshly rendered credentials and the
// service grant. The fallback is only used when the service account is
// configured with known credentials, is present in the rendered passwd and
// owns the generated readwrite healthcheck grant in the rendered ACL. Any
// other rule that grants the service account a topic is not the generated
// healthcheck grant and is never used as the fallback probe.
func (s *Service) serviceVerificationProbe(entries []mosquitto.PasswdEntry, rules []acl.Rule) (verificationProbe, bool) {
	username := s.mosquittoCfg.Username
	password := s.mosquittoCfg.Password
	if username == "" || password == "" {
		return verificationProbe{}, false
	}

	provisioned := false
	for _, e := range entries {
		if e.Username == username {
			provisioned = true
			break
		}
	}
	if !provisioned {
		return verificationProbe{}, false
	}

	for _, r := range rules {
		if r.EffectiveSelector() != acl.SelectorUser || r.Principal != username {
			continue
		}
		if r.Permission != acl.PermissionReadWrite {
			continue
		}
		if r.TopicFilter != serviceHealthcheckTopic {
			continue
		}
		topic, ok := concreteProbeTopic(r.TopicFilter, username, false)
		if !ok {
			continue
		}
		return verificationProbe{
			username:     username,
			password:     password,
			allowedTopic: topic,
			deniedTopic:  deniedTopicFor(rules, username),
			kind:         probeKindServiceGrant,
		}, true
	}
	return verificationProbe{}, false
}

// deniedTopicFor returns the topic filter the rendered ACL explicitly
// denies for the given identity, or "" when the ACL denies nothing that
// can be proven.
//
// The negative permission stage of the verifier authenticates as the probe
// identity and subscribes to this topic: the broker must refuse the
// subscription, which proves the rendered denial is in effect. A pattern
// deny applies to every client, so it is used when the identity has no
// deny rule of its own.
//
// A denial that a grant of the same identity also covers is skipped: the
// effective permission of that topic depends on the order the broker
// evaluates the rules in, so the verifier must not assert a denial the
// rendered policy does not express unambiguously.
//
// The value documents what the policy denies; it is the filter the operator
// wrote, not a concretized probe topic. The verifier derives the concrete
// topic it subscribes to from this filter.
func deniedTopicFor(rules []acl.Rule, identity string) string {
	for _, r := range rules {
		if r.EffectiveSelector() != acl.SelectorUser || r.Principal != identity {
			continue
		}
		if r.Permission != acl.PermissionDeny {
			continue
		}
		if !unambiguousDenial(rules, identity, r.TopicFilter) {
			continue
		}
		return r.TopicFilter
	}
	for _, r := range rules {
		if r.EffectiveSelector() != acl.SelectorPattern {
			continue
		}
		if r.Permission != acl.PermissionDeny {
			continue
		}
		if !unambiguousDenial(rules, identity, r.TopicFilter) {
			continue
		}
		return r.TopicFilter
	}
	return ""
}

// unambiguousDenial reports whether the deny filter denies a topic that no
// grant of the identity covers.
//
// The check uses the same concrete topic the verifier subscribes to, so
// the deploy and the verifier always talk about the same topic.
func unambiguousDenial(rules []acl.Rule, identity, denyFilter string) bool {
	topic, ok := diagnostics.ConcreteDeniedTopic(denyFilter)
	if !ok {
		return false
	}
	for _, r := range rules {
		switch r.EffectiveSelector() {
		case acl.SelectorUser:
			if r.Principal != identity {
				continue
			}
		case acl.SelectorPattern:
			// A pattern grant applies to every client.
		default:
			continue
		}
		if r.Permission == acl.PermissionDeny {
			continue
		}
		if acl.TopicMatchesFilter(r.TopicFilter, topic) {
			return false
		}
	}
	return true
}

// probeTopicSegment is the concrete topic level MCM uses when a grant is
// expressed as a wildcard filter and the verifier needs one concrete
// topic name to publish to and subscribe to.
const probeTopicSegment = "mcm-verify"

// concreteProbeTopic turns an ACL topic filter into one concrete topic
// name the verifier can use.
//
// Wildcard levels are replaced by probeTopicSegment, so the verifier
// never publishes to a filter. In a pattern rule %u expands to the
// probe identity, so a whole-level %u is replaced by that identity; a
// %c placeholder cannot be expanded (the verifier does not control the
// MQTT client id) and makes the rule unusable as a probe. In a user or
// anonymous rule %u and %c are literal characters and stay untouched.
func concreteProbeTopic(filter, identity string, patternRule bool) (string, bool) {
	if filter == "" {
		return "", false
	}
	levels := strings.Split(filter, "/")
	out := make([]string, 0, len(levels))
	for i, level := range levels {
		switch {
		case level == "#":
			if i != len(levels)-1 {
				return "", false
			}
			out = append(out, probeTopicSegment)
		case level == "+":
			out = append(out, probeTopicSegment)
		case patternRule && level == "%u":
			if !validProbeTopicLevel(identity) {
				return "", false
			}
			out = append(out, identity)
		case patternRule && (strings.Contains(level, "%u") || strings.Contains(level, "%c")):
			return "", false
		case strings.ContainsAny(level, "+#"):
			return "", false
		default:
			out = append(out, level)
		}
	}
	topic := strings.Join(out, "/")
	if topic == "" {
		return "", false
	}
	return topic, true
}

// validProbeTopicLevel reports whether the value can be used as one MQTT
// topic level: it must not be empty and must not contain the path
// separator, a wildcard character or a NUL byte.
func validProbeTopicLevel(level string) bool {
	if level == "" {
		return false
	}
	return !strings.ContainsAny(level, "/+#") && !strings.ContainsRune(level, 0)
}

// isServiceAccount reports whether the username is the managed broker
// service account (MCM_MOSQUITTO_USERNAME).
func (s *Service) isServiceAccount(username string) bool {
	return username != "" && username == s.mosquittoCfg.Username
}

// lookupCleartextPassword returns the cleartext password for the test
// user, if available in the in-memory store. When the store is not
// configured (e.g. in older test setups), returns false.
func (s *Service) lookupCleartextPassword(username string) (string, bool) {
	if s.passwordLookup == nil || username == "" {
		return "", false
	}
	return s.passwordLookup.CleartextPassword(username)
}

// rollbackRequest builds the apply request that restores the broker from
// the snapshot the deployment record carries.
//
// Every snapshot equals its body: the previous configuration is also what
// the files must hold when the rollback itself cannot finish, for example
// because the broker is down and does not reload. An empty snapshot would
// make the applier replace the files with empty ones.
func (s *Service) rollbackRequest(d *storage.Deployment, aclSnapshot, passwdSnapshot string) mosquitto.ApplyRequest {
	request := mosquitto.ApplyRequest{
		ACLBody:        aclSnapshot,
		ACLSnapshot:    aclSnapshot,
		PasswdBody:     passwdSnapshot,
		PasswdSnapshot: passwdSnapshot,
	}
	if snapshots, err := decodeListenerACLRendered(d.ListenerACLSnapshot); err == nil {
		paths := make([]string, 0, len(snapshots))
		for path := range snapshots {
			paths = append(paths, path)
		}
		sort.Strings(paths)
		for _, path := range paths {
			request.ListenerACLFiles = append(request.ListenerACLFiles,
				mosquitto.ACLFile{Path: path, Body: snapshots[path], Snapshot: snapshots[path]})
		}
	}
	return request
}

// rollbackAfterVerifyFailure rolls back from snapshot after verification
// exhausted retries and persists the appropriate status / audit event.
//
// The rollback restores every ACL file the apply touched: the broker-wide
// file, the per-listener files and the files the apply deleted.
func (s *Service) rollbackAfterVerifyFailure(ctx context.Context, actor string, d *storage.Deployment, aclSnapshot, passwdSnapshot, msg string, previousManaged []storage.ManagedACLFileRow) (storage.Deployment, error) {
	rollbackCtx, cancelRollback := context.WithTimeout(context.Background(), rollbackTimeout)
	defer cancelRollback()
	rollbackErr := s.applier.Apply(rollbackCtx, s.rollbackRequest(d, aclSnapshot, passwdSnapshot))
	if rollbackErr != nil {
		full := fmt.Sprintf("%s; rollback also failed: %s", msg, rollbackErr.Error())
		statusErr := s.updateDeploymentStatus(d.ID, "rollback_failed", full)
		s.emitAudit(ctx, actor, "deployment.rollback_failed", d.ID, "failure")
		deployment, getErr := s.getDeployment(d.ID)
		if statusErr != nil {
			return storage.Deployment{}, fmt.Errorf("verification rollback failed: %w; persist rollback_failed status: %v", rollbackErr, statusErr)
		}
		if getErr != nil {
			return storage.Deployment{}, fmt.Errorf("verification rollback failed: %w; get deployment: %v", rollbackErr, getErr)
		}
		return deployment, fmt.Errorf("verification rollback failed: %w", rollbackErr)
	}
	if err := s.restoreManagedACLFiles(ctx, previousManaged); err != nil {
		msg = fmt.Sprintf("%s; restore managed acl file registry: %s", msg, err.Error())
	}
	if err := s.updateDeploymentStatus(d.ID, "rolled_back", msg); err != nil {
		return storage.Deployment{}, fmt.Errorf("persist rolled_back status: %w", err)
	}
	s.emitAudit(ctx, actor, "deployment.rolled_back", d.ID, "failure")
	deployment, err := s.getDeployment(d.ID)
	if err != nil {
		return storage.Deployment{}, fmt.Errorf("get deployment after rollback: %w", err)
	}
	return deployment, nil
}

// rollbackAfterPersistenceFailure restores the broker after a lifecycle
// status could not be persisted. Verification has already run before this
// helper is called, so a bookkeeping failure cannot skip the operational
// safety path. A successful rollback leaves a known broker state but still
// reports the persistence failure; a failed rollback makes the full state
// indeterminate.
func (s *Service) rollbackAfterPersistenceFailure(ctx context.Context, actor string, d *storage.Deployment, aclSnapshot, passwdSnapshot string, persistenceErr error, previousManaged []storage.ManagedACLFileRow) (storage.Deployment, error) {
	deployment, rollbackErr := s.rollbackAfterVerifyFailure(ctx, actor, d, aclSnapshot, passwdSnapshot, persistenceErr.Error(), previousManaged)
	if rollbackErr != nil {
		return deployment, fmt.Errorf("%w: %w; rollback: %w", ErrDeploymentStateIndeterminate, persistenceErr, rollbackErr)
	}
	return deployment, fmt.Errorf("%w: %w", ErrDeploymentPersistence, persistenceErr)
}

// recordApplyFailure persists the appropriate status and audit event for
// an apply that did not reach the verification stage. Distinguishes
// between "failed but restored" (ErrApplyRestored — operator does not
// need to intervene) and "rollback also failed" (ErrRollbackFailed —
// broker is in an indeterminate state).
func (s *Service) recordApplyFailure(ctx context.Context, actor string, d *storage.Deployment, applyErr error) (storage.Deployment, error) {
	msg := applyErr.Error()
	if errors.Is(applyErr, mosquitto.ErrRollbackFailed) {
		statusErr := s.updateDeploymentStatus(d.ID, "rollback_failed", msg)
		s.emitAudit(ctx, actor, "deployment.rollback_failed", d.ID, "failure")
		if statusErr != nil {
			return storage.Deployment{}, fmt.Errorf("apply failed and rollback failed: %w; persist rollback_failed status: %v", applyErr, statusErr)
		}
		deployment, getErr := s.getDeployment(d.ID)
		if getErr != nil {
			return storage.Deployment{}, fmt.Errorf("apply failed and rollback failed: %w; get deployment: %v", applyErr, getErr)
		}
		return deployment, fmt.Errorf("apply failed and rollback failed: %w", applyErr)
	}
	statusErr := s.updateDeploymentStatus(d.ID, "failed", msg)
	s.emitAudit(ctx, actor, "deployment.failed", d.ID, "failure")
	if statusErr != nil {
		return storage.Deployment{}, fmt.Errorf("apply config: %w; persist failed status: %v", applyErr, statusErr)
	}
	deployment, getErr := s.getDeployment(d.ID)
	if getErr != nil {
		return storage.Deployment{}, fmt.Errorf("apply config: %w; get deployment: %v", applyErr, getErr)
	}
	return deployment, fmt.Errorf("apply config: %w", applyErr)
}

// List returns one page of deployment records whose status equals status
// (empty matches all), ordered newest first, plus the total number of matches.
// Returns ErrDeployDisabled when the deploy mode is not configured.
func (s *Service) List(ctx context.Context, status string, limit, offset int) ([]storage.Deployment, int, error) {
	if s.deployCfg.Mode == "" {
		return nil, 0, ErrDeployDisabled
	}
	return s.deployStore.ListDeploymentsPage(ctx, status, limit, offset)
}

// emitAudit records an audit event for a deployment outcome if auditFn is set.
func (s *Service) emitAudit(ctx context.Context, actor, action string, deploymentID int64, result string) {
	if s.auditFn == nil {
		return
	}
	metadata := []byte(fmt.Sprintf(`{"deployment_id":%d}`, deploymentID))
	s.auditFn(ctx, actor, action, "deployment", fmt.Sprintf("%d", deploymentID), result, metadata)
}

// RecoverInterruptedApply restores the broker's ACL/passwd files when the
// previous MCM process died in the middle of an apply (issue #292, S19).
// It runs once at startup, before the server accepts deploy requests:
// recovery always RESTORES the pre-apply content and never resumes the
// interrupted apply. The outcome is logged and audited. A restore whose
// follow-up broker reload failed keeps a "failure" audit result so the
// operator can reload the broker; a restore that itself failed keeps the
// recovery journal for the next start and is reported loudly.
func (s *Service) RecoverInterruptedApply() {
	recoverer, ok := s.applier.(mosquitto.InterruptedApplyRecoverer)
	if !ok {
		return
	}
	recovered, err := recoverer.RecoverInterruptedApply()
	if !recovered && err == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), persistenceTimeout)
	defer cancel()
	metadata := []byte(`{"source":"startup_recovery"}`)
	switch {
	case err == nil:
		slog.Warn("deploy: restored an apply interrupted by a previous process from the recovery journal")
		if s.auditFn != nil {
			s.auditFn(ctx, "system", "deployment.recovered", "deployment", "", "success", metadata)
		}
	case recovered:
		// Files restored, but the follow-up broker reload failed: the
		// broker may still serve the pre-restore content.
		slog.Error("deploy: interrupted apply restored but broker re-signal failed", "error", err)
		if s.auditFn != nil {
			s.auditFn(ctx, "system", "deployment.recovered", "deployment", "", "failure", metadata)
		}
	default:
		slog.Error("deploy: recovery of an interrupted apply failed; journal kept for the next start", "error", err)
		if s.auditFn != nil {
			s.auditFn(ctx, "system", "deployment.recovery_failed", "deployment", "", "failure", metadata)
		}
	}
}

func (s *Service) updateDeploymentStatus(id int64, status, message string) error {
	ctx, cancel := context.WithTimeout(context.Background(), persistenceTimeout)
	defer cancel()
	return s.deployStore.UpdateDeploymentStatus(ctx, id, status, message)
}

func (s *Service) consumePreviewRevision(id string, appliedAt time.Time) error {
	ctx, cancel := context.WithTimeout(context.Background(), persistenceTimeout)
	defer cancel()
	if err := s.revisionStore.ConsumePreviewRevision(ctx, id, appliedAt); err != nil {
		if errors.Is(err, storage.ErrPreviewRevisionConsumed) {
			return ErrRevisionConsumed
		}
		return err
	}
	return nil
}

func (s *Service) getDeployment(id int64) (storage.Deployment, error) {
	ctx, cancel := context.WithTimeout(context.Background(), persistenceTimeout)
	defer cancel()
	return s.deployStore.GetDeployment(ctx, id)
}

// ---------------------------------------------------------------------------
// Broker-config path — issue #298
// ---------------------------------------------------------------------------

// The broker-config flow re-uses the deployment lifecycle strings of the
// passwd/ACL flow (saved, applying, failed, pending_activation,
// active_verified) so a single API consumer can render both surfaces
// identically. The distinguishing axis is Deployment.Kind, not Status.
//
// The root file is never given permissions it did not already have: the
// activation writes it with the mode it had on disk, and a rollback
// restores those bytes with those same permissions.

// PreviewBrokerConfig parses the configured mosquitto.conf, walks its
// include_dir tree, validates against the catalog, and stores an
// immutable preview revision. The caller (HTTP handler) returns the
// PreviewResult to the operator; apply binds the returned RevisionID
// back through ApplyBrokerConfig.
func (s *Service) PreviewBrokerConfig(ctx context.Context, actor string) (PreviewResult, error) {
	return s.previewBrokerConfig(ctx, actor, nil)
}

func (s *Service) previewBrokerConfig(ctx context.Context, actor string, draft *BrokerConfigDraft) (PreviewResult, error) {
	if s.confPath == "" || s.confCatalog == nil {
		return PreviewResult{}, ErrBrokerConfigDisabled
	}
	if s.brokerCfgStore == nil {
		return PreviewResult{}, fmt.Errorf("broker-config store is not configured")
	}

	var (
		preview PreviewResult
		err     error
	)
	if s.mutationCoordinator != nil {
		s.mutationCoordinator.LockMutations()
		preview, err = s.previewBrokerConfigLocked(ctx, actor, draft)
		s.mutationCoordinator.UnlockMutations()
	} else {
		preview, err = s.previewBrokerConfigLocked(ctx, actor, draft)
	}
	if err != nil {
		return PreviewResult{}, err
	}
	if s.auditFn != nil {
		s.auditFn(ctx, actor, "deployment.preview", "broker_config", "", "success", nil)
	}
	return preview, nil
}

// ApplyBrokerConfig applies the immutable preview revision and signals
// the broker to reload (or refuses if a restart is required and force
// is false). When force is true and a restart-required directive
// changed, the applier uses the operator-configured ReloadCommand —
// which is the production deployment pattern (systemctl / k8s rollout).
//
// RequiresRestart is the only kind of failure surfaced to the handler as
// 409 Conflict; all other failures fall through to the existing
// snapshot/rollback machinery (issue #292). adopt==true records an
// adoption for the same revision base path so the apply can land even
// when no separate /adopt call was issued.
func (s *Service) ApplyBrokerConfig(ctx context.Context, actor, revisionID string, force, adopt bool) (storage.Deployment, error) {
	if s.confPath == "" || s.confCatalog == nil {
		return storage.Deployment{}, ErrBrokerConfigDisabled
	}
	if s.brokerCfgStore == nil {
		return storage.Deployment{}, fmt.Errorf("broker-config store is not configured")
	}
	if revisionID == "" {
		return storage.Deployment{}, ErrRevisionMissing
	}
	return s.applyBrokerConfigRevision(ctx, actor, revisionID, force, adopt, "broker_config")
}

// applyBrokerConfigRevision writes a reviewed revision to the managed
// configuration file and signals the broker.
//
// kind names the surface the revision belongs to ("broker_config" or
// "bridges"); it is recorded on the deployment so the operator can tell
// which change was activated.
func (s *Service) applyBrokerConfigRevision(ctx context.Context, actor, revisionID string, force, adopt bool, kind string) (storage.Deployment, error) {
	if !s.mu.TryLock() {
		return storage.Deployment{}, ErrDeployInProgress
	}
	defer s.mu.Unlock()

	if s.mutationCoordinator != nil {
		s.mutationCoordinator.LockMutations()
		defer s.mutationCoordinator.UnlockMutations()
	}

	rev, err := s.brokerCfgStore.GetBrokerConfigRevision(ctx, revisionID)
	if errors.Is(err, storage.ErrBrokerConfigRevisionNotFound) {
		return storage.Deployment{}, fmt.Errorf("%w: %s", ErrRevisionMissing, revisionID)
	}
	if err != nil {
		return storage.Deployment{}, fmt.Errorf("get broker-config revision: %w", err)
	}
	// Issue #305: a root-configuration revision must belong to this path
	// and must still hash to the body it was created from. The settings,
	// bridge and plugin revisions store a fragment, so the check applies to
	// the root configuration only.
	if kind == "broker_config" && (rev.BasePath != s.confPath || contentHash(rev.ConfRendered) != rev.RenderedConfHash) {
		return storage.Deployment{}, ErrRevisionMismatch
	}
	if !rev.AppliedAt.IsZero() {
		return storage.Deployment{}, ErrRevisionConsumed
	}
	if time.Now().UTC().After(rev.CreatedAt.Add(previewRevisionTTL)) {
		return storage.Deployment{}, ErrRevisionExpired
	}

	currentBody, err := os.ReadFile(s.confPath)
	if err != nil {
		return storage.Deployment{}, fmt.Errorf("snapshot broker config: %w", err)
	}
	if contentHash(string(currentBody)) != rev.BaseConfHash {
		return storage.Deployment{}, ErrRevisionMismatch
	}

	// Re-classify reload against the rendered body so we cannot apply
	// a restart-required diff without force=true. A revision that
	// knows its change set (the settings editor, issue #302) is
	// classified from the directives it actually touched: an
	// untouched restart-required directive must not block it.
	parsed, err := conf.ParseString(rev.ConfRendered, s.confPath)
	if err != nil {
		return storage.Deployment{}, fmt.Errorf("re-parse rendered conf: %w", err)
	}
	// Issue #305: the include tree must still match the snapshot the
	// preview was taken against, the body must not carry inline
	// credentials that the editor and the diffs would expose, and the
	// catalog must not report a value the broker cannot accept.
	validationFile := parsed
	if strings.TrimSpace(rev.IncludeSnapshot) != "" {
		resolved, err := s.resolveBrokerConfigIncludes(parsed, rev.IncludeSnapshot)
		if err != nil {
			return storage.Deployment{}, err
		}
		validationFile = resolved
	}
	if kind == "broker_config" {
		// A revision with a change set comes from a form (the settings, for
		// example), not from the text editor: it only carries over the
		// credentials already in the file, and its preview hides them.
		if rev.ChangedDirectives == nil && hasInlineCredentials(parsed) {
			return storage.Deployment{}, ErrSensitiveBrokerConfig
		}
		if cat, ok := s.confCatalog.(*catalog.Catalog); ok {
			for _, issue := range conf.Validate(validationFile, cat) {
				if issue.Kind == "type" || issue.Kind == "dependency" {
					return storage.Deployment{}, ErrInvalidBrokerConfig
				}
			}
		}
	}
	reloadKind, requiresRestart := classifyReload(parsed, s.confCatalog)
	if rev.ChangedDirectives != nil {
		changed := changedDirectiveNames(*rev.ChangedDirectives)
		reloadKind, requiresRestart = classifyChangedDirectives(changed, s.confCatalog)
	} else if kind == "broker_config" {
		// A root-configuration revision without a change set is classified
		// from the difference between the file the preview was taken
		// against and the reviewed body: an untouched restart-required
		// directive must not turn a reload-only edit into a restart.
		reloadKind, requiresRestart = s.brokerConfigImpact(string(currentBody), rev.ConfRendered)
	}
	if requiresRestart && !force {
		return storage.Deployment{}, fmt.Errorf("%w: directives %s", ErrRequiresRestart, restartDirectiveNames(parsed, s.confCatalog))
	}
	if kind == "broker_config" {
		// `force` authorizes applying a change that needs a restart, not
		// pretending a reload is a restart. An adapter that cannot restart
		// leaves the broker on the previous configuration, so the change
		// is refused before anything is written.
		if requiresRestart && !s.canRestartBroker() {
			return storage.Deployment{}, fmt.Errorf("%w: directives %s", ErrBrokerRestartUnavailable, restartDirectiveNames(parsed, s.confCatalog))
		}
		// Preflight: a change whose activation could never be observed
		// would leave the operator with no way to trust it. Refuse it
		// before the file is written.
		if available, reason := s.verificationAvailable(ctx); !available {
			return storage.Deployment{}, fmt.Errorf("%w: %s", ErrBrokerVerificationFailed, reason)
		}
	}

	// Adoption: adopt-in-this-call records a fresh row that the next
	// preview compares against; /adopt handler records it up front.
	if adopt {
		if _, err := s.brokerCfgStore.InsertBrokerConfigAdoption(ctx, s.confPath, actor); err != nil {
			return storage.Deployment{}, fmt.Errorf("record broker-config adoption: %w", err)
		}
	} else {
		// Refuse to apply unless a recent adoption exists for the
		// same base path. The check is intentionally tolerant: any
		// adoption newer than the revision's creation timestamp is
		// accepted.
		adoption, err := s.brokerCfgStore.LatestBrokerConfigAdoption(ctx, s.confPath)
		if err != nil {
			return storage.Deployment{}, fmt.Errorf("lookup broker-config adoption: %w", err)
		}
		if adoption.ID == 0 || adoption.AdoptedAt.Before(rev.CreatedAt) {
			return storage.Deployment{}, ErrAdoptionRequired
		}
	}

	// Persist the deployment row first; lifecycle starts at "saved".
	dep := &storage.Deployment{
		RevisionID:   revisionID,
		Actor:        actor,
		Status:       "saved",
		Kind:         kind,
		ReloadKind:   reloadKind,
		ConfRendered: rev.ConfRendered,
		BaseConfHash: rev.BaseConfHash,
	}
	if err := s.deployStore.InsertDeployment(ctx, dep); err != nil {
		return storage.Deployment{}, fmt.Errorf("insert broker-config deployment: %w", err)
	}
	s.emitAudit(ctx, actor, "deployment.saved", dep.ID, "success")

	if err := s.updateDeploymentStatus(dep.ID, "applying", ""); err != nil {
		return storage.Deployment{}, fmt.Errorf("update broker-config deployment status: %w", err)
	}
	s.emitAudit(ctx, actor, "deployment.applying", dep.ID, "success")

	if err := s.consumeBrokerConfigRevision(revisionID, time.Now().UTC()); err != nil {
		_ = s.updateDeploymentStatus(dep.ID, "failed", fmt.Sprintf("consume broker-config revision: %s", err))
		return storage.Deployment{}, fmt.Errorf("consume broker-config revision: %w", err)
	}

	return s.activateBrokerConfig(ctx, actor, dep, string(currentBody), rev.ConfRendered, kind, requiresRestart)
}

// kindNeedsRestart reports whether a deployment of this kind always
// needs a restart of the broker.
//
// Mosquitto reads a bridge and a plugin at start-up, so neither becomes
// active with a reload.
func kindNeedsRestart(kind string) bool {
	switch kind {
	case "bridges", "plugins", "dynsec":
		return true
	}
	return false
}

// restartBroker restarts the broker so that an applied change becomes
// active.
//
// It reports whether the broker was restarted. A deployment that cannot
// restart the broker is not an error: the change is written and reported
// as pending activation, because the operator may bounce the broker
// themselves.
func (s *Service) restartBroker(ctx context.Context) (bool, error) {
	restarter, ok := s.applier.(mosquitto.BrokerRestarter)
	if !ok {
		return false, nil
	}
	err := restarter.RestartBroker(ctx)
	if errors.Is(err, mosquitto.ErrRestartNotSupported) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// canRestartBroker reports whether the configured adapter can really
// restart the broker. A type assertion is not enough: the file applier
// implements the interface but refuses without a reload command, and the
// docker applier needs a container name. A change that needs a restart is
// refused when this is false, because writing the file and reloading would
// leave the broker serving the previous configuration.
func (s *Service) canRestartBroker() bool {
	restarter, ok := s.applier.(mosquitto.BrokerRestarter)
	if !ok {
		return false
	}
	return restarter.CanRestart()
}

// waitForBroker waits until the broker accepts connections again.
//
// A restart returns before the broker listens, so a change that needs the
// broker right after the restart — the adoption of the dynamic security
// plugin, which opens the control channel of the plugin that the restart
// just loaded — has to wait for it.
func (s *Service) waitForBroker(ctx context.Context) error {
	host := strings.TrimSpace(s.mosquittoCfg.Host)
	if host == "" {
		return fmt.Errorf("the address of the broker is not configured")
	}
	port := s.mosquittoCfg.Port
	if port <= 0 {
		port = 1883
	}
	address := net.JoinHostPort(host, strconv.Itoa(port))

	var tlsConfig *tls.Config
	if s.mosquittoCfg.TLS.Enabled {
		built, err := tlsutil.BuildMosquittoTLSConfig(s.mosquittoCfg)
		if err != nil {
			return fmt.Errorf("build broker TLS config: %w", err)
		}
		tlsConfig = built
	}

	const timeout = 30 * time.Second
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		dialer := &net.Dialer{Timeout: time.Second}
		var (
			conn net.Conn
			err  error
		)
		if tlsConfig != nil {
			conn, err = tls.DialWithDialer(dialer, "tcp", address, tlsConfig)
		} else {
			conn, err = dialer.DialContext(ctx, "tcp", address)
		}
		if err == nil {
			_ = conn.Close()
			return nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return fmt.Errorf("the broker at %s did not accept connections again within %s: %w", address, timeout, lastErr)
}

// restartDirectiveNames lists the restart-required directives that
// appear in the parsed conf. Used for the 409 error body so the
// operator can see exactly which directives triggered the refusal.
func restartDirectiveNames(f *conf.File, cat ConfCatalog) string {
	var names []string
	for _, it := range f.Items {
		if it.Kind != conf.ItemDirective && it.Kind != conf.ItemBlockOpen {
			continue
		}
		spec, ok := cat.Lookup(it.Key)
		if !ok {
			continue
		}
		if spec.ReloadKind == "restart" {
			names = append(names, it.Key)
		}
	}
	return strings.Join(names, ",")
}

// consumeBrokerConfigRevision marks the broker-config preview as
// consumed and surfaces the storage sentinel under the deploy sentinel.
func (s *Service) consumeBrokerConfigRevision(id string, appliedAt time.Time) error {
	ctx, cancel := context.WithTimeout(context.Background(), persistenceTimeout)
	defer cancel()
	if err := s.brokerCfgStore.ConsumeBrokerConfigRevision(ctx, id, appliedAt); err != nil {
		if errors.Is(err, storage.ErrBrokerConfigRevisionConsumed) {
			return ErrRevisionConsumed
		}
		return err
	}
	return nil
}

// AdoptBrokerConfig records an explicit operator adoption of the
// imported conf path so a subsequent apply can proceed without the
// `adopt=true` flag. It returns the resulting adoption row.
func (s *Service) AdoptBrokerConfig(ctx context.Context, actor string) (storage.BrokerConfigAdoption, error) {
	if s.confPath == "" {
		return storage.BrokerConfigAdoption{}, ErrBrokerConfigDisabled
	}
	if s.brokerCfgStore == nil {
		return storage.BrokerConfigAdoption{}, fmt.Errorf("broker-config store is not configured")
	}
	if s.mutationCoordinator != nil {
		s.mutationCoordinator.LockMutations()
		defer s.mutationCoordinator.UnlockMutations()
	}
	a, err := s.brokerCfgStore.InsertBrokerConfigAdoption(ctx, s.confPath, actor)
	if err != nil {
		return storage.BrokerConfigAdoption{}, fmt.Errorf("record broker-config adoption: %w", err)
	}
	if s.auditFn != nil {
		s.auditFn(ctx, actor, "deployment.adopt", "broker_config", s.confPath, "success", nil)
	}
	return a, nil
}

// GetBrokerConfig returns the current on-disk conf + parsed view
// without touching the include tree or the catalog. Used by the GET
// /api/v1/broker/config endpoint.
func (s *Service) GetBrokerConfig(ctx context.Context) (GetBrokerConfigResult, error) {
	if s.confPath == "" || s.confCatalog == nil || s.brokerCfgStore == nil {
		return GetBrokerConfigResult{}, ErrBrokerConfigDisabled
	}
	body, err := os.ReadFile(s.confPath)
	if err != nil {
		return GetBrokerConfigResult{}, fmt.Errorf("read broker config: %w", err)
	}
	parsed, err := conf.Parse(strings.NewReader(string(body)), s.confPath)
	if err != nil {
		return GetBrokerConfigResult{}, fmt.Errorf("parse broker config: %w", err)
	}
	if hasInlineCredentials(parsed) {
		return GetBrokerConfigResult{}, ErrSensitiveBrokerConfig
	}
	result := GetBrokerConfigResult{
		Path: s.confPath, Body: string(body), Hash: contentHash(string(body)), Parsed: parsed,
	}
	if err := s.brokerConfigState(ctx, &result); err != nil {
		return GetBrokerConfigResult{}, err
	}
	return result, nil
}

// GetBrokerConfigResult is the GET /api/v1/broker/config payload. The
// Parsed field is intentionally not serialised — the API returns Body
// and a derived summary, not the raw AST.
type GetBrokerConfigResult struct {
	Path            string                  `json:"path"`
	Body            string                  `json:"body"`
	Hash            string                  `json:"hash"`
	Parsed          *conf.File              `json:"-"`
	BrokerVersion   string                  `json:"broker_version"`
	CatalogVersion  string                  `json:"catalog_version"`
	Capabilities    map[string]bool         `json:"capabilities"`
	IncludeSnapshot conf.IncludeSnapshot    `json:"include_snapshot"`
	LastVerified    *BrokerConfigActivation `json:"last_verified"`
	ExternalDrift   bool                    `json:"external_drift"`
}
