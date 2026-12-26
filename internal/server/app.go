package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"io/fs"

	"github.com/fgjcarlos/mcm/internal/acl"
	"github.com/fgjcarlos/mcm/internal/alerting"
	"github.com/fgjcarlos/mcm/internal/auth"
	"github.com/fgjcarlos/mcm/internal/brokerlog"
	"github.com/fgjcarlos/mcm/internal/certificate"
	"github.com/fgjcarlos/mcm/internal/config"
	"github.com/fgjcarlos/mcm/internal/deploy"
	"github.com/fgjcarlos/mcm/internal/listener"
	listenerwriter "github.com/fgjcarlos/mcm/internal/listener/writer"
	"github.com/fgjcarlos/mcm/internal/metrics"
	"github.com/fgjcarlos/mcm/internal/mosquitto"
	"github.com/fgjcarlos/mcm/internal/mosquitto/catalog"
	"github.com/fgjcarlos/mcm/internal/mosquitto/certs"
	"github.com/fgjcarlos/mcm/internal/mosquitto/listeners"
	"github.com/fgjcarlos/mcm/internal/storage"
)

type contextKey string

const currentUserContextKey contextKey = "current_user"

// App wires the HTTP API to storage and auth dependencies.
type App struct {
	store                *storage.Store
	aclStore             acl.Store
	tokens               *auth.TokenManager
	brokerEvents         *BrokerEventHub
	schemaCache          *jsonSchemaCache
	alerts               *alerting.WebhookAlerter
	metrics              *metrics.Registry
	mosquitto            config.MosquittoConfig
	cfg                  config.Config
	deploySvc            deployServicer
	brokerCfgSvc         brokerConfigServicer
	brokerCfgCatalog     *catalog.Catalog
	bridgeSvc            bridgeServicer
	pluginSvc            pluginServicer
	dynsecSvc            dynSecServicer
	listenerSvc          *listener.ListenerService
	certificateSvc       *certificate.Service
	loginLockoutWindow   time.Duration
	loginMaxAttempts     int
	auditRetention       time.Duration
	securityRetention    time.Duration
	setupTokenDigest     [32]byte
	setupTokenConfigured bool
	trustedProxies       []*net.IPNet
	frontendFS           fs.FS
	logger               *slog.Logger
	now                  func() time.Time
	lookupMQTTUser       func(context.Context, int64) (storage.MQTTUser, error)
	brokerLogLimits      brokerlog.Limits
	brokerLogStateMu     sync.RWMutex
	brokerLogAvailable   bool
	brokerLogReason      string
	brokerLogEntries     []brokerlog.Entry

	// loginMFAMu serializes the second login step.
	loginMFAMu sync.Mutex

	// userPasswords holds cleartext MQTT passwords in memory keyed by
	// username. Populated by handleCreateMQTTUser when a new user is
	// created (so the deploy verifier can authenticate as that user
	// during the post-apply positive+negative tests). Never persisted;
	// lost on restart, which is acceptable because issue #293 requires
	// the verifier to run during the same process lifetime as the
	// apply that produced the rendered config.
	//
	// The operator-visible consequence of that contract (issue #339): a
	// deploy after a restart of MCM cannot verify the activation as the
	// affected user, because the cleartext password of that user is
	// gone. The deploy then verifies with the managed service account as
	// an operational fallback and its deployment message names the cause
	// and the remedy: reset the password of that user and apply again
	// immediately.
	userPasswords   map[string]string
	userPasswordsMu sync.RWMutex
}

// New creates an HTTP app configured for the auth MVP. logger may be nil; the
// app will fall back to slog.Default() in that case.
func New(cfg config.Config, store *storage.Store, logger *slog.Logger) (*App, error) {
	if logger == nil {
		logger = slog.Default()
	}
	ttl, err := time.ParseDuration(cfg.Auth.TokenTTL)
	if err != nil {
		return nil, fmt.Errorf("parse auth token ttl: %w", err)
	}
	metricsRetention, err := time.ParseDuration(cfg.Metrics.BrokerRetention)
	if err != nil {
		return nil, fmt.Errorf("parse broker metrics retention: %w", err)
	}
	auditRetention, err := time.ParseDuration(cfg.Metrics.AuditRetention)
	if err != nil {
		return nil, fmt.Errorf("parse audit event retention: %w", err)
	}
	securityRetention, err := time.ParseDuration(cfg.Metrics.SecurityRetention)
	if err != nil {
		return nil, fmt.Errorf("parse security event retention: %w", err)
	}
	loginLockoutWindow, err := time.ParseDuration(cfg.Auth.LoginLockout.Window)
	if err != nil {
		return nil, fmt.Errorf("parse auth login lockout window: %w", err)
	}
	trustedProxies, err := parseTrustedProxies(cfg.HTTP.TrustedProxies)
	if err != nil {
		return nil, fmt.Errorf("parse http trusted proxies: %w", err)
	}

	mcmMetrics := metrics.New()
	brokerEvents := NewBrokerEventHub()
	brokerEvents.SetPersistence(store, metricsRetention)
	brokerEvents.SetMetrics(mcmMetrics)

	composeReader := deploy.NewComposePortsReader(os.ReadFile, time.Now)
	composeReader.Configure(cfg.Mosquitto.ComposePath, cfg.Mosquitto.ComposeService)
	restartRunner := brokerRestartRunner(cfg.Mosquitto)

	app := &App{
		store:                store,
		aclStore:             store.ACLStore(),
		tokens:               auth.NewTokenManager(cfg.Auth.JWTSecret, ttl),
		brokerEvents:         brokerEvents,
		brokerLogLimits:      brokerlog.DefaultLimits(),
		brokerLogReason:      initialBrokerLogReason(cfg.Mosquitto.LogPath),
		schemaCache:          &jsonSchemaCache{},
		alerts:               alerting.NewWebhookAlerter(cfg.Alerting, logger),
		metrics:              mcmMetrics,
		mosquitto:            cfg.Mosquitto,
		cfg:                  cfg,
		loginLockoutWindow:   loginLockoutWindow,
		loginMaxAttempts:     cfg.Auth.LoginLockout.MaxAttempts,
		auditRetention:       auditRetention,
		securityRetention:    securityRetention,
		setupTokenDigest:     sha256.Sum256([]byte(cfg.Auth.SetupToken)),
		setupTokenConfigured: cfg.Auth.SetupToken != "",
		trustedProxies:       trustedProxies,
		logger:               logger,
		now:                  time.Now,
		lookupMQTTUser:       store.GetMQTTUser,
		userPasswords:        make(map[string]string),
	}
	listenerOpts := []listener.ListenerServiceOption{}
	if cfg.Mosquitto.ConfigDir != "" {
		listenerConfPath := filepath.Join(cfg.Mosquitto.ConfigDir, "mosquitto.conf")
		listenerOpts = append(listenerOpts, listener.WithListenerConfWriter(newListenerConfWriterAdapter(listenerwriter.New(listenerConfPath))))
	}
	// Issue #300: the directive catalog gates the per-listener TLS
	// directives. Without it the listener service refuses every certificate
	// binding, because it cannot prove that the broker understands the
	// directives it would render.
	//
	// The catalog is not published here: the broker-config surface keeps
	// its own contract of being disabled until Run wires the service.
	brokerCatalog, catalogErr := catalog.LoadVersion("2.0")
	if catalogErr == nil {
		listenerOpts = append(listenerOpts, listener.WithListenerCatalog(brokerCatalog))
	}
	// Issue #300: the certificate surface needs a directory MCM can write
	// the material into. Without a broker config dir there is no shared
	// volume to store the certificates, so the surface stays disabled.
	if cfg.Mosquitto.ConfigDir != "" {
		certsRoot := filepath.Join(cfg.Mosquitto.ConfigDir, "certs")
		brokerConfigDir := strings.TrimSpace(cfg.Mosquitto.BrokerConfigDir)
		if brokerConfigDir == "" {
			brokerConfigDir = defaultBrokerConfigDir
		}
		certificateOpts := []certificate.ServiceOption{
			certificate.WithCertificateAudit(app.recordListenerAudit),
			certificate.WithCertificateBindings(store),
			certificate.WithBrokerHost(cfg.Mosquitto.Host),
			certificate.WithBrokerCertsDir(filepath.Join(brokerConfigDir, "certs")),
		}
		if restartRunner != nil {
			certificateOpts = append(certificateOpts, certificate.WithCertificateRestarter(certificateRestartAdapter{
				runner: restartRunner,
				target: cfg.Mosquitto.ComposeService,
			}))
		}
		app.certificateSvc = certificate.NewService(certs.NewStore(certsRoot), store, certificateOpts...)
		listenerOpts = append(listenerOpts, listener.WithListenerCertificateResolver(app.certificateSvc))
	}
	app.listenerSvc = listener.NewListenerService(store, composeReader, restartRunner, app.recordListenerAudit, listenerOpts...)
	return app, nil
}

