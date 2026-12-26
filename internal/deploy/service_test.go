package deploy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fgjcarlos/mcm/internal/acl"
	"github.com/fgjcarlos/mcm/internal/config"
	"github.com/fgjcarlos/mcm/internal/diagnostics"
	"github.com/fgjcarlos/mcm/internal/mosquitto"
	"github.com/fgjcarlos/mcm/internal/storage"
)

// --- Fakes ---

// fakePasswordLookup answers CleartextPassword calls from an in-memory
// map populated by tests.
type fakePasswordLookup struct {
	mu   sync.Mutex
	pwds map[string]string
}

func newFakePasswordLookup() *fakePasswordLookup {
	return &fakePasswordLookup{pwds: make(map[string]string)}
}

func (f *fakePasswordLookup) remember(username, password string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pwds[username] = password
}

func (f *fakePasswordLookup) CleartextPassword(username string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pw, ok := f.pwds[username]
	return pw, ok
}

// fakeApplier records calls to Apply and can be configured to fail.
type fakeApplier struct {
	mu       sync.Mutex
	calls    []applyCall
	restarts int
	failOnce bool // fail the first Apply call
	failAll  bool // fail all Apply calls
}

type cancelingApplier struct {
	cancel context.CancelFunc
}

func (a *cancelingApplier) Apply(_ context.Context, _ mosquitto.ApplyRequest) error {
	a.cancel()
	return nil
}

func (a *cancelingApplier) ReloadBrokerOnly() error { return nil }

type applyCall struct {
	aclBody        string
	passwdBody     string
	aclSnapshot    string
	passwdSnapshot string
	aclFiles       []mosquitto.ACLFile
	removedFiles   []mosquitto.ACLFile
}

func (f *fakeApplier) Apply(_ context.Context, req mosquitto.ApplyRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, applyCall{
		aclBody:        req.ACLBody,
		passwdBody:     req.PasswdBody,
		aclSnapshot:    req.ACLSnapshot,
		passwdSnapshot: req.PasswdSnapshot,
		aclFiles:       req.ListenerACLFiles,
		removedFiles:   req.RemovedACLFiles,
	})
	if f.failAll {
		return errors.New("applier: write failed")
	}
	if f.failOnce && len(f.calls) == 1 {
		return errors.New("applier: write failed")
	}
	return nil
}

func (f *fakeApplier) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeApplier) callAt(i int) applyCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[i]
}

func (f *fakeApplier) ReloadBrokerOnly() error { return nil }

// RestartBroker records the restart. A bridge is only read by Mosquitto at
// start-up, so the bridge apply needs it.
func (f *fakeApplier) RestartBroker(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restarts++
	return nil
}

// CanRestart reports that this fake can bounce the broker.
func (f *fakeApplier) CanRestart() bool { return true }

// restartCount returns how often the broker was restarted.
func (f *fakeApplier) restartCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.restarts
}

// fakeDeploymentStore is an in-memory DeploymentStore.
type fakeDeploymentStore struct {
	mu          sync.Mutex
	deployments map[int64]*storage.Deployment
	nextID      int64
	// dynsecPlans holds the immutable plans of the dynamic security
	// changes (issue #304).
	dynsecPlans map[string]storage.DynSecPlan
}

type persistenceRecordingDeploymentStore struct {
	*fakeDeploymentStore
	failStatus string
	failGet    bool
	mu         sync.Mutex
	ctxErrs    []error
}

func (f *persistenceRecordingDeploymentStore) UpdateDeploymentStatus(ctx context.Context, id int64, status, message string) error {
	f.mu.Lock()
	f.ctxErrs = append(f.ctxErrs, ctx.Err())
	f.mu.Unlock()
	if status == f.failStatus {
		return errors.New("deployment status persistence failed")
	}
	return f.fakeDeploymentStore.UpdateDeploymentStatus(ctx, id, status, message)
}

func (f *persistenceRecordingDeploymentStore) GetDeployment(ctx context.Context, id int64) (storage.Deployment, error) {
	f.mu.Lock()
	f.ctxErrs = append(f.ctxErrs, ctx.Err())
	f.mu.Unlock()
	if f.failGet {
		return storage.Deployment{}, errors.New("deployment retrieval failed")
	}
	return f.fakeDeploymentStore.GetDeployment(ctx, id)
}

func (f *persistenceRecordingDeploymentStore) contextErrors() []error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]error(nil), f.ctxErrs...)
}

func newFakeDeploymentStore() *fakeDeploymentStore {
	return &fakeDeploymentStore{
		deployments: make(map[int64]*storage.Deployment),
		nextID:      1,
		dynsecPlans: make(map[string]storage.DynSecPlan),
	}
}

// InsertDynSecPlan persists a plan of the dynamic security surface.
func (f *fakeDeploymentStore) InsertDynSecPlan(_ context.Context, plan *storage.DynSecPlan) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if plan.CreatedAt.IsZero() {
		plan.CreatedAt = time.Now().UTC()
	}
	f.dynsecPlans[plan.ID] = *plan
	return nil
}

// GetDynSecPlan returns a plan of the dynamic security surface.
func (f *fakeDeploymentStore) GetDynSecPlan(_ context.Context, id string) (storage.DynSecPlan, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	plan, ok := f.dynsecPlans[id]
	if !ok {
		return storage.DynSecPlan{}, storage.ErrDynSecPlanNotFound
	}
	return plan, nil
}

// ConsumeDynSecPlan marks a plan of the dynamic security surface as
// applied exactly once.
func (f *fakeDeploymentStore) ConsumeDynSecPlan(_ context.Context, id string, appliedAt time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	plan, ok := f.dynsecPlans[id]
	if !ok {
		return storage.ErrDynSecPlanNotFound
	}
	if !plan.AppliedAt.IsZero() {
		return storage.ErrDynSecPlanConsumed
	}
	plan.AppliedAt = appliedAt
	f.dynsecPlans[id] = plan
	return nil
}

func (f *fakeDeploymentStore) InsertDeployment(_ context.Context, d *storage.Deployment) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now().UTC()
	d.ID = f.nextID
	f.nextID++
	d.CreatedAt = now
	d.UpdatedAt = now
	clone := *d
	f.deployments[d.ID] = &clone
	return nil
}

func (f *fakeDeploymentStore) GetDeployment(_ context.Context, id int64) (storage.Deployment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.deployments[id]
	if !ok {
		return storage.Deployment{}, storage.ErrDeploymentNotFound
	}
	return *d, nil
}

func (f *fakeDeploymentStore) UpdateDeploymentStatus(_ context.Context, id int64, status, message string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.deployments[id]
	if !ok {
		return storage.ErrDeploymentNotFound
	}
	d.Status = status
	d.Message = message
	d.UpdatedAt = time.Now().UTC()
	return nil
}

func (f *fakeDeploymentStore) ListDeployments(_ context.Context, limit, offset int) ([]storage.Deployment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	result := make([]storage.Deployment, 0, len(f.deployments))
	for _, d := range f.deployments {
		result = append(result, *d)
	}
	return result, nil
}

// ListDeploymentsPage filters by exact status (empty matches all), orders
// newest first with id as the tie-breaker and returns the page plus the
// total number of matches.
func (f *fakeDeploymentStore) ListDeploymentsPage(_ context.Context, status string, limit, offset int) ([]storage.Deployment, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	matches := make([]storage.Deployment, 0, len(f.deployments))
	for _, d := range f.deployments {
		if status == "" || d.Status == status {
			matches = append(matches, *d)
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if !matches[i].CreatedAt.Equal(matches[j].CreatedAt) {
			return matches[i].CreatedAt.After(matches[j].CreatedAt)
		}
		return matches[i].ID > matches[j].ID
	})
	total := len(matches)
	start := min(offset, total)
	end := min(start+limit, total)
	return matches[start:end], total, nil
}

func (f *fakeDeploymentStore) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.deployments)
}

// fakeACLStore is an in-memory acl.Store.
type fakeACLStore struct {
	rules []acl.Rule
}

func (f *fakeACLStore) ListRules(_ context.Context) ([]acl.Rule, error) {
	return f.rules, nil
}

func (f *fakeACLStore) ListRulesPaged(_ context.Context, _, _, _ string, _, _ int) ([]acl.Rule, int, error) {
	return f.rules, len(f.rules), nil
}

func (f *fakeACLStore) CreateRule(_ context.Context, rule acl.Rule) (acl.Rule, error) {
	return rule, nil
}

func (f *fakeACLStore) UpdateRule(_ context.Context, id string, rule acl.Rule, _ *string) (acl.Rule, error) {
	return rule, nil
}

func (f *fakeACLStore) DeleteRule(_ context.Context, id string, _ *string) error {
	return nil
}

