# Mosquitto Control Manager (MCM)

[![CI](https://github.com/fgjcarlos/mcm/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/fgjcarlos/mcm/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue)](./LICENSE)
[![Go](https://img.shields.io/badge/go-1.25-00ADD8?logo=go&logoColor=white)](./go.mod)
[![Node](https://img.shields.io/badge/node-22.13%20%7C%2024-339933?logo=node.js&logoColor=white)](./frontend/.nvmrc)
[![OpenAPI](https://img.shields.io/badge/OpenAPI-3.1-6BA539?logo=openapiinitiative&logoColor=white)](./docs/openapi.yaml)

**Website**: [fgjcarlos.github.io/mcm](https://fgjcarlos.github.io/mcm) · An open source graphical configuration manager for Eclipse Mosquitto.

> **Goal:** import, edit, validate, review, apply, and recover the configuration of one Mosquitto instance from a web interface, for explicitly supported broker versions.

Mosquitto remains the external MQTT broker. MCM provides the administration UI and API, stores its management state in SQLite, and connects to the broker for diagnostics.

## Project status

**Alpha — the graphical configuration MVP is not complete.** Today MCM manages MQTT users and basic ACLs, previews and applies their password/ACL files, manages the broker's MQTT listeners and its TLS certificate material, edits the general broker settings (persistence, queues, sessions and logging), manages the bridge connections to remote brokers and the plugins of the broker — including the security database of the dynamic security plugin — and provides observed traffic, broker metrics and logs, operator accounts, MFA and audit views. The advanced root `mosquitto.conf` editor supports import, draft validation, immutable review, apply and revision recovery, while the directives that are not exposed yet are not editable from the UI. `/api/v1/settings` is read-only and describes MCM settings, not the broker's full configuration.

### Available today

| Capability | Current scope |
| --- | --- |
| MQTT users and ACLs | Available; changes require a separate Deploy action. Native ACL coverage is partial. |
| Preview, apply and history | Available for password/ACL files, listeners, certificate material and the root configuration. Every apply route requires recent MFA: users and ACLs, the root configuration and its settings, listeners, certificate material, bridges, plugins, and the Dynamic Security apply and adoption. Configuration recovery restores, reloads and verifies MQTT access after an activation failure. |
| Listeners and broker TLS | Available when MCM can write `mosquitto.conf` and restart the broker (see [the configuration workflow](./docs/configuration-workflow.md#listeners-and-certificates-need-broker-control)); otherwise an apply is refused. A listener is bound to a certificate profile, with optional mutual TLS, and the material is rotated as an immutable revision. |
| General broker settings | Persistence, queues, connections, sessions and logging are editable through catalog-driven forms with a preview and a reload/restart distinction. |
| Broker configuration editor | Advanced root editor with catalog checks, disk/draft/last-verified state and drift detection, plus an explicit adoption gate. Includes remain read-only; directive-level editing is exposed for the general settings, the listeners, the bridges and the plugins too. |
| Bridges | Available; a bridge states its destination, credentials, TLS and topic rules, and is activated through a reviewed revision. A broker restart is required. |
| Plugins and Dynamic Security | A plugin catalog per broker version with a lossless editor of the plugin directives, and a Dynamic Security editor that reads the security database of the plugin from the broker itself. The file backend and the plugin backend are kept apart, and the migration between them is an explicit, reviewed operation. |
| Directive support matrix | Published per broker version: every directive the Mosquitto manual documents, with the level of support MCM gives it. See [docs/support-matrix.md](./docs/support-matrix.md). |
| Backup and restore | `task backup` and `task restore` capture and restore the MCM database, the broker configuration and its certificate material, with a manifest, checksum verification and a verified database restore. Broker persistence data is opt-in. |
| Broker metrics and logs | Real `$SYS` metrics and broker log entries, with explicit limits on what is observed. Not a complete broker/client inventory. |
| Dashboard, topics and logs | The dashboard home leads with broker health (an idle broker is told apart from a disconnected one, with when the status was last reported and when the last message arrived), changes saved but not applied in this browser with the next action the role allows, and a way to connect an application; the next step (reviewing pending changes, otherwise connecting an application) is its one primary action. When the live window holds related diagnostic events, a warning links to the Logs view with the matching filter already applied: MCM warnings and errors while the broker is disconnected or its status cannot be read, and Mosquitto log warnings and errors. Recent observed traffic follows. The Logs view lists the newest 100 MCM events and Mosquitto log entries received while the page is open as compact rows with an expandable detail, filters by source, severity and text (kept in the URL, so a filtered view can be linked and reloaded), and a pause that keeps the row being read in place until you return to live; it tells a lost stream, no activity and a filter without matches apart. The Topics view lists the newest 20 messages received while the page is open as compact rows next to the detail of the selected message (its payload preview, payload type and Sparkplug B or JSON Schema diagnostics), filters topics by text or by an MQTT topic filter with `+` and `#`, and pauses the same way. Not a complete broker/client inventory or a log history. |
| Operator accounts, roles, MFA and audit | Available; separate from MQTT users and broker permissions. Creating, editing or deleting an operator and resetting a password require recent MFA. |
| Sparkplug B and JSON Schema | Optional diagnostics; observing a payload does not enforce validation in Mosquitto. |

### Not available yet

| Area | Status |
| --- | --- |
| Directives without a dedicated control | Five directives per supported version are validated and preserved but edited only in the advanced root editor: `memory_limit`, `message_size_limit`, `port`, `sys_interval` and `user`. The rest of the upstream directives are preserved byte-for-byte and are not administered. See the [support matrix](./docs/support-matrix.md). |
| Included configuration files | `include_dir` trees are resolved and inspected on import, but the included files are not editable through the UI. |
| Multi-broker and fleets | Deferred. |
| SSO, multi-tenancy and high availability | Deferred. |
| PostgreSQL | Deferred. SQLite is the only implemented persistence backend. |

See the [configuration workflow and security prerequisites](./docs/configuration-workflow.md). Track the work in [epic #308](https://github.com/fgjcarlos/mcm/issues/308), the [roadmap](./ROADMAP.md), and the [configuration scope and acceptance criteria](./docs/product-scope.md). The Compose broker currently targets the `eclipse-mosquitto:2.0` image family; this is not a full compatibility guarantee across every Mosquitto release.

---

## Quickstart (Docker)

MCM ships as one application image alongside a separate Mosquitto container. Local development requires Git, Docker with Compose, and the Task runner.

```bash
git clone https://github.com/fgjcarlos/mcm.git
cd mcm
task build               # build the mcm:dev image
export MCM_SETUP_TOKEN="$(openssl rand -hex 32)" # keep this value private; do not put it in a URL
task up                  # start the mcm + mosquitto stack
```

Open <http://localhost:8080>, choose a username and password, and enter the setup token once to create the first administrator. The token is separate from the MQTT broker password and is not logged. Without a configured token, interactive setup is locked. For a remote or reverse-proxy deployment, configure `MCM_SETUP_TOKEN` through the deployment's secret store before exposing MCM; never send it in a URL. Automated provisioning remains available by explicitly setting both `MCM_BOOTSTRAP_ADMIN_USERNAME` and `MCM_BOOTSTRAP_ADMIN_PASSWORD`. Stop the stack with `task down`.

> The dev stack now ships with Mosquitto authentication **enabled** (no anonymous clients). The bundled broker is seeded with a single dev admin user by `deploy/mosquitto/config/mosquitto-bootstrap.sh`; the matching credentials are hardcoded in `docker-compose.yml` so MCM can connect at startup. MCM's deploy service then writes the canonical passwd/acl files into a shared named volume (`mosquitto_config`) and SIGHUPs the broker on every successful apply, so user/ACL changes created via the UI/API reach the live broker without an operator running `mosquitto_passwd` by hand. This is a **dev-only** convenience — production requires adapting the [broker template](./deploy/mosquitto/config/mosquitto.prod.conf), aligning file paths and permissions, and providing a verified activation mechanism. Read the [known production limitations](./docs/production.md#current-limitations) first.

---

## Configuration

MCM is configured through `MCM_*` environment variables. A YAML file can be mounted for non-secret defaults via `MCM_CONFIG_FILE`; env vars override every field the YAML sets. Every variable below is enforced by `internal/config/env_bindings.go` — a typo in a name or a malformed value aborts startup with an actionable error (see [issue #279](https://github.com/fgjcarlos/mcm/issues/279) for the strict-parsing contract).

### HTTP listener

| Variable | Default | Notes |
| --- | --- | --- |
| `MCM_HTTP_BIND_ADDRESS` | `0.0.0.0` | Interface the HTTP API binds to. Loopback/private in production (proxy owns the public address). |
| `MCM_HTTP_PORT` | `8080` | TCP port for the HTTP API. 1..65535. |
| `MCM_HTTP_TRUSTED_PROXIES` | *(unset)* | Comma-separated IP/CIDR list. MCM honors `X-Forwarded-For` / `X-Real-IP` from peers in this list. Empty (default) trusts no proxy. |
| `MCM_HTTP_CORS_ALLOWED_ORIGINS` | *(unset)* | Comma-separated exact origins (scheme://host[:port]) permitted to make cross-origin requests. Empty = same-origin only. |

### HTTP TLS / mTLS

| Variable | Default | Notes |
| --- | --- | --- |
| `MCM_HTTP_TLS_ENABLED` | `false` | Serve HTTPS directly from MCM. Off (default) means terminate TLS at the proxy. |
| `MCM_HTTP_TLS_CERT_FILE` | *(unset)* | Path to PEM-encoded server certificate. Required when `MCM_HTTP_TLS_ENABLED=true`. |
| `MCM_HTTP_TLS_KEY_FILE` | *(unset)* | Path to PEM-encoded server private key. Required when `MCM_HTTP_TLS_ENABLED=true`. |
| `MCM_HTTP_TLS_MIN_VERSION` | `1.2` | `"1.2"` or `"1.3"`. |
| `MCM_HTTP_TLS_CLIENT_CA_FILE` | *(unset)* | Path to PEM-encoded CA bundle for mTLS client cert verification. Required when `MCM_HTTP_TLS_REQUIRE_CLIENT_CERT=true`. |
| `MCM_HTTP_TLS_REQUIRE_CLIENT_CERT` | `false` | Enforce mTLS: every request must present a client certificate signed by `MCM_HTTP_TLS_CLIENT_CA_FILE`. |

### Database

| Variable | Default | Notes |
| --- | --- | --- |
| `MCM_DATABASE_BACKEND` | `sqlite` | Only `"sqlite"` is implemented. Selecting `"postgres"` aborts startup. |
| `MCM_DATABASE_PATH` | `/var/lib/mcm/mcm.db` | SQLite file path. Parent dir must be writable so the JWT-secret bootstrap can persist. |
| `MCM_DATABASE_DSN` | *(unset)* | Reserved for an unimplemented Postgres backend; not usable in this release. |

### Auth

| Variable | Default | Notes |
| --- | --- | --- |
| `MCM_AUTH_JWT_SECRET` | *(auto-generated)* | 64-hex-char random secret persisted to `<db dir>/.bootstrap.json` (mode 0600). Set explicitly to control across restarts. |
| `MCM_AUTH_TOKEN_TTL` | `24h` | Go duration (e.g. `"24h"`, `"30m"`). |
| `MCM_SETUP_TOKEN` | *(unset)* | Required for interactive first-admin setup; configure it before claiming a new instance. |
| `MCM_BOOTSTRAP_ADMIN_USERNAME` | *(unset)* | Optional explicit username for automated first-admin provisioning. |
| `MCM_BOOTSTRAP_ADMIN_PASSWORD` | *(unset)* | Optional explicit password for automated first-admin provisioning (>=8 chars, non-trivial). |
| `MCM_AUTH_LOGIN_LOCKOUT_WINDOW` | `15m` | Sliding window for failed-login counting. Go duration. |
| `MCM_AUTH_LOGIN_LOCKOUT_MAX_ATTEMPTS` | `6` | Maximum failed logins within window before the source is locked out. `>=1`. |
| `MCM_AUTH_LOGIN_LOCKOUT_COOLDOWN` | `15m` | How long a source remains blocked after the lockout window expires. Go duration. |

### Mosquitto broker connection

| Variable | Default | Notes |
| --- | --- | --- |
| `MCM_MOSQUITTO_HOST` | `mosquitto` | Broker hostname or IP. Default matches the bundled compose service. |
| `MCM_MOSQUITTO_PORT` | `1883` | Broker TCP port. 1..65535. Use `8883` for TLS. |
| `MCM_MOSQUITTO_USERNAME` | *(unset)* | Broker service user. Both `_USERNAME` and `_PASSWORD` must be set or both empty. The dev `docker-compose.yml` sets `admin` to match the Mosquitto bootstrap script. |
| `MCM_MOSQUITTO_PASSWORD` | *(unset)* | Broker service user password. Read from a secret manager in production. The dev `docker-compose.yml` hardcodes `mcm-dev-broker-password`; never reuse it outside dev. |
| `MCM_MOSQUITTO_CONFIG_DIR` | *(unset)* | Directory containing the Mosquitto configuration. |
| `MCM_MOSQUITTO_BROKER_CONFIG_DIR` | *(unset)* | Broker-side path of the configuration directory that holds the broker certificate material. It must point at the same volume as `MCM_MOSQUITTO_CONFIG_DIR`. |
| `MCM_MOSQUITTO_DATA_DIR` | *(unset)* | Directory for Mosquitto persistent data (retained messages, persistence file). |
| `MCM_MOSQUITTO_LOG_PATH` | *(unset)* | Path to Mosquitto's broker log file. Empty (default) disables broker log ingestion. |

### Mosquitto TLS

| Variable | Default | Notes |
| --- | --- | --- |
| `MCM_MOSQUITTO_TLS_ENABLED` | `false` | Connect to the broker over TLS (typically port 8883). |
| `MCM_MOSQUITTO_TLS_CA_CERT_FILE` | *(unset)* | Path to PEM-encoded CA bundle used to verify the broker certificate. Required when `MCM_MOSQUITTO_TLS_ENABLED=true`. |
| `MCM_MOSQUITTO_TLS_CLIENT_CERT_FILE` | *(unset)* | Path to PEM-encoded client certificate for mTLS to the broker. Required when `MCM_MOSQUITTO_TLS_ENABLED=true`. |
| `MCM_MOSQUITTO_TLS_CLIENT_KEY_FILE` | *(unset)* | Path to PEM-encoded client private key for mTLS to the broker. Required when `MCM_MOSQUITTO_TLS_ENABLED=true`. |
| `MCM_MOSQUITTO_TLS_INSECURE_SKIP_VERIFY` | `false` | Skip broker certificate verification. DEV-ONLY escape hatch for self-signed testing; never enable in production. |

### Broker certificate profiles

MCM manages the certificate the broker serves to its own clients. The CA, the certificate, the key and the optional chain are uploaded as an immutable revision, activated atomically, verified against the live broker and rotated without rewriting `mosquitto.conf`. A listener is bound to a profile through its `tls_profile` field, with `options.require_certificate: true` for mutual TLS.

| Variable | Default | Notes |
| --- | --- | --- |
| `MCM_MOSQUITTO_CONFIG_DIR` | *(unset)* | Directory MCM writes the certificate material into. The certificate surface stays disabled while it is unset. |
| `MCM_MOSQUITTO_BROKER_CONFIG_DIR` | `/mosquitto/config` | Path the **broker** uses for the same directory. It must be the same volume as `MCM_MOSQUITTO_CONFIG_DIR` under the broker's mount. |

The private key is write-only: it never appears in an API response, in a preview, in a rendered configuration or in the MCM logs. Rotation, recovery, expiry handling and the production checklist are documented in [deploy/mosquitto/README.md](./deploy/mosquitto/README.md#managing-the-broker-tls-material-from-mcm).

### Mosquitto deploy (file / docker)

| Variable | Default | Notes |
| --- | --- | --- |
| `MCM_MOSQUITTO_DEPLOY_MODE` | *(unset)* | `""` (disabled), `"file"` (write passwd/acl on disk + SIGHUP), or `"docker"` (write files + `docker exec`). |
| `MCM_MOSQUITTO_DEPLOY_ACL_PATH` | *(unset)* | On-disk path for the rendered ACL file. Required when `deploy.mode` is `"file"` or `"docker"`. |
| `MCM_MOSQUITTO_DEPLOY_PASSWD_PATH` | *(unset)* | On-disk path for the rendered passwd file. Required when `deploy.mode` is `"file"` or `"docker"`. |
| `MCM_MOSQUITTO_DEPLOY_PID_PATH` | *(unset)* | Path to the broker's PID file. Optional. |
| `MCM_MOSQUITTO_DEPLOY_CONTAINER_NAME` | *(unset)* | Mosquitto container name for the `"docker"` deploy strategy (used by `docker exec kill -HUP 1`). |
| `MCM_MOSQUITTO_DEPLOY_RELOAD_STRATEGY` | *(unset)* | `""` or `"sighup"` (the only supported strategy right now). |
| `MCM_MOSQUITTO_DEPLOY_RELOAD_COMMAND` | *(unset)* | Whitespace-separated command + argv invoked after a successful deploy write. Issue #294 production reload mechanism. Example: `"systemctl reload mosquitto.service"`. Takes precedence over `reload_strategy=sighup` and `pid_path` when set. |
| `MCM_MOSQUITTO_DEPLOY_RESTART_COMMAND` | *(unset)* | Whitespace-separated command + argv invoked when a change needs a broker RESTART (a bridge, a plugin, the dynamic security plugin — Mosquitto reads them only at start-up). Separate from the reload command on purpose: a reload does not restart the broker. Example: `"systemctl restart mosquitto.service"`. Unset means the deployment cannot restart the broker and a change that needs one is refused or stays `pending_activation` instead of being reported active. |
| `MCM_MOSQUITTO_DEPLOY_HEALTHCHECK_TIMEOUT` | `5s` | Max time the deploy service waits for the broker to come back healthy after a reload. Go duration. |
| `MCM_MOSQUITTO_DEPLOY_WORKDIR` | *(unset)* | Working directory for the deploy service when writing passwd/acl files. |
| `MCM_MOSQUITTO_COMPOSE_PATH` | *(unset)* | Path to the `docker-compose.yml` that lists the broker's published ports. With a deploy mode set, MCM also restarts the broker through it for listener and certificate changes. When unset, listener port validation against docker-compose is disabled and the restart uses the deploy mode's own mechanism. |
| `MCM_MOSQUITTO_COMPOSE_SERVICE` | `mosquitto` | Service name inside `docker-compose.yml` whose `ports:` mapping is inspected. Used by listener port validation (issue #299). |

### Mosquitto Sparkplug tuning

| Variable | Default | Notes |
| --- | --- | --- |
| `MCM_MOSQUITTO_SPARKPLUG_PAYLOAD_DECODE` | `false` | Decode Sparkplug B payloads into typed metrics on the broker events stream. |
| `MCM_MOSQUITTO_SPARKPLUG_MAX_METRICS` | `50` | Cap on the number of metrics kept per Sparkplug payload (defends against unbounded payloads). `>=1`. |

### Metrics / event retention

| Variable | Default | Notes |
| --- | --- | --- |
| `MCM_METRICS_BROKER_RETENTION` | `168h` | How long broker events are persisted. Go duration. Default 7d. |
| `MCM_METRICS_AUDIT_RETENTION` | `2160h` | How long audit events are persisted. Go duration. Default 90d. |
| `MCM_METRICS_SECURITY_RETENTION` | `2160h` | How long security events are persisted. Go duration. Default 90d. |

### Alerting (outbound operational webhooks)

| Variable | Default | Notes |
| --- | --- | --- |
| `MCM_ALERTING_ENABLED` | `false` | Send operational alerts to the configured webhook endpoint. |
| `MCM_ALERTING_ENDPOINT_URL` | *(unset)* | Webhook URL to receive operational alerts. Required when `MCM_ALERTING_ENABLED=true`. |
| `MCM_ALERTING_TIMEOUT` | `5s` | Timeout for individual webhook POSTs. Go duration. |
| `MCM_ALERTING_SIGNING_SECRET` | *(unset)* | HMAC-SHA256 secret used to sign the `X-MCM-Signature` header on outbound alerts. |
| `MCM_ALERTING_COOLDOWN` | `5m` | Minimum interval between repeated alerts of the same class. Go duration. |

### Logging

| Variable | Default | Notes |
| --- | --- | --- |
| `MCM_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error`. |
| `MCM_LOG_FORMAT` | `json` | `json` (default, recommended for production / SIEM) or `text`. |

### Other

| Variable | Default | Notes |
| --- | --- | --- |
| `MCM_CONFIG_FILE` | *(unset)* | Optional YAML file loaded before env overrides. Not part of the strict-parser table; missing file is an error. |

Full field documentation lives at the top of [`internal/config/config.go`](./internal/config/config.go). The canonical table (and the test that guards it) is in [`internal/config/env_bindings.go`](./internal/config/env_bindings.go).

---

## Development

The local workflow is driven by [`Taskfile.yml`](./Taskfile.yml). Run `task` with no arguments to list every recipe; the table covers the common ones.

| Command           | Purpose                                                   |
| ----------------- | --------------------------------------------------------- |
| `task build`      | Build the `mcm:dev` image.                                |
| `task up`         | Start `mcm` + `mosquitto` in the background.              |
| `task down`       | Stop the stack.                                           |
| `task ps`         | List running services.                                    |
| `task logs`       | Tail operational `mcm` logs; administrator credentials are not printed. |
| `task ready`      | Block until `/healthz` returns 200.                       |
| `task smoke`      | Curl `/healthz`, `/readyz`, `/api/v1/status`.             |
| `task backup`     | Capture an MCM + Mosquitto configuration archive; see [backup and restore](./docs/production.md#6-backup-and-restore). |
| `task restore`    | Restore an archive after verifying its manifest; stop MCM first, and pass `RESTORE_FLAGS=--overwrite` when the volumes already hold data; see [running a restore](./docs/production.md#63-running-a-restore). |
| `task test:go`    | `go test ./... -race -count=1 -timeout 25m` (same as CI). |
| `task test:frontend` | Install `frontend/` deps and run Vitest.              |
| `task test`       | Both test suites.                                         |
| `task lint:go`    | `go vet ./...`.                                           |
| `task lint:frontend` | ESLint over `frontend/`.                              |
| `task lint:openapi` | Redocly lint over `docs/openapi.yaml`.                 |
| `task lint:site`  | Build the Astro site under `site/`.                       |
| `task lint`       | Every linter.                                             |
| `task format`     | `gofmt -l -w .`                                           |
| `task clean`      | Remove the dev image, data volume, build artifacts. Keeps `backups/`. |
| `task clean:backups` | Delete the local backup archives under `backups/` (asks first). |
| `task help`       | Print the quick-start recipe.                             |

Backend tests, frontend tests, four-platform builds, OpenAPI lint, frontend lint, and an image smoke run all live in CI ([`.github/workflows/ci.yml`](./.github/workflows/ci.yml)). A successful run takes ~6 min.

Frontend work happens under [`frontend/`](./frontend/). Toolchain is pinned by [`frontend/.nvmrc`](./frontend/.nvmrc) and [`frontend/package-lock.json`](./frontend/package-lock.json) — use `npm ci` for reproducible installs.

---

## Architecture

```text
                ┌────────────────────┐
                │     Web UI          │
                │ React + Vite        │
                └─────────┬──────────┘
                          │
                    REST / WebSocket
                          │
                ┌─────────▼──────────┐
                │      MCM API        │
                │        Go           │
                └─────────┬──────────┘
                          │
       ┌──────────────────┼──────────────────┐
       ▼                  ▼                  ▼
┌──────────────┐   ┌──────────────┐   ┌──────────────┐
│ Mosquitto    │   │ SQLite       │   │ Realtime     │
│ Broker       │   │ Config/Auth  │   │ Events       │
└──────────────┘   └──────────────┘   └──────────────┘
```

- **Go 1.25** + stdlib `net/http` + `log/slog` (no third-party HTTP framework).
- **SQLite** via the pure-Go `modernc.org/sqlite` driver (CGO disabled).
- **MQTT**: `eclipse/paho.mqtt.golang` (keepalive, auto-reconnect, TLS).
- **Frontend**: React 19 + Vite 8 + TypeScript 6 + Tailwind CSS 4.
- **Auth**: `golang-jwt/jwt/v5` + Argon2id.
- **Metrics**: `prometheus/client_golang` on a private registry.

---

## Reference

### CLI flags

| Flag       | Default          | Description                                            |
| ---------- | ---------------- | ------------------------------------------------------ |
| `--config` | (none, env-only) | Path to a YAML config file. All settings can also be set via `MCM_*` environment variables. See [deploy/mcm/README.md](./deploy/mcm/README.md). |
| `--version`| `false`          | Print build info (`mcm <version> (commit <sha>, built <iso8601>)`) and exit. Values come from `-ldflags` at build time; a plain `docker buildx build` (no `--build-arg`) prints `mcm dev (commit none, built unknown)`. |

### Health probes

| Endpoint     | Body                              | Status           | Semantics                                                                                  |
| ------------ | --------------------------------- | ---------------- | ------------------------------------------------------------------------------------------ |
| `GET /livez` | `{"status":"alive"}`              | `200`            | Pure process check — never touches the DB or the broker. Use for K8s/Compose liveness.     |
| `GET /healthz` | `{"status":"ok"}`              | `200`            | Alias of `/livez`, kept for backward compatibility with existing probes.                   |
| `GET /readyz` | `{"status":"ready"\|"not_ready"}` | `200` / `503`    | Pings DB and checks the broker monitor connection state; no fresh MQTT probe or failure-phase field.     |

### More

- [ROADMAP.md](./ROADMAP.md) — high-level product direction.
- [docs/openapi.yaml](./docs/openapi.yaml) — full REST + WebSocket contract.
- [docs/production.md](./docs/production.md) — production deployment guide.
- [docs/acl.md](./docs/acl.md) — ACL model and REST shape.
- [docs/mqtt-onboarding.md](./docs/mqtt-onboarding.md) — the MQTT user onboarding journey: user, access rule, preview and apply in one place.
- [docs/bridges.md](./docs/bridges.md) — bridge model, Mosquitto mapping and REST shape.
- [docs/plugins.md](./docs/plugins.md) — plugin catalog, Dynamic Security model, management channel and REST shape.
- [docs/json-schemas.md](./docs/json-schemas.md) — JSON Schema validators bound to MQTT topic filters.
- [docs/sparkplug.md](./docs/sparkplug.md) — Sparkplug B namespace classification.
- [docs/webhook-alerting.md](./docs/webhook-alerting.md) — outbound operational webhooks.
- [docs/adr](./docs/adr/) — architecture decision records.
- [deploy/mcm/README.md](./deploy/mcm/README.md) — operator-facing variable reference.

---

## Contributing

MCM is public and feedback is welcome, but it is currently maintainer-led. Issues and pull requests should be focused, actionable, and aligned with the roadmap.

Before opening a non-trivial pull request, please open an issue first and wait for maintainer feedback. All changes to `main` go through pull requests and require maintainer/code owner review.

See [CONTRIBUTING.md](./CONTRIBUTING.md) for the contribution workflow and [SECURITY.md](./SECURITY.md) for security reporting.

---

## License

MCM is licensed under the [Apache License 2.0](./LICENSE).

Please preserve copyright, license, and attribution notices when redistributing or modifying the project. See [NOTICE](./NOTICE).

If you use MCM in research, documentation, talks, articles, commercial case studies, or public deployments, citation is appreciated. See [CITATION.cff](./CITATION.cff).

---

## Name

**MCM** stands for **Mosquitto Control Manager**.