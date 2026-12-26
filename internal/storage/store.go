package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fgjcarlos/mcm/internal/acl"
	"github.com/fgjcarlos/mcm/internal/schema"
	_ "modernc.org/sqlite"
)

var (
	// ErrUserNotFound is returned when an admin user does not exist.
	ErrUserNotFound = errors.New("admin user not found")
	// ErrLastActiveAdmin is returned when mutating the last active admin would lock out the system.
	ErrLastActiveAdmin = errors.New("cannot disable or delete the last active admin")
	// ErrAdminSetupComplete is returned when an admin already exists during first-admin setup.
	ErrAdminSetupComplete = errors.New("first admin setup is already complete")
)

type migration struct {
	version int
	name    string
	sql     string
}

var migrations = []migration{
	{
		version: 1,
		name:    "create_admin_users",
		sql: `
CREATE TABLE admin_users (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	username TEXT NOT NULL UNIQUE,
	password_hash TEXT NOT NULL,
	disabled INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX idx_admin_users_username ON admin_users(username);
`,
	},
	{
		version: 2,
		name:    "create_broker_metrics",
		sql: `
CREATE TABLE broker_metric_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	type TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT '',
	topic TEXT NOT NULL DEFAULT '',
	payload_format TEXT NOT NULL DEFAULT '',
	payload_bytes INTEGER NOT NULL DEFAULT 0,
	truncated INTEGER NOT NULL DEFAULT 0,
	observed_at TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX idx_broker_metric_events_observed_at ON broker_metric_events(observed_at);
CREATE INDEX idx_broker_metric_events_type ON broker_metric_events(type);

CREATE TABLE broker_metric_samples (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	observed_at TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT '',
	messages_total INTEGER NOT NULL DEFAULT 0,
	payload_bytes_total INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
CREATE INDEX idx_broker_metric_samples_observed_at ON broker_metric_samples(observed_at);
`,
	},
	{
		version: 3,
		name:    "create_security_events",
		sql: `
CREATE TABLE security_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	category TEXT NOT NULL,
	reason TEXT NOT NULL,
	username TEXT NOT NULL DEFAULT '',
	source_ip TEXT NOT NULL DEFAULT '',
	method TEXT NOT NULL DEFAULT '',
	path TEXT NOT NULL DEFAULT '',
	observed_at TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX idx_security_events_observed_at ON security_events(observed_at);
CREATE INDEX idx_security_events_category ON security_events(category);
`,
	},
	{
		version: 4,
		name:    "create_audit_events",
		sql: `
CREATE TABLE audit_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	occurred_at TEXT NOT NULL,
	actor TEXT NOT NULL,
	action TEXT NOT NULL,
	resource_type TEXT NOT NULL,
	resource_id TEXT NOT NULL DEFAULT '',
	result TEXT NOT NULL,
	metadata TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX idx_audit_events_occurred_at ON audit_events(occurred_at);
CREATE INDEX idx_audit_events_resource ON audit_events(resource_type, resource_id);
CREATE INDEX idx_audit_events_actor ON audit_events(actor);
`,
	},
	{
		version: 5,
		name:    "create_json_schemas",
		sql: `
CREATE TABLE json_schemas (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL,
	topic_filter TEXT NOT NULL,
	schema TEXT NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	enabled INTEGER NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX idx_json_schemas_topic_filter ON json_schemas(topic_filter);
CREATE INDEX idx_json_schemas_enabled ON json_schemas(enabled);
`,
	},
	{
		version: 6,
		name:    "create_acl_rules",
		sql: `
CREATE TABLE acl_rules (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	principal TEXT NOT NULL,
	topic_filter TEXT NOT NULL,
	permission TEXT NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX idx_acl_rules_principal ON acl_rules(principal);
CREATE INDEX idx_acl_rules_topic_filter ON acl_rules(topic_filter);
`,
	},
	{
		version: 7,
		name:    "create_login_attempts",
		sql: `
CREATE TABLE login_attempts (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	username TEXT NOT NULL DEFAULT '',
	source_ip TEXT NOT NULL DEFAULT '',
	success INTEGER NOT NULL DEFAULT 0,
	attempted_at TEXT NOT NULL
);
CREATE INDEX idx_login_attempts_source_ip_attempted ON login_attempts(source_ip, attempted_at);
CREATE INDEX idx_login_attempts_username_attempted ON login_attempts(username, attempted_at);
CREATE INDEX idx_login_attempts_attempted_at ON login_attempts(attempted_at);
`,
	},
	{
		version: 8,
		name:    "add_admin_users_role",
		sql: `
ALTER TABLE admin_users ADD COLUMN role TEXT NOT NULL DEFAULT 'admin';
CREATE INDEX idx_admin_users_role ON admin_users(role);
`,
	},
	{
		version: 9,
		name:    "add_admin_users_mfa",
		sql: `
ALTER TABLE admin_users ADD COLUMN mfa_enabled INTEGER NOT NULL DEFAULT 0;
ALTER TABLE admin_users ADD COLUMN mfa_secret TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 10,
		name:    "create_admin_mfa_recovery_codes",
		sql: `
CREATE TABLE admin_mfa_recovery_codes (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	admin_user_id INTEGER NOT NULL,
	code_hash TEXT NOT NULL,
	used INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	used_at TEXT NOT NULL DEFAULT '',
	FOREIGN KEY (admin_user_id) REFERENCES admin_users(id) ON DELETE CASCADE
);
CREATE INDEX idx_admin_mfa_recovery_codes_user ON admin_mfa_recovery_codes(admin_user_id, used);
`,
	},
	{
		version: 11,
		name:    "create_mqtt_users",
		sql: `
CREATE TABLE mqtt_users (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	username TEXT NOT NULL UNIQUE,
	password_hash TEXT NOT NULL,
	disabled INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX idx_mqtt_users_username ON mqtt_users(username);
`,
	},
	{
		version: 12,
		name:    "create_deployments",
		sql: `
CREATE TABLE deployments (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	actor TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'pending',
	acl_snapshot TEXT NOT NULL DEFAULT '',
	passwd_snapshot TEXT NOT NULL DEFAULT '',
	acl_rendered TEXT NOT NULL DEFAULT '',
	passwd_rendered TEXT NOT NULL DEFAULT '',
	message TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX idx_deployments_status ON deployments(status);
CREATE INDEX idx_deployments_created_at ON deployments(created_at);
`,
	},
	{
		version: 14,
		name:    "add_admin_users_mfa_last_totp_step",
		sql: `
ALTER TABLE admin_users ADD COLUMN mfa_last_totp_step INTEGER NOT NULL DEFAULT -1;
`,
	},
	{
		version: 15,
		name:    "create_preview_revisions",
		sql: `
CREATE TABLE preview_revisions (
	id TEXT PRIMARY KEY,
	actor TEXT NOT NULL DEFAULT '',
	base_acl_hash TEXT NOT NULL DEFAULT '',
	base_passwd_hash TEXT NOT NULL DEFAULT '',
	rendered_acl_hash TEXT NOT NULL DEFAULT '',
	rendered_passwd_hash TEXT NOT NULL DEFAULT '',
	acl_rendered TEXT NOT NULL DEFAULT '',
	passwd_rendered TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	applied_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_preview_revisions_created_at ON preview_revisions(created_at);
CREATE INDEX idx_preview_revisions_applied_at ON preview_revisions(applied_at);
`,
	},
	{
		version: 16,
		name:    "create_broker_config_revisions_and_adoptions",
		sql: `
CREATE TABLE broker_config_revisions (
	id TEXT PRIMARY KEY,
	actor TEXT NOT NULL DEFAULT '',
	base_conf_hash TEXT NOT NULL DEFAULT '',
	rendered_conf_hash TEXT NOT NULL DEFAULT '',
	base_path TEXT NOT NULL DEFAULT '',
	conf_rendered TEXT NOT NULL DEFAULT '',
	include_snapshot TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	applied_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_broker_config_revisions_created_at ON broker_config_revisions(created_at);
CREATE INDEX idx_broker_config_revisions_applied_at ON broker_config_revisions(applied_at);

CREATE TABLE broker_config_adoptions (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	source_path TEXT NOT NULL,
	adopted_by TEXT NOT NULL DEFAULT '',
	adopted_at TEXT NOT NULL
);
CREATE INDEX idx_broker_config_adoptions_source_path ON broker_config_adoptions(source_path, adopted_at);
`,
	},
	{
		version: 17,
		name:    "add_deployments_kind_reload_kind_conf",
		sql: `
ALTER TABLE deployments ADD COLUMN kind TEXT NOT NULL DEFAULT 'passwd_acl';
ALTER TABLE deployments ADD COLUMN reload_kind TEXT NOT NULL DEFAULT '';
ALTER TABLE deployments ADD COLUMN conf_rendered TEXT NOT NULL DEFAULT '';
ALTER TABLE deployments ADD COLUMN base_conf_hash TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_deployments_kind ON deployments(kind);
`,
	},
	{
		version: 18,
		name:    "ensure_broker_config_and_listener_schemas",
		sql: `
CREATE TABLE IF NOT EXISTS broker_config_revisions (
	id TEXT PRIMARY KEY,
	actor TEXT NOT NULL DEFAULT '',
	base_conf_hash TEXT NOT NULL DEFAULT '',
	rendered_conf_hash TEXT NOT NULL DEFAULT '',
	base_path TEXT NOT NULL DEFAULT '',
	conf_rendered TEXT NOT NULL DEFAULT '',
	include_snapshot TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	applied_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_broker_config_revisions_created_at ON broker_config_revisions(created_at);
CREATE INDEX IF NOT EXISTS idx_broker_config_revisions_applied_at ON broker_config_revisions(applied_at);

CREATE TABLE IF NOT EXISTS broker_config_adoptions (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	source_path TEXT NOT NULL,
	adopted_by TEXT NOT NULL DEFAULT '',
	adopted_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_broker_config_adoptions_source_path ON broker_config_adoptions(source_path, adopted_at);

CREATE TABLE IF NOT EXISTS listener_specs (
	id          TEXT PRIMARY KEY,
	port        INTEGER NOT NULL,
	bind        TEXT NOT NULL DEFAULT '0.0.0.0',
	protocols   TEXT NOT NULL DEFAULT '[]',
	options     TEXT NOT NULL DEFAULT '{}',
	created_at  TEXT NOT NULL,
	updated_at  TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_listener_specs_port_bind ON listener_specs(port, bind);
CREATE INDEX IF NOT EXISTS idx_listener_specs_updated_at ON listener_specs(updated_at);
`,
	},
	{
		version: 19,
		name:    "create_certificate_profiles_and_revisions",
		sql: `
CREATE TABLE IF NOT EXISTS certificate_profiles (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	name        TEXT NOT NULL UNIQUE,
	description TEXT NOT NULL DEFAULT '',
	created_at  TEXT NOT NULL,
	updated_at  TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS certificate_revisions (
	id                  INTEGER PRIMARY KEY AUTOINCREMENT,
	profile_id          INTEGER NOT NULL,
	revision_id         TEXT NOT NULL,
	actor               TEXT NOT NULL DEFAULT '',
	state               TEXT NOT NULL DEFAULT 'pending',
	material_hash       TEXT NOT NULL DEFAULT '',
	subject             TEXT NOT NULL DEFAULT '',
	issuer              TEXT NOT NULL DEFAULT '',
	dns_names           TEXT NOT NULL DEFAULT '[]',
	ip_addresses        TEXT NOT NULL DEFAULT '[]',
	not_before          TEXT NOT NULL DEFAULT '',
	not_after           TEXT NOT NULL DEFAULT '',
	fingerprint_sha256  TEXT NOT NULL DEFAULT '',
	key_algorithm       TEXT NOT NULL DEFAULT '',
	is_ca               INTEGER NOT NULL DEFAULT 0,
	has_ca              INTEGER NOT NULL DEFAULT 0,
	has_chain           INTEGER NOT NULL DEFAULT 0,
	serial_number       TEXT NOT NULL DEFAULT '',
	failure_reason      TEXT NOT NULL DEFAULT '',
	created_at          TEXT NOT NULL,
	activated_at        TEXT NOT NULL DEFAULT '',
	UNIQUE(profile_id, revision_id)
);
CREATE INDEX IF NOT EXISTS idx_certificate_revisions_profile ON certificate_revisions(profile_id, created_at);
`,
	},
	{
		version: 20,
		name:    "add_listener_tls_profile",
		sql: `
ALTER TABLE listener_specs ADD COLUMN tls_profile TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 21,
		name:    "add_acl_rules_selector",
		sql: `
ALTER TABLE acl_rules ADD COLUMN selector TEXT NOT NULL DEFAULT 'user';
`,
	},
	{
		version: 22,
		name:    "create_acl_sources",
		sql: `
CREATE TABLE IF NOT EXISTS acl_sources (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	path TEXT NOT NULL UNIQUE,
	body TEXT NOT NULL,
	content_hash TEXT NOT NULL,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
`,
	},
	{
		version: 23,
		name:    "add_acl_rules_scope",
		sql: `
ALTER TABLE acl_rules ADD COLUMN scope TEXT NOT NULL DEFAULT 'global';
ALTER TABLE acl_rules ADD COLUMN listener_id TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 24,
		name:    "add_listener_acl_revisions",
		sql: `
ALTER TABLE preview_revisions ADD COLUMN listener_acl_rendered TEXT NOT NULL DEFAULT '';
ALTER TABLE preview_revisions ADD COLUMN rendered_acl_files_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE deployments ADD COLUMN listener_acl_snapshot TEXT NOT NULL DEFAULT '';
ALTER TABLE deployments ADD COLUMN listener_acl_rendered TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 25,
		name:    "create_managed_acl_files",
		sql: `
CREATE TABLE IF NOT EXISTS managed_acl_files (
	path TEXT PRIMARY KEY,
	listener_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
`,
	},
	{
		version: 26,
		name:    "add_broker_config_changed_directives",
		sql: `
ALTER TABLE broker_config_revisions ADD COLUMN changed_directives TEXT;
`,
	},
	{
		version: 27,
		name:    "create_dynsec_plans",
		sql: `
CREATE TABLE IF NOT EXISTS dynsec_plans (
	id TEXT PRIMARY KEY,
	actor TEXT NOT NULL,
	kind TEXT NOT NULL DEFAULT 'update',
	base_hash TEXT NOT NULL DEFAULT '',
	plan TEXT NOT NULL DEFAULT '',
	desired TEXT NOT NULL DEFAULT '',
	management_client TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	applied_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_dynsec_plans_created ON dynsec_plans(created_at);
`,
	},
	{
		version: 28,
		name:    "bind_deployments_to_revisions",
		sql: `
ALTER TABLE deployments ADD COLUMN revision_id TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 29,
		name:    "end_admin_sessions",
		sql: `
ALTER TABLE admin_users ADD COLUMN session_version INTEGER NOT NULL DEFAULT 0;
ALTER TABLE admin_users ADD COLUMN kept_session TEXT NOT NULL DEFAULT '';
CREATE TABLE revoked_sessions (
	id TEXT PRIMARY KEY,
	expires_at INTEGER NOT NULL
);
`,
	},
}

// AdminUser is the stored administrative user model.
type AdminUser struct {
	ID              int64  `json:"id"`
	Username        string `json:"username"`
	PasswordHash    string `json:"-"`
	Disabled        bool   `json:"disabled"`
	Role            string `json:"role"`
	MFAEnabled      bool   `json:"mfa_enabled"`
	MFASecret       string `json:"-"`
	MFALastTOTPStep int64  `json:"-"`
	// SessionVersion ends the sessions of the user: a token carries the
	// version it was issued with. KeptSession is the one session that stays
	// open, the one that made the change.
	SessionVersion int64     `json:"-"`
	KeptSession    string    `json:"-"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// CreateAdminUserParams holds fields for user creation.
type CreateAdminUserParams struct {
	Username     string
	PasswordHash string
	Disabled     bool
	Role         string
}

// UpdateAdminUserParams holds mutable fields for user updates.
type UpdateAdminUserParams struct {
	Username     string
	PasswordHash *string
	Disabled     bool
	Role         string
	// KeepSession is the session to keep when the update ends the others.
	KeepSession string
}

// MQTTUser is a stored MQTT broker credential.
type MQTTUser struct {
	ID           int64     `json:"id"`
	Username     string    `json:"username"`
	PasswordHash string    `json:"-"`
	Disabled     bool      `json:"disabled"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// CreateMQTTUserParams holds fields for MQTT user creation.
// ServiceReserved lets the caller reject usernames that would shadow the
// broker service account (issue #297). The HTTP layer is the only caller
// that sets it today; tests can opt in to exercise the storage-layer guard.
type CreateMQTTUserParams struct {
	Username        string
	PasswordHash    string
	ServiceReserved string
}

// UpdateMQTTUserParams holds mutable fields for MQTT user updates.
// ServiceReserved applies the same shadowing guard as in CreateMQTTUserParams.
type UpdateMQTTUserParams struct {
	Username        *string
	PasswordHash    *string
	Disabled        *bool
	ServiceReserved string
}

// ErrMQTTUserNotFound is returned when an MQTT user does not exist.
var ErrMQTTUserNotFound = errors.New("mqtt user not found")

// ErrMQTTUserConflict is returned when a rename collides with another
// existing username (issue #297). The transaction is rolled back so the
// cascaded ACL changes are not left half-applied.
var ErrMQTTUserConflict = errors.New("mqtt user conflict")

// ErrMQTTUserServiceReserved is returned when a caller tries to create or
// rename an MQTT user to a username reserved for the broker service account
// (issue #297).
var ErrMQTTUserServiceReserved = errors.New("mqtt user reserved for broker service account")

// BrokerMetricEvent is a persisted broker metric/event without raw payload data.
type BrokerMetricEvent struct {
	ID            int64     `json:"id"`
	Type          string    `json:"type"`
	Status        string    `json:"status,omitempty"`
	Topic         string    `json:"topic,omitempty"`
	PayloadFormat string    `json:"payload_format,omitempty"`
	PayloadBytes  int       `json:"payload_bytes,omitempty"`
	Truncated     bool      `json:"truncated,omitempty"`
	ObservedAt    time.Time `json:"observed_at"`
	CreatedAt     time.Time `json:"created_at"`
}

// CreateBrokerMetricEventParams holds broker metric fields safe for persistence.
type CreateBrokerMetricEventParams struct {
	Type          string
	Status        string
	Topic         string
	PayloadFormat string
	PayloadBytes  int
	Truncated     bool
	ObservedAt    time.Time
}

// BrokerMetricSample stores counters derived from broker events.
type BrokerMetricSample struct {
	ID                int64     `json:"id"`
	ObservedAt        time.Time `json:"observed_at"`
	Status            string    `json:"status,omitempty"`
	MessagesTotal     int       `json:"messages_total"`
	PayloadBytesTotal int       `json:"payload_bytes_total"`
	CreatedAt         time.Time `json:"created_at"`
}

// BrokerMetricQuery controls metric query bounds.
type BrokerMetricQuery struct {
	Since time.Time
	Until time.Time
	Limit int
}

// SecurityEvent is an operator-facing audit event without secrets or request payloads.
type SecurityEvent struct {
	ID         int64     `json:"id"`
	Category   string    `json:"category"`
	Reason     string    `json:"reason"`
	Username   string    `json:"username,omitempty"`
	SourceIP   string    `json:"source_ip,omitempty"`
	Method     string    `json:"method,omitempty"`
	Path       string    `json:"path,omitempty"`
	ObservedAt time.Time `json:"observed_at"`
	CreatedAt  time.Time `json:"created_at"`
}

// CreateSecurityEventParams holds sanitized event fields safe for persistence.
type CreateSecurityEventParams struct {
	Category   string
	Reason     string
	Username   string
	SourceIP   string
	Method     string
	Path       string
	ObservedAt time.Time
}

// SecurityEventQuery controls security event query bounds.
type SecurityEventQuery struct {
	Limit int
}

// AuditEvent is a durable record of a security-relevant administrative action.
type AuditEvent struct {
	ID           int64           `json:"id"`
	OccurredAt   time.Time       `json:"occurred_at"`
	Actor        string          `json:"actor"`
	Action       string          `json:"action"`
	ResourceType string          `json:"resource_type"`
	ResourceID   string          `json:"resource_id,omitempty"`
	Result       string          `json:"result"`
	Metadata     json.RawMessage `json:"metadata"`
}

// CreateAuditEventParams holds fields for audit event creation.
type CreateAuditEventParams struct {
	OccurredAt   time.Time
	Actor        string
	Action       string
	ResourceType string
	ResourceID   string
	Result       string
	Metadata     json.RawMessage
}

// AuditEventQuery controls audit event pagination.
type AuditEventQuery struct {
	Limit  int
	Offset int
}

// JSONSchemaDefinition is an operator-defined JSON schema bound to an MQTT topic filter.
type JSONSchemaDefinition struct {
	ID          int64           `json:"id"`
	Name        string          `json:"name"`
	TopicFilter string          `json:"topic_filter"`
	Schema      json.RawMessage `json:"schema"`
	Description string          `json:"description,omitempty"`
	Enabled     bool            `json:"enabled"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

// CreateJSONSchemaParams holds fields for schema definition creation.
type CreateJSONSchemaParams struct {
	Name        string
	TopicFilter string
	Schema      json.RawMessage
	Description string
	Enabled     bool
}

// UpdateJSONSchemaParams holds mutable schema definition fields.
type UpdateJSONSchemaParams struct {
	Name        string
	TopicFilter string
	Schema      json.RawMessage
	Description string
	Enabled     bool
}

// Store wraps SQLite persistence.
type Store struct {
	db         *sql.DB
	mutationMu sync.Mutex
}

// LockMutations serializes managed MQTT and ACL mutations with deploy apply.
// Deployment code may also hold it while assembling a preview revision so the
// rendered configuration and its immutable base hashes share one snapshot.
// The lock itself does not impose ordering on deployment bookkeeping.
func (s *Store) LockMutations() {
	s.mutationMu.Lock()
}

// UnlockMutations releases the managed configuration mutation lock.
func (s *Store) UnlockMutations() {
	s.mutationMu.Unlock()
}

// sqliteDSNBase returns the "file:" URI form of path with the given query
// params appended. Using the "file:" URI scheme is required for correctness:
// the plain "path?..." form works only when path contains no "?" character;
// any "?" in the path would corrupt DSN parsing in the modernc.org/sqlite
// driver. The "file:" form with url.PathEscape is unambiguous for all paths
// including those with spaces, question marks, or other special characters.
//
// The driver passes SQLITE_OPEN_URI to sqlite3_open_v2 so the "file:" URI is
// handled natively by SQLite. Relative paths remain relative; absolute paths
// (both Unix and Windows) are preserved exactly by PathEscape which encodes
// only characters that are not valid in a URI path segment.
func sqliteDSNBase(path string) string {
	return "file:" + url.PathEscape(path)
}

// SQLiteDSN builds the canonical DSN for the server store. It enables WAL
// journal mode, a 5-second busy timeout, NORMAL synchronous mode, and
// foreign-key enforcement on every connection.
//
// Design notes:
//   - SetMaxOpenConns(1) + SetMaxIdleConns(1) serialise all writes through a
//     single connection, eliminating SQLITE_BUSY from internal goroutines.
//     WAL's reader concurrency only matters for external processes (e.g. the
//     backup CLI); busy_timeout covers that case.
//   - foreign_keys is a per-connection pragma (not persisted), so it must be
//     applied on every new connection via _pragma=.
//   - modernc.org/sqlite automatically runs busy_timeout before other pragmas
//     (gitlab.com/cznic/sqlite issue #198), so declaration order here does not
//     matter.
func SQLiteDSN(path string) string {
	return sqliteDSNBase(path) + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)"
}

// SQLiteBackupDSN builds a read-intent DSN for use by the backup command when
// opening either the source database (for VACUUM INTO) or a backup artifact
// (for validation). It intentionally omits journal_mode(WAL): setting
// journal_mode on the backup artifact would convert it from DELETE mode to WAL,
// which is an unwanted and irreversible side-effect on the artifact file. Only
// busy_timeout is applied so that VACUUM INTO retries under write pressure from
// the server process instead of returning SQLITE_BUSY immediately.
func SQLiteBackupDSN(path string) string {
	return sqliteDSNBase(path) + "?_pragma=busy_timeout(5000)"
}

// Open opens a SQLite database and ensures the schema is initialized.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, fmt.Errorf("database path is required")
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create database directory: %w", err)
	}

	db, err := sql.Open("sqlite", SQLiteDSN(path))
	if err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}

	// Serialise all writes through a single connection. WAL mode allows
	// concurrent reads from additional connections, but having more than one
	// writer causes SQLITE_BUSY under load. A single connection also removes
	// the "cannot start a transaction within a transaction" error that occurs
	// when database/sql re-uses a connection that still has an open transaction.
	// SetMaxIdleConns(1) matches SetMaxOpenConns(1) so that database/sql does
	// not retain more idle connections than the pool can ever open.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	store := &Store{db: db}
	if err := store.Init(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}

	return store, nil
}

// Close closes the database handle.
func (s *Store) Close() error {
	return s.db.Close()
}

// Ping verifies that the database connection is available.
func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

// Init applies database migrations.
func (s *Store) Init(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	if _, err = tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	applied_at TEXT NOT NULL
);
`); err != nil {
		return fmt.Errorf("create schema_migrations table: %w", err)
	}

	for _, migration := range migrations {
		var exists int
		if err = tx.QueryRowContext(ctx, `SELECT 1 FROM schema_migrations WHERE version = ?`, migration.version).Scan(&exists); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check migration %d: %w", migration.version, err)
		}
		if exists == 1 {
			continue
		}

		if _, err = tx.ExecContext(ctx, migration.sql); err != nil {
			return fmt.Errorf("apply migration %d (%s): %w", migration.version, migration.name, err)
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, name, applied_at) VALUES(?, ?, ?)`, migration.version, migration.name, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record migration %d: %w", migration.version, err)
		}
	}

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit migrations: %w", err)
	}
	return nil
}

// CountAdminUsers returns the number of stored admin users.
func (s *Store) CountAdminUsers(ctx context.Context) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM admin_users`).Scan(&count); err != nil {
		return 0, fmt.Errorf("count admin users: %w", err)
	}
	return count, nil
}

// CountActiveAdminUsers returns the number of enabled users with the admin role.
func (s *Store) CountActiveAdminUsers(ctx context.Context) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM admin_users WHERE disabled = 0 AND role = 'admin'`).Scan(&count); err != nil {
		return 0, fmt.Errorf("count active admin users: %w", err)
	}
	return count, nil
}

// CreateFirstAdminUser conditionally creates the first stored admin user. The
// issueSession callback runs inside the transaction so a token-signing failure
// rolls back the insert; callers must not perform external side effects in it.
func (s *Store) CreateFirstAdminUser(ctx context.Context, params CreateAdminUserParams, issueSession func(AdminUser) error) (AdminUser, error) {
	role := strings.TrimSpace(params.Role)
	if role == "" {
		role = "admin"
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AdminUser{}, fmt.Errorf("begin first admin transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	result, err := tx.ExecContext(ctx, `
INSERT INTO admin_users(username, password_hash, disabled, role, mfa_enabled, mfa_secret, created_at, updated_at)
SELECT ?, ?, 0, ?, 0, '', ?, ?
WHERE NOT EXISTS (SELECT 1 FROM admin_users)`,
		strings.TrimSpace(params.Username), params.PasswordHash, role, now, now)
	if err != nil {
		return AdminUser{}, fmt.Errorf("create first admin user: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return AdminUser{}, fmt.Errorf("get first admin insert count: %w", err)
	}
	if rows == 0 {
		return AdminUser{}, ErrAdminSetupComplete
	}
	id, err := result.LastInsertId()
	if err != nil {
		return AdminUser{}, fmt.Errorf("get first admin user id: %w", err)
	}
	user, err := scanAdminUser(tx.QueryRowContext(ctx, `SELECT `+adminUserColumns+` FROM admin_users WHERE id = ?`, id))
	if err != nil {
		return AdminUser{}, err
	}
	if issueSession != nil {
		if err := issueSession(user); err != nil {
			return AdminUser{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return AdminUser{}, fmt.Errorf("commit first admin user: %w", err)
	}
	return user, nil
}

// CreateAdminUser creates a new admin user.
func (s *Store) CreateAdminUser(ctx context.Context, params CreateAdminUserParams) (AdminUser, error) {
	role := strings.TrimSpace(params.Role)
	if role == "" {
		role = "admin"
	}
	now := time.Now().UTC()
	result, err := s.db.ExecContext(
		ctx,
		`INSERT INTO admin_users(username, password_hash, disabled, role, mfa_enabled, mfa_secret, created_at, updated_at) VALUES(?, ?, ?, ?, 0, '', ?, ?)`,
		strings.TrimSpace(params.Username),
		params.PasswordHash,
		boolToInt(params.Disabled),
		role,
		now.Format(time.RFC3339Nano),
		now.Format(time.RFC3339Nano),
	)
	if err != nil {
		return AdminUser{}, fmt.Errorf("create admin user: %w", err)
	}

	id, err := result.LastInsertId()
	if err != nil {
		return AdminUser{}, fmt.Errorf("get created admin user id: %w", err)
	}

	return s.GetAdminUserByID(ctx, id)
}

// GetAdminUserByID returns an admin user by ID.
func (s *Store) GetAdminUserByID(ctx context.Context, id int64) (AdminUser, error) {
	return s.getAdminUser(ctx, `SELECT `+adminUserColumns+` FROM admin_users WHERE id = ?`, id)
}

// GetAdminUserByUsername returns an admin user by username.
func (s *Store) GetAdminUserByUsername(ctx context.Context, username string) (AdminUser, error) {
	return s.getAdminUser(ctx, `SELECT `+adminUserColumns+` FROM admin_users WHERE username = ?`, strings.TrimSpace(username))
}

const adminUserColumns = `id, username, password_hash, disabled, role, mfa_enabled, mfa_secret, mfa_last_totp_step, session_version, kept_session, created_at, updated_at`

func (s *Store) getAdminUser(ctx context.Context, query string, arg any) (AdminUser, error) {
	return scanAdminUser(s.db.QueryRowContext(ctx, query, arg))
}

func scanAdminUser(row interface{ Scan(dest ...any) error }) (AdminUser, error) {
	var user AdminUser
	var disabled int
	var mfaEnabled int
	var createdAt string
	var updatedAt string

	err := row.Scan(
		&user.ID,
		&user.Username,
		&user.PasswordHash,
		&disabled,
		&user.Role,
		&mfaEnabled,
		&user.MFASecret,
		&user.MFALastTOTPStep,
		&user.SessionVersion,
		&user.KeptSession,
		&createdAt,
		&updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return AdminUser{}, ErrUserNotFound
	}
	if err != nil {
		return AdminUser{}, fmt.Errorf("query admin user: %w", err)
	}

	user.Disabled = disabled == 1
	user.MFAEnabled = mfaEnabled == 1
	user.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return AdminUser{}, fmt.Errorf("parse admin user created_at: %w", err)
	}
	user.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt)
	if err != nil {
		return AdminUser{}, fmt.Errorf("parse admin user updated_at: %w", err)
	}

	return user, nil
}

// ListAdminUsers returns all admin users ordered by username.
func (s *Store) ListAdminUsers(ctx context.Context) ([]AdminUser, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+adminUserColumns+` FROM admin_users ORDER BY username ASC`)
	if err != nil {
		return nil, fmt.Errorf("list admin users: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	var users []AdminUser
	for rows.Next() {
		user, err := scanAdminUser(rows)
		if err != nil {
			return nil, err
		}
		users = append(users, user)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate admin users: %w", err)
	}
	return users, nil
}

// UpdateAdminUser updates a stored admin user. A new password or a disabled
// account ends the sessions of the user, except params.KeepSession.
func (s *Store) UpdateAdminUser(ctx context.Context, id int64, params UpdateAdminUserParams) (AdminUser, error) {
	// One transaction: another request must not remove the other admin between
	// the check and the change.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AdminUser{}, fmt.Errorf("begin admin user update: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	current, err := adminUserInTx(ctx, tx, id)
	if err != nil {
		return AdminUser{}, err
	}

	passwordHash := current.PasswordHash
	if params.PasswordHash != nil {
		passwordHash = *params.PasswordHash
	}
	role := strings.TrimSpace(params.Role)
	if role == "" {
		role = current.Role
	}
	if params.Disabled || role != "admin" {
		if err := requireAnotherActiveAdmin(ctx, tx, current); err != nil {
			return AdminUser{}, err
		}
	}
	sessionVersion, keptSession := current.SessionVersion, current.KeptSession
	if params.PasswordHash != nil || (params.Disabled && !current.Disabled) {
		sessionVersion++
		keptSession = params.KeepSession
		if params.Disabled {
			keptSession = ""
		}
	}

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE admin_users SET username = ?, password_hash = ?, disabled = ?, role = ?, session_version = ?, kept_session = ?, updated_at = ? WHERE id = ?`,
		strings.TrimSpace(params.Username),
		passwordHash,
		boolToInt(params.Disabled),
		role,
		sessionVersion,
		keptSession,
		time.Now().UTC().Format(time.RFC3339Nano),
		id,
	); err != nil {
		return AdminUser{}, fmt.Errorf("update admin user: %w", err)
	}
	updated, err := adminUserInTx(ctx, tx, id)
	if err != nil {
		return AdminUser{}, err
	}
	if err := tx.Commit(); err != nil {
		return AdminUser{}, fmt.Errorf("commit admin user update: %w", err)
	}
	return updated, nil
}

// DeleteAdminUser removes an admin user.
func (s *Store) DeleteAdminUser(ctx context.Context, id int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin admin user delete: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	current, err := adminUserInTx(ctx, tx, id)
	if err != nil {
		return err
	}
	if err := requireAnotherActiveAdmin(ctx, tx, current); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM admin_users WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete admin user: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit admin user delete: %w", err)
	}
	return nil
}

func adminUserInTx(ctx context.Context, tx *sql.Tx, id int64) (AdminUser, error) {
	return scanAdminUser(tx.QueryRowContext(ctx, `SELECT `+adminUserColumns+` FROM admin_users WHERE id = ?`, id))
}

// requireAnotherActiveAdmin refuses a change that takes user out of the active
// admins when there is no other one.
func requireAnotherActiveAdmin(ctx context.Context, tx *sql.Tx, user AdminUser) error {
	if user.Role != "admin" || user.Disabled {
		return nil
	}
	var others int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM admin_users WHERE disabled = 0 AND role = 'admin' AND id <> ?`, user.ID).Scan(&others); err != nil {
		return fmt.Errorf("count active admin users: %w", err)
	}
	if others == 0 {
		return ErrLastActiveAdmin
	}
	return nil
}

// RevokeSession ends one session before it expires. It also forgets the
// revoked sessions that have expired by now.
func (s *Store) RevokeSession(ctx context.Context, id string, expiresAt, now time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM revoked_sessions WHERE expires_at <= ?`, now.Unix()); err != nil {
		return fmt.Errorf("prune revoked sessions: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO revoked_sessions(id, expires_at) VALUES(?, ?)`, id, expiresAt.Unix()); err != nil {
		return fmt.Errorf("revoke session: %w", err)
	}
	return nil
}

// SessionRevoked reports whether RevokeSession ended the session.
func (s *Store) SessionRevoked(ctx context.Context, id string) (bool, error) {
	var revoked bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM revoked_sessions WHERE id = ?)`, id).Scan(&revoked); err != nil {
		return false, fmt.Errorf("query revoked session: %w", err)
	}
	return revoked, nil
}

// CreateJSONSchema creates a JSON schema definition.
func (s *Store) CreateJSONSchema(ctx context.Context, params CreateJSONSchemaParams) (JSONSchemaDefinition, error) {
	if err := validateJSONSchemaFields(params.Name, params.TopicFilter, params.Schema); err != nil {
		return JSONSchemaDefinition{}, err
	}
	now := time.Now().UTC()
	result, err := s.db.ExecContext(ctx, `
INSERT INTO json_schemas(name, topic_filter, schema, description, enabled, created_at, updated_at)
VALUES(?, ?, ?, ?, ?, ?, ?)`,
		strings.TrimSpace(params.Name),
		strings.TrimSpace(params.TopicFilter),
		strings.TrimSpace(string(params.Schema)),
		strings.TrimSpace(params.Description),
		boolToInt(params.Enabled),
		now.Format(time.RFC3339Nano),
		now.Format(time.RFC3339Nano),
	)
	if err != nil {
		return JSONSchemaDefinition{}, fmt.Errorf("create json schema: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return JSONSchemaDefinition{}, fmt.Errorf("get json schema id: %w", err)
	}
	return s.GetJSONSchema(ctx, id)
}

// GetJSONSchema returns a schema definition by ID.
func (s *Store) GetJSONSchema(ctx context.Context, id int64) (JSONSchemaDefinition, error) {
	row := s.db.QueryRowContext(ctx, `SELECT id, name, topic_filter, schema, description, enabled, created_at, updated_at FROM json_schemas WHERE id = ?`, id)
	return scanJSONSchema(row)
}

// ListJSONSchemas returns all schema definitions ordered by topic filter and name.
func (s *Store) ListJSONSchemas(ctx context.Context) ([]JSONSchemaDefinition, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, topic_filter, schema, description, enabled, created_at, updated_at FROM json_schemas ORDER BY topic_filter ASC, name ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list json schemas: %w", err)
	}
	defer rows.Close() //nolint:errcheck
	var schemas []JSONSchemaDefinition
	for rows.Next() {
		definition, err := scanJSONSchema(rows)
		if err != nil {
			return nil, err
		}
		schemas = append(schemas, definition)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate json schemas: %w", err)
	}
	return schemas, nil
}

// UpdateJSONSchema updates a schema definition.
func (s *Store) UpdateJSONSchema(ctx context.Context, id int64, params UpdateJSONSchemaParams) (JSONSchemaDefinition, error) {
	if err := validateJSONSchemaFields(params.Name, params.TopicFilter, params.Schema); err != nil {
		return JSONSchemaDefinition{}, err
	}
	result, err := s.db.ExecContext(ctx, `
UPDATE json_schemas SET name = ?, topic_filter = ?, schema = ?, description = ?, enabled = ?, updated_at = ? WHERE id = ?`,
		strings.TrimSpace(params.Name),
		strings.TrimSpace(params.TopicFilter),
		strings.TrimSpace(string(params.Schema)),
		strings.TrimSpace(params.Description),
		boolToInt(params.Enabled),
		time.Now().UTC().Format(time.RFC3339Nano),
		id,
	)
	if err != nil {
		return JSONSchemaDefinition{}, fmt.Errorf("update json schema: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return JSONSchemaDefinition{}, fmt.Errorf("get updated json schema row count: %w", err)
	} else if affected == 0 {
		return JSONSchemaDefinition{}, sql.ErrNoRows
	}
	return s.GetJSONSchema(ctx, id)
}

// DeleteJSONSchema removes a schema definition.
func (s *Store) DeleteJSONSchema(ctx context.Context, id int64) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM json_schemas WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete json schema: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("get deleted json schema row count: %w", err)
	} else if affected == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func validateJSONSchemaFields(name, topicFilter string, schemaDoc json.RawMessage) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("schema name is required")
	}
	if err := acl.ValidateTopicFilter(strings.TrimSpace(topicFilter)); err != nil {
		return err
	}
	if len(schemaDoc) > 64*1024 {
		return fmt.Errorf("schema document exceeds 65536 bytes")
	}
	if err := schema.ValidateSchemaDocument(schemaDoc); err != nil {
		return err
	}
	return nil
}

func scanJSONSchema(rows interface{ Scan(dest ...any) error }) (JSONSchemaDefinition, error) {
	var definition JSONSchemaDefinition
	var schemaText string
	var enabled int
	var createdAt string
	var updatedAt string
	if err := rows.Scan(&definition.ID, &definition.Name, &definition.TopicFilter, &schemaText, &definition.Description, &enabled, &createdAt, &updatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return JSONSchemaDefinition{}, err
		}
		return JSONSchemaDefinition{}, fmt.Errorf("scan json schema: %w", err)
	}
	definition.Schema = json.RawMessage(schemaText)
	definition.Enabled = enabled == 1
	var err error
	definition.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return JSONSchemaDefinition{}, fmt.Errorf("parse json schema created_at: %w", err)
	}
	definition.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt)
	if err != nil {
		return JSONSchemaDefinition{}, fmt.Errorf("parse json schema updated_at: %w", err)
	}
	return definition, nil
}

// RecordBrokerMetricEvent stores a broker event and its derived counter sample.
func (s *Store) RecordBrokerMetricEvent(ctx context.Context, params CreateBrokerMetricEventParams) (BrokerMetricEvent, error) {
	if strings.TrimSpace(params.Type) == "" {
		return BrokerMetricEvent{}, fmt.Errorf("broker metric event type is required")
	}
	if params.PayloadBytes < 0 {
		return BrokerMetricEvent{}, fmt.Errorf("broker metric payload bytes cannot be negative")
	}
	observedAt := params.ObservedAt.UTC()
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}
	createdAt := time.Now().UTC()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return BrokerMetricEvent{}, fmt.Errorf("begin broker metric transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	result, err := tx.ExecContext(ctx, `
INSERT INTO broker_metric_events(type, status, topic, payload_format, payload_bytes, truncated, observed_at, created_at)
VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		strings.TrimSpace(params.Type),
		strings.TrimSpace(params.Status),
		strings.TrimSpace(params.Topic),
		strings.TrimSpace(params.PayloadFormat),
		params.PayloadBytes,
		boolToInt(params.Truncated),
		observedAt.Format(time.RFC3339Nano),
		createdAt.Format(time.RFC3339Nano),
	)
	if err != nil {
		return BrokerMetricEvent{}, fmt.Errorf("insert broker metric event: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return BrokerMetricEvent{}, fmt.Errorf("get broker metric event id: %w", err)
	}

	messagesTotal := 0
	payloadBytesTotal := 0
	if strings.TrimSpace(params.Type) == "topic_message" {
		messagesTotal = 1
		payloadBytesTotal = params.PayloadBytes
	}
	if _, err = tx.ExecContext(ctx, `
INSERT INTO broker_metric_samples(observed_at, status, messages_total, payload_bytes_total, created_at)
VALUES(?, ?, ?, ?, ?)`,
		observedAt.Format(time.RFC3339Nano),
		strings.TrimSpace(params.Status),
		messagesTotal,
		payloadBytesTotal,
		createdAt.Format(time.RFC3339Nano),
	); err != nil {
		return BrokerMetricEvent{}, fmt.Errorf("insert broker metric sample: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return BrokerMetricEvent{}, fmt.Errorf("commit broker metric event: %w", err)
	}

	return BrokerMetricEvent{
		ID:            id,
		Type:          strings.TrimSpace(params.Type),
		Status:        strings.TrimSpace(params.Status),
		Topic:         strings.TrimSpace(params.Topic),
		PayloadFormat: strings.TrimSpace(params.PayloadFormat),
		PayloadBytes:  params.PayloadBytes,
		Truncated:     params.Truncated,
		ObservedAt:    observedAt,
		CreatedAt:     createdAt,
	}, nil
}

// ListBrokerMetricEvents returns persisted broker events ordered newest first.
func (s *Store) ListBrokerMetricEvents(ctx context.Context, query BrokerMetricQuery) ([]BrokerMetricEvent, error) {
	where, args := brokerMetricWhere(query)
	limit := query.Limit
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, `SELECT id, type, status, topic, payload_format, payload_bytes, truncated, observed_at, created_at FROM broker_metric_events`+where+` ORDER BY observed_at DESC, id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("list broker metric events: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	var events []BrokerMetricEvent
	for rows.Next() {
		event, err := scanBrokerMetricEvent(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate broker metric events: %w", err)
	}
	return events, nil
}

// ListBrokerMetricSamples returns persisted broker metric samples ordered newest first.
func (s *Store) ListBrokerMetricSamples(ctx context.Context, query BrokerMetricQuery) ([]BrokerMetricSample, error) {
	where, args := brokerMetricWhere(query)
	limit := query.Limit
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, `SELECT id, observed_at, status, messages_total, payload_bytes_total, created_at FROM broker_metric_samples`+where+` ORDER BY observed_at DESC, id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("list broker metric samples: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	var samples []BrokerMetricSample
	for rows.Next() {
		var sample BrokerMetricSample
		var observedAt string
		var createdAt string
		if err := rows.Scan(&sample.ID, &observedAt, &sample.Status, &sample.MessagesTotal, &sample.PayloadBytesTotal, &createdAt); err != nil {
			return nil, fmt.Errorf("scan broker metric sample: %w", err)
		}
		var err error
		sample.ObservedAt, err = time.Parse(time.RFC3339Nano, observedAt)
		if err != nil {
			return nil, fmt.Errorf("parse broker metric sample observed_at: %w", err)
		}
		sample.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
		if err != nil {
			return nil, fmt.Errorf("parse broker metric sample created_at: %w", err)
		}
		samples = append(samples, sample)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate broker metric samples: %w", err)
	}
	return samples, nil
}

// PruneBrokerMetrics deletes broker metrics older than cutoff and returns deleted row counts.
func (s *Store) PruneBrokerMetrics(ctx context.Context, cutoff time.Time) (int64, int64, error) {
	cutoffText := cutoff.UTC().Format(time.RFC3339Nano)
	eventResult, err := s.db.ExecContext(ctx, `DELETE FROM broker_metric_events WHERE observed_at < ?`, cutoffText)
	if err != nil {
		return 0, 0, fmt.Errorf("prune broker metric events: %w", err)
	}
	sampleResult, err := s.db.ExecContext(ctx, `DELETE FROM broker_metric_samples WHERE observed_at < ?`, cutoffText)
	if err != nil {
		return 0, 0, fmt.Errorf("prune broker metric samples: %w", err)
	}
	eventsDeleted, err := eventResult.RowsAffected()
	if err != nil {
		return 0, 0, fmt.Errorf("count pruned broker metric events: %w", err)
	}
	samplesDeleted, err := sampleResult.RowsAffected()
	if err != nil {
		return 0, 0, fmt.Errorf("count pruned broker metric samples: %w", err)
	}
	return eventsDeleted, samplesDeleted, nil
}

// PruneAuditEvents deletes audit events older than cutoff and returns the number of rows removed.
func (s *Store) PruneAuditEvents(ctx context.Context, cutoff time.Time) (int64, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM audit_events WHERE occurred_at < ?`, cutoff.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return 0, fmt.Errorf("prune audit events: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count pruned audit events: %w", err)
	}
	return affected, nil
}

// PruneSecurityEvents deletes security events older than cutoff and returns the number of rows removed.
func (s *Store) PruneSecurityEvents(ctx context.Context, cutoff time.Time) (int64, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM security_events WHERE observed_at < ?`, cutoff.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return 0, fmt.Errorf("prune security events: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count pruned security events: %w", err)
	}
	return affected, nil
}

// RecordAuditEvent stores a sanitized audit event.
func (s *Store) RecordAuditEvent(ctx context.Context, params CreateAuditEventParams) (AuditEvent, error) {
	occurredAt := params.OccurredAt.UTC()
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	}
	metadata := strings.TrimSpace(string(params.Metadata))
	if metadata == "" || !json.Valid([]byte(metadata)) {
		metadata = "{}"
	}

	result, err := s.db.ExecContext(ctx, `
INSERT INTO audit_events(occurred_at, actor, action, resource_type, resource_id, result, metadata)
VALUES(?, ?, ?, ?, ?, ?, ?)`,
		occurredAt.Format(time.RFC3339Nano),
		defaultString(strings.TrimSpace(params.Actor), "unknown"),
		strings.TrimSpace(params.Action),
		strings.TrimSpace(params.ResourceType),
		strings.TrimSpace(params.ResourceID),
		defaultString(strings.TrimSpace(params.Result), "unknown"),
		metadata,
	)
	if err != nil {
		return AuditEvent{}, fmt.Errorf("record audit event: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return AuditEvent{}, fmt.Errorf("get audit event id: %w", err)
	}
	return AuditEvent{
		ID:           id,
		OccurredAt:   occurredAt,
		Actor:        defaultString(strings.TrimSpace(params.Actor), "unknown"),
		Action:       strings.TrimSpace(params.Action),
		ResourceType: strings.TrimSpace(params.ResourceType),
		ResourceID:   strings.TrimSpace(params.ResourceID),
		Result:       defaultString(strings.TrimSpace(params.Result), "unknown"),
		Metadata:     json.RawMessage(metadata),
	}, nil
}

// ListAuditEvents returns audit events ordered newest first with offset pagination.
func (s *Store) ListAuditEvents(ctx context.Context, query AuditEventQuery) ([]AuditEvent, error) {
	limit := query.Limit
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	offset := query.Offset
	if offset < 0 {
		offset = 0
	}

	rows, err := s.db.QueryContext(ctx, `SELECT id, occurred_at, actor, action, resource_type, resource_id, result, metadata FROM audit_events ORDER BY occurred_at DESC, id DESC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("list audit events: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	var events []AuditEvent
	for rows.Next() {
		var event AuditEvent
		var occurredAt string
		var metadata string
		if err := rows.Scan(&event.ID, &occurredAt, &event.Actor, &event.Action, &event.ResourceType, &event.ResourceID, &event.Result, &metadata); err != nil {
			return nil, fmt.Errorf("scan audit event: %w", err)
		}
		var err error
		event.OccurredAt, err = time.Parse(time.RFC3339Nano, occurredAt)
		if err != nil {
			return nil, fmt.Errorf("parse audit event occurred_at: %w", err)
		}
		event.Metadata = json.RawMessage(metadata)
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate audit events: %w", err)
	}
	return events, nil
}

// RecordSecurityEvent stores a sanitized security event for operator visibility.
func (s *Store) RecordSecurityEvent(ctx context.Context, params CreateSecurityEventParams) (SecurityEvent, error) {
	category := strings.TrimSpace(params.Category)
	reason := strings.TrimSpace(params.Reason)
	if category == "" {
		return SecurityEvent{}, fmt.Errorf("security event category is required")
	}
	if reason == "" {
		return SecurityEvent{}, fmt.Errorf("security event reason is required")
	}
	observedAt := params.ObservedAt.UTC()
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}
	createdAt := time.Now().UTC()

	result, err := s.db.ExecContext(ctx, `
INSERT INTO security_events(category, reason, username, source_ip, method, path, observed_at, created_at)
VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		category,
		reason,
		strings.TrimSpace(params.Username),
		strings.TrimSpace(params.SourceIP),
		strings.TrimSpace(params.Method),
		strings.TrimSpace(params.Path),
		observedAt.Format(time.RFC3339Nano),
		createdAt.Format(time.RFC3339Nano),
	)
	if err != nil {
		return SecurityEvent{}, fmt.Errorf("insert security event: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return SecurityEvent{}, fmt.Errorf("get security event id: %w", err)
	}

	return SecurityEvent{
		ID:         id,
		Category:   category,
		Reason:     reason,
		Username:   strings.TrimSpace(params.Username),
		SourceIP:   strings.TrimSpace(params.SourceIP),
		Method:     strings.TrimSpace(params.Method),
		Path:       strings.TrimSpace(params.Path),
		ObservedAt: observedAt,
		CreatedAt:  createdAt,
	}, nil
}

// ListSecurityEvents returns recent security events ordered newest first.
func (s *Store) ListSecurityEvents(ctx context.Context, query SecurityEventQuery) ([]SecurityEvent, error) {
	limit := query.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}

	rows, err := s.db.QueryContext(ctx, `SELECT id, category, reason, username, source_ip, method, path, observed_at, created_at FROM security_events ORDER BY observed_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("list security events: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	var events []SecurityEvent
	for rows.Next() {
		event, err := scanSecurityEvent(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate security events: %w", err)
	}
	return events, nil
}

func scanBrokerMetricEvent(rows interface {
	Scan(dest ...any) error
}) (BrokerMetricEvent, error) {
	var event BrokerMetricEvent
	var truncated int
	var observedAt string
	var createdAt string
	if err := rows.Scan(&event.ID, &event.Type, &event.Status, &event.Topic, &event.PayloadFormat, &event.PayloadBytes, &truncated, &observedAt, &createdAt); err != nil {
		return BrokerMetricEvent{}, fmt.Errorf("scan broker metric event: %w", err)
	}
	var err error
	event.Truncated = truncated == 1
	event.ObservedAt, err = time.Parse(time.RFC3339Nano, observedAt)
	if err != nil {
		return BrokerMetricEvent{}, fmt.Errorf("parse broker metric event observed_at: %w", err)
	}
	event.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return BrokerMetricEvent{}, fmt.Errorf("parse broker metric event created_at: %w", err)
	}
	return event, nil
}

func scanSecurityEvent(rows interface {
	Scan(dest ...any) error
}) (SecurityEvent, error) {
	var event SecurityEvent
	var observedAt string
	var createdAt string
	if err := rows.Scan(&event.ID, &event.Category, &event.Reason, &event.Username, &event.SourceIP, &event.Method, &event.Path, &observedAt, &createdAt); err != nil {
		return SecurityEvent{}, fmt.Errorf("scan security event: %w", err)
	}
	var err error
	event.ObservedAt, err = time.Parse(time.RFC3339Nano, observedAt)
	if err != nil {
		return SecurityEvent{}, fmt.Errorf("parse security event observed_at: %w", err)
	}
	event.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return SecurityEvent{}, fmt.Errorf("parse security event created_at: %w", err)
	}
	return event, nil
}

func brokerMetricWhere(query BrokerMetricQuery) (string, []any) {
	var clauses []string
	var args []any
	if !query.Since.IsZero() {
		clauses = append(clauses, "observed_at >= ?")
		args = append(args, query.Since.UTC().Format(time.RFC3339Nano))
	}
	if !query.Until.IsZero() {
		clauses = append(clauses, "observed_at <= ?")
		args = append(args, query.Until.UTC().Format(time.RFC3339Nano))
	}
	if len(clauses) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

func defaultString(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