// fakeMQTTUserLister is a minimal MQTTUserLister.
type fakeMQTTUserLister struct {
	users       []storage.MQTTUser
	orphanRules []storage.ACLRuleRow
	orphanErr   error
}

func (f *fakeMQTTUserLister) ListMQTTUsers(_ context.Context) ([]storage.MQTTUser, error) {
	return f.users, nil
}

func (f *fakeMQTTUserLister) FindOrphanRules(_ context.Context) ([]storage.ACLRuleRow, error) {
	return f.orphanRules, f.orphanErr
}

type coordinatedMQTTUserLister struct {
	*fakeMQTTUserLister
	mu          sync.Mutex
	listStarted chan struct{}
	releaseList chan struct{}
}

func (f *coordinatedMQTTUserLister) ListMQTTUsers(ctx context.Context) ([]storage.MQTTUser, error) {
	if f.listStarted != nil {
		close(f.listStarted)
		<-f.releaseList
	}
	return f.fakeMQTTUserLister.ListMQTTUsers(ctx)
}

func (f *coordinatedMQTTUserLister) LockMutations() {
	f.mu.Lock()
}

func (f *coordinatedMQTTUserLister) UnlockMutations() {
	f.mu.Unlock()
}

// --- Helpers ---

// enabledDeployCfg returns a DeployConfig with deploy enabled pointing at temp files.
func enabledDeployCfg(t *testing.T) (config.DeployConfig, string, string) {
	t.Helper()
	dir := t.TempDir()
	aclPath := filepath.Join(dir, "acl")
	passwdPath := filepath.Join(dir, "passwd")
	return config.DeployConfig{
		Mode:               "file",
		ACLPath:            aclPath,
		PasswdPath:         passwdPath,
		HealthcheckTimeout: 5 * time.Second,
	}, aclPath, passwdPath
}

// okVerifier is the ActiveVerifier that always returns OK=true.
func okVerifier(_ context.Context, _ diagnostics.VerifyActiveOptions) diagnostics.VerifyActiveResult {
	return diagnostics.VerifyActiveResult{
		OK:              true,
		Stage:           "ok",
		Message:         "positive: OK; negative: rejected",
		PositiveMessage: "positive: round-trip OK",
		NegativeMessage: "negative: rejected (0x80)",
	}
}

// failVerifier is the ActiveVerifier that always returns OK=false.
func failVerifier(_ context.Context, _ diagnostics.VerifyActiveOptions) diagnostics.VerifyActiveResult {
	return diagnostics.VerifyActiveResult{
		OK:              false,
		Stage:           "positive",
		Message:         "positive: subscribe failed",
		PositiveMessage: "positive: subscribe failed",
	}
}

// flakyVerifier returns OK=false on the first failUntil calls and OK=true
// afterwards. Used to exercise the bounded-retry path.
type flakyVerifier struct {
	mu        sync.Mutex
	failUntil int
	calls     int
}

func (f *flakyVerifier) VerifyActive(_ context.Context, _ diagnostics.VerifyActiveOptions) diagnostics.VerifyActiveResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.calls <= f.failUntil {
		return failVerifier(context.Background(), diagnostics.VerifyActiveOptions{})
	}
	return okVerifier(context.Background(), diagnostics.VerifyActiveOptions{})
}

func (f *flakyVerifier) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func noAudit(_ context.Context, _, _, _, _, _ string, _ []byte) {}

func newTestService(
	applier mosquitto.Applier,
	aclStore acl.Store,
	mqttStore MQTTUserLister,
	deployStore DeploymentStore,
	verifier ActiveVerifier,
	passwordLookup CleartextPasswordLookup,
	deployCfg config.DeployConfig,
) *Service {
	svc := NewService(applier, aclStore, mqttStore, deployStore, verifier, passwordLookup,
		config.MosquittoConfig{Host: "localhost", Port: 1883},
		deployCfg,
		noAudit,
	)
	return svc
}

// writeFile writes content to a file path (used to set up on-disk state in tests).
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("writeFile %q: %v", path, err)
	}
}

func applyPreview(t *testing.T, svc *Service, ctx context.Context, actor string) (storage.Deployment, error) {
	t.Helper()
	preview, err := svc.Preview(context.Background(), actor)
	if err != nil {
		return storage.Deployment{}, err
	}
	return svc.Apply(ctx, actor, preview.RevisionID)
}

// --- Tests ---

func TestPreview_Disabled(t *testing.T) {
	t.Parallel()
	store := newFakeDeploymentStore()
	svc := newTestService(
		&fakeApplier{},
		&fakeACLStore{},
		&fakeMQTTUserLister{},
		store,
		diagnostics.VerifierFunc(okVerifier),
		&fakePasswordLookup{},
		config.DeployConfig{Mode: ""}, // disabled
	)

	_, err := svc.Preview(context.Background(), "operator")
	if !errors.Is(err, ErrDeployDisabled) {
		t.Errorf("error = %v, want ErrDeployDisabled", err)
	}
	if store.count() != 0 {
		t.Error("Preview (disabled) must not create deployment records")
	}
}

func TestPreview_NoChanges(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)

	aclStore := &fakeACLStore{rules: []acl.Rule{}}
	mqttStore := &fakeMQTTUserLister{users: []storage.MQTTUser{}}

	// On-disk files match rendered output (both empty).
	writeFile(t, aclPath, "")
	writeFile(t, passwdPath, "")

	svc := newTestService(&fakeApplier{}, aclStore, mqttStore, newFakeDeploymentStore(), diagnostics.VerifierFunc(okVerifier), &fakePasswordLookup{}, deployCfg)

	result, err := svc.Preview(context.Background(), "operator")
	if err != nil {
		t.Fatalf("Preview returned error: %v", err)
	}
	if result.HasChanges {
		t.Error("want HasChanges = false, got true")
	}
	if result.ACLDiff != "" {
		t.Errorf("want empty ACLDiff, got %q", result.ACLDiff)
	}
	if result.PasswdDiff != "" {
		t.Errorf("want empty PasswdDiff, got %q", result.PasswdDiff)
	}
}

func TestPreview_HappyPath(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)

	// Store has a rule; on-disk file is empty (stale).
	aclStore := &fakeACLStore{rules: []acl.Rule{
		{ID: "1", Principal: "alice", TopicFilter: "sensors/#", Permission: "read"},
	}}
	mqttStore := &fakeMQTTUserLister{}

	writeFile(t, aclPath, "")
	writeFile(t, passwdPath, "")

	svc := newTestService(&fakeApplier{}, aclStore, mqttStore, newFakeDeploymentStore(), diagnostics.VerifierFunc(okVerifier), &fakePasswordLookup{}, deployCfg)

	result, err := svc.Preview(context.Background(), "operator")
	if err != nil {
		t.Fatalf("Preview returned error: %v", err)
	}
	if !result.HasChanges {
		t.Error("want HasChanges = true, got false")
	}
	if result.ACLDiff == "" {
		t.Error("want non-empty ACLDiff")
	}
}

func TestRenderRejectsMalformedImportedPasswdWithoutEchoingHash(t *testing.T) {
	t.Parallel()
	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "")
	writeFile(t, passwdPath, "not-a-passwd-line-with-secret-material")
	svc := newTestService(&fakeApplier{}, &fakeACLStore{}, &fakeMQTTUserLister{}, newFakeDeploymentStore(), diagnostics.VerifierFunc(okVerifier), &fakePasswordLookup{}, deployCfg)
	_, _, _, err := svc.render(context.Background())
	if err == nil || !strings.Contains(err.Error(), "expected username:hash fields") {
		t.Fatalf("render() error = %v, want passwd field validation", err)
	}
	if strings.Contains(err.Error(), "secret-material") {
		t.Fatal("render error leaked passwd content")
	}
}

func TestPreview_SurfacesAndFiltersOrphanRules(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "")
	writeFile(t, passwdPath, "")

	aclStore := &fakeACLStore{rules: []acl.Rule{
		{ID: "1", Principal: "active-user", TopicFilter: "sensors/#", Permission: acl.PermissionRead},
		{ID: "2", Principal: "deleted-user", TopicFilter: "legacy/#", Permission: acl.PermissionWrite},
	}}
	mqttStore := &fakeMQTTUserLister{
		users: []storage.MQTTUser{{Username: "active-user", PasswordHash: "fixture-hash"}},
		orphanRules: []storage.ACLRuleRow{{
			ID:          "2",
			Principal:   "deleted-user",
			TopicFilter: "legacy/#",
			Permission:  acl.PermissionWrite,
		}},
	}

	svc := newTestService(&fakeApplier{}, aclStore, mqttStore, newFakeDeploymentStore(), diagnostics.VerifierFunc(okVerifier), &fakePasswordLookup{}, deployCfg)
	result, err := svc.Preview(context.Background(), "operator")
	if err != nil {
		t.Fatalf("Preview returned error: %v", err)
	}

	if len(result.OrphanRules) != 1 || result.OrphanRules[0].Principal != "deleted-user" {
		t.Fatalf("OrphanRules = %+v, want deleted-user rule", result.OrphanRules)
	}
	if !strings.Contains(result.ACLBody, "user active-user\ntopic read sensors/#") {
		t.Fatalf("ACLBody missing active rule:\n%s", result.ACLBody)
	}
	if strings.Contains(result.ACLBody, "deleted-user") || strings.Contains(result.ACLBody, "legacy/#") {
		t.Fatalf("ACLBody rendered orphan rule:\n%s", result.ACLBody)
	}
}

