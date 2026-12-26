# MCM environment variable reference

<!-- Generated from internal/config/env_bindings.go. Do not edit by hand:
     change the table there and run "task docs:gen". -->

MCM reads its configuration from these variables. An empty variable counts as
unset. A malformed value, or an unknown `MCM_*` name, stops MCM at startup
with an error that names the variable.

`MCM_CONFIG_FILE` points at an optional YAML file with the same options, under
the YAML path of each row. MCM reads the file first and the variables override
it. A path that does not exist is an error.

These options never had an effect and were removed. MCM still starts when one
is set, and logs a warning: `MCM_AUTH_LOGIN_LOCKOUT_COOLDOWN`, `MCM_ALERTING_COOLDOWN`,
`MCM_MOSQUITTO_DATA_DIR`, `MCM_MOSQUITTO_DEPLOY_WORKDIR`.

The variables that only the Compose files and the broker container read, such
as `MCM_IMAGE` or `MCM_BROKER_LOG_MAX_BYTES`, are in the comments of
[docker-compose.prod.yml](../docker-compose.prod.yml) and in the
[production guide](./production.md).

| Variable | YAML path | Default | Description |
| --- | --- | --- | --- |
| `MCM_HTTP_BIND_ADDRESS` | `http.bind_address` | `0.0.0.0` | Interface the HTTP API binds to. In a container keep the default and publish the port on the loopback interface; use 127.0.0.1 when MCM runs directly on the host behind a proxy. |
| `MCM_HTTP_PORT` | `http.port` | `8080` | TCP port for the HTTP API. 1..65535. |
| `MCM_HTTP_TRUSTED_PROXIES` | `http.trusted_proxies` | *(unset)* | Comma-separated IP/CIDR list. MCM honors X-Forwarded-For / X-Real-IP from peers in this list. Empty (default) trusts no proxy. |
| `MCM_HTTP_TLS_ENABLED` | `http.tls.enabled` | `false` | Serve HTTPS directly from MCM. Off (default) means terminate TLS at the proxy. |
| `MCM_HTTP_TLS_CERT_FILE` | `http.tls.cert_file` | *(unset)* | Path to PEM-encoded server certificate. Required when http.tls.enabled is true. |
| `MCM_HTTP_TLS_KEY_FILE` | `http.tls.key_file` | *(unset)* | Path to PEM-encoded server private key. Required when http.tls.enabled is true. |
| `MCM_HTTP_TLS_MIN_VERSION` | `http.tls.min_version` | `1.2` | Minimum TLS version for the HTTPS listener. "1.2" or "1.3". |
| `MCM_HTTP_TLS_CLIENT_CA_FILE` | `http.tls.client_ca_file` | *(unset)* | Path to PEM-encoded CA bundle for mTLS client cert verification. Required when require_client_cert is true. |
| `MCM_HTTP_TLS_REQUIRE_CLIENT_CERT` | `http.tls.require_client_cert` | `false` | Enforce mTLS: every request must present a client certificate signed by client_ca_file. |
| `MCM_HTTP_CORS_ALLOWED_ORIGINS` | `http.cors.allowed_origins` | *(unset)* | Comma-separated list of exact origins (scheme://host[:port]) permitted to make cross-origin requests. Empty (default) = same-origin only. |
| `MCM_DATABASE_BACKEND` | `database.backend` | `sqlite` | Only "sqlite" is implemented. Validation accepts "postgres" for forward-compatibility, but selecting it aborts startup. |
| `MCM_DATABASE_PATH` | `database.path` | `/var/lib/mcm/mcm.db` | SQLite file path. Parent dir must be writable so the JWT-secret bootstrap can persist. |
| `MCM_DATABASE_DSN` | `database.dsn` | *(unset)* | Reserved for an unimplemented Postgres backend; not usable in this release. |
| `MCM_AUTH_JWT_SECRET` | `auth.jwt_secret` | *(unset)* | HMAC secret for signing JWTs. >=32 chars. If unset, a random one is generated and persisted to .bootstrap.json next to the database (mode 0600). |
| `MCM_AUTH_TOKEN_TTL` | `auth.token_ttl` | `24h` | JWT lifetime. Go duration (e.g. "24h"). |
| `MCM_SETUP_TOKEN` | `auth.setup_token` | *(unset)* | Required token for interactive first-admin setup. No setup is allowed when unset. |
| `MCM_BOOTSTRAP_ADMIN_USERNAME` | `auth.bootstrap_admin.username` | *(unset)* | Explicit first-boot admin username for automated provisioning. |
| `MCM_BOOTSTRAP_ADMIN_PASSWORD` | `auth.bootstrap_admin.password` | *(unset)* | Explicit first-boot admin password for automated provisioning. >=8 chars, non-trivial. |
| `MCM_AUTH_LOGIN_LOCKOUT_WINDOW` | `auth.login_lockout.window` | `15m` | Sliding window for failed-login counting. Go duration. |
| `MCM_AUTH_LOGIN_LOCKOUT_MAX_ATTEMPTS` | `auth.login_lockout.max_attempts` | `6` | Maximum failed logins within window before the source is locked out. >=1. |
| `MCM_MOSQUITTO_HOST` | `mosquitto.host` | `mosquitto` | Broker hostname or IP. The default is the service name of the bundled Compose stacks. |
| `MCM_MOSQUITTO_PORT` | `mosquitto.port` | `1883` | Broker TCP port. 1..65535. Use 8883 for TLS. |
| `MCM_MOSQUITTO_USERNAME` | `mosquitto.username` | *(unset)* | Broker service user. Both _USERNAME and _PASSWORD must be set or both empty. |
| `MCM_MOSQUITTO_PASSWORD` | `mosquitto.password` | *(unset)* | Broker service user password. Read from a secret manager in production. |
| `MCM_MOSQUITTO_TLS_ENABLED` | `mosquitto.tls.enabled` | `false` | Connect to the broker over TLS (typically port 8883). |
| `MCM_MOSQUITTO_TLS_CA_CERT_FILE` | `mosquitto.tls.ca_cert_file` | *(unset)* | Path to PEM-encoded CA bundle used to verify the broker certificate. Required when mosquitto.tls.enabled is true. |
| `MCM_MOSQUITTO_TLS_CLIENT_CERT_FILE` | `mosquitto.tls.client_cert_file` | *(unset)* | Path to PEM-encoded client certificate for mTLS to the broker. Required when mosquitto.tls.enabled is true. |
| `MCM_MOSQUITTO_TLS_CLIENT_KEY_FILE` | `mosquitto.tls.client_key_file` | *(unset)* | Path to PEM-encoded client private key for mTLS to the broker. Required when mosquitto.tls.enabled is true. |
| `MCM_MOSQUITTO_TLS_INSECURE_SKIP_VERIFY` | `mosquitto.tls.insecure_skip_verify` | `false` | Skip broker certificate verification. DEV-ONLY escape hatch for self-signed testing; never enable in production. |
| `MCM_MOSQUITTO_DEPLOY_MODE` | `mosquitto.deploy.mode` | *(unset)* | Deploy strategy. "" (disabled), "file" (write passwd/acl on disk + SIGHUP), or "docker" (write files + docker exec). |
| `MCM_MOSQUITTO_DEPLOY_ACL_PATH` | `mosquitto.deploy.acl_path` | *(unset)* | On-disk path for the rendered ACL file. Required when deploy.mode is "file" or "docker". |
| `MCM_MOSQUITTO_DEPLOY_PASSWD_PATH` | `mosquitto.deploy.passwd_path` | *(unset)* | On-disk path for the rendered passwd file. Required when deploy.mode is "file" or "docker". |
| `MCM_MOSQUITTO_DEPLOY_PID_PATH` | `mosquitto.deploy.pid_path` | *(unset)* | Path to the broker's PID file. Optional even when deploy.mode is "file". |
| `MCM_MOSQUITTO_DEPLOY_CONTAINER_NAME` | `mosquitto.deploy.container_name` | *(unset)* | Mosquitto container name for the "docker" deploy strategy (used by `docker exec kill -HUP 1`). |
| `MCM_MOSQUITTO_DEPLOY_RELOAD_STRATEGY` | `mosquitto.deploy.reload_strategy` | *(unset)* | Reload strategy for the "file" deploy mode. "" or "sighup" (the only supported strategy right now). |
| `MCM_MOSQUITTO_DEPLOY_RELOAD_COMMAND` | `mosquitto.deploy.reload_command` | *(unset)* | Whitespace-separated command + argv that MCM invokes after a successful deploy write. Example: "systemctl reload mosquitto.service". Takes precedence over the reload strategy and the PID path. Required in production, where MCM has no Docker socket. |
| `MCM_MOSQUITTO_DEPLOY_RESTART_COMMAND` | `mosquitto.deploy.restart_command` | *(unset)* | Whitespace-separated command + argv that MCM invokes when a change needs a broker RESTART (a bridge, a plugin, the dynamic security plugin — Mosquitto reads them only at start-up). Separate from the reload command on purpose: a reload does not restart the broker. Example: "systemctl restart mosquitto.service". Unset means the deployment cannot restart the broker and a change that needs one is refused or stays pending_activation instead of being reported active (issue #294). |
| `MCM_MOSQUITTO_DEPLOY_HEALTHCHECK_TIMEOUT` | `mosquitto.deploy.healthcheck_timeout` | `5s` | Max time the deploy service waits for the broker to come back healthy after a reload. Go duration. |
| `MCM_MOSQUITTO_CONFIG_DIR` | `mosquitto.config_dir` | *(unset)* | Directory of the broker configuration as MCM sees it. MCM writes the broker certificate material into it; the certificate surface stays disabled while it is unset. |
| `MCM_MOSQUITTO_BROKER_CONFIG_DIR` | `mosquitto.broker_config_dir` | *(unset)* | Path the broker uses for the same directory, that is, the same volume as MCM_MOSQUITTO_CONFIG_DIR under the mount of the broker. Unset means /mosquitto/config. |
| `MCM_MOSQUITTO_COMPOSE_PATH` | `mosquitto.compose_path` | *(unset)* | Path to the docker-compose.yml that lists the broker's published ports. With a deploy mode set, MCM also restarts the broker through it for listener and certificate changes. When unset, listener ports are not checked against it and the restart uses the mechanism of the deploy mode. |
| `MCM_MOSQUITTO_COMPOSE_SERVICE` | `mosquitto.compose_service` | `mosquitto` | Service of MCM_MOSQUITTO_COMPOSE_PATH that runs Mosquitto. |
| `MCM_MOSQUITTO_LOG_PATH` | `mosquitto.log_path` | *(unset)* | Path to Mosquitto's log file, which MCM reads for the Logs view. Unset disables broker log ingestion. |
| `MCM_MOSQUITTO_SPARKPLUG_PAYLOAD_DECODE` | `mosquitto.sparkplug_payload_decode` | `false` | Decode Sparkplug B payloads into typed metrics on the broker events stream. |
| `MCM_MOSQUITTO_SPARKPLUG_MAX_METRICS` | `mosquitto.sparkplug_max_metrics` | `50` | Cap on the number of metrics kept per Sparkplug payload (defends against unbounded payloads). >=1. |
| `MCM_METRICS_BROKER_RETENTION` | `metrics.broker_retention` | `168h` | How long broker events are persisted. Go duration. |
| `MCM_METRICS_AUDIT_RETENTION` | `metrics.audit_retention` | `2160h` | How long audit events are persisted. Go duration. |
| `MCM_METRICS_SECURITY_RETENTION` | `metrics.security_retention` | `2160h` | How long security events are persisted. Go duration. |
| `MCM_ALERTING_ENABLED` | `alerting.enabled` | `false` | Send operational alerts to the configured webhook endpoint. |
| `MCM_ALERTING_ENDPOINT_URL` | `alerting.endpoint_url` | *(unset)* | Webhook URL to receive operational alerts. Required when alerting.enabled is true. |
| `MCM_ALERTING_TIMEOUT` | `alerting.timeout` | `5s` | Timeout for individual webhook POSTs. Go duration. |
| `MCM_ALERTING_SIGNING_SECRET` | `alerting.signing_secret` | *(unset)* | HMAC-SHA256 secret used to sign the X-MCM-Signature header on outbound alerts. |
| `MCM_LOG_LEVEL` | `logging.level` | `info` | Log verbosity. One of "debug", "info", "warn", "error". |
| `MCM_LOG_FORMAT` | `logging.format` | `json` | Log output format. "json" (recommended for production / SIEM) or "text". |
