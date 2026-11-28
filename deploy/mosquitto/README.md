# Mosquitto deployment

This directory contains the local Eclipse Mosquitto configuration used by the MCM development Docker Compose stack, plus operator guidance for production TLS connectivity from MCM to Mosquitto.

## Files

- `config/mosquitto.conf`: dev-stack Mosquitto configuration with auth + ACL enabled. The dev stack shares this dir with MCM via a named volume; see [Integration with MCM](#integration-with-mcm) below for the deploy flow.
- `config/mosquitto.prod.conf`: operator-adapted starting template. Disables anonymous access, uses `passwords`, binds plain MQTT to `0.0.0.0`, and defines a TLS listener on `8883`. It references `acl_file /mosquitto/config/acl`; mTLS is commented out by default. Review the comments inside the file and this README's TLS checklist before use.
- `config/mosquitto-bootstrap.sh`: dev-only init script that seeds the shared config volume on first boot (see [Integration with MCM](#integration-with-mcm)).

## Exposed ports

- `1883`: MQTT TCP listener.
- `9001`: MQTT over WebSocket listener.

## Data and logs

Both Compose stacks (`docker-compose.yml` and `docker-compose.prod.yml`) store broker data and logs in named Docker volumes:

- `mosquitto_data`
- `mosquitto_logs`
- `mosquitto_config` — the shared passwd/acl volume (see [Integration with MCM](#integration-with-mcm))

Inspect them with:

```bash
docker volume ls | grep mcm
```

## Integration with MCM

The dev Compose stack wires MCM's deploy service directly to the bundled broker:

```
┌─────────────────┐  HTTP API   ┌─────────────────┐  passwd/acl   ┌─────────────────┐
│  MCM container  │ ──────────▶ │  mcm DB (SQLite)│              │  shared volume  │
│  (Go process)   │             │                 │              │  mosquitto_config│
└────────┬────────┘             └─────────────────┘              └────────┬────────┘
         │                                                               │ rw
         │ docker exec                                                    │ rw
         │ kill -HUP 1                                                    │
         ▼                                                               ▼
┌─────────────────┐                                            ┌─────────────────┐
│  docker socket  │                                            │  mosquitto      │
│  (DEV ONLY)     │                                            │  container      │
└─────────────────┘                                            └─────────────────┘
```

The end-to-end flow on every successful deploy apply:

1. MCM renders the current ACL rules + MQTT users into two files (`mosquitto.RenderACLFile` / `mosquitto.RenderPasswdFile`).
2. The deploy service includes the service account and its baseline ACLs. It reuses the existing hash when it matches the configured password; otherwise it generates a new hash.
3. `internal/mosquitto.DockerApplier` replaces each file atomically (temp + rename); the pair is not one atomic transaction. It writes into the named volume that Mosquitto mounts at `/mosquitto/config/`.
4. `docker exec mcm-mosquitto kill -HUP 1` signals the broker to reload the passwd/acl without a container restart.
5. MCM runs a healthcheck (`diagnostics.CheckMQTTConnectivity`) that does a real MQTT CONNECT/CONNACK exchange. If it fails, the deploy service reverts to the snapshot it took before applying and emits an audit event — see `internal/deploy/service.go` and the `TestApply_HealthcheckFailure_AuditAndFilesReverted` / `TestApply_RollbackFailure_AuditEmitted` tests.

This flow is limited to password/ACL files, and a successful CONNECT does not verify ACL changes. Before replacing any file, the applier writes a recovery journal with fsynced backups; a failure after a partial write rolls the files back from that journal, and a failed rollback keeps the journal for the next start (`internal/mosquitto/applier.go`, `recovery.go`).

#### Shared config ownership and listener restarts

`config/mosquitto.conf` is the initialization template, not a file copied on every broker start. On the first successful bootstrap, the entrypoint replaces the image-prepopulated anonymous-default config with this template and writes `.mcm-bootstrap-initialized` in the shared config volume. Thereafter, that volume owns `mosquitto.conf`: MCM's listener writer can add or remove listener blocks, and a full broker-container restart preserves those managed edits even if the source template changes. If the sidecar marker is missing but a config exists, bootstrap preserves that config (including legacy managed configs without a marker); it only replaces a markerless config with no active directives (the image's commented-only default). If the config file is missing, bootstrap seeds it again from the current template; a failed seed does not create an initialization marker or start the broker. The existing passwd and ACL seeding behavior is unchanged.

Listener changes still require the full Compose container restart managed by MCM. Do not replace it with SIGHUP: Mosquitto 2.0 does not reload listener definitions on SIGHUP. The initialization template is therefore only the seed for a new config volume (or a missing config file), while the shared volume is the runtime source of truth.

The production template is not a drop-in version of this managed flow. Align its password/ACL paths, ownership and reload mechanism with MCM first; see [production limitations](../../docs/production.md#current-limitations). Do not switch an existing broker to MCM-generated files before reviewing how its existing users and rules will be imported.

### Dev-only knobs (don't carry to production)

| Knob | Dev value | Why it's dev-only |
|---|---|---|
| `MCM_MOSQUITTO_PASSWORD` | Hardcoded `mcm-dev-broker-password` in `docker-compose.yml` and `mosquitto-bootstrap.sh` | Production reads the broker password from a secret manager; never embed it in source. |
| Broker runs as the `mcm` UID (`MCM_SERVICE_UID`/`MCM_SERVICE_GID`, default `100`/`101`) | Set by `mosquitto-bootstrap.sh` | MCM writes `passwd`/`acl` as `0600` files owned by its own user, and Mosquitto warns (future versions refuse to load) a password or ACL file whose owner or group is not the broker's user, or that is world readable. The bootstrap starts as root, hands `passwd`, `acl`, the data directory and the log to that user, and runs the broker as it, so the broker owns every file MCM writes. The `user root` in `mosquitto.conf` is ignored by a non-root broker. Production should run the broker and MCM as the same user. |
| `chmod 777` on the shared config dir | Set by `mosquitto-bootstrap.sh` | Same UID-mismatch workaround. Production matches UIDs, no chmod needed. |
| Mount of `/var/run/docker.sock` into mcm | Set | Lets MCM run `docker exec … kill -HUP 1` against the host daemon. **Do NOT do this in production.** File mode needs compatible ownership and a configured PID/signal path. Any broker-side reload trigger is operator-provided through `MCM_MOSQUITTO_DEPLOY_RELOAD_COMMAND` / `MCM_MOSQUITTO_DEPLOY_RESTART_COMMAND`; `docker-compose.prod.yml` shows one way to do it without the socket. |
| `docker-cli` installed in the mcm image | Set | Companion to the docker socket mount; the `DockerApplier` shells out to `docker exec`. Production does not need the docker CLI. |
| Bootstrap `admin` user seeded by the script | `admin` / `mcm-dev-broker-password` | Production creates the broker user with `mosquitto_passwd -c` on the host as the mosquitto user before the first broker boot. |

### Verifying the deploy flow locally

```bash
task build && task up
docker compose exec mosquitto mosquitto_pub -h 127.0.0.1 -p 1883 \
    -u admin -P mcm-dev-broker-password -t mcm/healthcheck -m "ping"
```

MCM never logs administrator credentials. Create the first administrator in the web UI (see the [Quickstart](../../README.md#quickstart-docker)), then create an MQTT user, review the pending change and apply it. Applying requires a recent MFA step-up, so the API path is longer than a few `curl` calls; [`scripts/e2e-deploy.sh`](../../scripts/e2e-deploy.sh) is the executable reference for it (login, MFA step-up, preview, apply bound to the previewed revision, broker verification) and runs in CI.

`scripts/e2e-deploy.sh` exercises this end-to-end and is invoked from CI (`.github/workflows/ci.yml::e2e-deploy` job).

## Production TLS for MCM to Mosquitto

Production deployments should connect MCM to a TLS-enabled Mosquitto listener and should authenticate both the broker and the MCM client where possible. The development listener in this repository is intentionally plain TCP and anonymous; do not expose it outside a trusted local development environment.

### MCM TLS settings

Configure these fields under `mosquitto.tls` in the MCM config file:

- `enabled`: Set to `true` to connect to Mosquitto with MQTT over TLS. Use the broker TLS port, commonly `8883`, in `mosquitto.port`.
- `ca_cert_file`: Path inside the MCM container/host to the PEM CA certificate used to verify the Mosquitto server certificate. Use your private CA bundle or the issuing public CA chain. Do not point this at a private key.
- `client_cert_file`: Path to the PEM client certificate presented by MCM when Mosquitto requires mutual TLS.
- `client_key_file`: Path to the PEM private key for `client_cert_file`. Treat this as a secret.
- `insecure_skip_verify`: Disables server certificate verification. Keep this `false` in production. Only set it temporarily for local development diagnostics with disposable, self-signed certificates.

MCM currently validates that `ca_cert_file`, `client_cert_file`, and `client_key_file` are set when `mosquitto.tls.enabled` is `true`, so mount all three files even if your Mosquitto policy is otherwise permissive.

### Production TLS checklist

- Create a dedicated Mosquitto TLS listener, for example on `8883`, with `cafile`, `certfile`, and `keyfile` configured on the broker.
- Mount a `/mosquitto/certs/` volume (e.g. `./deploy/mosquitto/certs:/mosquitto/certs:ro`) in the Mosquitto container when enabling the TLS listener — the paths referenced in `mosquitto.prod.conf` (`/mosquitto/certs/ca.crt`, `/mosquitto/certs/server.crt`, `/mosquitto/certs/server.key`) require this mount to be present.
- Issue a Mosquitto server certificate whose SAN includes the exact DNS name MCM uses in `mosquitto.host` (for example `mosquitto.example.internal` or the Docker service DNS name). Avoid relying on IP addresses unless the certificate contains the IP SAN.
- Issue a dedicated MCM client certificate and key if Mosquitto uses mutual TLS. Do not reuse broker certificates or human/operator certificates.
- Keep `mosquitto.tls.insecure_skip_verify: false` in production.
- Store certificate material outside the image. Mount it as read-only Docker secrets, Kubernetes Secrets, or an edge device secret store.
- Use restrictive file permissions:
  - CA bundle: readable by the MCM process, normally `0444` or `0644`.
  - Client certificate: readable by the MCM process, normally `0444` or `0644`.
  - Client private key: readable only by the MCM process user, normally `0400` or `0440`.
  - Parent directory: avoid world-writable permissions; use `0750` or stricter where possible.
- Run MCM as a non-root user and mount secrets with ownership or group permissions that allow that user to read only the required files.
- Rotate certificates before expiry and restart/reload MCM after updating mounted secret files if your deployment platform does not update mounts atomically.
- Verify connectivity with `curl -fsS http://localhost:8080/readyz` during deployment and after certificate rotation. `/readyz` checks SQLite and the broker monitor connection state; it does not perform a fresh MQTT probe or return a failure-phase field. For external checks, `mosquitto_pub` with the configured host, port, credentials and TLS options from any host that can reach the broker is a good end-to-end probe.

### Example production MCM config

```yaml
mosquitto:
  host: mosquitto.example.internal
  port: 8883
  username: ""
  password: ""
  tls:
    enabled: true
    ca_cert_file: /run/secrets/mosquitto-ca.crt
    client_cert_file: /run/secrets/mcm-client.crt
    client_key_file: /run/secrets/mcm-client.key
    insecure_skip_verify: false
```

For Docker or edge deployments, mount the secrets read-only instead of baking them into an image:

```yaml
services:
  mcm:
    image: mcm:latest
    volumes:
      - type: bind
        source: /etc/mcm/secrets
        target: /run/secrets
        read_only: true
```

### MQTT readiness diagnostics

`GET /readyz` pings SQLite and checks the broker monitor's connection state. It returns `200` when ready or `503` with `database unavailable` / `broker unavailable`. It does not run a fresh CONNECT/CONNACK probe or return a `phase` field.

The deploy healthcheck internally uses `CheckMQTTConnectivity` for a real TCP/TLS/MQTT connection check. Its diagnostic message can distinguish those stages; exposing structured diagnostics in the UI/API is tracked in [#306](https://github.com/fgjcarlos/mcm/issues/306). Connectivity alone does not verify a configuration change.

`/livez` and `/healthz` are process liveness endpoints; they do not check SQLite or Mosquitto.

### Development-only self-signed example

The following pattern is acceptable only for local testing with disposable certificates. Do not use it in production because it disables server identity verification.

```yaml
mosquitto:
  host: 127.0.0.1
  port: 8883
  username: ""
  password: ""
  tls:
    enabled: true
    ca_cert_file: ./dev-certs/ca.crt
    client_cert_file: ./dev-certs/client.crt
    client_key_file: ./dev-certs/client.key
    insecure_skip_verify: true # development only; never production
```

## Managing the broker TLS material from MCM

MCM manages the certificate the **broker serves to its own clients** — the server side of the broker's TLS listeners. It is the mirror image of the section above: there MCM connects to a TLS broker as a client; here MCM gives the broker its server certificate, keeps every upload as an immutable revision, rotates it, and binds TLS or mutual TLS to individual listeners.

This is the capability delivered by [issue #300](https://github.com/fgjcarlos/mcm/issues/300). The web UI exposes it in the **Certificates** panel (Broker configuration → Certificates) and in the **MQTT listeners** panel, where a listener is bound to a certificate profile.

### Path alignment

The material has to be visible to both processes, and each one sees the shared volume under a different path:

| Setting | Meaning |
| --- | --- |
| `MCM_MOSQUITTO_CONFIG_DIR` | Where MCM writes the material. The certificate surface stays disabled while this is unset. |
| `MCM_MOSQUITTO_BROKER_CONFIG_DIR` | The path the **broker** uses for the same directory. It is the path that ends up in the rendered `mosquitto.conf`, so it must match the broker's mount, not MCM's. Defaults to `/mosquitto/config`. |

Both settings must point at the same volume. In the dev stack the `mosquitto_config` volume is mounted twice — `/mosquitto/config` in the broker and `/var/lib/mosquitto-config` in MCM — so enabling the certificate surface there means setting `MCM_MOSQUITTO_CONFIG_DIR=/var/lib/mosquitto-config`; `docker-compose.yml` leaves it empty by default, and the broker-side default `/mosquitto/config` already matches.

```text
# MCM view: $MCM_MOSQUITTO_CONFIG_DIR
/var/lib/mosquitto-config/certs/production/
├── revisions/20260101T120000Z-a1b2c3d4/
│   ├── ca.crt        # authority that signs the broker certificate
│   ├── chain.crt     # intermediate chain, optional
│   ├── server.crt    # the certificate the broker serves
│   └── server.key    # the private key (0600)
└── active -> revisions/20260101T120000Z-a1b2c3d4

# Broker view: $MCM_MOSQUITTO_BROKER_CONFIG_DIR (same volume, other mount)
/mosquitto/config/certs/production/active/server.crt
```

The `active` link is relative and swapped atomically, so the broker never observes a half-written revision and there is no window without material.

### The lifecycle

| Step | Endpoint | Role | Effect |
| --- | --- | --- | --- |
| Upload a revision | `POST /api/v1/broker/certificates/profiles/{name}/revisions` | operator | Validates the CA, the certificate, the key and the chain, and stores them as an immutable `pending` revision. A certificate and a key that do not belong together are rejected with the reported issues. |
| Preview | `POST /api/v1/broker/certificates/preview` | operator | Resolves the target paths and the material metadata of a revision. The preview contains paths and metadata, never PEM material. |
| Activate | `POST /api/v1/broker/certificates/apply` | admin | Installs the material, restarts the broker, verifies the handshake of every listener bound to the profile, and marks the revision `active`. |
| Inspect | `GET /api/v1/broker/certificates` | auditor | Reports the profiles, their revisions, the active revision and the expiry status (`valid`, `expiring`, `expired`). |

### Rotation

Rotation is an upload plus an activation; there is no separate rotation command:

1. Upload the new material under the same profile. The previous revision stays `active` and keeps serving the broker.
2. Preview and activate the new revision. The activation restarts the broker, verifies the handshake and only then marks the new revision `active` and the previous one `superseded`.
3. The broker now serves the new certificate and rejects clients that trust only the previous authority.

Keep both authorities trusted during the overlap window if external clients still use the old certificate: upload the new revision, activate it, and only remove the old authority from the clients afterwards.

### Recovery

An activation that the broker does not serve does not leave the broker without material. When the restart fails or the verification reports `failed`, MCM restores the previous material, restarts the broker again and marks the rejected revision `failed` with the reason. The API answers `502` with the recovery state so the operator can see that the previous revision is still the one in service.

A listener that cannot be reached is reported as `unverified`, never as `verified`: an unreachable port proves nothing about the material.

### Expiry

Every revision and every profile carries an `expiry_status`:

| Status | Meaning |
| --- | --- |
| `valid` | The certificate is not close to its expiry. |
| `expiring` | The certificate expires inside the warning window (30 days by default). The upload also returns an `expiring_soon` warning. |
| `expired` | The certificate is already expired. |
| `unknown` | The validity window could not be determined. |

An expired certificate is rejected at upload time: it is a validation issue, not a warning. Only the window before the expiry is a warning.

### Key handling

- The private key is **write-only**. It travels in the upload request body and never appears in an API response, in a preview, in a configuration diff or in the MCM logs.
- The key is written with `0600` inside the revision directory, so the broker process must own it or share its group to read it.
- The rendered `mosquitto.conf` contains only paths (`certfile`, `keyfile`, `cafile`), never PEM material.
- MCM does not issue, renew or revoke certificates; it installs the material an external CA produced.

### Binding a listener to a profile

A listener is bound to a profile through its `tls_profile` field, in the **MQTT listeners** panel or through `POST /api/v1/listeners/preview`:

| Listener | Options | Result |
| --- | --- | --- |
| Plain TLS | `tls_profile: production` | The listener serves the profile material. |
| Mutual TLS | `tls_profile: production` and `options.require_certificate: true` | The listener also demands a client certificate signed by the profile authority (`cafile`). |

The broker-side paths of the profile are injected into the rendered configuration, so a rotation never rewrites `mosquitto.conf`: only the `active` link changes and the broker picks the new material up after the restart.

### What the activation verification reports

| Status | Meaning |
| --- | --- |
| `verified` | The broker completed the handshake and served the expected certificate. |
| `unverified` | The handshake could not be completed: the port is not published, the broker asked for a client certificate that MCM does not own, or the material could not be read. The activation still succeeds — an unreachable listener is not proof of a bad certificate. |
| `failed` | The handshake failed for a reason that points at the material. The activation is rolled back and the previous revision keeps serving the broker. |

A mutual TLS listener is always reported as `unverified`: MCM owns no client certificate, so it cannot complete a usable handshake against it.

### Production checklist additions

- Keep `MCM_MOSQUITTO_CONFIG_DIR` and `MCM_MOSQUITTO_BROKER_CONFIG_DIR` aligned with the broker's mount, and make sure the broker process can read the `active` material (the private key is `0600`, so it must be owned by the broker user or its group).
- Back up the certificate directory together with the database: the revisions are the audit trail of every rotation.
- Alert on `expiry_status: expiring`. A rotation that is only triggered by the broker failing to start is a rotation that already cost an outage.
- Test the rotation on a disposable broker first. The activation restarts the broker; a broken certificate must not reach production.

`scripts/e2e-broker-tls.sh` exercises this whole surface against the dev stack — plain TLS, mutual TLS, rejection of a client without a certificate, rejection of an untrusted authority, rollback of a rejected activation, rotation under a new authority and the expiry warning. CI runs it in the `e2e-broker-tls` job.

## Security note

The development configuration enables authentication (no anonymous access) and uses a shared volume so MCM can manage users and ACLs through the deploy service. The dev-only shortcuts above (hardcoded password, broker running as the MCM service user, docker socket mount, world-writable shared dir) exist purely so a clean clone of the repo works without operator input.

Do not use this configuration in production. Production deployments must use authentication, ACLs, TLS where appropriate, and explicit listener hardening — see the [Production TLS checklist](#production-tls-checklist) below.