func TestPreview_ReturnsOrphanRuleLookupError(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "")
	writeFile(t, passwdPath, "")
	lookupErr := errors.New("orphan lookup failed")
	mqttStore := &fakeMQTTUserLister{orphanErr: lookupErr}
	svc := newTestService(&fakeApplier{}, &fakeACLStore{}, mqttStore, newFakeDeploymentStore(), diagnostics.VerifierFunc(okVerifier), &fakePasswordLookup{}, deployCfg)

	_, err := svc.Preview(context.Background(), "operator")
	if !errors.Is(err, lookupErr) {
		t.Fatalf("Preview error = %v, want lookup error", err)
	}
	if !strings.Contains(err.Error(), "find orphan acl rules") {
		t.Fatalf("Preview error = %v, want orphan lookup context", err)
	}
}

func TestPreview_UsesStorageOrphanRules(t *testing.T) {
	t.Parallel()

	store, err := storage.Open(filepath.Join(t.TempDir(), "mcm.db"))
	if err != nil {
		t.Fatalf("storage.Open returned error: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()

	user, err := store.CreateMQTTUser(ctx, storage.CreateMQTTUserParams{Username: "disabled-user"})
	if err != nil {
		t.Fatalf("CreateMQTTUser returned error: %v", err)
	}
	if _, err := store.ACLStore().CreateRule(ctx, acl.Rule{
		Principal:   user.Username,
		TopicFilter: "legacy/#",
		Permission:  acl.PermissionRead,
	}); err != nil {
		t.Fatalf("CreateRule returned error: %v", err)
	}
	disabled := true
	if _, err := store.UpdateMQTTUser(ctx, user.ID, storage.UpdateMQTTUserParams{Disabled: &disabled}); err != nil {
		t.Fatalf("UpdateMQTTUser returned error: %v", err)
	}

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "")
	writeFile(t, passwdPath, "")
	svc := newTestService(&fakeApplier{}, store.ACLStore(), store, newFakeDeploymentStore(), diagnostics.VerifierFunc(okVerifier), &fakePasswordLookup{}, deployCfg)

	result, err := svc.Preview(ctx, "operator")
	if err != nil {
		t.Fatalf("Preview returned error: %v", err)
	}
	if len(result.OrphanRules) != 1 || result.OrphanRules[0].Principal != "disabled-user" {
		t.Fatalf("OrphanRules = %+v, want disabled-user rule", result.OrphanRules)
	}
	if result.ACLBody != "" {
		t.Fatalf("ACLBody = %q, want orphan rule excluded", result.ACLBody)
	}
}

// TestPreview_ServiceUserHashReused covers the follow-up review on PR #284:
// render() must NOT re-hash the broker service user on every call. Re-hashing
// with a fresh random salt makes the rendered passwd file always-different
// from the on-disk file, so has_changes is never false on a no-op preview,
// and every apply call rewrites the file + SIGHUPs the broker even when
// nothing changed. The fix: read the existing passwd file, look up the
// service user, reuse that hash verbatim.
func TestPreview_ServiceUserHashReused(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)

	// Pre-seed the on-disk passwd with the service user and the same
	// configured password. A matching valid hash must be reused verbatim.
	existingHash, err := mosquitto.HashPassword("anything", mosquitto.DefaultIterations)
	if err != nil {
		t.Fatalf("HashPassword returned error: %v", err)
	}
	writeFile(t, aclPath, "")
	writeFile(t, passwdPath, "svc-admin:"+existingHash+"\n")

	aclStore := &fakeACLStore{}
	mqttStore := &fakeMQTTUserLister{}

	svc := newTestService(&fakeApplier{}, aclStore, mqttStore, newFakeDeploymentStore(), diagnostics.VerifierFunc(okVerifier), &fakePasswordLookup{}, deployCfg)
	// Configure the service user so render() looks it up.
	svc.mosquittoCfg.Username = "svc-admin"
	svc.mosquittoCfg.Password = "anything" // never re-hashed; the existing entry wins

	result, err := svc.Preview(context.Background(), "operator")
	if err != nil {
		t.Fatalf("Preview returned error: %v", err)
	}

	// The passwd body must use the existing hash verbatim, not a fresh one.
	if !strings.Contains(result.PasswdBody, existingHash) {
		t.Errorf("PasswdBody did not reuse the existing hash.\nGot:\n%s", result.PasswdBody)
	}
	// The passwd diff against the on-disk file must be empty: the rendered
	// passwd is byte-identical to the existing one. We assert on the
	// passwd diff specifically (not HasChanges) because the service user
	// ACL block is also always emitted, so the ACL diff is non-empty on
	// first preview — that's intentional.
	if result.PasswdDiff != "" {
		t.Errorf("want empty PasswdDiff (hash reused), got:\n%s", result.PasswdDiff)
	}
}

func TestPreview_ServiceUserPasswordChangeRehashes(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	oldHash, err := mosquitto.HashPassword("old-password", mosquitto.DefaultIterations)
	if err != nil {
		t.Fatalf("HashPassword returned error: %v", err)
	}
	writeFile(t, aclPath, "")
	writeFile(t, passwdPath, "svc-admin:"+oldHash+"\n")

	svc := newTestService(
		&fakeApplier{},
		&fakeACLStore{},
		&fakeMQTTUserLister{},
		newFakeDeploymentStore(),
		diagnostics.VerifierFunc(okVerifier),
		&fakePasswordLookup{},
		deployCfg,
	)
	svc.mosquittoCfg.Username = "svc-admin"
	svc.mosquittoCfg.Password = "new-password"

	result, err := svc.Preview(context.Background(), "operator")
	if err != nil {
		t.Fatalf("Preview returned error: %v", err)
	}
	entries, err := mosquitto.ParsePasswdFile(result.PasswdBody)
	if err != nil {
		t.Fatalf("parse rendered passwd: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("rendered passwd entries = %d, want 1", len(entries))
	}
	if entries[0].Hash == oldHash {
		t.Fatal("service user retained the old hash after its configured password changed")
	}
	ok, err := mosquitto.VerifyPassword(entries[0].Hash, "new-password")
	if err != nil {
		t.Fatalf("VerifyPassword returned error: %v", err)
	}
	if !ok {
		t.Fatal("rendered service-user hash does not match the new configured password")
	}
}

// TestPreview_ServiceUserACLAlwaysPresent covers the follow-up review on
// PR #284: an empty ACL file means DENY ALL in Mosquitto. The service
// user (MCM_MOSQUITTO_USERNAME) is the operator's own connection to the
// broker — it must always have at least a baseline set of rules so the
// deploy healthcheck and the broker events feed keep working after every
// apply. The fix: render() always appends a service-user block to the
// ACL body, regardless of what the operator's rule store contains.
func TestPreview_ServiceUserACLAlwaysPresent(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)

	// Empty operator ruleset + empty on-disk ACL.
	aclStore := &fakeACLStore{}
	mqttStore := &fakeMQTTUserLister{}
	writeFile(t, aclPath, "")
	writeFile(t, passwdPath, "")

	svc := newTestService(&fakeApplier{}, aclStore, mqttStore, newFakeDeploymentStore(), diagnostics.VerifierFunc(okVerifier), &fakePasswordLookup{}, deployCfg)
	svc.mosquittoCfg.Username = "svc-admin"
	svc.mosquittoCfg.Password = "p"

	result, err := svc.Preview(context.Background(), "operator")
	if err != nil {
		t.Fatalf("Preview returned error: %v", err)
	}

	// The ACL body must contain the baseline service grants. The explicit
	// $SYS rule is necessary because MQTT # does not match system topics.
	if !strings.Contains(result.ACLBody, "user svc-admin") {
		t.Errorf("ACLBody missing service user block.\nGot:\n%s", result.ACLBody)
	}
	if !strings.Contains(result.ACLBody, "topic read #") {
		t.Errorf("ACLBody missing service user 'topic read #' rule.\nGot:\n%s", result.ACLBody)
	}
	if !strings.Contains(result.ACLBody, "topic readwrite mcm/healthcheck") {
		t.Errorf("ACLBody missing service user 'topic readwrite mcm/healthcheck' rule.\nGot:\n%s", result.ACLBody)
	}
	if !strings.Contains(result.ACLBody, "topic read $SYS/#") {
		t.Errorf("ACLBody missing service user 'topic read $SYS/#' rule.\nGot:\n%s", result.ACLBody)
	}
}