// defaultBrokerConfigDir is the broker-side configuration directory used when
// the operator does not pin one.
const defaultBrokerConfigDir = "/mosquitto/config"

// brokerRestartRunner returns how this deployment restarts the broker, or nil
// when it cannot. The Compose file wins when it is configured; otherwise the
// deploy applier restarts the broker with the mechanism the bridges and the
// plugins already use.
func brokerRestartRunner(cfg config.MosquittoConfig) listener.ListenerRestartRunner {
	if cfg.Deploy.Mode == "" {
		return nil
	}
	if cfg.ComposePath != "" {
		return listener.DockerComposeRestartRunner{ComposePath: cfg.ComposePath, ServiceName: cfg.ComposeService}
	}
	if restarter, ok := buildApplier(cfg.Deploy).(mosquitto.BrokerRestarter); ok && restarter.CanRestart() {
		return applierRestartRunner{restarter: restarter}
	}
	return nil
}

// applierRestartRunner restarts the broker through the deploy applier, which
// already knows its target.
type applierRestartRunner struct {
	restarter mosquitto.BrokerRestarter
}

// Restart restarts the configured broker.
func (r applierRestartRunner) Restart(ctx context.Context, _ string) error {
	return r.restarter.RestartBroker(ctx)
}

// certificateRestartAdapter adapts the listener restart runner to the
// certificate service contract.
type certificateRestartAdapter struct {
	runner listener.ListenerRestartRunner
	target string
}

// Restart restarts the broker so it serves the new certificate material.
func (a certificateRestartAdapter) Restart(ctx context.Context) error {
	return a.runner.Restart(ctx, a.target)
}

// newListenerConfWriterAdapter wraps the writer package's full
// Rendered-returning Writer into the simpler listener.ListenerConfWriter
// interface used by Apply. The adapter intentionally drops the Rendered
// detail: Apply only needs the write to succeed or fail — the rendered
// text is already surfaced to operators through the listener preview.
func newListenerConfWriterAdapter(w *listenerwriter.FileWriter) listener.ListenerConfWriter {
	return listenerWriterAdapter{w: w}
}

type listenerWriterAdapter struct {
	w *listenerwriter.FileWriter
}

func (a listenerWriterAdapter) Read() ([]listeners.ListenerSpec, []string, error) {
	return a.w.Read()
}

func (a listenerWriterAdapter) Write(specs []listeners.ListenerSpec) error {
	_, err := a.w.Write(specs)
	return err
}

func (a listenerWriterAdapter) Snapshot() ([]byte, error) {
	return a.w.Snapshot()
}

func (a listenerWriterAdapter) Restore(snapshot []byte) error {
	return a.w.Restore(snapshot)
}

// BootstrapAdmin creates the configured bootstrap admin if no admin users exist yet.
func (a *App) BootstrapAdmin(ctx context.Context, cfg config.Config) error {
	count, err := a.store.CountActiveAdminUsers(ctx)
	if err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	if cfg.Auth.BootstrapAdmin.Username == "" || cfg.Auth.BootstrapAdmin.Password == "" {
		return nil
	}

	passwordHash, err := auth.HashPassword(cfg.Auth.BootstrapAdmin.Password)
	if err != nil {
		return fmt.Errorf("hash bootstrap admin password: %w", err)
	}

	_, err = a.store.CreateAdminUser(ctx, storage.CreateAdminUserParams{
		Username:     cfg.Auth.BootstrapAdmin.Username,
		PasswordHash: passwordHash,
		Role:         string(auth.RoleAdmin),
	})
	if err != nil {
		return fmt.Errorf("create bootstrap admin user: %w", err)
	}

	return nil
}

func (a *App) loadCurrentUser(ctx context.Context, claims auth.UserClaims) (storage.AdminUser, error) {
	user, err := a.store.GetAdminUserByID(ctx, claims.UserID)
	if err != nil {
		return storage.AdminUser{}, err
	}
	if user.Disabled {
		return storage.AdminUser{}, storage.ErrUserNotFound
	}
	if claims.SessionVersion != user.SessionVersion && (claims.SessionID == "" || claims.SessionID != user.KeptSession) {
		return storage.AdminUser{}, storage.ErrUserNotFound
	}
	revoked, err := a.store.SessionRevoked(ctx, claims.SessionID)
	if err != nil {
		return storage.AdminUser{}, err
	}
	if revoked {
		return storage.AdminUser{}, storage.ErrUserNotFound
	}
	return user, nil
}

// StartEventRetentionPruner periodically enforces bounded retention for durable audit and security event tables.
func (a *App) StartEventRetentionPruner(ctx context.Context) {
	if a.store == nil {
		return
	}
	a.pruneEventRetention(ctx)
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.pruneEventRetention(ctx)
		}
	}
}

func (a *App) pruneEventRetention(ctx context.Context) {
	now := a.now().UTC()
	if a.auditRetention > 0 {
		if deleted, err := a.store.PruneAuditEvents(ctx, now.Add(-a.auditRetention)); err != nil {
			a.logger.Warn("prune audit events failed", "err", err)
		} else if deleted > 0 {
			a.logger.Info("pruned audit events", "deleted", deleted)
		}
	}
	if a.securityRetention > 0 {
		if deleted, err := a.store.PruneSecurityEvents(ctx, now.Add(-a.securityRetention)); err != nil {
			a.logger.Warn("prune security events failed", "err", err)
		} else if deleted > 0 {
			a.logger.Info("pruned security events", "deleted", deleted)
		}
	}
}

// Handler returns the configured HTTP handler tree.
//
// CleartextPassword implements deploy.CleartextPasswordLookup so the
// deploy verifier can authenticate as a non-service user during the
// post-apply verification (issue #293). Returns the cleartext only if
// it was stored in memory by a prior handleCreateMQTTUser call in the
// same process lifetime.
//
// The operator-visible consequence of that contract (issue #339): after a
// restart of MCM the cleartext password of a user is gone, so a deploy
// cannot verify the activation as that user. The deploy falls back to the
// managed service account (an operational fallback that does not prove the
// client policy semantics of that user) and its deployment message tells
// the operator to reset the password of that user and apply again
// immediately.
func (a *App) CleartextPassword(username string) (string, bool) {
	if username == "" || a.userPasswords == nil {
		return "", false
	}
	a.userPasswordsMu.RLock()
	defer a.userPasswordsMu.RUnlock()
	pw, ok := a.userPasswords[username]
	return pw, ok
}

// rememberMQTTPassword stores the cleartext MQTT password in memory so
// the deploy verifier can use it later. Called by handleCreateMQTTUser
// after the user is persisted. Never logged or persisted.
func (a *App) rememberMQTTPassword(username, password string) {
	if username == "" || password == "" {
		return
	}
	a.userPasswordsMu.Lock()
	defer a.userPasswordsMu.Unlock()
	a.userPasswords[username] = password
}

// forgetMQTTPassword removes the cleartext for a username from the
// in-memory store. Called when a user is deleted or disabled so the
// cleartext does not outlive the user.
func (a *App) forgetMQTTPassword(username string) {
	if username == "" || a.userPasswords == nil {
		return
	}
	a.userPasswordsMu.Lock()
	defer a.userPasswordsMu.Unlock()
	delete(a.userPasswords, username)
}

