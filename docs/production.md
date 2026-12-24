# Production deployment guide

This guide covers running MCM in production behind a reverse proxy with TLS termination, supplying secrets safely, performing upgrades and backups, scraping Prometheus metrics, and applying a baseline hardening checklist. It assumes the **Docker** path: [`docker-compose.prod.yml`](../docker-compose.prod.yml) runs MCM and Mosquitto on one host.

> MCM is pre-1.0 software. Treat the security model as evolving: pin an
> image tag, watch releases, and keep an upgrade window ready. The project
> status is documented in the top-level [README](../README.md#project-status).

Every `MCM_*` environment variable mentioned below is enforced by the strict table-driven parser in [`internal/config/env_bindings.go`](../internal/config/env_bindings.go). A typo in a name or a malformed value aborts startup with an actionable error — there are no silent fallbacks to YAML or defaults. The full canonical list (with defaults and notes) lives in the [Configuration section of the README](../README.md#configuration).

---

## Current limitations

MCM is alpha. The graphical configuration and recovery workflow is implemented and verified against a real Mosquitto; see [product scope](product-scope.md), the [support matrix](support-matrix.md) and [epic #308](https://github.com/fgjcarlos/mcm/issues/308).

- The broker configuration is written through a reviewed revision, so an apply is bound to the exact preview that was approved. A change that the broker only reads at start-up (a listener, a bridge, a plugin) is reported as `pending_activation` until the restart is confirmed, not as active.
- `docker-compose.prod.yml` reloads and restarts its own broker. For a broker you run yourself the activation path is yours to provide: MCM writes the files and then runs the reload or restart command you configure. Without `MCM_MOSQUITTO_DEPLOY_RELOAD_COMMAND` and `MCM_MOSQUITTO_DEPLOY_RESTART_COMMAND`, a change that needs a restart stays `pending_activation` instead of being reported active. See [section 3](#3-secrets-management).
- File mode requires compatible filesystem ownership. The atomic replacement needs MCM to own the target directory, and the broker must be able to read the result.
- Five directives per supported version are validated and preserved but have no dedicated graphical control, so the operator edits them in the advanced root editor. The [support matrix](support-matrix.md) lists them per version.
- The included files of an `include_dir` tree are resolved and inspected on import, but they are not editable through the UI.
- Read [section 6](#6-backup-and-restore) before upgrading or restoring: the backup is a script you run, and it captures the MCM database, the broker configuration and its certificate material. The broker's own persistence data is opt-in.
- SQLite is the only implemented database backend; PostgreSQL and multiple-writer HA are not available.


## 1. Deployment shape

The recommended production shape is:

```
┌──────────┐    TLS     ┌────────────────┐    plain    ┌──────────────┐
│ Browsers │  ────────▶ │ Reverse proxy  │  ────────▶  │   mcm (docker)│ ──▶ Mosquitto
│ / API    │   :443     │  (Caddy/nginx  │   :8080     │   :8080      │     :1883 / :8883
│ clients  │            │   / Traefik)   │             │   (loopback) │     (plain / TLS)
└──────────┘            └────────────────┘             └──────────────┘
```

### Install the production stack

`docker-compose.prod.yml` is that shape without the proxy. MCM runs as its own
user with a read-only filesystem, without the Docker socket, and reloads and
restarts the broker through a shared volume that accepts those two requests
and nothing else.

```bash
git clone https://github.com/fgjcarlos/mcm.git && cd mcm

# There is no published image yet: build it from the commit you checked out.
docker build --target prod -t "mcm:$(git rev-parse --short HEAD)" .

(umask 077; cat > .env <<EOF
COMPOSE_FILE=docker-compose.prod.yml
MCM_IMAGE=mcm:$(git rev-parse --short HEAD)
MCM_AUTH_JWT_SECRET=$(openssl rand -hex 32)
MCM_MOSQUITTO_PASSWORD=$(openssl rand -hex 32)
MCM_SETUP_TOKEN=$(openssl rand -hex 32)
EOF
)
docker compose up -d
```

1. Put the [reverse proxy](#2-reverse-proxy-examples) in front of
   `127.0.0.1:8080`, open MCM and create the first administrator with the
   `MCM_SETUP_TOKEN` of `.env`. Enable MFA under **Panel administration →
   Account**: applying changes needs it.
2. No MQTT client can connect yet, because plaintext MQTT is not published.
   Under **Broker configuration → Certificates**, upload the certificate of the
   name your clients use and activate it.
3. Under **MQTT listeners**, keep the listener on port 1883, which is the one
   MCM uses, and add one on port 8883 bound to that certificate profile.
4. Create the MQTT users and their ACL rules, and apply them.

| `.env` variable | Default | Meaning |
|---|---|---|
| `MCM_IMAGE` | *(required)* | Image to run. Pin a tag. |
| `MCM_AUTH_JWT_SECRET` | *(required)* | Signs the sessions. |
| `MCM_MOSQUITTO_USERNAME` | `mcm` | Broker account MCM connects with. |
| `MCM_MOSQUITTO_PASSWORD` | *(required)* | Its password. The first start creates the account; see below to change it. |
| `MCM_PUBLISH_PORT` | `8080` | Loopback port of the MCM panel and API. |
| `MCM_BROKER_TLS_PORT` | `8883` | Public port of the MQTT TLS listener. |
| `MCM_SUBNET` | `172.31.213.0/28` | Private network of the stack. Change it if the host already uses it. |

To change the broker password of MCM, change `MCM_MOSQUITTO_PASSWORD` in `.env`,
recreate the containers and apply a deployment from the panel: MCM cannot
connect to the broker until that apply writes the new password.

To avoid the interruption, set the password in the broker first:

```bash
docker compose exec mosquitto mosquitto_passwd -b /mosquitto/config/passwd mcm "$NEW_PASSWORD"
# Edit MCM_MOSQUITTO_PASSWORD in .env, then:
docker compose up -d
```

To publish another listener, such as WebSockets over TLS, add its port to the
`mosquitto` service in a `docker-compose.override.yml` and list both files in
`COMPOSE_FILE`, separated by a colon.

Why a proxy in front of `mcm`:

- **TLS termination** with HSTS, modern ciphers, and ACME automation that the
  Go `net/http` server does not provide.
- **Single port for HTTP and WebSocket traffic** (the broker events stream on
  `/api/v1/broker/events` is a WebSocket; proxies must forward `Upgrade`).
- **`trusted_proxies` integration** so the rate-limit lockout and audit logs
  see the real client IP, not the proxy's.

For a container, keep MCM listening on `0.0.0.0:8080` inside its network namespace and restrict the published host address, as `docker-compose.prod.yml` does. A bare-metal process can bind to loopback directly. Let the reverse proxy own the public address.

---

## 2. Reverse proxy examples

The Caddy and nginx snippets assume the proxy runs on the host and reaches MCM at `127.0.0.1:8080`, which is
where `docker-compose.prod.yml` publishes it.

### Caddy (simplest, ACME built in)

```caddyfile
mcm.example.com {
    encode zstd gzip
    reverse_proxy 127.0.0.1:8080 {
        # Forward the real client IP; MCM honors X-Forwarded-For
        # only when the peer is in `http.trusted_proxies`.
        header_up X-Forwarded-For {remote_host}
        header_up X-Forwarded-Proto {scheme}
    }
}
```

`MCM_HTTP_TRUSTED_PROXIES` must list the address MCM sees the proxy connect
from. In a container that is **not** `127.0.0.1`: a proxy on the host reaches
the published port through the gateway of the container's network. The
production stack already trusts its own network, which holds nothing else. Set
`127.0.0.1/32` when MCM runs outside a container, or the CIDR of a remote proxy.
If it is wrong, every login attempt appears to come from one address.

### nginx

```nginx
# WebSocket upgrade map (broker events stream). It belongs to the http
# context, so keep it outside the server block.
map $http_upgrade $connection_upgrade {
    default upgrade;
    ''      close;
}

server {
    listen 443 ssl http2;
    server_name mcm.example.com;

    ssl_certificate     /etc/letsencrypt/live/mcm.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/mcm.example.com/privkey.pem;
    ssl_protocols       TLSv1.2 TLSv1.3;
    add_header Strict-Transport-Security "max-age=31536000; includeSubDomains" always;

    location / {
        proxy_pass         http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header   Host              $host;
        proxy_set_header   X-Real-IP         $remote_addr;
        proxy_set_header   X-Forwarded-For   $proxy_add_x_forwarded_for;
        proxy_set_header   X-Forwarded-Proto $scheme;
        proxy_set_header   Upgrade           $http_upgrade;
        proxy_set_header   Connection        $connection_upgrade;
        proxy_read_timeout 86400s;   # long-lived WebSocket
    }
}
```

### Traefik (Docker labels)

```yaml
labels:
  - "traefik.enable=true"
  - "traefik.http.routers.mcm.rule=Host(`mcm.example.com`)"
  - "traefik.http.routers.mcm.tls=true"
  - "traefik.http.routers.mcm.tls.certresolver=letsencrypt"
  - "traefik.http.services.mcm.loadbalancer.server.port=8080"
```

If you terminate TLS at the proxy, leave MCM's built-in HTTPS off (default).
For air-gapped edge installs where a proxy is overkill, you can terminate
TLS directly at the MCM container by mounting certificates and setting the
corresponding `MCM_HTTP_TLS_*` env vars; see
[`internal/config/config.go`](../internal/config/config.go) for the field
list.

---

## 3. Secrets management

Configure MCM through `MCM_*` environment variables. Keep the real values in
the gitignored `.env` file of [section 1](#install-the-production-stack), or
supply them via your orchestrator's secret store.

Set `MCM_AUTH_JWT_SECRET` explicitly in production; if unset, the server
generates one and persists it to `<MCM_DATABASE_PATH's dir>/.bootstrap.json`
(mode 0600). Choose one first-admin method:

- **Interactive (recommended for Docker and reverse-proxy deployments):**
  configure `MCM_SETUP_TOKEN` in the deployment secret store before making
the instance reachable. Enter it once in the first-admin setup form, then
  choose the username and password. The token is not the administrator
  password or the separate MQTT broker password. Never put it in a URL or
  logs. Without it, interactive setup is locked; completing setup remains
  closed across restarts and token changes.
- **Automated:** explicitly set both `MCM_BOOTSTRAP_ADMIN_USERNAME` and
  `MCM_BOOTSTRAP_ADMIN_PASSWORD`. This non-interactive first-boot path is
  unchanged and does not require the setup token.

Neither method writes an administrator password to the logs. `MCM_AUTH_TOKEN_TTL`
sets the JWT lifetime, Go duration (default `24h`).

Generate a strong JWT secret with:

```bash
openssl rand -base64 48
```

Pass the value to the container via your platform's secret store. Do
**not** commit real secrets. The default image is safe to ship; the
production values come from the deployment platform.

### Production env-var reference

Every variable below is enforced by the strict parser (issue #279): a
typo in a name aborts startup with `unknown env var ...`; a malformed
value aborts with `invalid env var ...`. The YAML file is loaded first,
then the env vars override it field-by-field.

#### Listener

- `MCM_HTTP_BIND_ADDRESS` (default `0.0.0.0`) — keep the default in a
  container and publish the port on the loopback interface; bind to
  `127.0.0.1` when MCM runs directly on the host.
- `MCM_HTTP_PORT` (default `8080`) — exposed on the loopback interface.
- `MCM_HTTP_TRUSTED_PROXIES` — comma-separated IP/CIDR list of proxies
  whose `X-Forwarded-For` / `X-Real-IP` headers MCM honors. Empty
  (default) trusts no proxy and the direct peer is always used as the
  client IP.
- `MCM_HTTP_CORS_ALLOWED_ORIGINS` — comma-separated exact origins
  permitted to make cross-origin requests. Empty = same-origin only.

#### TLS (only when terminating TLS at MCM directly)

- `MCM_HTTP_TLS_ENABLED` (default `false`) — leave off when terminating
  TLS at the proxy.
- `MCM_HTTP_TLS_CERT_FILE` — PEM-encoded server certificate path.
- `MCM_HTTP_TLS_KEY_FILE` — PEM-encoded server private key path.
- `MCM_HTTP_TLS_MIN_VERSION` (default `1.2`) — `"1.2"` or `"1.3"`.
- `MCM_HTTP_TLS_CLIENT_CA_FILE` — CA bundle for client cert verification.
- `MCM_HTTP_TLS_REQUIRE_CLIENT_CERT` (default `false`) — enable for mTLS.

#### Database

- `MCM_DATABASE_BACKEND` (default `sqlite`) — only `"sqlite"` is implemented. Selecting `"postgres"` aborts startup.
- `MCM_DATABASE_PATH` (default `/var/lib/mcm/mcm.db`) — SQLite path; parent
  dir must be writable.
- `MCM_DATABASE_DSN` — reserved for an unimplemented backend; not usable in this release.

#### Auth

- `MCM_AUTH_JWT_SECRET` — see [§3 Secrets management](#3-secrets-management).
- `MCM_SETUP_TOKEN` — required for interactive first-admin setup; supply through a secret store before exposing the instance. Unset means setup remains unavailable.
- `MCM_AUTH_TOKEN_TTL` (default `24h`) — JWT lifetime.
- `MCM_AUTH_LOGIN_LOCKOUT_WINDOW` (default `15m`) — sliding window for
  failed-login counting.
- `MCM_AUTH_LOGIN_LOCKOUT_MAX_ATTEMPTS` (default `6`) — lockout threshold.
- `MCM_AUTH_LOGIN_LOCKOUT_COOLDOWN` (default `15m`) — how long the source
  remains blocked after the window expires.
- `MCM_BOOTSTRAP_ADMIN_USERNAME`, `MCM_BOOTSTRAP_ADMIN_PASSWORD` — see
  [§3 Secrets management](#3-secrets-management).

#### Mosquitto broker connection

- `MCM_MOSQUITTO_HOST` (default `mosquitto`) — broker hostname.
- `MCM_MOSQUITTO_PORT` (default `1883`, use `8883` for TLS) — broker port.
- `MCM_MOSQUITTO_USERNAME` / `MCM_MOSQUITTO_PASSWORD` — broker service user
  (production reads from a secret manager).
- `MCM_MOSQUITTO_TLS_ENABLED` (default `false`) — connect over TLS.
- `MCM_MOSQUITTO_TLS_CA_CERT_FILE`, `MCM_MOSQUITTO_TLS_CLIENT_CERT_FILE`,
  `MCM_MOSQUITTO_TLS_CLIENT_KEY_FILE` — required when TLS is enabled.
- `MCM_MOSQUITTO_TLS_INSECURE_SKIP_VERIFY` (default `false`) — never
  enable in production.
- `MCM_MOSQUITTO_CONFIG_DIR`, `MCM_MOSQUITTO_DATA_DIR` — broker
  configuration and persistent data directories.
- `MCM_MOSQUITTO_BROKER_CONFIG_DIR` (default `/mosquitto/config`) —
  broker-side path of the configuration directory that holds the broker
  certificate material. It must point at the same volume as
  `MCM_MOSQUITTO_CONFIG_DIR` under a different mount. The certificate
  surface stays disabled while `MCM_MOSQUITTO_CONFIG_DIR` is unset; see
  [the broker TLS guide](../deploy/mosquitto/README.md#managing-the-broker-tls-material-from-mcm).

#### Mosquitto deploy (write passwd/acl + reload)

- `MCM_MOSQUITTO_DEPLOY_MODE` — `""` (disabled), `"file"` (production),
  or `"docker"` (dev compose).
- `MCM_MOSQUITTO_DEPLOY_ACL_PATH` — on-disk ACL file path.
- `MCM_MOSQUITTO_DEPLOY_PASSWD_PATH` — on-disk passwd file path.
- `MCM_MOSQUITTO_DEPLOY_CONTAINER_NAME` — required when mode is `"docker"`.
- `MCM_MOSQUITTO_DEPLOY_RELOAD_STRATEGY` (default `""`) — `"sighup"`.
- `MCM_MOSQUITTO_DEPLOY_RELOAD_COMMAND` (default unset) — whitespace-
  separated command + argv that MCM invokes after a successful deploy
  write. Takes precedence over `reload_strategy=sighup` and `pid_path`
  when set. Example: `"systemctl reload mosquitto.service"`. Required for
  production deployments that do NOT mount the Docker socket into MCM
  (issue #294).
- `MCM_MOSQUITTO_DEPLOY_HEALTHCHECK_TIMEOUT` (default `5s`) — broker
  healthcheck wait after reload.

The production Compose stack sets all of these. The rest of this section is
for a broker you run yourself.

##### Production reload command (issue #294)

Production deployments must NOT mount `/var/run/docker.sock` into the
MCM container — a process with socket access is effectively root on
the host, and the broker reload is trivial to perform out-of-band.
The `MCM_MOSQUITTO_DEPLOY_RELOAD_COMMAND` setting lets MCM hand the
reload off to a sidecar without escalating privileges:

- **systemd**: `"systemctl reload mosquitto.service"`, when MCM runs on the
  broker host outside a container and its user may manage the unit. The MCM
  image has no `systemctl`: from a container, use one of the next two.
- **Broker in another container**: the pair in
  [`deploy/mosquitto/prod/`](../deploy/mosquitto/prod/). `broker-supervisor.sh`
  runs the broker and answers reload and restart requests left in a shared
  volume; `broker-control.sh reload|restart` is the command MCM runs.
- **Custom script**: any executable + argv that exits 0 on success. MCM runs it
  without a shell and splits the value on whitespace, so neither the path nor
  an argument can contain spaces. What it prints is part of the error MCM
  reports when it fails.

MCM resolves a bare command name through its `PATH` and refuses to start when
the command does not exist.

The dev Compose stack continues to use the legacy `docker exec kill -HUP 1`
path (which requires `/var/run/docker.sock` mounted into MCM) — this is
the only deploy mode that still benefits from the legacy `pid_path` +
`signal_func` plumbing. Production deployments should set
`MCM_MOSQUITTO_DEPLOY_MODE=file` and `MCM_MOSQUITTO_DEPLOY_RELOAD_COMMAND`
exclusively.

##### Restarting the broker (issue #294)

A RELOAD is not a RESTART. Mosquitto reads a bridge, a plugin or the
dynamic security plugin only at start-up, so a change to those surfaces
needs a broker restart to become active. `MCM_MOSQUITTO_DEPLOY_RESTART_COMMAND`
(default unset) is the controlled restart mechanism, separate from the
reload command on purpose:

- When it is set (e.g. `"systemctl restart mosquitto.service"`, or an
  SSH hop / sidecar that bounces the broker), a change that needs a
  restart is applied and the broker is restarted through that command.
- When it is unset, MCM cannot restart the broker: a change that needs
  a restart is refused before anything is written (or lands in
  `pending_activation` where the surface cannot be verified), instead of
  being reported active after a mere reload.

The production stack in `docker-compose.prod.yml` sets both commands to
`broker-control.sh`, so listeners, certificates, bridges and plugins can be
applied without the Docker socket.

##### Production path alignment (issue #294)

Both `mosquitto.conf` and `mosquitto.prod.conf` reference the same
file paths (`/mosquitto/config/passwd` + `/mosquitto/config/acl`) so
the MCM render output lands where the broker expects it. Operators
migrating from the legacy `passwords` (with `s`) path must rename the
file before deploying — the MCM startup capability check will refuse
to boot if the configured paths are not writable.

The MCM process MUST have write access to the parent directory of
both `ACLPath` and `PasswdPath`. The atomic-rename applier writes a
temp file in the parent and `os.Rename`s it into place — if the parent
is not writable, the apply fails. To satisfy this in production:

- Run MCM and Mosquitto as the same UID (recommended), or in the same
  supplementary group with write access to the shared config dir.
- Set the shared config dir's group to that group and apply the
  setgid bit (`chmod g+s`); MCM's atomic-rename preserves the group.
- Do NOT use `chmod 777`: any process that sees the directory could then
  replace the files the broker reads. MCM warns about it at startup.


#### Retention

- `MCM_METRICS_BROKER_RETENTION` (default `168h`, 7d).
- `MCM_METRICS_AUDIT_RETENTION` (default `2160h`, 90d).
- `MCM_METRICS_SECURITY_RETENTION` (default `2160h`, 90d).

#### Alerting

- `MCM_ALERTING_ENABLED` (default `false`).
- `MCM_ALERTING_ENDPOINT_URL` — webhook URL (required when enabled).
- `MCM_ALERTING_TIMEOUT` (default `5s`) — per-POST timeout.
- `MCM_ALERTING_SIGNING_SECRET` — HMAC-SHA256 secret for the
  `X-MCM-Signature` header.
- `MCM_ALERTING_COOLDOWN` (default `5m`) — minimum interval between
  repeated alerts of the same class.

#### Logging

- `MCM_LOG_LEVEL` (default `info`) — `debug`, `info`, `warn`, `error`.
- `MCM_LOG_FORMAT` (default `json`) — `json` (recommended for SIEM) or
  `text`.

---

## 4. Operating the stack

The daily workflow uses the [`Taskfile.yml`](../Taskfile.yml). Its commands act
on the production stack because `.env` sets `COMPOSE_FILE` (see
[section 1](#install-the-production-stack)):

```bash
task up                  # start mcm + mosquitto
task logs                # inspect operational startup logs; no admin credentials are emitted
task ps                  # confirm both services healthy
task smoke               # curl /healthz, /readyz, /api/v1/status
task ready               # block until /healthz returns 200
task down                # stop the stack
```

For liveness, point your orchestrator at the container's
`GET /healthz`. For readiness, use `GET /readyz`. For human / dashboard
status, use `GET /api/v1/status` (do **not** treat it as a liveness probe —
broker disconnects are reported here without implying the MCM process
should be restarted).

---

## 5. Upgrades

MCM tracks its schema with an internal `schema_migrations` table. The server
applies pending migrations on startup, so the upgrade is a stop → replace
image → start cycle.

### Choosing the image

**Today:** there is no tagged release or published image yet. Build the
`prod` target from a recorded `main` commit
(`docker build --target prod -t mcm:<commit> .`), set `MCM_IMAGE=mcm:<commit>`
in `.env`, and in the upgrade steps below rebuild instead of
`docker compose pull`.

**Once releases are published** (not yet), images will live at
`ghcr.io/fgjcarlos/mcm`. Pin a specific tag in production — the `latest`
tag moves on every release and is convenient for home labs, not for
production stability. It never points at a prerelease:

```bash
# In .env. Release v0.1.0 is image tag 0.1.0, without the v.
MCM_IMAGE=ghcr.io/fgjcarlos/mcm:0.1.0
```

```bash
docker compose pull mcm
docker compose up -d
```

The release workflow builds multi-arch (`linux/amd64`, `linux/arm64`) with provenance
attestations and an SBOM. Inspect the manifest digest from the GitHub Release
page or with `docker buildx imagetools inspect --raw`.

### Upgrade steps

```bash
# 1. Obtain and verify a consistent backup using the process in section 6.
#    Verify the restore path on a disposable deployment before you need it.
#    The Compose file and the broker scripts belong to the release too:
#    check out its tag before you continue.

# 2. Pull (or rebuild, before the first release) the new image and
#    recreate the container.
docker compose pull mcm
docker compose up -d

# 3. Watch the logs until migrations complete.
task logs
```

A new minor version is **backwards-compatible** at the SQLite level:
existing rows are preserved, and migrations add columns or tables
additively. **Major versions may require the documented upgrade path in
the release notes**; check the release notes before upgrading across major
boundaries.

An earlier `docker-compose.prod.yml` was a test fixture that ran MCM and the
broker as root with a fixed broker account. To keep the data of a stack created
with it, set `MCM_MOSQUITTO_USERNAME=admin` and
`MCM_MOSQUITTO_PASSWORD=mcm-dev-broker-password` in `.env`, and give the
database to the user MCM runs as now, before the first `up -d`:

```bash
docker compose run --rm --no-deps --user root --cap-add CHOWN --cap-add DAC_OVERRIDE \
    --entrypoint chown mcm -R mcm:mcm /var/lib/mcm
```

Roll back the same way: stop the stack, point at the previous image tag,
restore the volume snapshot if needed.

---

## 6. Backup and restore

The MCM deploy service exposes two scripts — `scripts/backup.sh` and
`scripts/restore.sh` — that capture a consistent, restartable
recovery set covering the MCM database, the Mosquitto configuration,
and the broker certificates. They were rewritten in #295 to fix
three defects the legacy Taskfile recipes had:

- The legacy archive put files at `data/...` and extracted to `/data`,
  producing `/data/data/...` rather than restoring files to their
  original volume paths. The new scripts use relative paths in the
  helper containers so each file lands at the right volume path.
- The legacy recipes hardcoded `mcm_mcm_data`; the new scripts
  take the volume names from `docker compose config`, so any
  `COMPOSE_PROJECT_NAME` or explicit volume `name:` works.
- The legacy backup copied a live SQLite database without a consistent
  snapshot. The new backup uses `sqlite3 .backup` for a
  WAL-inclusive snapshot — no server downtime, no torn writes.

Both scripts operate on the Compose model named by `COMPOSE_FILE`
(relative paths are taken from the repository root; default
`docker-compose.yml`). The `.env` of the production stack already sets it;
otherwise point it at the stack that is actually deployed, for example
`COMPOSE_FILE=docker-compose.prod.yml bash scripts/backup.sh …`;
volume resolution and the running-services checks of the restore use
that model (issue #424). When the model does not declare a volume the
script needs (`mcm_data`, `mosquitto_config`, or `mosquitto_data` for
broker persistence), the script exits 1 with
`lib-backup: volume <key> is not declared in the Compose model (COMPOSE_FILE=<file>); refusing to continue`
before writing anything. Both bundled Compose files
(`docker-compose.yml` and `docker-compose.prod.yml`) declare `mcm_data`
and persist `/var/lib/mcm`, so the scripts run against either; any
other undeclared volume still makes them refuse.

The backup also exits non-zero, without writing an archive, when a volume
does not exist, when `mcm.db` is missing, empty or has no schema, and when
the broker configuration volume holds none of the files below.

### 6.1 What the backup captures

By default (without `--include-broker-data`):

- `mcm_data` volume:
  - `mcm.db` — a consistent `sqlite3 .backup` snapshot of the database
    (the `-wal`/`-shm` sidecars are not copied; the snapshot is self-contained).
  - `.bootstrap.json` — the JWT secret.
- `mosquitto_config` volume:
  - `passwd` — broker password file.
  - `acl` — broker ACL file.
  - `acl.<listener>` — ACL files of the listeners with their own rules.
  - `mosquitto.conf` — broker configuration.
  - `dynamic-security.json` — users, groups and roles of the Dynamic
    Security plugin (when present).
  - `certs/` — broker certificates (when present).

Any other file in the `mosquitto_config` volume, for example the files of an
`include_dir`, is **not** captured. The backup names each one with
`backup.sh: WARN not captured: <file>`; back those up separately. Archives
made before `acl.<listener>` and `dynamic-security.json` were captured do not
contain them: take a new backup.

`mosquitto_data` and `mosquitto_logs` are skipped. Use
`--include-broker-data` to also capture the broker's persistent
message store (often larger; the operator may prefer a separate
retention strategy).

### 6.2 Running a backup

```sh
task backup                 # writes backups/mcm-data.tgz
# or:
bash scripts/backup.sh /path/to/backup-$(date +%Y%m%d).tgz
```

`task clean` keeps `backups/`. Deleting the local archives is a separate,
confirmed step: `task clean:backups`.

`scripts/backup.sh` accepts these flags:

- `--include-broker-data`: also backup the `mosquitto_data` volume.
- `--skip-mosquitto`: skip the broker config (MCM-only backups).
- `--operator NAME`: tag the manifest with an operator name.
- `--alpine-image IMAGE`: override the alpine image used by helpers
  (default `alpine:3.21`).

The output is a single `.tgz` containing the captured files plus a
`manifest.json` with sha256 of every payload file (including optional
certificates and broker persistence). The archive is created with mode
`0600` and private member permissions because it contains the MCM JWT
bootstrap secret, MQTT password hashes and may include TLS private keys.
The archive is **not encrypted**: store it in an access-controlled,
encrypted backup location and do not attach it to issues or logs. Restore
validates the sha256 against the staging tree and refuses to proceed on
mismatch.

### 6.3 Running a restore

```sh
# Stop the MCM service so it doesn't write to the volume mid-restore.
task down

# Into an EMPTY deployment (fresh bootstrap or wiped volumes):
bash scripts/restore.sh --confirm backups/mcm-data.tgz

# Over an existing deployment with data (replaces its state):
bash scripts/restore.sh --confirm --overwrite backups/mcm-data.tgz
# Equivalent Taskfile recipe:
task restore RESTORE_FLAGS=--overwrite

# Restart the MCM service AND the broker — the broker must re-read
# the restored passwd/acl files; MCM's in-memory verifier cleartext
# store (#293) is empty after a container restart, so we restart both
# services rather than relying on a deploy apply.
docker compose up -d
docker compose restart mosquitto
```

`scripts/restore.sh --confirm` requires explicit confirmation, and
additionally requires `--overwrite` when the destination volumes
already contain data (an existing `mcm.db`, `passwd` or `acl`): a
restore replaces them, and the script refuses to destroy existing
data on a mere `--confirm`. Restoring over a freshly bootstrapped
empty stack is the intended `--overwrite` case. The script:

1. Extracts the archive to a private staging directory.
2. Re-reads `manifest.json` and verifies every file's sha256 — every
   captured file is enumerated, including certificates and broker
   persistence when `--include-broker-data` was used. A manifest that
   lists no files, or an archived file the manifest does not list, is
   refused.
3. VERIFIES the staged database before touching any volume: SQLite
   `integrity_check` plus a non-empty schema read-back. A snapshot
   that fails either check is rejected and the existing `mcm.db`, its
   `-wal`/`-shm` sidecars and every other destination file stay
   untouched.
4. Resolves the volumes via `docker compose config`
   against the `COMPOSE_FILE` model (failing when a needed volume is
   not declared there) and refuses to restore while `mcm` is running. When the archive
   holds broker persistence (`--include-broker-data`) it also refuses
   while `mosquitto` is running; stop it with
   `docker compose stop mosquitto` first. Both checks run before any
   volume is touched.
5. Writes each file to its original volume path using a helper
   container that sets the correct UID/GID (MCM runs as UID 100 in
   the alpine-based image; the dev broker runs as the same user).
   `.bootstrap.json`, `passwd`, `acl`, `acl.<listener>`,
   `mosquitto.conf` and `dynamic-security.json` are optional: one missing from the archive is skipped, but one the
   archive contains that fails to write aborts the restore with a
   non-zero exit naming the file, and `SUCCESS` is never printed.
   The recovery journal of an apply interrupted before the restore
   (`.mcm-recovery/`) is removed, because MCM would otherwise put the old
   files back at its next start.
6. Writes every restored file with mode `0600`, including the broker
   config, so the broker must run as the same user as MCM (the dev
   stack does). Stale
   `mcm.db-wal`/`mcm.db-shm` sidecars from older archives are
   ignored — the `sqlite3 .backup` snapshot is self-contained.

### 6.4 Recovery validation

Run the recovery drill in an isolated environment with explicitly
selected volumes (`task down` first; do not operate on a live
deployment). The `scripts/e2e-recovery.sh` test in CI runs the full
flow end-to-end, in its own Compose project (`mcm-e2e-recovery`):

1. Apply a known-good config (creates an MQTT user + ACL).
2. Run `scripts/backup.sh` to capture the state.
3. `docker compose down -v` (wipe EVERYTHING).
4. `docker compose up -d` (re-up empty; the drill provisions a new admin
   through `MCM_BOOTSTRAP_ADMIN_*`).
5. `docker compose stop mcm` (restore refuses while MCM runs), then run
   `scripts/restore.sh --confirm --overwrite` to replace the
   freshly-bootstrapped files with the captured ones.
6. Restart mosquitto (so it reads the restored passwd/acl).
7. Verify: the original admin password works (proves .bootstrap.json
   + SQLite round-tripped), the captured user still exists, and the
   broker accepts the user's original cleartext password on the
   granted topic.

A failed drill exposes missing files, wrong perms, or volume
resolution bugs that would otherwise surface only in a real outage.
Re-run after every release that touches `internal/storage`,
`internal/server`, or `scripts/`.

### 6.5 Operating notes

- The archive contains secrets (`.bootstrap.json` is the JWT signing
  key, `passwd` is the broker password file). Encrypt at rest
  (LUKS, cloud KMS, age, etc.) and never commit a backup archive to
  version control.
- A backup is only useful if the verifier can re-arm after a
  restore. The deploy verifier (#293) holds cleartext passwords in
  memory — after a container restart this map is empty. Operators
  who resume deploys after a restore need to either re-create users
  via the API or wait for the next password rotation. The
  `scripts/e2e-recovery.sh` test accounts for this and does NOT run
  a deploy apply after the restore; it restarts mosquitto to pick
  up the restored passwd/acl directly.
- Backup frequency and retention are operational choices outside
  the scope of these scripts. Schedule a daily backup with a 30-day
  retention as a starting point; tune to your recovery objectives.

---

## 7. Monitoring

MCM exposes Prometheus metrics on `/metrics` and operational status on
`/api/v1/status`. The full metric inventory and scrape config are in the
top-level [README](../README.md#reference); a starter Grafana dashboard lives at
[`deploy/grafana/mcm-dashboard.json`](../deploy/grafana/mcm-dashboard.json).

Minimal scrape config:

```yaml
scrape_configs:
  - job_name: mcm
    metrics_path: /metrics
    scheme: http   # use https when terminating TLS at MCM directly
    static_configs:
      - targets: ["mcm.internal:8080"]
```

Recommended alerts:

- `mcm_broker_status == 0` for more than 2 minutes.
- `rate(mcm_login_attempts_total{result="failure"}[5m]) > 5` sustained
  (possible credential stuffing).
- `histogram_quantile(0.95, sum by (le) (rate(mcm_http_request_duration_seconds_bucket[5m])))`
  above your SLO.
- `up{job="mcm"} == 0` for the scrape job, plus an external probe (for
  example blackbox exporter) that hits `/livez` from outside the proxy to
  catch proxy outages.

---

## 8. Hardening checklist

- [ ] `MCM_AUTH_JWT_SECRET` is at least 32 random characters, rotated on
      suspected compromise.
- [ ] Either `MCM_SETUP_TOKEN` is set through the deployment secret store for interactive first-admin setup, or both `MCM_BOOTSTRAP_ADMIN_USERNAME` and `MCM_BOOTSTRAP_ADMIN_PASSWORD` are explicitly set for automated provisioning.
- [ ] `MCM_AUTH_TOKEN_TTL` is pinned to your session policy (default
      `24h`).
- [ ] `MCM_AUTH_LOGIN_LOCKOUT_WINDOW`, `MCM_AUTH_LOGIN_LOCKOUT_MAX_ATTEMPTS`,
      and `MCM_AUTH_LOGIN_LOCKOUT_COOLDOWN` are tuned to your threat model
      (defaults `15m` / `6` / `15m`).
- [ ] MCM is reachable on `127.0.0.1` or a private interface only (the
      published port of a container, `MCM_HTTP_BIND_ADDRESS` otherwise); a
      reverse proxy owns the public address.
- [ ] TLS is terminated at the proxy with HSTS, modern ciphers, and ACME
      renewal; built-in TLS is off at the MCM layer unless required
      (`MCM_HTTP_TLS_ENABLED=false`).
- [ ] If MCM terminates TLS directly: `MCM_HTTP_TLS_ENABLED=true`,
      `MCM_HTTP_TLS_CERT_FILE`, `MCM_HTTP_TLS_KEY_FILE`,
      `MCM_HTTP_TLS_MIN_VERSION=1.3`, and (for mTLS)
      `MCM_HTTP_TLS_CLIENT_CA_FILE` + `MCM_HTTP_TLS_REQUIRE_CLIENT_CERT=true`.
- [ ] `MCM_HTTP_TRUSTED_PROXIES` lists the proxy's source address/CIDR so
      the rate-limit lockout and audit logs see the real client IP.
- [ ] `MCM_DATABASE_BACKEND=sqlite` with one MCM writer; PostgreSQL/HA are not implemented.
- [ ] MCM reaches the broker over a private container network, as in the
      production stack, or with `MCM_MOSQUITTO_TLS_ENABLED=true` and the CA /
      client cert / key paths. MQTT clients connect over TLS only.
- [ ] `MCM_MOSQUITTO_TLS_INSECURE_SKIP_VERIFY` is `false` (never enable
      in production).
- [ ] `MCM_MOSQUITTO_DEPLOY_MODE=file` with verified signaling (or empty to disable deployment) and `MCM_MOSQUITTO_DEPLOY_ACL_PATH` /
      `MCM_MOSQUITTO_DEPLOY_PASSWD_PATH` are mounted from a writable
      shared volume.
- [ ] `MCM_METRICS_BROKER_RETENTION`, `MCM_METRICS_AUDIT_RETENTION`, and
      `MCM_METRICS_SECURITY_RETENTION` are sized to your retention
      obligations (defaults `168h` / `2160h` / `2160h`).
- [ ] `MCM_ALERTING_ENABLED=true` with `MCM_ALERTING_ENDPOINT_URL` and
      `MCM_ALERTING_SIGNING_SECRET` set when an on-call channel exists;
      otherwise leave `MCM_ALERTING_ENABLED=false`.
- [ ] The container runs as a non-root user (the image defaults to `mcm`).
- [ ] `MCM_AUTH_JWT_SECRET`, `MCM_BOOTSTRAP_ADMIN_PASSWORD`,
      `MCM_MOSQUITTO_PASSWORD`, `MCM_ALERTING_SIGNING_SECRET` live in the
      platform's secret store, mode `0600`; nothing real in version
      control.
- [ ] Mosquitto runs with its own authentication and ACL; MCM is the
      control plane, not a replacement for broker security.
- [ ] An operator-managed consistent backup process exists and an isolated restore drill
      has been executed at least once.
- [ ] Prometheus is scraping `/metrics`; broker-down, login-failure-spike,
      and p95-latency alerts are wired.
- [ ] `task smoke` runs cleanly after every config or topology change.

---

## See also

- [README](../README.md) — quickstart, configuration, development commands.
- [SECURITY.md](../SECURITY.md) — how to report a vulnerability.
- [`docs/openapi.yaml`](./openapi.yaml) — the HTTP API contract.