func TestApply_Disabled(t *testing.T) {
	t.Parallel()

	store := newFakeDeploymentStore()
	svc := newTestService(
		&fakeApplier{},
		&fakeACLStore{},
		&fakeMQTTUserLister{},
		store,
		diagnostics.VerifierFunc(okVerifier),
		&fakePasswordLookup{},
		config.DeployConfig{Mode: ""},
	)

	_, err := svc.Apply(context.Background(), "operator", "")
	if !errors.Is(err, ErrDeployDisabled) {
		t.Errorf("error = %v, want ErrDeployDisabled", err)
	}
	if store.count() != 0 {
		t.Error("Apply (disabled) must not create deployment records")
	}
}

func TestApply_Success(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "old acl")
	writeFile(t, passwdPath, "olduser:legacy-hash\n")

	applier := &fakeApplier{}
	store := newFakeDeploymentStore()
	aclStore, mqttStore, pwLookup := withSeedUsers(t)

	svc := newTestService(applier, aclStore, mqttStore, store, diagnostics.VerifierFunc(okVerifier), pwLookup, deployCfg)

	d, err := applyPreview(t, svc, context.Background(), "operator")
	if err != nil {
		t.Fatalf("Apply returned error: %v", err)
	}
	if d.Status != "active_verified" {
		t.Errorf("Status = %q, want %q", d.Status, "active_verified")
	}
	if applier.callCount() != 1 {
		t.Errorf("applier called %d times, want 1", applier.callCount())
	}
	if store.count() != 1 {
		t.Error("want exactly 1 deployment record")
	}
}

func TestApplyRequiresRevisionID(t *testing.T) {
	t.Parallel()
	deployCfg, _, _ := enabledDeployCfg(t)
	store := newFakeDeploymentStore()
	svc := newTestService(&fakeApplier{}, &fakeACLStore{}, &fakeMQTTUserLister{}, store, diagnostics.VerifierFunc(okVerifier), &fakePasswordLookup{}, deployCfg)

	_, err := svc.Apply(context.Background(), "operator", "")
	if !errors.Is(err, ErrRevisionMissing) {
		t.Fatalf("Apply without revision ID error = %v, want ErrRevisionMissing", err)
	}
	if store.count() != 0 {
		t.Fatalf("Apply without revision ID created %d deployment records", store.count())
	}
}

func TestApplyConsumesRevisionBeforeExternalApply(t *testing.T) {
	t.Parallel()
	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "old acl")
	writeFile(t, passwdPath, "olduser:legacy-hash\n")
	applier := &fakeApplier{}
	store := newFakeDeploymentStore()
	aclStore, mqttStore, pwLookup := withSeedUsers(t)
	svc := newTestService(applier, aclStore, mqttStore, store, diagnostics.VerifierFunc(okVerifier), pwLookup, deployCfg)

	preview, err := svc.Preview(context.Background(), "operator")
	if err != nil {
		t.Fatalf("Preview returned error: %v", err)
	}
	if _, err := svc.Apply(context.Background(), "operator", preview.RevisionID); err != nil {
		t.Fatalf("first Apply returned error: %v", err)
	}
	if _, err := svc.Apply(context.Background(), "operator", preview.RevisionID); !errors.Is(err, ErrRevisionConsumed) {
		t.Fatalf("second Apply error = %v, want ErrRevisionConsumed", err)
	}
	if applier.callCount() != 1 {
		t.Fatalf("applier calls = %d, want 1", applier.callCount())
	}
}

func TestApplyPostExternalPersistenceUsesDetachedContext(t *testing.T) {
	t.Parallel()
	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "old acl")
	writeFile(t, passwdPath, "olduser:legacy-hash\n")
	applier := &cancelingApplier{}
	store := &persistenceRecordingDeploymentStore{fakeDeploymentStore: newFakeDeploymentStore()}
	aclStore, mqttStore, pwLookup := withSeedUsers(t)
	svc := newTestService(applier, aclStore, mqttStore, store, diagnostics.VerifierFunc(okVerifier), pwLookup, deployCfg)
	preview, err := svc.Preview(context.Background(), "operator")
	if err != nil {
		t.Fatalf("Preview returned error: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	applier.cancel = cancel
	deployment, err := svc.Apply(ctx, "operator", preview.RevisionID)
	if err != nil {
		t.Fatalf("Apply returned error after request cancellation: %v", err)
	}
	if deployment.Status != "active_verified" {
		t.Fatalf("deployment status = %q, want active_verified", deployment.Status)
	}
	for _, ctxErr := range store.contextErrors() {
		if ctxErr != nil {
			t.Fatalf("persistence operation used canceled context: %v", ctxErr)
		}
	}
}

func TestApplyReportsStatusPersistenceFailureAndRollsBack(t *testing.T) {
	t.Parallel()
	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "old acl")
	writeFile(t, passwdPath, "olduser:legacy-hash\n")
	store := &persistenceRecordingDeploymentStore{
		fakeDeploymentStore: newFakeDeploymentStore(),
		failStatus:          "active_verified",
	}
	aclStore, mqttStore, pwLookup := withSeedUsers(t)
	applier := &fakeApplier{}
	svc := newTestService(applier, aclStore, mqttStore, store, diagnostics.VerifierFunc(okVerifier), pwLookup, deployCfg)
	preview, err := svc.Preview(context.Background(), "operator")
	if err != nil {
		t.Fatalf("Preview returned error: %v", err)
	}

	deployment, err := svc.Apply(context.Background(), "operator", preview.RevisionID)
	if !errors.Is(err, ErrDeploymentPersistence) {
		t.Fatalf("Apply error = %v, want ErrDeploymentPersistence", err)
	}
	if deployment.Status != "rolled_back" {
		t.Fatalf("deployment status = %q, want rolled_back after status persistence failure", deployment.Status)
	}
	if !strings.Contains(err.Error(), "active_verified") {
		t.Fatalf("Apply error = %v, want active_verified persistence context", err)
	}
	if applier.callCount() != 2 {
		t.Fatalf("applier calls = %d, want 2 (apply + rollback)", applier.callCount())
	}
}

func TestApplyPendingActivationPersistenceFailureStillVerifiesAndRollsBack(t *testing.T) {
	t.Parallel()
	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "old acl")
	writeFile(t, passwdPath, "olduser:legacy-hash\n")
	store := &persistenceRecordingDeploymentStore{
		fakeDeploymentStore: newFakeDeploymentStore(),
		failStatus:          "pending_activation",
	}
	aclStore, mqttStore, pwLookup := withSeedUsers(t)
	applier := &fakeApplier{}
	verifier := &flakyVerifier{failUntil: verifyAttempts}
	svc := newTestService(applier, aclStore, mqttStore, store, diagnostics.VerifierFunc(verifier.VerifyActive), pwLookup, deployCfg)
	preview, err := svc.Preview(context.Background(), "operator")
	if err != nil {
		t.Fatalf("Preview returned error: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	deployment, err := svc.Apply(ctx, "operator", preview.RevisionID)
	if !errors.Is(err, ErrDeploymentPersistence) {
		t.Fatalf("Apply error = %v, want ErrDeploymentPersistence", err)
	}
	if deployment.Status != "rolled_back" {
		t.Fatalf("deployment status = %q, want rolled_back", deployment.Status)
	}
	if verifier.callCount() != 1 {
		t.Fatalf("verifier calls = %d, want 1 after cancelled request context", verifier.callCount())
	}
	if applier.callCount() != 2 {
		t.Fatalf("applier calls = %d, want 2 (apply + rollback)", applier.callCount())
	}
	if !strings.Contains(deployment.Message, "pending_activation") {
		t.Fatalf("deployment message = %q, want pending_activation persistence context", deployment.Message)
	}
}

func TestApplyReportsDeploymentRetrievalFailure(t *testing.T) {
	t.Parallel()
	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "old acl")
	writeFile(t, passwdPath, "olduser:legacy-hash\n")
	store := &persistenceRecordingDeploymentStore{
		fakeDeploymentStore: newFakeDeploymentStore(),
		failGet:             true,
	}
	aclStore, mqttStore, pwLookup := withSeedUsers(t)
	svc := newTestService(&fakeApplier{}, aclStore, mqttStore, store, diagnostics.VerifierFunc(okVerifier), pwLookup, deployCfg)
	preview, err := svc.Preview(context.Background(), "operator")
	if err != nil {
		t.Fatalf("Preview returned error: %v", err)
	}

	deployment, err := svc.Apply(context.Background(), "operator", preview.RevisionID)
	if err == nil {
		t.Fatal("Apply returned nil error after deployment retrieval failure")
	}
	if deployment.ID != 0 {
		t.Fatalf("Apply returned deployment ID %d after retrieval failure", deployment.ID)
	}
	if !strings.Contains(err.Error(), "get deployment") {
		t.Fatalf("Apply error = %v, want deployment retrieval context", err)
	}
}

