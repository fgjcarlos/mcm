package config

import "fmt"

// exampleYAML returns a documented example configuration file.
// It is a complete, valid sample (every required field populated) so an
// operator copying it as a starting point gets a config that passes
// Validate() and only needs edits. The example fills in a JWT secret and
// explicit bootstrap admin credentials so it remains runnable as-is.
func exampleYAML() string {
	cfg := Default()
	cfg.Auth.JWTSecret = "0123456789abcdef0123456789abcdef"
	cfg.Auth.BootstrapAdmin = BootstrapAdminConfig{
		Username: "admin",
		Password: "bootstrap-secret-password",
	}
	return renderYAML(cfg)
}

func renderYAML(cfg Config) string {
	return fmt.Sprintf(`# MCM configuration
# HTTP listener configuration.
# Enable tls.enabled and point cert_file/key_file at PEM files to serve HTTPS.
# Set require_client_cert and client_ca_file to enforce mTLS.
http:
  bind_address: %q
  port: %d
  # Trusted reverse-proxy IPs/CIDRs. When the direct peer matches one of these,
  # X-Forwarded-For / X-Real-IP is used to determine the client IP (for rate-limit
  # lockout and audit). Empty = trust no headers and always use the peer address.
  trusted_proxies: []
  tls:
    enabled: %t
    cert_file: ""
    key_file: ""
    # Minimum TLS version: "1.2" (broad compatibility) or "1.3".
    min_version: %q
    client_ca_file: ""
    require_client_cert: false

# SQLite is the only implemented storage backend. Config validation accepts
# "postgres" for forward-compatibility, but configuring it aborts startup with
# an error directing the operator to use "sqlite".
database:
  backend: "sqlite"
  path: %q
  # postgres DSN example (accepted by validation for forward-compatibility only;
  # PostgreSQL is not implemented, and configuring it aborts startup with an
  # error directing the operator to use "sqlite"):
  # dsn: "postgres://user:pass@host:5432/mcm?sslmode=require"

# API authentication settings.
auth:
  jwt_secret: %q
  token_ttl: %q
  bootstrap_admin:
    username: %q
    password: %q
  # Admin login brute-force protection. When more than max_attempts failed
  # logins are recorded for the same source IP (or username) inside window,
  # additional attempts return HTTP 429 with a Retry-After header.
  login_lockout:
    window: %q
    max_attempts: %d

# Mosquitto connection settings.
# Prefer secret mounts, generated config, or deployment templating for credentials and TLS files in production.
# For production TLS, use a TLS listener (often port 8883), mount CA/client cert/key
# files read-only, and keep insecure_skip_verify false.
mosquitto:
  host: %q
  port: %d
  username: ""
  password: ""
  tls:
    enabled: %t
    ca_cert_file: ""
    client_cert_file: ""
    client_key_file: ""
    # Development-only escape hatch for self-signed testing; never enable in production.
    insecure_skip_verify: %t
  # deploy controls how MCM writes ACL/password files and signals the broker.
  # mode: "" (disabled), "file" (local filesystem + SIGHUP), "docker" (docker exec).
  # deploy:
  #   mode: file
  #   acl_path: /etc/mosquitto/acl
  #   passwd_path: /etc/mosquitto/passwd
  #   pid_path: /var/run/mosquitto/mosquitto.pid
  #   container_name: ""   # only required for docker mode
  # compose_path optionally enables host-port discovery from a Compose file.
  # compose_service defaults to "mosquitto" when compose_path is configured.
  # compose_path: /path/to/docker-compose.yml
  # compose_service: mosquitto

# Broker metric/event persistence. Raw message payloads are not stored.
# Audit and security event retention defaults to 90 days.
metrics:
  broker_retention: %q
  audit_retention: %q
  security_retention: %q

# Optional outbound webhook alerts for operational events.
# signing_secret enables the X-MCM-Signature HMAC-SHA256 header.
alerting:
  enabled: %t
  endpoint_url: ""
  timeout: %q
  signing_secret: ""

# Valid levels: debug, info, warn, error.
# Valid formats: json (default, recommended for production / SIEM ingestion) or text.
logging:
  level: %q
  format: %q
`, cfg.HTTP.BindAddress, cfg.HTTP.Port, cfg.HTTP.TLS.Enabled, cfg.HTTP.TLS.MinVersion, cfg.Database.Path, cfg.Auth.JWTSecret, cfg.Auth.TokenTTL, cfg.Auth.BootstrapAdmin.Username, cfg.Auth.BootstrapAdmin.Password, cfg.Auth.LoginLockout.Window, cfg.Auth.LoginLockout.MaxAttempts, cfg.Mosquitto.Host, cfg.Mosquitto.Port, cfg.Mosquitto.TLS.Enabled, cfg.Mosquitto.TLS.InsecureSkipVerify, cfg.Metrics.BrokerRetention, cfg.Metrics.AuditRetention, cfg.Metrics.SecurityRetention, cfg.Alerting.Enabled, cfg.Alerting.Timeout, cfg.Logging.Level, cfg.Logging.Format)
}