// Body-size limiting: the entire mux is wrapped with withBodyLimit so every route —
// including pre-auth endpoints such as POST /api/v1/auth/login — enforces the 1 MiB
// cap. Routes that carry no body (GET /healthz, GET /metrics, GET /api/v1/broker/events
// WebSocket upgrade) are unaffected because http.MaxBytesReader is a no-op when
// nothing is read from the body.
func (a *App) Handler() http.Handler {
	aclAPI := &aclAPI{
		store:                 a.aclStore,
		audit:                 a.recordAuditFromRequest,
		recordSecurityFailure: a.recordSecurityFailure,
		recordSecurityChange:  a.recordSecurityChange,
	}
	// The listeners own the ACL file of their scope: MCM points a listener
	// at the file it writes and removes the option again when the last
	// scoped rule of the listener is gone.
	if a.mosquitto.Deploy.ACLPath != "" {
		aclAPI.scopeSync = &aclScopeSync{
			store:   a.store,
			rules:   a.aclStore,
			aclPath: a.mosquitto.Deploy.ACLPath,
		}
	}

	// The native ACL surface: the scopes a rule can belong to, the ACL
	// sources MCM adopted and the effective permissions of an identity.
	scopeAPI := &aclScopeAPI{
		store:                 a.aclStore,
		listeners:             a.store,
		users:                 a.store,
		sources:               a.store,
		aclPath:               a.mosquitto.Deploy.ACLPath,
		audit:                 a.recordAuditFromRequest,
		recordSecurityFailure: a.recordSecurityFailure,
	}
	if svc, ok := a.deploySvc.(interface {
		PerListenerSettingsEnabled(context.Context) (bool, error)
	}); ok {
		scopeAPI.perListenerSettings = svc.PerListenerSettingsEnabled
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /livez", aclAPI.handleLivez)
	mux.HandleFunc("GET /healthz", aclAPI.handleHealthz)
	mux.HandleFunc("GET /readyz", a.handleReadyz)
	mux.Handle("GET /metrics", a.metrics.Handler())
	mux.Handle("GET /api/v1/acls", a.requireRole(auth.RoleAuditor, http.HandlerFunc(aclAPI.handleListRules)))
	mux.Handle("POST /api/v1/acls", a.requireRole(auth.RoleOperator, http.HandlerFunc(aclAPI.handleCreateRule)))
	mux.Handle("PUT /api/v1/acls/{id}", a.requireRole(auth.RoleOperator, http.HandlerFunc(aclAPI.handleUpdateRule)))
	mux.Handle("DELETE /api/v1/acls/{id}", a.requireRole(auth.RoleOperator, http.HandlerFunc(aclAPI.handleDeleteRule)))
	mux.Handle("GET /api/v1/acls/scopes", a.requireRole(auth.RoleAuditor, http.HandlerFunc(scopeAPI.handleListScopes)))
	mux.Handle("GET /api/v1/acls/source", a.requireRole(auth.RoleAuditor, http.HandlerFunc(scopeAPI.handleGetSource)))
	mux.Handle("POST /api/v1/acls/source/adopt", a.requireRole(auth.RoleOperator, http.HandlerFunc(scopeAPI.handleAdoptSource)))
	mux.Handle("GET /api/v1/acls/effective", a.requireRole(auth.RoleAuditor, http.HandlerFunc(scopeAPI.handleEffective)))
	mux.Handle("POST /api/v1/acls/effective/simulate", a.requireRole(auth.RoleAuditor, http.HandlerFunc(scopeAPI.handleSimulate)))
	mux.HandleFunc("GET /api/v1/auth/setup", a.handleSetupStatus)
	mux.HandleFunc("POST /api/v1/auth/setup", a.handleSetup)
	mux.HandleFunc("POST /api/v1/auth/login", a.handleLogin)
	mux.HandleFunc("POST /api/v1/auth/login/mfa", a.handleLoginMFA)
	mux.Handle("POST /api/v1/auth/logout", a.requireAuth(http.HandlerFunc(a.handleLogout)))
	mux.Handle("GET /api/v1/auth/me", a.requireAuth(http.HandlerFunc(a.handleCurrentUser)))
	mux.Handle("POST /api/v1/auth/mfa/setup", a.requireAuth(http.HandlerFunc(a.handleMFASetup)))
	mux.Handle("POST /api/v1/auth/mfa/step-up", a.requireAuth(http.HandlerFunc(a.handleMFAStepUp)))
	mux.Handle("POST /api/v1/auth/mfa/verify", a.requireAuth(http.HandlerFunc(a.handleMFAVerify)))
	mux.Handle("DELETE /api/v1/auth/mfa", a.requireAuth(http.HandlerFunc(a.handleMFADisable)))
	mux.Handle("GET /api/v1/admin-users", a.requireRole(auth.RoleAuditor, http.HandlerFunc(a.handleListAdminUsers)))
	mux.Handle("POST /api/v1/admin-users", a.requireRole(auth.RoleAdmin, a.requireRecentMFA(http.HandlerFunc(a.handleCreateAdminUser))))
	mux.Handle("GET /api/v1/admin-users/{id}", a.requireRole(auth.RoleAuditor, http.HandlerFunc(a.handleGetAdminUser)))
	mux.Handle("PUT /api/v1/admin-users/{id}", a.requireRole(auth.RoleAdmin, a.requireRecentMFA(http.HandlerFunc(a.handleUpdateAdminUser))))
	mux.Handle("DELETE /api/v1/admin-users/{id}", a.requireRole(auth.RoleAdmin, a.requireRecentMFA(http.HandlerFunc(a.handleDeleteAdminUser))))
	mux.Handle("POST /api/v1/admin-users/{id}/reset-password", a.requireRole(auth.RoleAdmin, a.requireRecentMFA(http.HandlerFunc(a.handleResetAdminUserPassword))))
	mux.Handle("GET /api/v1/json-schemas", a.requireRole(auth.RoleAuditor, http.HandlerFunc(a.handleListJSONSchemas)))
	mux.Handle("POST /api/v1/json-schemas", a.requireRole(auth.RoleOperator, http.HandlerFunc(a.handleCreateJSONSchema)))
	mux.Handle("PUT /api/v1/json-schemas/{id}", a.requireRole(auth.RoleOperator, http.HandlerFunc(a.handleUpdateJSONSchema)))
	mux.Handle("DELETE /api/v1/json-schemas/{id}", a.requireRole(auth.RoleOperator, http.HandlerFunc(a.handleDeleteJSONSchema)))
	mux.Handle("GET /api/v1/audit-events", a.requireRole(auth.RoleAuditor, http.HandlerFunc(a.handleListAuditEvents)))
	mux.Handle("GET /api/v1/security/events", a.requireRole(auth.RoleAuditor, http.HandlerFunc(a.handleSecurityEvents)))
	mux.HandleFunc("GET /api/v1/status", a.handleStatus)
	mux.Handle("GET /api/v1/broker/diagnostics", a.requireRole(auth.RoleAuditor, http.HandlerFunc(a.handleBrokerDiagnostics)))
	mux.HandleFunc("GET /api/v1/broker/events", a.handleBrokerEvents)
	mux.Handle("GET /api/v1/mqtt-users", a.requireRole(auth.RoleAuditor, http.HandlerFunc(a.handleListMQTTUsers)))
	mux.Handle("POST /api/v1/mqtt-users", a.requireRole(auth.RoleOperator, http.HandlerFunc(a.handleCreateMQTTUser)))
	mux.Handle("GET /api/v1/mqtt-users/{id}", a.requireRole(auth.RoleAuditor, http.HandlerFunc(a.handleGetMQTTUser)))
	mux.Handle("PUT /api/v1/mqtt-users/{id}", a.requireRole(auth.RoleOperator, http.HandlerFunc(a.handleUpdateMQTTUser)))
	mux.Handle("DELETE /api/v1/mqtt-users/{id}", a.requireRole(auth.RoleOperator, http.HandlerFunc(a.handleDeleteMQTTUser)))
	mux.Handle("POST /api/v1/mqtt-users/{id}/reset-password", a.requireRole(auth.RoleOperator, http.HandlerFunc(a.handleResetMQTTUserPassword)))
	if a.deploySvc != nil {
		dAPI := &deployAPI{svc: a.deploySvc}
		mux.Handle("GET /api/v1/deployments", a.requireRole(auth.RoleAuditor, http.HandlerFunc(dAPI.handleList)))
		mux.Handle("POST /api/v1/deployments/preview", a.requireRole(auth.RoleOperator, http.HandlerFunc(dAPI.handlePreview)))
		mux.Handle("POST /api/v1/deployments/apply", a.requireRole(auth.RoleAdmin, a.requireRecentMFA(withLongResponse(http.HandlerFunc(dAPI.handleApply)))))
	}
	if a.listenerSvc != nil {
		lAPI := &listenerAPI{svc: a.listenerSvc}
		mux.Handle("GET /api/v1/listeners", a.requireRole(auth.RoleViewer, http.HandlerFunc(lAPI.handleList)))
		mux.Handle("POST /api/v1/listeners/preview", a.requireRole(auth.RoleOperator, http.HandlerFunc(lAPI.handlePreview)))
		mux.Handle("POST /api/v1/listeners/apply", a.requireRole(auth.RoleAdmin, a.requireRecentMFA(withLongResponse(http.HandlerFunc(lAPI.handleApply)))))
	}
	if a.certificateSvc != nil {
		cAPI := &certificateAPI{svc: a.certificateSvc}
		mux.Handle("GET /api/v1/broker/certificates", a.requireRole(auth.RoleAuditor, http.HandlerFunc(cAPI.handleList)))
		mux.Handle("POST /api/v1/broker/certificates/profiles/{name}/revisions", a.requireRole(auth.RoleOperator, http.HandlerFunc(cAPI.handleCreateRevision)))
		mux.Handle("POST /api/v1/broker/certificates/preview", a.requireRole(auth.RoleOperator, http.HandlerFunc(cAPI.handlePreview)))
		mux.Handle("POST /api/v1/broker/certificates/apply", a.requireRole(auth.RoleAdmin, a.requireRecentMFA(withLongResponse(http.HandlerFunc(cAPI.handleApply)))))
	}
	{
		bAPI := a.brokerConfigAPI()
		mux.Handle("GET /api/v1/broker/config", a.requireRole(auth.RoleAuditor, http.HandlerFunc(bAPI.handleGet)))
		mux.Handle("POST /api/v1/broker/config/import", a.requireRole(auth.RoleOperator, http.HandlerFunc(bAPI.handleImport)))
		mux.Handle("POST /api/v1/broker/config/preview", a.requireRole(auth.RoleOperator, http.HandlerFunc(bAPI.handleImport)))
		mux.Handle("POST /api/v1/broker/config/adopt", a.requireRole(auth.RoleAdmin, http.HandlerFunc(bAPI.handleAdopt)))
		mux.Handle("POST /api/v1/broker/config/apply", a.requireRole(auth.RoleAdmin, a.requireRecentMFA(withLongResponse(http.HandlerFunc(bAPI.handleApply)))))
		mux.Handle("GET /api/v1/broker/config/catalog", a.requireRole(auth.RoleAuditor, http.HandlerFunc(bAPI.handleCatalog)))
		mux.Handle("GET /api/v1/broker/config/support-matrix", a.requireRole(auth.RoleAuditor, http.HandlerFunc(bAPI.handleSupportMatrix)))
		mux.Handle("GET /api/v1/broker/settings", a.requireRole(auth.RoleAuditor, http.HandlerFunc(bAPI.handleGetSettings)))
		mux.Handle("POST /api/v1/broker/settings/preview", a.requireRole(auth.RoleOperator, http.HandlerFunc(bAPI.handlePreviewSettings)))

		// Issue #305: revision history, recovery to a new preview, and
		// root-configuration copies. Recovery and copies change what the
		// broker serves, so they require admin and recent MFA.
		mux.Handle("GET /api/v1/broker/config/revisions", a.requireRole(auth.RoleAuditor, http.HandlerFunc(a.handleBrokerConfigRevisions)))
		mux.Handle("POST /api/v1/broker/config/revisions/{id}/recover", a.requireRole(auth.RoleAdmin, a.requireRecentMFA(withLongResponse(http.HandlerFunc(a.handleBrokerConfigRecover)))))
		mux.Handle("GET /api/v1/broker/config/copy", a.requireRole(auth.RoleAdmin, a.requireRecentMFA(http.HandlerFunc(a.handleBrokerConfigExport))))
		mux.Handle("POST /api/v1/broker/config/copy", a.requireRole(auth.RoleAdmin, a.requireRecentMFA(http.HandlerFunc(a.handleBrokerConfigCopyImport))))
	}
	{
		brAPI := &bridgeAPI{svc: a.bridgeSvc}
		mux.Handle("GET /api/v1/broker/bridges", a.requireRole(auth.RoleAuditor, http.HandlerFunc(brAPI.handleList)))
		mux.Handle("POST /api/v1/broker/bridges/preview", a.requireRole(auth.RoleOperator, http.HandlerFunc(brAPI.handlePreview)))
		mux.Handle("POST /api/v1/broker/bridges/apply", a.requireRole(auth.RoleAdmin, a.requireRecentMFA(withLongResponse(http.HandlerFunc(brAPI.handleApply)))))

		// Issue #304: the plugin surface and the dynamic security
		// surface. The plugin catalog is readable by an auditor, the
		// preview needs an operator and the apply needs an admin.
		plAPI := &pluginAPI{svc: a.pluginSvc}
		mux.Handle("GET /api/v1/broker/plugins", a.requireRole(auth.RoleAuditor, http.HandlerFunc(plAPI.handleList)))
		mux.Handle("POST /api/v1/broker/plugins/preview", a.requireRole(auth.RoleOperator, http.HandlerFunc(plAPI.handlePreview)))
		mux.Handle("POST /api/v1/broker/plugins/apply", a.requireRole(auth.RoleAdmin, a.requireRecentMFA(withLongResponse(http.HandlerFunc(plAPI.handleApply)))))

		dsAPI := &dynSecAPI{svc: a.dynsecSvc}
		mux.Handle("GET /api/v1/broker/dynsec", a.requireRole(auth.RoleAuditor, http.HandlerFunc(dsAPI.handleGet)))
		mux.Handle("POST /api/v1/broker/dynsec/preview", a.requireRole(auth.RoleOperator, http.HandlerFunc(dsAPI.handlePreview)))
		mux.Handle("POST /api/v1/broker/dynsec/apply", a.requireRole(auth.RoleAdmin, a.requireRecentMFA(withLongResponse(http.HandlerFunc(dsAPI.handleApply)))))
		mux.Handle("POST /api/v1/broker/dynsec/adopt", a.requireRole(auth.RoleAdmin, a.requireRecentMFA(withLongResponse(http.HandlerFunc(dsAPI.handleAdopt)))))
	}
	mux.Handle("GET /api/v1/settings", a.requireRole(auth.RoleAdmin, http.HandlerFunc(a.handleSettings)))
	// Without this route the SPA fallback below answers an unknown API path
	// (or a known one with the wrong method) with 200 and index.html, which
	// hides a broken call from the client.
	mux.HandleFunc("/api/", handleUnknownAPIRoute)
	if a.frontendFS != nil {
		mux.Handle("/", spaHandler(a.frontendFS))
	}
	// The panic recovery sits closest to the handlers: it turns a bug in a
	// handler into a normal JSON error instead of a connection the client
	// cannot read. The security headers and the CORS headers still wrap it,
	// so the answer of the recovery is a well-formed response.
	return withSecurityHeaders(withCORS(withBodyLimit(withPanicRecovery(mux, a.logger), apiBodyLimitBytes), a.cfg.HTTP.CORS.AllowedOrigins))
}

type statusResponse struct {
	Broker brokerStatusResponse `json:"broker"`
}

type brokerStatusResponse struct {
	Status     string                `json:"status"`
	ObservedAt time.Time             `json:"observed_at"`
	Target     brokerTargetResponse  `json:"target"`
	Metrics    brokerMetricsResponse `json:"metrics"`
}

type brokerTargetResponse struct {
	Host       string `json:"host"`
	Port       int    `json:"port"`
	Address    string `json:"address"`
	TLSEnabled bool   `json:"tls_enabled"`
}

type brokerMetricsResponse struct {
	EventSubscribers int                  `json:"event_subscribers"`
	StatusEvents     uint64               `json:"status_events"`
	TopicMessages    uint64               `json:"topic_messages"`
	LastMessageAt    *time.Time           `json:"last_message_at,omitempty"`
	Traffic          BrokerTrafficMetrics `json:"traffic"`
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type adminUserRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Disabled bool   `json:"disabled"`
	Role     string `json:"role"`
}

type jsonSchemaRequest struct {
	Name        string          `json:"name"`
	TopicFilter string          `json:"topic_filter"`
	Schema      json.RawMessage `json:"schema"`
	Description string          `json:"description"`
	Enabled     bool            `json:"enabled"`
}

type loginResponse struct {
	Token        string            `json:"token,omitempty"`
	ExpiresAt    time.Time         `json:"expires_at,omitempty"`
	User         adminUserResponse `json:"user,omitzero"`
	MFARequired  bool              `json:"mfa_required,omitempty"`
	MFAChallenge string            `json:"mfa_challenge,omitempty"`
}

type adminUserResponse struct {
	ID         int64     `json:"id"`
	Username   string    `json:"username"`
	Disabled   bool      `json:"disabled"`
	Role       string    `json:"role"`
	MFAEnabled bool      `json:"mfa_enabled"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// adminUserWithPasswordResponse carries a generated password. It is the only
// time the password is readable.
type adminUserWithPasswordResponse struct {
	adminUserResponse
	Password string `json:"password"`
}

type errorResponse struct {
	Error   string   `json:"error"`
	Details []string `json:"details,omitempty"`
}

func (a *App) handleStatus(w http.ResponseWriter, r *http.Request) {
	snapshot := a.brokerEvents.Snapshot()
	address := net.JoinHostPort(a.mosquitto.Host, strconv.Itoa(a.mosquitto.Port))

	writeJSON(w, http.StatusOK, statusResponse{
		Broker: brokerStatusResponse{
			Status:     snapshot.Status.Status,
			ObservedAt: snapshot.Status.ObservedAt,
			Target: brokerTargetResponse{
				Host:       a.mosquitto.Host,
				Port:       a.mosquitto.Port,
				Address:    address,
				TLSEnabled: a.mosquitto.TLS.Enabled,
			},
			Metrics: brokerMetricsResponse{
				EventSubscribers: snapshot.EventSubscribers,
				StatusEvents:     snapshot.StatusEvents,
				TopicMessages:    snapshot.TopicMessages,
				LastMessageAt:    snapshot.LastMessageAt,
				Traffic:          snapshot.Traffic,
			},
		},
	})
}

func (a *App) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if err := a.store.Ping(r.Context()); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"status": "not_ready",
			"error":  "database unavailable",
		})
		return
	}

	if snapshot := a.brokerEvents.Snapshot(); snapshot.Status.Status != "connected" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"status": "not_ready",
			"error":  "broker unavailable",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		if isMaxBytesError(err) {
			writeJSON(w, http.StatusRequestEntityTooLarge, errorResponse{Error: "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid request body"})
		return
	}
	username := strings.TrimSpace(req.Username)
	if username == "" || req.Password == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "username and password are required"})
		return
	}

	if a.enforceLoginLockout(w, r, username) {
		return
	}

	user, err := a.store.GetAdminUserByUsername(r.Context(), username)
	if errors.Is(err, storage.ErrUserNotFound) {
		a.recordSecurityFailure(r, "admin_login_failed", "invalid_credentials", username)
		a.recordLoginAttempt(r, username, false)
		writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "invalid credentials"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
		return
	}
	if user.Disabled {
		a.recordSecurityFailure(r, "admin_login_failed", "disabled_user", user.Username)
		a.recordLoginAttempt(r, user.Username, false)
		writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "user is disabled"})
		return
	}

	match, err := auth.VerifyPassword(user.PasswordHash, req.Password)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
		return
	}
	if !match {
		a.recordSecurityFailure(r, "admin_login_failed", "invalid_credentials", user.Username)
		a.recordLoginAttempt(r, user.Username, false)
		writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "invalid credentials"})
		return
	}

	if user.MFAEnabled {
		// Password is correct but MFA is required; issue a short-lived challenge
		// that the second-step endpoint exchanges for a real access token.
		challenge, err := a.tokens.IssueMFAChallenge(user.ID, user.Username, user.SessionVersion, mfaChallengeTTL, a.now().UTC())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
			return
		}
		// The password attempt itself is recorded as a success here so the IP/username
		// brute-force counter does not punish a user mid-MFA prompt. The MFA verify
		// step has its own audit + security events.
		a.recordLoginAttempt(r, user.Username, true)
		writeJSON(w, http.StatusOK, loginResponse{
			MFARequired:  true,
			MFAChallenge: challenge,
		})
		return
	}

	userRole, err := auth.ParseRole(user.Role, auth.RoleAdmin)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
		return
	}
	token, expiresAt, err := a.tokens.Issue(user.ID, user.Username, userRole, user.SessionVersion, a.now().UTC())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
		return
	}

	a.recordLoginAttempt(r, user.Username, true)
	a.resetFailedLoginAttempts(r, user.Username)

	writeJSON(w, http.StatusOK, loginResponse{
		Token:     token,
		ExpiresAt: expiresAt,
		User:      toAdminUserResponse(user),
	})
}

// handleLogout ends the session of the request on the server: its token stops
// working even if somebody kept a copy.
func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	claims, _ := currentUserFromContext(r.Context())
	if err := a.store.RevokeSession(r.Context(), claims.SessionID, claims.ExpiresAt, a.now().UTC()); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
		return
	}
	// This closes every live view of the user. The ones of other sessions
	// connect again by themselves.
	if a.brokerEvents != nil {
		a.brokerEvents.RevokeUser(claims.UserID)
	}
	a.recordAuditFromRequest(r, "auth.logout", "admin_user", strconv.FormatInt(claims.UserID, 10), "success", map[string]any{"username": claims.Username})
	w.WriteHeader(http.StatusNoContent)
}

const mfaChallengeTTL = 5 * time.Minute

type loginMFARequest struct {
	Challenge string `json:"mfa_challenge"`
	Code      string `json:"code"`
}

func (a *App) handleLoginMFA(w http.ResponseWriter, r *http.Request) {
	var req loginMFARequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		if isMaxBytesError(err) {
			writeJSON(w, http.StatusRequestEntityTooLarge, errorResponse{Error: "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid request body"})
		return
	}
	challenge := strings.TrimSpace(req.Challenge)
	code := strings.TrimSpace(req.Code)
	if challenge == "" || code == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "mfa_challenge and code are required"})
		return
	}

	claimed, err := a.tokens.VerifyMFAChallenge(challenge, a.now().UTC())
	if err != nil {
		a.recordSecurityFailure(r, "admin_login_failed", "invalid_mfa_challenge", "")
		writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "invalid credentials"})
		return
	}

	user, err := a.store.GetAdminUserByID(r.Context(), claimed.UserID)
	if errors.Is(err, storage.ErrUserNotFound) || (err == nil && user.SessionVersion != claimed.SessionVersion) {
		a.recordSecurityFailure(r, "admin_login_failed", "invalid_mfa_challenge", claimed.Username)
		writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "invalid credentials"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
		return
	}
	if user.Disabled || !user.MFAEnabled {
		a.recordSecurityFailure(r, "admin_login_failed", "mfa_not_enrolled", user.Username)
		writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "invalid credentials"})
		return
	}

	// One guess at a time: checking the budget and recording the outcome
	// must not interleave, or a burst of parallel guesses would all pass the
	// check before the first failure is stored.
	a.loginMFAMu.Lock()
	defer a.loginMFAMu.Unlock()
	if a.enforceLoginLockout(w, r, user.Username) {
		return
	}

	usedRecovery := false
	if totpStep, ok := auth.MatchTOTPStep(user.MFASecret, code, a.now().UTC()); ok {
		if err := a.store.ConsumeTOTPTimeStep(r.Context(), user.ID, totpStep); err != nil {
			if !errors.Is(err, storage.ErrTOTPCodeReused) {
				a.recordSecurityFailure(r, "admin_login_failed", "totp_code_consume_failed", user.Username)
				writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
				return
			}
			a.recordSecurityFailure(r, "admin_login_failed", "totp_code_reused", user.Username)
			a.recordLoginAttempt(r, user.Username, false)
			writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "invalid credentials"})
			return
		}
	} else if id, ok := a.matchRecoveryCode(r.Context(), user.ID, code); ok {
		if err := a.store.ConsumeRecoveryCode(r.Context(), id); err != nil {
			a.recordSecurityFailure(r, "admin_login_failed", "recovery_code_consume_failed", user.Username)
			a.recordLoginAttempt(r, user.Username, false)
			writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "invalid credentials"})
			return
		}
		usedRecovery = true
		a.recordSecurityChange(r, "mfa_recovery_code_used", "recovery_code", user.Username)
	} else {
		a.recordSecurityFailure(r, "admin_login_failed", "invalid_mfa_code", user.Username)
		a.recordLoginAttempt(r, user.Username, false)
		writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "invalid credentials"})
		return
	}

	userRole, err := auth.ParseRole(user.Role, auth.RoleAdmin)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
		return
	}
	token, expiresAt, err := a.tokens.Issue(user.ID, user.Username, userRole, user.SessionVersion, a.now().UTC())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
		return
	}

	if usedRecovery {
		a.recordAuditFromRequest(r, "mfa.recovery_code_used", "admin_user", strconv.FormatInt(user.ID, 10), "success", map[string]any{"username": user.Username})
	}
	a.resetFailedLoginAttempts(r, user.Username)

	writeJSON(w, http.StatusOK, loginResponse{
		Token:     token,
		ExpiresAt: expiresAt,
		User:      toAdminUserResponse(user),
	})
}

func (a *App) matchRecoveryCode(ctx context.Context, userID int64, code string) (int64, bool) {
	codes, err := a.store.UnusedRecoveryCodeHashes(ctx, userID)
	if err != nil {
		return 0, false
	}
	for _, rec := range codes {
		if auth.MatchRecoveryCode(rec.Hash, code) {
			return rec.ID, true
		}
	}
	return 0, false
}

func (a *App) enforceLoginLockout(w http.ResponseWriter, r *http.Request, username string) bool {
	if a.loginMaxAttempts <= 0 || a.loginLockoutWindow <= 0 {
		return false
	}

	// The check must not depend on the client staying connected, and a
	// counter that cannot be read stops the request: skipping it would turn
	// a cancelled request into an unlimited guess.
	ctx := context.WithoutCancel(r.Context())
	now := a.now().UTC()
	windowStart := now.Add(-a.loginLockoutWindow)
	sourceIP := clientIP(r, a.trustedProxies)

	if sourceIP != "" {
		stats, err := a.store.CountFailedLoginAttemptsByIP(ctx, sourceIP, windowStart)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
			return true
		}
		if stats.Count >= a.loginMaxAttempts {
			a.respondWithLockout(w, r, "ip_lockout", username, stats.OldestAt, now)
			return true
		}
	}
	if username != "" {
		stats, err := a.store.CountFailedLoginAttemptsByUsername(ctx, username, windowStart)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
			return true
		}
		if stats.Count >= a.loginMaxAttempts {
			a.respondWithLockout(w, r, "username_lockout", username, stats.OldestAt, now)
			return true
		}
	}
	return false
}

func (a *App) respondWithLockout(w http.ResponseWriter, r *http.Request, reason string, username string, oldestAt time.Time, now time.Time) {
	a.recordSecurityFailure(r, "admin_login_rate_limited", reason, username)

	retryAfter := int64(1)
	if !oldestAt.IsZero() {
		until := oldestAt.Add(a.loginLockoutWindow).Sub(now)
		if until > 0 {
			seconds := int64(until / time.Second)
			if until%time.Second > 0 {
				seconds++
			}
			if seconds > retryAfter {
				retryAfter = seconds
			}
		}
	}
	w.Header().Set("Retry-After", strconv.FormatInt(retryAfter, 10))
	writeJSON(w, http.StatusTooManyRequests, errorResponse{Error: "too many login attempts, please try again later"})
}

// recordLoginAttempt stores the outcome of one guess. It outlives the request:
// a client that disconnects early must not keep its failures uncounted.
func (a *App) recordLoginAttempt(r *http.Request, username string, success bool) {
	ctx := context.WithoutCancel(r.Context())
	now := a.now().UTC()
	_ = a.store.RecordLoginAttempt(ctx, storage.LoginAttemptParams{
		Username:    username,
		SourceIP:    clientIP(r, a.trustedProxies),
		Success:     success,
		AttemptedAt: now,
	})
	if a.loginLockoutWindow > 0 {
		_, _ = a.store.PruneLoginAttempts(ctx, now.Add(-a.loginLockoutWindow*4))
	}
	if a.metrics != nil {
		result := "failure"
		if success {
			result = "success"
		}
		a.metrics.LoginAttempts.WithLabelValues(result).Inc()
	}
}

// resetFailedLoginAttempts clears the failures of the account that just
// authenticated. The failures of other accounts behind the same IP stay.
func (a *App) resetFailedLoginAttempts(r *http.Request, username string) {
	_, _ = a.store.ResetFailedLoginAttempts(context.WithoutCancel(r.Context()), username)
}

func (a *App) handleCurrentUser(w http.ResponseWriter, r *http.Request) {
	user, ok := currentUserFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "authentication required"})
		return
	}

	storedUser, err := a.store.GetAdminUserByID(r.Context(), user.UserID)
	if errors.Is(err, storage.ErrUserNotFound) || storedUser.Disabled {
		writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "authentication required"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
		return
	}

	writeJSON(w, http.StatusOK, toAdminUserResponse(storedUser))
}

func (a *App) handleListAdminUsers(w http.ResponseWriter, r *http.Request) {
	users, err := a.store.ListAdminUsers(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
		return
	}

	response := make([]adminUserResponse, 0, len(users))
	for _, user := range users {
		response = append(response, toAdminUserResponse(user))
	}
	writeJSON(w, http.StatusOK, response)
}

// handleCreateAdminUser handles POST /api/v1/admin-users. Without a password in
// the request it generates one and returns it, once.
func (a *App) handleCreateAdminUser(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeAdminUserRequest(w, r)
	if !ok {
		a.recordAuditFromRequest(r, "admin_user.create", "admin_user", "", "failure", map[string]any{"reason": "invalid_request"})
		return
	}

	generated := req.Password == ""
	if generated {
		password, err := generatePassword()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
			return
		}
		req.Password = password
	} else if err := validateAdminPassword(req.Username, req.Password); err != nil {
		a.recordAuditFromRequest(r, "admin_user.create", "admin_user", "", "failure", map[string]any{"username": req.Username, "reason": "weak_password"})
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: err.Error()})
		return
	}

	passwordHash, err := auth.HashPassword(req.Password)
	if err != nil {
		a.recordAuditFromRequest(r, "admin_user.create", "admin_user", "", "failure", map[string]any{"username": req.Username, "reason": "password_hash_failed"})
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
		return
	}

	user, err := a.store.CreateAdminUser(r.Context(), storage.CreateAdminUserParams{
		Username:     req.Username,
		PasswordHash: passwordHash,
		Disabled:     req.Disabled,
		Role:         strings.TrimSpace(req.Role),
	})
	if err != nil {
		a.recordAuditFromRequest(r, "admin_user.create", "admin_user", "", "failure", map[string]any{"username": req.Username, "disabled": req.Disabled, "reason": err.Error()})
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: err.Error()})
		return
	}

	a.recordAuditFromRequest(r, "admin_user.create", "admin_user", strconv.FormatInt(user.ID, 10), "success", map[string]any{"username": user.Username, "disabled": user.Disabled})
	if generated {
		writeAdminUserPassword(w, http.StatusCreated, user, req.Password)
		return
	}
	writeJSON(w, http.StatusCreated, toAdminUserResponse(user))
}

// handleResetAdminUserPassword handles POST /api/v1/admin-users/{id}/reset-password.
// It replaces the password with a generated one and returns it, once.
func (a *App) handleResetAdminUserPassword(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r)
	if !ok {
		return
	}
	resourceID := strconv.FormatInt(id, 10)

	current, err := a.store.GetAdminUserByID(r.Context(), id)
	if errors.Is(err, storage.ErrUserNotFound) {
		a.recordAuditFromRequest(r, "admin_user.reset_password", "admin_user", resourceID, "failure", map[string]any{"reason": "admin user not found"})
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "admin user not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
		return
	}
	password, err := generatePassword()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
		return
	}
	passwordHash, err := auth.HashPassword(password)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
		return
	}
	user, err := a.store.UpdateAdminUser(r.Context(), id, storage.UpdateAdminUserParams{
		Username:     current.Username,
		PasswordHash: &passwordHash,
		Disabled:     current.Disabled,
		Role:         current.Role,
		KeepSession:  ownSession(r, id),
	})
	if err != nil {
		a.recordAuditFromRequest(r, "admin_user.reset_password", "admin_user", resourceID, "failure", map[string]any{"username": current.Username, "reason": err.Error()})
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
		return
	}
	a.closeLiveViews(r, user, "password_changed")
	a.recordAuditFromRequest(r, "admin_user.reset_password", "admin_user", resourceID, "success", map[string]any{"username": user.Username})
	writeAdminUserPassword(w, http.StatusOK, user, password)
}

// ownSession returns the session of the request when it belongs to the user
// being changed, so changing your own password does not sign you out.
func ownSession(r *http.Request, userID int64) string {
	if claims, ok := currentUserFromContext(r.Context()); ok && claims.UserID == userID {
		return claims.SessionID
	}
	return ""
}

// closeLiveViews closes the event streams of a user whose access changed. A
// session that is still valid connects again, with its current role.
func (a *App) closeLiveViews(r *http.Request, user storage.AdminUser, reason string) {
	if a.brokerEvents == nil {
		return
	}
	if a.brokerEvents.RevokeUser(user.ID) > 0 {
		a.recordSecurityChange(r, "admin_user.broker_revoked", reason, user.Username)
	}
}

func writeAdminUserPassword(w http.ResponseWriter, status int, user storage.AdminUser, password string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, adminUserWithPasswordResponse{adminUserResponse: toAdminUserResponse(user), Password: password})
}

func (a *App) handleGetAdminUser(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r)
	if !ok {
		return
	}

	user, err := a.store.GetAdminUserByID(r.Context(), id)
	if errors.Is(err, storage.ErrUserNotFound) {
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "admin user not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
		return
	}

	writeJSON(w, http.StatusOK, toAdminUserResponse(user))
}

func (a *App) handleUpdateAdminUser(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r)
	if !ok {
		return
	}

	req, ok := decodeAdminUserRequest(w, r)
	if !ok {
		a.recordAuditFromRequest(r, "admin_user.update", "admin_user", strconv.FormatInt(id, 10), "failure", map[string]any{"reason": "invalid_request"})
		return
	}

	var passwordHash *string
	passwordChanged := req.Password != ""
	if passwordChanged {
		if err := validateAdminPassword(req.Username, req.Password); err != nil {
			a.recordAuditFromRequest(r, "admin_user.update", "admin_user", strconv.FormatInt(id, 10), "failure", map[string]any{"username": req.Username, "reason": "weak_password"})
			writeJSON(w, http.StatusBadRequest, errorResponse{Error: err.Error()})
			return
		}
		hashed, err := auth.HashPassword(req.Password)
		if err != nil {
			a.recordAuditFromRequest(r, "admin_user.update", "admin_user", strconv.FormatInt(id, 10), "failure", map[string]any{"username": req.Username, "reason": "password_hash_failed"})
			writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
			return
		}
		passwordHash = &hashed
	}

	// Capture the user before the update to see what changed: a disabled
	// account, a new password and a new role close the live views.
	previous, prevErr := a.store.GetAdminUserByID(r.Context(), id)
	previousDisabled := prevErr == nil && previous.Disabled

	user, err := a.store.UpdateAdminUser(r.Context(), id, storage.UpdateAdminUserParams{
		Username:     req.Username,
		PasswordHash: passwordHash,
		Disabled:     req.Disabled,
		Role:         strings.TrimSpace(req.Role),
		KeepSession:  ownSession(r, id),
	})
	if errors.Is(err, storage.ErrUserNotFound) {
		a.recordAuditFromRequest(r, "admin_user.update", "admin_user", strconv.FormatInt(id, 10), "failure", map[string]any{"reason": "admin user not found"})
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "admin user not found"})
		return
	}
	if errors.Is(err, storage.ErrLastActiveAdmin) {
		a.recordAuditFromRequest(r, "admin_user.update", "admin_user", strconv.FormatInt(id, 10), "failure", map[string]any{"reason": err.Error()})
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: err.Error()})
		return
	}
	if err != nil {
		a.recordAuditFromRequest(r, "admin_user.update", "admin_user", strconv.FormatInt(id, 10), "failure", map[string]any{"username": req.Username, "disabled": req.Disabled, "password_changed": passwordChanged, "reason": err.Error()})
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: err.Error()})
		return
	}

	// Audit the revoke so the operator can see which dashboards got dropped.
	switch {
	case !previousDisabled && user.Disabled:
		if a.brokerEvents != nil && a.brokerEvents.RevokeUser(user.ID) > 0 {
			a.recordSecurityChange(r, "admin_user.disabled_broker_revoked", "user_disabled", user.Username)
		}
	case passwordChanged:
		a.closeLiveViews(r, user, "password_changed")
	case prevErr == nil && previous.Role != user.Role:
		a.closeLiveViews(r, user, "role_changed")
	}

	a.recordAuditFromRequest(r, "admin_user.update", "admin_user", strconv.FormatInt(user.ID, 10), "success", map[string]any{"username": user.Username, "disabled": user.Disabled, "password_changed": passwordChanged})
	writeJSON(w, http.StatusOK, toAdminUserResponse(user))
}

func (a *App) handleDeleteAdminUser(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r)
	if !ok {
		return
	}
	resourceID := strconv.FormatInt(id, 10)

	switch err := a.store.DeleteAdminUser(r.Context(), id); {
	case errors.Is(err, storage.ErrUserNotFound):
		a.recordAuditFromRequest(r, "admin_user.delete", "admin_user", resourceID, "failure", map[string]any{"reason": "admin user not found"})
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "admin user not found"})
	case errors.Is(err, storage.ErrLastActiveAdmin):
		a.recordAuditFromRequest(r, "admin_user.delete", "admin_user", resourceID, "failure", map[string]any{"reason": err.Error()})
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: err.Error()})
	case err != nil:
		a.recordAuditFromRequest(r, "admin_user.delete", "admin_user", resourceID, "failure", map[string]any{"reason": err.Error()})
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
	default:
		// Drop any live broker-event subscriptions owned by the deleted user.
		// The DELETE has already succeeded at this point — revoke failure
		// must not roll it back.
		if a.brokerEvents != nil {
			if revoked := a.brokerEvents.RevokeUser(id); revoked > 0 {
				a.recordSecurityChange(r, "admin_user.deleted_broker_revoked", "user_deleted", resourceID)
			}
		}
		a.recordAuditFromRequest(r, "admin_user.delete", "admin_user", resourceID, "success", nil)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (a *App) handleListJSONSchemas(w http.ResponseWriter, r *http.Request) {
	schemas, err := a.store.ListJSONSchemas(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"schemas": schemas})
}

func (a *App) handleCreateJSONSchema(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeJSONSchemaRequest(w, r)
	if !ok {
		a.recordAuditFromRequest(r, "json_schema.create", "json_schema", "", "failure", map[string]any{"reason": "invalid_request"})
		return
	}
	definition, err := a.store.CreateJSONSchema(r.Context(), storage.CreateJSONSchemaParams{
		Name:        req.Name,
		TopicFilter: req.TopicFilter,
		Schema:      req.Schema,
		Description: req.Description,
		Enabled:     req.Enabled,
	})
	if err != nil {
		a.recordAuditFromRequest(r, "json_schema.create", "json_schema", "", "failure", map[string]any{"name": req.Name, "topic_filter": req.TopicFilter, "reason": err.Error()})
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: err.Error()})
		return
	}
	a.schemaCache.invalidate()
	a.recordAuditFromRequest(r, "json_schema.create", "json_schema", strconv.FormatInt(definition.ID, 10), "success", map[string]any{"name": definition.Name, "topic_filter": definition.TopicFilter, "enabled": definition.Enabled})
	writeJSON(w, http.StatusCreated, definition)
}

func (a *App) handleUpdateJSONSchema(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r)
	if !ok {
		return
	}
	req, ok := decodeJSONSchemaRequest(w, r)
	if !ok {
		a.recordAuditFromRequest(r, "json_schema.update", "json_schema", strconv.FormatInt(id, 10), "failure", map[string]any{"reason": "invalid_request"})
		return
	}
	definition, err := a.store.UpdateJSONSchema(r.Context(), id, storage.UpdateJSONSchemaParams{
		Name:        req.Name,
		TopicFilter: req.TopicFilter,
		Schema:      req.Schema,
		Description: req.Description,
		Enabled:     req.Enabled,
	})
	if errors.Is(err, sql.ErrNoRows) {
		a.recordAuditFromRequest(r, "json_schema.update", "json_schema", strconv.FormatInt(id, 10), "failure", map[string]any{"reason": "json schema not found"})
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "json schema not found"})
		return
	}
	if err != nil {
		a.recordAuditFromRequest(r, "json_schema.update", "json_schema", strconv.FormatInt(id, 10), "failure", map[string]any{"name": req.Name, "topic_filter": req.TopicFilter, "reason": err.Error()})
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: err.Error()})
		return
	}
	a.schemaCache.invalidate()
	a.recordAuditFromRequest(r, "json_schema.update", "json_schema", strconv.FormatInt(definition.ID, 10), "success", map[string]any{"name": definition.Name, "topic_filter": definition.TopicFilter, "enabled": definition.Enabled})
	writeJSON(w, http.StatusOK, definition)
}

func (a *App) handleDeleteJSONSchema(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r)
	if !ok {
		return
	}
	resourceID := strconv.FormatInt(id, 10)
	if err := a.store.DeleteJSONSchema(r.Context(), id); errors.Is(err, sql.ErrNoRows) {
		a.recordAuditFromRequest(r, "json_schema.delete", "json_schema", resourceID, "failure", map[string]any{"reason": "json schema not found"})
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "json schema not found"})
	} else if err != nil {
		a.recordAuditFromRequest(r, "json_schema.delete", "json_schema", resourceID, "failure", map[string]any{"reason": err.Error()})
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
	} else {
		a.schemaCache.invalidate()
		a.recordAuditFromRequest(r, "json_schema.delete", "json_schema", resourceID, "success", nil)
		w.WriteHeader(http.StatusNoContent)
	}
}

func decodeJSONSchemaRequest(w http.ResponseWriter, r *http.Request) (jsonSchemaRequest, bool) {
	var req jsonSchemaRequest
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		if isMaxBytesError(err) {
			writeJSON(w, http.StatusRequestEntityTooLarge, errorResponse{Error: "request body too large"})
			return req, false
		}
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid request body"})
		return req, false
	}
	return req, true
}

func (a *App) handleListAuditEvents(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	events, err := a.store.ListAuditEvents(r.Context(), storage.AuditEventQuery{Limit: limit, Offset: offset})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events, "limit": limit, "offset": offset})
}

func (a *App) handleSecurityEvents(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		parsedLimit, err := strconv.Atoi(rawLimit)
		if err != nil || parsedLimit < 1 {
			writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid limit"})
			return
		}
		limit = parsedLimit
	}

	events, err := a.store.ListSecurityEvents(r.Context(), storage.SecurityEventQuery{Limit: limit})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}
func (a *App) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := strings.TrimSpace(r.Header.Get("Authorization"))
		if !strings.HasPrefix(header, "Bearer ") {
			a.recordSecurityFailure(r, "protected_api_access_failed", "missing_bearer_token", "")
			writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "authentication required"})
			return
		}

		claims, err := a.tokens.VerifyAt(strings.TrimSpace(strings.TrimPrefix(header, "Bearer ")), a.now().UTC())
		if err != nil {
			a.recordSecurityFailure(r, "protected_api_access_failed", "invalid_bearer_token", "")
			writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "authentication required"})
			return
		}
		user, err := a.loadCurrentUser(r.Context(), claims)
		if errors.Is(err, storage.ErrUserNotFound) {
			a.recordSecurityFailure(r, "protected_api_access_failed", "inactive_user", claims.Username)
			writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "authentication required"})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
			return
		}
		claims.Username = user.Username
		claims.Role = auth.Role(user.Role)

		ctx := context.WithValue(r.Context(), currentUserContextKey, claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// requireRole authenticates the request and verifies that the token role meets the minimum required.
// Returns 401 when the bearer token is missing/invalid (consistent with requireAuth) and 403 when the
// role is insufficient. Both paths record a security event so audit trails capture rejected access.
func (a *App) requireRole(min auth.Role, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := strings.TrimSpace(r.Header.Get("Authorization"))
		if !strings.HasPrefix(header, "Bearer ") {
			a.recordSecurityFailure(r, "protected_api_access_failed", "missing_bearer_token", "")
			writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "authentication required"})
			return
		}
		claims, err := a.tokens.VerifyAt(strings.TrimSpace(strings.TrimPrefix(header, "Bearer ")), a.now().UTC())
		if err != nil {
			a.recordSecurityFailure(r, "protected_api_access_failed", "invalid_bearer_token", "")
			writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "authentication required"})
			return
		}
		user, err := a.loadCurrentUser(r.Context(), claims)
		if errors.Is(err, storage.ErrUserNotFound) {
			a.recordSecurityFailure(r, "protected_api_access_failed", "inactive_user", claims.Username)
			writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "authentication required"})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
			return
		}
		claims.Username = user.Username
		claims.Role = auth.Role(user.Role)
		if !claims.Role.AtLeast(min) {
			a.recordSecurityFailure(r, "protected_api_access_denied", "insufficient_role", claims.Username)
			writeJSON(w, http.StatusForbidden, errorResponse{Error: "insufficient role"})
			return
		}
		ctx := context.WithValue(r.Context(), currentUserContextKey, claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (a *App) optionalAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := strings.TrimSpace(r.Header.Get("Authorization"))
		if strings.HasPrefix(header, "Bearer ") {
			if claims, err := a.tokens.VerifyAt(strings.TrimSpace(strings.TrimPrefix(header, "Bearer ")), a.now().UTC()); err == nil {
				r = r.WithContext(context.WithValue(r.Context(), currentUserContextKey, claims))
			}
		}
		next.ServeHTTP(w, r)
	})
}

// recordListenerAudit adapts listener lifecycle events to the application's audit store.
func (a *App) recordListenerAudit(ctx context.Context, actor, action, resourceType, resourceID, result string, metadata []byte) {
	if metadata == nil {
		metadata = []byte(`{}`)
	}
	_, _ = a.store.RecordAuditEvent(ctx, storage.CreateAuditEventParams{
		OccurredAt:   a.now().UTC(),
		Actor:        actor,
		Action:       action,
		ResourceType: resourceType,
		ResourceID:   resourceID,
		Result:       result,
		Metadata:     metadata,
	})
}

func (a *App) recordAuditFromRequest(r *http.Request, action string, resourceType string, resourceID string, result string, metadata map[string]any) {
	actor := "anonymous"
	if claims, ok := currentUserFromContext(r.Context()); ok && strings.TrimSpace(claims.Username) != "" {
		actor = claims.Username
	}
	payload, err := json.Marshal(sanitizeAuditMetadata(metadata))
	if err != nil {
		payload = []byte(`{}`)
	}
	// The trail outlives the request: a client cannot drop it by leaving.
	ctx := context.WithoutCancel(r.Context())
	now := a.now().UTC()
	_, _ = a.store.RecordAuditEvent(ctx, storage.CreateAuditEventParams{
		OccurredAt:   now,
		Actor:        actor,
		Action:       action,
		ResourceType: resourceType,
		ResourceID:   resourceID,
		Result:       result,
		Metadata:     payload,
	})
	if a.auditRetention > 0 {
		_, _ = a.store.PruneAuditEvents(ctx, now.Add(-a.auditRetention))
	}
	if a.metrics != nil {
		safeResult := strings.TrimSpace(result)
		if safeResult == "" {
			safeResult = "unknown"
		}
		a.metrics.AuditEvents.WithLabelValues(safeResult).Inc()
	}
}

func sanitizeAuditMetadata(metadata map[string]any) map[string]any {
	if metadata == nil {
		return map[string]any{}
	}
	safe := make(map[string]any, len(metadata))
	for key, value := range metadata {
		lower := strings.ToLower(key)
		if strings.Contains(lower, "password") || strings.Contains(lower, "token") || strings.Contains(lower, "jwt") || strings.Contains(lower, "secret") {
			continue
		}
		safe[key] = value
	}
	return safe
}

func (a *App) recordSecurityFailure(r *http.Request, category string, reason string, username string) {
	a.recordSecurityEvent(r, category, reason, username)
}

func (a *App) recordSecurityChange(r *http.Request, category string, reason string, _ string) {
	a.recordSecurityEvent(r, category, reason, "")
}

func (a *App) recordSecurityEvent(r *http.Request, category string, reason string, username string) {
	observedAt := a.now().UTC()
	if a.metrics != nil {
		safeCategory := strings.TrimSpace(category)
		if safeCategory == "" {
			safeCategory = "unknown"
		}
		a.metrics.SecurityEvents.WithLabelValues(safeCategory).Inc()
	}
	ctx := context.WithoutCancel(r.Context())
	_, _ = a.store.RecordSecurityEvent(ctx, storage.CreateSecurityEventParams{
		Category:   category,
		Reason:     reason,
		Username:   username,
		SourceIP:   clientIP(r, a.trustedProxies),
		Method:     r.Method,
		Path:       r.URL.Path,
		ObservedAt: observedAt,
	})
	if a.securityRetention > 0 {
		_, _ = a.store.PruneSecurityEvents(ctx, observedAt.Add(-a.securityRetention))
	}
	a.alerts.Enqueue(alerting.WebhookAlert{
		Type:       "security_event",
		Severity:   "warning",
		Source:     "http_api",
		Message:    fmt.Sprintf("Security event: %s (%s)", category, reason),
		ObservedAt: observedAt,
		Details: map[string]any{
			"category":  category,
			"reason":    reason,
			"username":  username,
			"source_ip": clientIP(r, a.trustedProxies),
			"method":    r.Method,
			"path":      r.URL.Path,
		},
	})
}

func currentUserFromContext(ctx context.Context) (auth.UserClaims, bool) {
	claims, ok := ctx.Value(currentUserContextKey).(auth.UserClaims)
	return claims, ok
}

func decodeAdminUserRequest(w http.ResponseWriter, r *http.Request) (adminUserRequest, bool) {
	var req adminUserRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		if isMaxBytesError(err) {
			writeJSON(w, http.StatusRequestEntityTooLarge, errorResponse{Error: "request body too large"})
			return adminUserRequest{}, false
		}
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid request body"})
		return adminUserRequest{}, false
	}
	if strings.TrimSpace(req.Username) == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "username is required"})
		return adminUserRequest{}, false
	}
	if strings.TrimSpace(req.Role) != "" && !auth.Role(strings.TrimSpace(req.Role)).Valid() {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: `role must be one of "viewer", "auditor", "operator", "admin"`})
		return adminUserRequest{}, false
	}
	return req, true
}

func parseIDParam(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid admin user id"})
		return 0, false
	}
	return id, true
}

func toAdminUserResponse(user storage.AdminUser) adminUserResponse {
	return adminUserResponse{
		ID:         user.ID,
		Username:   user.Username,
		Disabled:   user.Disabled,
		Role:       user.Role,
		MFAEnabled: user.MFAEnabled,
		CreatedAt:  user.CreatedAt,
		UpdatedAt:  user.UpdatedAt,
	}
}

func handleUnknownAPIRoute(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown API route: " + r.Method + " " + r.URL.Path})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