func TestApply_ApplierError(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "old acl")
	writeFile(t, passwdPath, "olduser:legacy-hash\n")

	applier := &fakeApplier{failAll: true}
	store := newFakeDeploymentStore()

	svc := newTestService(applier, &fakeACLStore{}, &fakeMQTTUserLister{}, store, diagnostics.VerifierFunc(okVerifier), &fakePasswordLookup{}, deployCfg)

	_, err := applyPreview(t, svc, context.Background(), "operator")
	if err == nil {
		t.Fatal("Apply: want error, got nil")
	}

	// Check deployment record is "failed".
	recs, _ := store.ListDeployments(context.Background(), 20, 0)
	if len(recs) != 1 {
		t.Fatalf("want 1 deployment record, got %d", len(recs))
	}
	if recs[0].Status != "failed" {
		t.Errorf("Status = %q, want %q", recs[0].Status, "failed")
	}
	// No verification should have been called; applier called exactly once.
	if applier.callCount() != 1 {
		t.Errorf("applier called %d times, want 1", applier.callCount())
	}
}

// TestApply_LifecycleSavedApplyingPendingActivationActiveVerified
// covers issue #293 acceptance criterion 1: the deployment record must
// walk the explicit lifecycle states in order — saved (record inserted),
// applying (applier writing), pending_activation (applier done, awaiting
// verification), and finally active_verified (positive + negative
// verification passed).
func TestApply_LifecycleSavedApplyingPendingActivationActiveVerified(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "old acl")
	writeFile(t, passwdPath, "olduser:legacy-hash\n")

	applier := &fakeApplier{}
	store := newRecordingDeploymentStore()
	aclStore, mqttStore, pwLookup := withSeedUsers(t)

	svc := newTestService(applier, aclStore, mqttStore, store, diagnostics.VerifierFunc(okVerifier), pwLookup, deployCfg)

	d, err := applyPreview(t, svc, context.Background(), "operator")
	if err != nil {
		t.Fatalf("Apply returned error: %v", err)
	}
	if d.Status != "active_verified" {
		t.Errorf("Status = %q, want %q", d.Status, "active_verified")
	}
	// Every lifecycle state must appear in the recorded transitions in
	// the expected order.
	want := []string{"saved", "applying", "pending_activation", "active_verified"}
	got := store.statuses()
	if len(got) != len(want) {
		t.Fatalf("recorded statuses = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("transition[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestApply_VerifierRetriesThenSucceeds covers issue #293 acceptance
// criterion 4: bounded retries. The first attempt fails (transient),
// the second succeeds — apply still ends in active_verified.
func TestApply_VerifierRetriesThenSucceeds(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "old acl")
	writeFile(t, passwdPath, "olduser:legacy-hash\n")

	applier := &fakeApplier{}
	store := newFakeDeploymentStore()
	aclStore, mqttStore, pwLookup := withSeedUsers(t)
	verifier := &flakyVerifier{failUntil: 1}

	svc := newTestService(applier, aclStore, mqttStore, store, diagnostics.VerifierFunc(verifier.VerifyActive), pwLookup, deployCfg)

	d, err := applyPreview(t, svc, context.Background(), "operator")
	if err != nil {
		t.Fatalf("Apply returned error: %v", err)
	}
	if d.Status != "active_verified" {
		t.Errorf("Status = %q, want %q", d.Status, "active_verified")
	}
	if verifier.callCount() != 2 {
		t.Errorf("verifier called %d times, want 2 (one retry)", verifier.callCount())
	}
}

// TestApply_VerifierExhaustsRetries covers issue #293 acceptance
// criterion 4: bounded retries must terminate. When the verifier fails
// every attempt, the apply rolls back and lands in rolled_back (NOT
// active_verified).
func TestApply_VerifierExhaustsRetries(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "old acl")
	writeFile(t, passwdPath, "olduser:legacy-hash\n")

	applier := &fakeApplier{}
	store := newFakeDeploymentStore()
	aclStore, mqttStore, pwLookup := withSeedUsers(t)
	verifier := &flakyVerifier{failUntil: 99} // never succeeds

	svc := newTestService(applier, aclStore, mqttStore, store, diagnostics.VerifierFunc(verifier.VerifyActive), pwLookup, deployCfg)

	d, err := applyPreview(t, svc, context.Background(), "operator")
	if err != nil {
		t.Fatalf("Apply returned error: %v", err)
	}
	if d.Status != "rolled_back" {
		t.Errorf("Status = %q, want %q", d.Status, "rolled_back")
	}
	if verifier.callCount() != verifyAttempts {
		t.Errorf("verifier called %d times, want %d", verifier.callCount(), verifyAttempts)
	}
	// Applier called twice: once for apply, once for rollback.
	if applier.callCount() != 2 {
		t.Errorf("applier called %d times, want 2 (apply + rollback)", applier.callCount())
	}
}

func TestApply_HealthcheckFailure_Rollback(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "old acl content")
	writeFile(t, passwdPath, "olduser:legacy-hash\n")

	// Applier succeeds both times (apply + rollback).
	applier := &fakeApplier{}
	store := newFakeDeploymentStore()

	svc := newTestService(applier, &fakeACLStore{}, &fakeMQTTUserLister{}, store, diagnostics.VerifierFunc(failVerifier), &fakePasswordLookup{}, deployCfg)

	d, err := applyPreview(t, svc, context.Background(), "operator")
	// rolled_back is not an error to the caller according to spec scenarios; the
	// deployment record should be returned with status rolled_back.
	if err != nil {
		t.Fatalf("Apply returned unexpected error: %v", err)
	}
	if d.Status != "rolled_back" {
		t.Errorf("Status = %q, want %q", d.Status, "rolled_back")
	}
	// Applier called twice: apply + rollback.
	if applier.callCount() != 2 {
		t.Errorf("applier called %d times, want 2", applier.callCount())
	}
	// Second call (rollback) uses the snapshot content.
	rollbackCall := applier.callAt(1)
	if rollbackCall.aclBody != "old acl content" {
		t.Errorf("rollback aclBody = %q, want %q", rollbackCall.aclBody, "old acl content")
	}
}

func TestApply_RollbackFailure(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "old acl")
	writeFile(t, passwdPath, "olduser:legacy-hash\n")

	// Applier succeeds on first call (apply), fails on second (rollback).
	applier := &fakeApplier{}
	applier.failOnce = false

	// We need a custom applier that succeeds first, fails second.
	rollbackFailApplier := &rollbackFailFakeApplier{}
	store := newFakeDeploymentStore()

	svc := newTestService(rollbackFailApplier, &fakeACLStore{}, &fakeMQTTUserLister{}, store, diagnostics.VerifierFunc(failVerifier), &fakePasswordLookup{}, deployCfg)

	_, err := applyPreview(t, svc, context.Background(), "operator")
	if err == nil {
		t.Fatal("Apply with rollback failure: want error, got nil")
	}

	recs, _ := store.ListDeployments(context.Background(), 20, 0)
	if len(recs) != 1 {
		t.Fatalf("want 1 deployment record, got %d", len(recs))
	}
	if recs[0].Status != "rollback_failed" {
		t.Errorf("Status = %q, want %q", recs[0].Status, "rollback_failed")
	}
}

// rollbackFailFakeApplier succeeds on the first Apply, fails on the second.
type rollbackFailFakeApplier struct {
	count int32
}

func (r *rollbackFailFakeApplier) Apply(_ context.Context, _ mosquitto.ApplyRequest) error {
	n := atomic.AddInt32(&r.count, 1)
	if n == 1 {
		return nil // first call (apply) succeeds
	}
	return errors.New("rollback applier: write failed")
}

func (r *rollbackFailFakeApplier) ReloadBrokerOnly() error { return nil }

// recordingDeploymentStore extends fakeDeploymentStore to record every
// status transition in order so the lifecycle test can assert the
// recorded sequence.
type recordingDeploymentStore struct {
	*fakeDeploymentStore
	mu        sync.Mutex
	transitns []string
}

func newRecordingDeploymentStore() *recordingDeploymentStore {
	return &recordingDeploymentStore{fakeDeploymentStore: newFakeDeploymentStore()}
}

func (r *recordingDeploymentStore) InsertDeployment(ctx context.Context, d *storage.Deployment) error {
	r.mu.Lock()
	r.transitns = append(r.transitns, d.Status)
	r.mu.Unlock()
	return r.fakeDeploymentStore.InsertDeployment(ctx, d)
}

func (r *recordingDeploymentStore) UpdateDeploymentStatus(ctx context.Context, id int64, status, message string) error {
	r.mu.Lock()
	r.transitns = append(r.transitns, status)
	r.mu.Unlock()
	return r.fakeDeploymentStore.UpdateDeploymentStatus(ctx, id, status, message)
}

func (r *recordingDeploymentStore) statuses() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.transitns))
	copy(out, r.transitns)
	return out
}

// recordingAudit captures every audit call for assertions.
type recordingAudit struct {
	mu    sync.Mutex
	calls []auditCall
}

type auditCall struct {
	actor        string
	action       string
	resourceType string
	resourceID   string
	result       string
}

func (r *recordingAudit) record(_ context.Context, actor, action, resourceType, resourceID, result string, _ []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, auditCall{
		actor:        actor,
		action:       action,
		resourceType: resourceType,
		resourceID:   resourceID,
		result:       result,
	})
}

func (r *recordingAudit) actions() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.calls))
	for _, c := range r.calls {
		out = append(out, c.action+":"+c.result)
	}
	return out
}

// withSeedUsers returns an ACL store, an MQTT user list store, and a
// password lookup pre-populated with a single test user ("verify-user")
// that has a readwrite grant on "verify/topic". Use this in tests that
// expect the deploy verifier to succeed (active_verified) — without
// the seed the verifier has no test subject and the apply rolls back.
func withSeedUsers(t *testing.T) (*fakeACLStore, *fakeMQTTUserLister, *fakePasswordLookup) {
	t.Helper()
	hash, err := mosquitto.HashPassword("verify-pass", mosquitto.DefaultIterations)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	aclStore := &fakeACLStore{rules: []acl.Rule{
		{Principal: "verify-user", TopicFilter: "verify/topic", Permission: acl.PermissionReadWrite},
	}}
	mqttStore := &fakeMQTTUserLister{users: []storage.MQTTUser{
		{Username: "verify-user", PasswordHash: hash},
	}}
	pwLookup := newFakePasswordLookup()
	pwLookup.remember("verify-user", "verify-pass")
	return aclStore, mqttStore, pwLookup
}

// newTestServiceWithAudit wires the service with a recording audit fn.
func newTestServiceWithAudit(
	applier mosquitto.Applier,
	aclStore acl.Store,
	mqttStore MQTTUserLister,
	deployStore DeploymentStore,
	verifier ActiveVerifier,
	passwordLookup CleartextPasswordLookup,
	deployCfg config.DeployConfig,
	audit *recordingAudit,
) *Service {
	return NewService(applier, aclStore, mqttStore, deployStore, verifier, passwordLookup,
		config.MosquittoConfig{Host: "localhost", Port: 1883},
		deployCfg,
		audit.record,
	)
}

// TestApply_HealthcheckFailure_AuditAndFilesReverted covers the full rollback
// lifecycle: when the healthcheck fails but the rollback applier call succeeds,
// the on-disk files must be reverted to the snapshot and an audit event of
// type deployment.rolled_back with result "failure" must be emitted.
//
// This locks in the contract that #275 depends on: a successful rollback
// leaves the broker in the exact state it was in before the failed deploy.
func TestApply_HealthcheckFailure_AuditAndFilesReverted(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "old acl content")
	writeFile(t, passwdPath, "olduser:legacy-hash\n")

	applier := &fakeApplier{}
	store := newFakeDeploymentStore()
	audit := &recordingAudit{}

	svc := newTestServiceWithAudit(applier, &fakeACLStore{}, &fakeMQTTUserLister{}, store, diagnostics.VerifierFunc(failVerifier), &fakePasswordLookup{}, deployCfg, audit)

	d, err := applyPreview(t, svc, context.Background(), "operator")
	if err != nil {
		t.Fatalf("Apply returned unexpected error: %v", err)
	}
	if d.Status != "rolled_back" {
		t.Errorf("Status = %q, want %q", d.Status, "rolled_back")
	}
	// Applier was called twice: apply + rollback.
	if applier.callCount() != 2 {
		t.Fatalf("applier called %d times, want 2", applier.callCount())
	}
	// Second call (rollback) uses the snapshot content.
	rollbackCall := applier.callAt(1)
	if rollbackCall.aclBody != "old acl content" {
		t.Errorf("rollback aclBody = %q, want %q", rollbackCall.aclBody, "old acl content")
	}
	if rollbackCall.passwdBody != "olduser:legacy-hash\n" {
		t.Errorf("rollback passwdBody = %q, want %q", rollbackCall.passwdBody, "olduser:legacy-hash\n")
	}

	// On-disk files must match the snapshot after rollback.
	gotACL, err := os.ReadFile(aclPath)
	if err != nil {
		t.Fatalf("ReadFile acl: %v", err)
	}
	if string(gotACL) != "old acl content" {
		t.Errorf("acl on disk after rollback = %q, want %q", string(gotACL), "old acl content")
	}
	gotPasswd, err := os.ReadFile(passwdPath)
	if err != nil {
		t.Fatalf("ReadFile passwd: %v", err)
	}
	if string(gotPasswd) != "olduser:legacy-hash\n" {
		t.Errorf("passwd on disk after rollback = %q, want %q", string(gotPasswd), "olduser:legacy-hash\n")
	}

	// Audit events: must contain deployment.rolled_back:failure, must NOT
	// contain deployment.applied:success.
	actions := audit.actions()
	if !contains(actions, "deployment.rolled_back:failure") {
		t.Errorf("audit actions = %v, want deployment.rolled_back:failure", actions)
	}
	for _, a := range actions {
		if a == "deployment.applied:success" {
			t.Errorf("audit actions = %v, must not include deployment.applied:success when healthcheck failed", actions)
		}
	}
}

// TestApply_RollbackFailure_AuditEmitted covers the case where the rollback
// applier call itself fails. The service must surface an error to the caller,
// persist status "rollback_failed", and emit an audit event of type
// deployment.rollback_failed with result "failure".
//
// This is the contract #275 acceptance criteria "A failed reload reverts the
// files and emits an audit event" depends on. When the rollback itself fails
// the revert is necessarily incomplete, so the audit must record the failure
// so operators can investigate.
func TestApply_RollbackFailure_AuditEmitted(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "old acl")
	writeFile(t, passwdPath, "olduser:legacy-hash\n")

	applier := &rollbackFailFakeApplier{}
	store := newFakeDeploymentStore()
	audit := &recordingAudit{}

	svc := newTestServiceWithAudit(applier, &fakeACLStore{}, &fakeMQTTUserLister{}, store, diagnostics.VerifierFunc(failVerifier), &fakePasswordLookup{}, deployCfg, audit)

	_, err := applyPreview(t, svc, context.Background(), "operator")
	if err == nil {
		t.Fatal("Apply with rollback failure: want error, got nil")
	}

	recs, _ := store.ListDeployments(context.Background(), 20, 0)
	if len(recs) != 1 {
		t.Fatalf("want 1 deployment record, got %d", len(recs))
	}
	if recs[0].Status != "rollback_failed" {
		t.Errorf("Status = %q, want %q", recs[0].Status, "rollback_failed")
	}
	if !strings.Contains(recs[0].Message, "rollback") {
		t.Errorf("Message = %q, want substring 'rollback'", recs[0].Message)
	}

	actions := audit.actions()
	if !contains(actions, "deployment.rollback_failed:failure") {
		t.Errorf("audit actions = %v, want deployment.rollback_failed:failure", actions)
	}
	for _, a := range actions {
		if a == "deployment.applied:success" {
			t.Errorf("audit actions = %v, must not include deployment.applied:success when rollback failed", actions)
		}
	}
}

// rollbackCtxRecordingApplier captures the ctx passed to the rollback Apply
// call so the test can assert it is derived from context.Background()
// (not from the cancelled request ctx).
type rollbackCtxRecordingApplier struct {
	applyErrs      []error // errors to return on each Apply call
	rollbackCtxErr error   // error captured from the rollback call's ctx
}

func (r *rollbackCtxRecordingApplier) Apply(ctx context.Context, _ mosquitto.ApplyRequest) error {
	// Record the ctx.Err() of the SECOND call (the rollback) to confirm
	// it is NOT cancelled.
	if len(r.applyErrs) >= 1 {
		r.rollbackCtxErr = ctx.Err()
	}
	if len(r.applyErrs) == 0 {
		r.applyErrs = append(r.applyErrs, nil) // apply succeeds
		return nil
	}
	// rollback fails
	return errors.New("rollback applier: simulated failure")
}

func (r *rollbackCtxRecordingApplier) ReloadBrokerOnly() error { return nil }

// TestApply_RollbackUsesIndependentContext covers issue #292 acceptance
// criterion 3: when the request ctx is cancelled, the rollback must still
// run. The rollback applier call must use a fresh context derived from
// context.Background() — not the cancelled request ctx.
func TestApply_RollbackUsesIndependentContext(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "old acl")
	writeFile(t, passwdPath, "olduser:legacy-hash\n")

	applier := &rollbackCtxRecordingApplier{}
	store := newFakeDeploymentStore()

	svc := newTestService(applier, &fakeACLStore{}, &fakeMQTTUserLister{}, store, diagnostics.VerifierFunc(failVerifier), &fakePasswordLookup{}, deployCfg)

	// Use a context that is cancelled BEFORE Apply runs. The healthcheck
	// will fail because failVerifier ignores ctx and always returns
	// failure; the rollback must then run with an independent ctx.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	preview, previewErr := svc.Preview(context.Background(), "operator")
	if previewErr != nil {
		t.Fatalf("Preview returned error: %v", previewErr)
	}
	_, err := svc.Apply(ctx, "operator", preview.RevisionID)
	if err == nil {
		t.Fatal("Apply: want error (rollback failure), got nil")
	}

	// The rollback applier call must have seen a non-cancelled context.
	if applier.rollbackCtxErr != nil {
		t.Errorf("rollback ctx.Err() = %v, want nil (rollback must use an independent context)", applier.rollbackCtxErr)
	}

	// The deployment record must reflect rollback_failed.
	recs, _ := store.ListDeployments(context.Background(), 20, 0)
	if len(recs) != 1 {
		t.Fatalf("want 1 deployment record, got %d", len(recs))
	}
	if recs[0].Status != "rollback_failed" {
		t.Errorf("Status = %q, want %q", recs[0].Status, "rollback_failed")
	}
}

// errApplyRolledBackFakeApplier always returns an error wrapping
// mosquitto.ErrApplyRestored (apply failed but applier restored from
// snapshot). Used to verify the deploy service records status "failed"
// with the right audit event when the applier handles the rollback itself.
type errApplyRolledBackFakeApplier struct{}

func (errApplyRolledBackFakeApplier) Apply(_ context.Context, _ mosquitto.ApplyRequest) error {
	return fmt.Errorf("simulated: %w", mosquitto.ErrApplyRestored)
}

func (errApplyRolledBackFakeApplier) ReloadBrokerOnly() error { return nil }

// TestApply_ApplierRolledBack_StatusFailed covers the case where the
// applier handles the partial-failure rollback internally and returns
// ErrApplyRestored. The deploy service must record status "failed"
// (NOT "rollback_failed") because the broker is back on the previous
// configuration — operator does not need to intervene.
func TestApply_ApplierRolledBack_StatusFailed(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "old acl")
	writeFile(t, passwdPath, "olduser:legacy-hash\n")

	applier := errApplyRolledBackFakeApplier{}
	store := newFakeDeploymentStore()
	audit := &recordingAudit{}

	svc := newTestServiceWithAudit(applier, &fakeACLStore{}, &fakeMQTTUserLister{}, store, diagnostics.VerifierFunc(okVerifier), &fakePasswordLookup{}, deployCfg, audit)

	_, err := applyPreview(t, svc, context.Background(), "operator")
	if err == nil {
		t.Fatal("Apply: want error (apply failed), got nil")
	}

	recs, _ := store.ListDeployments(context.Background(), 20, 0)
	if len(recs) != 1 {
		t.Fatalf("want 1 deployment record, got %d", len(recs))
	}
	// Status must be "failed" (broker was restored to snapshot, but
	// the apply itself did not succeed).
	if recs[0].Status != "failed" {
		t.Errorf("Status = %q, want %q (broker was restored by applier; operator does not need to intervene)", recs[0].Status, "failed")
	}
	// The audit must record deployment.failed, NOT deployment.rollback_failed.
	actions := audit.actions()
	if !contains(actions, "deployment.failed:failure") {
		t.Errorf("audit actions = %v, want deployment.failed:failure", actions)
	}
	for _, a := range actions {
		if a == "deployment.rollback_failed:failure" {
			t.Errorf("audit actions = %v, must NOT include deployment.rollback_failed when applier restored successfully", actions)
		}
		if a == "deployment.applied:success" {
			t.Errorf("audit actions = %v, must not include deployment.applied:success on apply failure", actions)
		}
	}
}

// errApplyRollbackFailedFakeApplier always returns an error wrapping
// mosquitto.ErrRollbackFailed. Used to verify the deploy service records
// status "rollback_failed" (not "failed") when the applier could not
// restore from snapshot and the broker is in an indeterminate state.
type errApplyRollbackFailedFakeApplier struct{}

func (errApplyRollbackFailedFakeApplier) Apply(_ context.Context, _ mosquitto.ApplyRequest) error {
	return fmt.Errorf("simulated: %w", mosquitto.ErrRollbackFailed)
}

func (errApplyRollbackFailedFakeApplier) ReloadBrokerOnly() error { return nil }

// TestApply_ApplierRollbackFailed_StatusRollbackFailed covers the case
// where the applier fails to restore from snapshot and returns
// ErrRollbackFailed. The deploy service must record status
// "rollback_failed" because the broker is in an indeterminate state and
// requires operator intervention.
func TestApply_ApplierRollbackFailed_StatusRollbackFailed(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "old acl")
	writeFile(t, passwdPath, "olduser:legacy-hash\n")

	applier := errApplyRollbackFailedFakeApplier{}
	store := newFakeDeploymentStore()
	audit := &recordingAudit{}

	svc := newTestServiceWithAudit(applier, &fakeACLStore{}, &fakeMQTTUserLister{}, store, diagnostics.VerifierFunc(okVerifier), &fakePasswordLookup{}, deployCfg, audit)

	_, err := applyPreview(t, svc, context.Background(), "operator")
	if err == nil {
		t.Fatal("Apply: want error, got nil")
	}

	recs, _ := store.ListDeployments(context.Background(), 20, 0)
	if len(recs) != 1 {
		t.Fatalf("want 1 deployment record, got %d", len(recs))
	}
	if recs[0].Status != "rollback_failed" {
		t.Errorf("Status = %q, want %q (applier could not restore; broker indeterminate)", recs[0].Status, "rollback_failed")
	}

	actions := audit.actions()
	if !contains(actions, "deployment.rollback_failed:failure") {
		t.Errorf("audit actions = %v, want deployment.rollback_failed:failure", actions)
	}
	for _, a := range actions {
		if a == "deployment.failed:failure" {
			t.Errorf("audit actions = %v, must NOT include deployment.failed when applier rollback also failed", actions)
		}
	}
}

// contains reports whether slice contains s.
func contains(slice []string, s string) bool {
	for _, v := range slice {
		if v == s {
			return true
		}
	}
	return false
}

func TestApply_ConcurrentApplyReturnsInProgress(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "")
	writeFile(t, passwdPath, "")

	applier := newBlockingApplier()
	store := newFakeDeploymentStore()
	svc := newTestService(applier, &fakeACLStore{}, &fakeMQTTUserLister{}, store, diagnostics.VerifierFunc(okVerifier), &fakePasswordLookup{}, deployCfg)
	preview, err := svc.Preview(context.Background(), "first")
	if err != nil {
		t.Fatalf("Preview returned error: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := svc.Apply(context.Background(), "first", preview.RevisionID)
		done <- err
	}()
	<-applier.started

	_, err = svc.Apply(context.Background(), "second", preview.RevisionID)
	if !errors.Is(err, ErrDeployInProgress) {
		t.Fatalf("concurrent Apply error = %v, want ErrDeployInProgress", err)
	}
	if store.count() != 1 {
		t.Fatalf("deployment records while first apply is running = %d, want 1", store.count())
	}
	if applier.called() != 1 {
		t.Fatalf("applier calls after rejected concurrent apply = %d, want 1", applier.called())
	}

	applier.release()
	if err := <-done; err != nil {
		t.Fatalf("first Apply returned error: %v", err)
	}
	if store.count() != 1 {
		t.Fatalf("deployment records after first apply completes = %d, want 1", store.count())
	}
}

func TestApply_HoldsMutationLockThroughExternalApply(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "old acl")
	writeFile(t, passwdPath, "olduser:legacy-hash\n")

	aclStore, mqttStore, pwLookup := withSeedUsers(t)
	coordinatedStore := &coordinatedMQTTUserLister{fakeMQTTUserLister: mqttStore}
	applier := newBlockingApplier()
	svc := newTestService(applier, aclStore, coordinatedStore, newFakeDeploymentStore(), diagnostics.VerifierFunc(okVerifier), pwLookup, deployCfg)
	preview, err := svc.Preview(context.Background(), "operator")
	if err != nil {
		t.Fatalf("Preview returned error: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := svc.Apply(context.Background(), "operator", preview.RevisionID)
		done <- err
	}()
	<-applier.started

	mutationAcquired := make(chan struct{})
	go func() {
		coordinatedStore.LockMutations()
		close(mutationAcquired)
		coordinatedStore.UnlockMutations()
	}()

	select {
	case <-mutationAcquired:
		t.Fatal("mutation lock was released before external apply completed")
	case <-time.After(50 * time.Millisecond):
	}

	applier.release()
	if err := <-done; err != nil {
		t.Fatalf("Apply returned error: %v", err)
	}
	select {
	case <-mutationAcquired:
	case <-time.After(time.Second):
		t.Fatal("mutation lock was not released after apply completed")
	}
}

func TestPreview_HoldsMutationLockAcrossSnapshot(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	writeFile(t, aclPath, "old acl")
	writeFile(t, passwdPath, "olduser:legacy-hash\n")
	coordinatedStore := &coordinatedMQTTUserLister{
		fakeMQTTUserLister: &fakeMQTTUserLister{},
		listStarted:        make(chan struct{}),
		releaseList:        make(chan struct{}),
	}
	svc := newTestService(&fakeApplier{}, &fakeACLStore{}, coordinatedStore, newFakeDeploymentStore(), diagnostics.VerifierFunc(okVerifier), &fakePasswordLookup{}, deployCfg)

	previewDone := make(chan error, 1)
	go func() {
		_, err := svc.Preview(context.Background(), "operator")
		previewDone <- err
	}()
	<-coordinatedStore.listStarted

	mutationAcquired := make(chan struct{})
	go func() {
		coordinatedStore.LockMutations()
		close(mutationAcquired)
		coordinatedStore.UnlockMutations()
	}()
	select {
	case <-mutationAcquired:
		t.Fatal("mutation lock was released while Preview was assembling its snapshot")
	case <-time.After(50 * time.Millisecond):
	}

	close(coordinatedStore.releaseList)
	if err := <-previewDone; err != nil {
		t.Fatalf("Preview returned error: %v", err)
	}
	select {
	case <-mutationAcquired:
	case <-time.After(time.Second):
		t.Fatal("mutation lock was not released after Preview completed")
	}
}

type blockingApplier struct {
	started   chan struct{}
	releaseCh chan struct{}
	once      sync.Once
	mu        sync.Mutex
	count     int
}

func newBlockingApplier() *blockingApplier {
	return &blockingApplier{started: make(chan struct{}), releaseCh: make(chan struct{})}
}

func (b *blockingApplier) Apply(_ context.Context, _ mosquitto.ApplyRequest) error {
	b.mu.Lock()
	b.count++
	b.mu.Unlock()
	b.once.Do(func() { close(b.started) })
	<-b.releaseCh
	return nil
}

func (b *blockingApplier) ReloadBrokerOnly() error { return nil }

func (b *blockingApplier) release() { close(b.releaseCh) }

func (b *blockingApplier) called() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.count
}

func TestPreview_DiffTruncation(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)

	// Generate > 500 lines for the ACL file.
	var sb strings.Builder
	for i := 0; i < 600; i++ {
		sb.WriteString("line content here\n")
	}
	bigContent := sb.String()

	writeFile(t, aclPath, bigContent)
	writeFile(t, passwdPath, "")

	// ACL store has no rules → rendered ACL is empty → big diff.
	svc := newTestService(&fakeApplier{}, &fakeACLStore{}, &fakeMQTTUserLister{}, newFakeDeploymentStore(), diagnostics.VerifierFunc(okVerifier), &fakePasswordLookup{}, deployCfg)

	result, err := svc.Preview(context.Background(), "operator")
	if err != nil {
		t.Fatalf("Preview returned error: %v", err)
	}
	lines := strings.SplitAfter(result.ACLDiff, "\n")
	// Allow some slack for the truncation marker line.
	if len(lines) > maxDiffLines+5 {
		t.Errorf("ACLDiff has %d lines, want at most %d", len(lines), maxDiffLines+5)
	}
	if !strings.Contains(result.ACLDiff, "truncated") {
		t.Error("expected truncation indicator in ACLDiff")
	}
}

// TestList_Disabled pins that the deployments listing answers
// ErrDeployDisabled when the deploy feature is off.
func TestList_Disabled(t *testing.T) {
	t.Parallel()
	svc := newTestService(
		&fakeApplier{},
		&fakeACLStore{},
		&fakeMQTTUserLister{},
		newFakeDeploymentStore(),
		diagnostics.VerifierFunc(okVerifier),
		&fakePasswordLookup{},
		config.DeployConfig{Mode: ""},
	)

	got, total, err := svc.List(context.Background(), "", 50, 0)
	if !errors.Is(err, ErrDeployDisabled) {
		t.Errorf("error = %v, want ErrDeployDisabled", err)
	}
	if got != nil || total != 0 {
		t.Errorf("got %d rows total %d, want nil and 0", len(got), total)
	}
}

// TestList_FiltersAndPages pins that the service forwards the status filter,
// limit and offset to the store and returns the page with the full total.
func TestList_FiltersAndPages(t *testing.T) {
	t.Parallel()
	store := newFakeDeploymentStore()
	ctx := context.Background()
	for _, status := range []string{"failed", "saved", "failed", "failed"} {
		if err := store.InsertDeployment(ctx, &storage.Deployment{Actor: "operator", Status: status}); err != nil {
			t.Fatalf("InsertDeployment: %v", err)
		}
	}
	deployCfg, _, _ := enabledDeployCfg(t)
	svc := newTestService(
		&fakeApplier{},
		&fakeACLStore{},
		&fakeMQTTUserLister{},
		store,
		diagnostics.VerifierFunc(okVerifier),
		&fakePasswordLookup{},
		deployCfg,
	)

	page, total, err := svc.List(ctx, "failed", 2, 1)
	if err != nil {
		t.Fatalf("List returned error: %v", err)
	}
	if total != 3 {
		t.Errorf("total = %d, want 3", total)
	}
	if len(page) != 2 {
		t.Fatalf("page size = %d, want 2", len(page))
	}
	for _, d := range page {
		if d.Status != "failed" {
			t.Errorf("status filter leaked row %d with status %q", d.ID, d.Status)
		}
	}
}

// TestApply_ServiceUserPasswordChange pins issue #452: when only
// MCM_MOSQUITTO_PASSWORD changes, the apply must accept the hash its own
// preview generated instead of salting another one and refusing it.
func TestApply_ServiceUserPasswordChange(t *testing.T) {
	t.Parallel()

	deployCfg, aclPath, passwdPath := enabledDeployCfg(t)
	oldHash, err := mosquitto.HashPassword("old-password", mosquitto.DefaultIterations)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, aclPath, "")
	writeFile(t, passwdPath, "svc-admin:"+oldHash+"\n")

	applier := &fakeApplier{}
	svc := newTestService(applier, &fakeACLStore{}, &fakeMQTTUserLister{}, newFakeDeploymentStore(),
		diagnostics.VerifierFunc(okVerifier), &fakePasswordLookup{}, deployCfg)
	svc.mosquittoCfg.Username = "svc-admin"
	svc.mosquittoCfg.Password = "new-password"

	// The ACL already matches, so the password is the only change.
	aclBody, _, _, err := svc.render(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, aclPath, aclBody)

	preview, err := svc.Preview(context.Background(), "operator")
	if err != nil {
		t.Fatalf("Preview returned error: %v", err)
	}
	if !preview.HasChanges {
		t.Error("HasChanges = false, want true: the operator could not apply the new password")
	}
	deployment, err := svc.Apply(context.Background(), "operator", preview.RevisionID)
	if err != nil {
		t.Fatalf("Apply returned error: %v", err)
	}
	if deployment.Status != "active_verified" {
		t.Errorf("status = %q, want active_verified", deployment.Status)
	}
	entries, err := mosquitto.ParsePasswdFile(applier.callAt(0).passwdBody)
	if err != nil || len(entries) != 1 {
		t.Fatalf("applied passwd entries = %v, error = %v; want one entry", entries, err)
	}
	if ok, _ := mosquitto.VerifyPassword(entries[0].Hash, "new-password"); !ok {
		t.Error("the applied hash does not match the configured password")
	}
}
