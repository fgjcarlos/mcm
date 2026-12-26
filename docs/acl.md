# ACL API

MCM manages Mosquitto 2.0 ACL rules. A rule states **who** may act on
**which topics** with **which permission**, and it renders one-for-one
into a Mosquitto ACL file.

This page covers the rule model, the native scopes, the validation rules
and the Mosquitto mapping. The deployment of a rendered file is described
in the [production guide](production.md). The operator journey that
creates a user, its rule and applies both is described in the
[onboarding guide](mqtt-onboarding.md).

## Rule model

| Field | Meaning |
|-------|---------|
| `id` | MCM-generated rule identifier. |
| `selector` | Native scope of the rule: `user`, `anonymous` or `pattern`. |
| `scope` | ACL file the rule is rendered into: `global` or `listener`. |
| `listener_id` | Listener whose ACL file carries the rule. Required for `listener` only. |
| `principal` | The MQTT username. Required for `user` only. |
| `topic_filter` | An MQTT topic filter, with wildcards `+` and `#`. |
| `permission` | `read`, `write`, `readwrite` or `deny`. |
| `description` | Optional operator-facing note. |

A request without `selector` means `user`. A request with `principal`
but without `selector` is a legacy user-scoped request. A request without
`scope` means `global`.

## Scopes

Mosquitto ACL files distinguish three scopes. MCM models them with
`selector`:

| Selector | Applies to | Rendered as | Principal |
|----------|------------|-------------|-----------|
| `user` | The named MQTT user. | `topic` in a `user` section. | Required |
| `anonymous` | Unauthenticated only. | `topic` before first `user`. | Empty |
| `pattern` | Every user in the ACL. | `pattern` line. | Empty |

Two rules matter when reading a rendered file:

- An anonymous rule is **not** a fallback for authenticated users. In
  Mosquitto a `topic` line before the first `user` line applies to
  anonymous clients only.
- A pattern rule is **globally applicable**. Mosquitto evaluates
  `pattern` lines for every user, whatever `user` section surrounds
  them.

### ACL files

A rule also names the **ACL file** it is rendered into. MCM manages two
kinds of files:

| Scope | File | Applies to |
|-------|------|-----------|
| `global` | The broker-wide ACL file, the `acl_file` of the configuration. | Every listener. |
| `listener` | The ACL file of one listener, next to the broker-wide one. | That listener only. |

Mosquitto resolves the access control per listener once
`per_listener_settings true` is set. From that moment a `listener` block
that declares no `acl_file` has **no access control at all**, and a client
that authenticates is refused. MCM therefore:

- enables `per_listener_settings` when a listener owns a scoped rule;
- writes the broker-wide `acl_file` and `password_file` into every listener
  block that does not declare its own, so the broker-wide rules and the
  broker-wide accounts keep applying there;
- points a listener with scoped rules at the file MCM writes for it, and
  removes the option again when the last scoped rule of that listener is
  gone;
- deletes the file it owned for that listener, so the listener cannot keep
  serving access the operator removed.

The deploy preview names the listeners whose scope the broker does not
apply yet, and the apply **refuses** a scope that is not wired: an apply
that reported success while the rules never reached the broker would be a
lie.

The `per_listener_settings` directive only works **before** the first
security setting of the configuration: Mosquitto refuses to start with
`per_listener_settings must be set before any other security settings.`
MCM inserts the directive ahead of `allow_anonymous`, `password_file`,
`acl_file`, `psk_file` and `auth_plugin`, and moves an existing directive
that sits behind them to the position the broker requires.

### The two paths of a listener file

The file of a listener is written by MCM and read by the broker, and the
two processes do not necessarily see the same filesystem. In a container
deployment the shared volume is mounted under a different path in each
container:

| Process | Path of the file of the listener `plant` |
|---------|------------------------------------------|
| MCM | `/var/lib/mosquitto-config/acl.plant` |
| The broker | `/mosquitto/config/acl.plant` |

MCM writes the file under **its own** path and declares the **broker's**
path in the `acl_file` of the listener. The broker path is resolved
against the `acl_file` of the configuration head — the path the broker
uses for the broker-wide file — so the file of a listener always sits next
to it. A file MCM does not manage (an operator-provided path) keeps the
value it was given, and creating or deleting rules never changes it. MCM
recognizes its own files by their name, `acl.<listener id>`, so an operator
file needs a different one, other than the name of the broker-wide file.

### Activating a listener scope

The file has to exist before the configuration declares it: Mosquitto
refuses to start when the `acl_file` of a listener is missing. The order is
therefore:

1. **Apply the deployment.** It writes the broker-wide file and the file of
   every listener that owns scoped rules.
2. **Apply the listener configuration.** It declares the `acl_file` of the
   listener and restarts the broker.

The deploy preview reports the second step as pending, so the operator
sees it before the first step:

```json
{
  "scope_pending_activation": [
    "listener \"plant\" does not declare \"/mosquitto/config/acl.plant\" in the broker configuration yet; apply the listener configuration to activate its scoped rules"
  ]
}
```

A scope that can never work is **blocking**, and the apply refuses it:

- MCM does not manage the configuration of the broker, so it cannot declare
  the file at all;
- the listener of a scoped rule does not exist;
- the listener owns no `acl_file` of its own;
- the listener declares a different file than the one MCM writes.

The listener apply refuses a configuration that declares a file MCM has not
written yet (`the acl file of a listener has not been written yet`), so a
misordered apply cannot take the broker down.

### The listener on the default port

With `per_listener_settings true` Mosquitto always creates a listener of
its own on the default port (1883), with the global authentication and
access control. A `listener` block of the configuration on that port
collides with it and the broker refuses to start with `Address in use`.

MCM therefore drops the spec of the listener on the default port: the
broker keeps serving the port with the broker-wide rules, which is the
access that spec asked for. A listener on that port that owns an ACL file
of its own is refused instead — Mosquitto would ignore the file and the
scoped rules would never apply.

The end-to-end test `scripts/tests/test-e2e-acl-scoped-listener.sh` proves
all of it against a live Mosquitto: the scoped rule reaches a subscriber
on the scoped listener and nowhere else, and the broker-wide rule does the
opposite.

### Backward compatibility

- A request without `selector` keeps the legacy `user` scope, so existing
  clients and stored rules keep their meaning.
- A stored rule created before native selectors existed reads back with
  `selector: "user"`.
- A malformed legacy request (no principal, no selector) is **rejected**
  with `principal is required`. It never silently becomes an anonymous
  rule. Only an explicit `"selector": "anonymous"` selects anonymous
  semantics.

## Permissions

| Permission | Meaning | Broker requirement |
|------------|---------|--------------------|
| `read` | Receive the messages published to the topic. | Mosquitto 1.x and later |
| `write` | Publish to the topic. | Mosquitto 1.x and later |
| `readwrite` | Receive the messages and publish to the topic. | Mosquitto 1.x and later |
| `deny` | Deny the action. | Mosquitto 2.0 or later |

The `read` permission controls the **delivery** of a message, not the
subscription itself: the ACL file of Mosquitto accepts a subscription and
filters the messages the subscriber receives. The integration test in
`internal/acl` proves this against a real broker.

ACL rules are validated against Mosquitto **2.0**, even though the
configuration catalog also covers 2.1 ([support matrix](support-matrix.md)).
The `deny` permission is validated against that version, so a rule that needs a newer broker is rejected at
creation time instead of failing silently at runtime. MCM does not
discover the running broker version; the supported version is a
compile-time constant (`acl.SupportedMosquittoVersion`).

## Placeholders

Mosquitto substitutes two placeholders when it evaluates a pattern rule:

| Placeholder | Substituted with |
|-------------|------------------|
| `%u` | The username of the connecting client. |
| `%c` | The client id of the connecting client. |

Each placeholder must occupy an entire topic level:

- Valid: `clients/%u/state`, `clients/%c/state`
- Invalid: `clients/%uX/state`, `clients/%u%c/state`

The whole-level rule applies to **pattern rules only**. A `user` or
`anonymous` topic filter keeps a literal `%u` or `%c`: MCM neither
rewrites nor rejects it, because Mosquitto only substitutes placeholders
for pattern entries.

## REST endpoints

- `GET /api/v1/acls`: list ACL rules. Accepts `user` and `topic` (case-insensitive
  substring filters on the principal and the topic filter), and optional `principal`
  (exact, case-sensitive match restricted to `user`-selector rules). Nonempty filters
  combine with AND; an empty `principal` adds no filter. Also accepts `limit`
  (default 50, max 100) and `offset`. Returns
  `{"rules": [...], "total": N, "limit": L, "offset": O}`, where `total` counts
  the rules matching the filters.
- `POST /api/v1/acls`: create a rule.
- `PUT /api/v1/acls/{id}`: update a rule. The optional body field
  `expected_principal` is an exact, case-sensitive precondition on the
  currently stored principal; it is independent of the new `principal` in
  the update. A mismatch returns HTTP `409` with
  `{"error":"acl principal precondition failed"}`, leaves the rule
  unchanged, and records the failed attempt in the security audit. Omitting
  the field preserves legacy behavior, including global reassignment.
- `DELETE /api/v1/acls/{id}`: delete a rule. The optional query parameter
  `expected_principal` applies the same exact, case-sensitive check against
  the stored principal. A mismatch returns HTTP `409` with
  `{"error":"acl principal precondition failed"}`, leaves the rule
  unchanged, and records the failed attempt in the security audit. Omitting
  it preserves legacy behavior.
- `GET /api/v1/acls/scopes`: list the ACL files MCM manages and whether the
  broker configuration applies them.
- `GET /api/v1/acls/source`: read the adopted ACL source.
- `POST /api/v1/acls/source/adopt`: adopt an existing ACL file.
- `GET /api/v1/acls/effective`: resolve the effective permissions of every
  identity.
- `POST /api/v1/acls/effective/simulate`: answer one access question.

Role requirements are unchanged: `auditor` may list, `operator` may
create, update and delete.

For example, an update can include both the expected current principal and
its replacement:

```json
{
  "expected_principal": "old-user",
  "principal": "new-user",
  "topic_filter": "factory/+/temperature",
  "permission": "read"
}
```

A delete may use `DELETE /api/v1/acls/1?expected_principal=old-user`.

Example create request:

```json
{
  "principal": "operator",
  "topic_filter": "factory/+/temperature",
  "permission": "read",
  "description": "Read all line temperature telemetry"
}
```

Example response:

```json
{
  "id": "1",
  "selector": "user",
  "principal": "operator",
  "topic_filter": "factory/+/temperature",
  "permission": "read",
  "description": "Read all line temperature telemetry"
}
```

Example anonymous rule:

```json
{
  "selector": "anonymous",
  "topic_filter": "public/status",
  "permission": "read"
}
```

Example pattern rule:

```json
{
  "selector": "pattern",
  "topic_filter": "clients/%u/state",
  "permission": "readwrite"
}
```

## Effective permissions

Listing the rules back does not answer the question an operator asks when
a rule looks wrong: may this client do this on this topic? MCM resolves the
rules the way Mosquitto does.

- `GET /api/v1/acls/effective` returns, per ACL file and per identity, the
  grants that apply and the verdict the deny rules have on them.
- `POST /api/v1/acls/effective/simulate` answers a concrete question.

The resolution follows the documented semantics of Mosquitto:

- a **deny** rule is handled before any grant, so a deny that matches the
  topic wins over a broader grant;
- the **anonymous** section applies to unauthenticated clients only and is
  not a fallback for the authenticated ones;
- the **pattern** rules apply to every client, with `%u` and `%c`
  substituted;
- a client is denied when no rule grants the access.

Example simulation request:

```json
{
  "username": "device-01",
  "client_id": "device-01-7f3a",
  "topic": "sensors/1/temperature",
  "access": "read"
}
```

Example response:

```json
{
  "allowed": true,
  "reason": "a read rule grants read on the topic",
  "matching_rules": [
    {
      "id": "3",
      "selector": "user",
      "scope": "global",
      "principal": "device-01",
      "topic_filter": "sensors/#",
      "permission": "read"
    }
  ]
}
```

The view and the simulator speak MQTT access control only. The MCM
administrative roles (viewer, auditor, operator, admin) belong to the
administration panel and are never presented as MQTT permissions.

## Adopting an existing ACL file

An operator who installs MCM on a running broker usually has an ACL file
already. `POST /api/v1/acls/source/adopt` takes it under the management of
MCM:

- the content is stored **verbatim**, with a SHA-256 hash of it;
- the deploy composes the managed rules into the adopted document, without
  dropping the original lines and without duplicating a rule that is
  already present;
- the preview reports the access the composition would drop (`at_risk_entries`)
  and the lines that survive (`preserved_entries`);
- an apply that would drop access MCM can neither reproduce nor attribute
  to a managed MQTT user is **refused** with the blocking entries.

The adoption works per path, so the ACL file of a listener can be adopted
the same way as the broker-wide one. Only the files MCM manages are accepted:
the broker-wide ACL file and `acl.<listener>` next to it. To bring in a file
from another location, send its content in `body`.

The deploy preview of the graphical interface shows that impact: the access
at risk, the lines that survive, the file of every listener that owns
scoped rules (`listener_acl_files`) and the files the deploy would delete
(`removed_acl_files`).

## What the deploy preview shows first

The preview answers three questions in this order, so the operator reads
the impact before the technical detail:

1. **The scope.** The preview opens with what the deploy covers: every
   change saved in MCM, including the changes saved outside the task at
   hand. MCM does not attribute a pending change to the task or the
   person who saved it, so the preview does not claim one either. The
   counters of the response (`summary`) describe the broker-wide password
   and ACL files; the file of every listener is reported separately.
2. **The blockers.** A configuration problem that leaves the
   listener-scoped rules without effect (`scope_issues`) blocks the
   apply, so the preview shows it expanded and the apply control stays
   unavailable until the problem is resolved. A blocker is never folded
   away from the operator.
3. **The detail on demand.** The ACL diff, the password-file diff, the
   preserved entries and the contents of the listener files stay behind a
   disclosure, so the preview does not stack several technical blocks at
   once. The files the deploy would delete (`removed_acl_files`) stay
   visible: a deletion is an impact the operator has to see.

The warnings — the orphan rules, the access at risk, the composition
warnings and the listener scopes that await the listener configuration —
are not blockers. They are visible, and they do not prevent the apply.

## Validation

MCM rejects a rule with HTTP `400` and a top-level `error` plus detailed
messages under `details` when:

- `principal` is missing for a `user` rule, or set on an `anonymous` or
  `pattern` rule.
- `selector` is not one of `user`, `anonymous`, `pattern`.
- `permission` is not one of `read`, `write`, `readwrite`, `deny`, or
  `deny` is used with a broker older than 2.0.
- The topic filter breaks the MQTT wildcard rules.
- A pattern topic filter breaks the whole-level placeholder rule.

### Topic-filter validation

- `#` must occupy an entire topic level.
- `#` may only appear in the final topic level.
- `+` must occupy an entire topic level.

Examples:

- Valid: `factory/#`
- Valid: `factory/+/temperature`
- Invalid: `factory/#/temperature`
- Invalid: `factory/area+1/temperature`

### Injection safety

A rule can never introduce a new ACL directive. The principal, the topic
filter and the permission are validated before storage, and a rule whose
scope is not one of the three known selectors is rejected outright, so no
stored value can terminate a line or start a new one.

Concretely:

- Control characters (including newline) are rejected in the principal
  and in the topic filter, so a stored value can never end its ACL line
  and open a new directive.
- `selector` and `permission` are allowlists, so they cannot carry a
  directive or a permission name that Mosquitto would read as something
  else.
- The description is operator-facing metadata and is never rendered into
  the ACL file.

Limitation: the principal is an MQTT username and is rendered verbatim.
MCM does not reject a username that contains spaces, because MQTT
usernames may contain them; Mosquitto's own ACL parser decides what to
do with such a line. Treat unusual usernames as a broker-configuration
concern rather than an ACL-syntax guarantee.

## Mosquitto ACL mapping

MCM renders the rules of one ACL file in a fixed order:

1. The **anonymous** section (`topic` lines) comes first.
2. The **pattern** section (`pattern` lines) follows.
3. The **user** sections come last, grouped by principal in
   lexicographic order.

Given these three rules:

```text
user operator / topic read factory/+/temperature
anonymous / topic read public/status
pattern / topic deny clients/%u/state
```

Mosquitto ACL output:

```text
topic read public/status

pattern deny clients/%u/state

user operator
topic read factory/+/temperature
```

## Deploy behavior

- The managed deploy renders every rule kind: anonymous, pattern, user
  and `deny`, plus the service-generated grants for the MCM broker
  account.
- Orphan detection and the username-rename cascade only apply to
  user-scoped rules. An anonymous or pattern record is not an MQTT
  username, so it never becomes an orphan and is never rewritten by a
  rename.

### Activation probe

After the files are written and the broker is signalled, MCM runs a
bounded activation probe against the live broker. The probe publishes and
subscribes as one identity on one concrete topic. The identity and the
topic are chosen in this order:

1. A **user-scoped `readwrite` grant**. The probe identity is the
   granted user.
2. A **`pattern` `readwrite` grant**. The probe identity is substituted
   into a whole-level `%u` placeholder, so the broker expands the same
   topic the rule describes.
3. The **managed service account** and the grant MCM always emits for
   it (`readwrite mcm/healthcheck`).

The third option is an operational fallback. It is used for **any** policy
without a usable user-scoped probe, not only for a user with a `readwrite`
grant: a policy whose only user-scoped grants are narrower than
`readwrite`, a pattern-only policy and a deny-only policy all fall back to
it. It proves that the broker serves the new credentials and the service
grant; it does **not** prove the client policy semantics.

Rules for the probe topic:

- The probe publishes to a concrete topic, never to a filter. A wildcard
  level is replaced by a fixed probe segment.
- A `%c` placeholder is skipped: the verifier does not control the MQTT
  client id, so the placeholder cannot be expanded.
- A grant is only usable when its identity has a known cleartext
  password. MCM never invents credentials.
- An identity whose cleartext password is unknown is **skipped**: it does
  not discard the valid candidates that come after it. MCM keeps looking
  for another identity it can authenticate as.
- An identity that owns only narrower grants (no `readwrite` of its own
  and none through a `pattern` grant) is skipped for a different
  reason: a probe publishes and subscribes, so it needs a `readwrite`
  grant. MCM does not report a lost password for such an identity,
  because the lost password is not why it was skipped.

The deployment status names the probe, for example
`activation probe: pattern grant`.

If no probe is available at all (no usable grant and no configured
service account), the verification stage fails, the deployment is rolled
back and the deployment record names the missing probe. The message keeps
the `no activation probe available` prefix and names the cause and the
remedy (see below).

### Activation probe after a restart of MCM

The cleartext password of an MQTT user only lives in the process memory of
MCM, so a restart of MCM loses it. A deploy after a restart therefore
cannot verify the activation as the affected user: the verifier cannot
authenticate as that user.

MCM remembers the **first** identity it skips for that reason, in both
probe phases: an identity that owns a `readwrite` grant — a user-scoped
one or a `pattern` one — whose cleartext password MCM does not know.
Whenever such an identity was recorded, the deployment message names it,
the cause and the remedy, **whatever probe was used**:

- with the probe of another identity:

```text
activation probe: user grant; MCM does not know the cleartext password of user "alice" because it only lives in the process memory and is lost on restart; reset that user's password and apply again immediately
```

- with the **managed service account** as the labelled operational
  fallback. The last clause states that the client policy semantics of
  the named user were **not** proven by that probe:

```text
activation probe: managed service healthcheck grant (operational fallback); MCM does not know the cleartext password of user "alice" because it only lives in the process memory and is lost on restart; reset that user's password and apply again immediately; this probe did not prove the client policy semantics of user "alice"
```

When no probe can be built at all, the message keeps the
`no activation probe available` prefix and adds the same cause and the
same remedy:

```text
no activation probe available (need a user readwrite grant, a pattern readwrite grant or the configured managed service account); MCM does not know the cleartext password of user "alice" because it only lives in the process memory and is lost on restart; reset that user's password and apply again immediately
```

The remedy is the same in both cases: reset the password of the named user
and apply again immediately.

An identity that owns **no** `readwrite` grant — neither of its own nor
through a `pattern` grant — is never named as a lost password. Such an
identity is skipped because a probe publishes and subscribes, so it
needs a `readwrite` grant: the lost password is not the reason it was
skipped. MCM remembers two different facts, because they answer two
different questions:

- the identity that owns a `readwrite` grant — a user-scoped one or a
  `pattern` one — and whose cleartext password is unknown. The deployment
  message names it, the cause and the remedy.
- the identity that owns a **user-scoped** grant, whatever the permission
  of that grant, and whose cleartext password is unknown. The
  broker-configuration surface refuses on it (see below).

### The broker-configuration surface

The broker-configuration surface (`/api/v1/broker/config/apply`) has its
own activation-state contract, and that contract does not change here.

The surface refuses the apply in its **preflight**: the apply is rejected
with the reason below, the broker configuration file is not written and
no `pending_activation` deployment status is produced. It refuses in two
situations, and both are the ones the surface had before the
activation-probe feature:

- MCM cannot authenticate as an identity that owns a user-scoped grant,
  because the cleartext password of that identity only lived in the
  process memory of MCM and a restart of MCM lost it. The reason names
  the identity, the cause and the remedy:

```text
MQTT verification unavailable: no managed test identity with a known password and an ACL grant; MCM does not know the cleartext password of user "alice" because it only lives in the process memory and is lost on restart; reset that user's password and apply again immediately
```

The refusal keeps the `MQTT verification unavailable` wording, so a CI
script that greps for it still recognizes the refusal.

- No activation probe can be built at all: no usable grant, no
  configured service account, or an unreadable managed file. The reason
  is the plain wording, without an identity:
  `MQTT verification unavailable: no managed test identity with a known password and an ACL grant`

When no identity with a grant is affected **and** the operational
fallback is available, the surface behaves exactly as it did before the
feature: it uses the fallback and accepts the apply. A pattern-only
policy is such a case, because a pattern grant is not a user-scoped
grant: a lost cleartext password never refused that policy.

The deploy surface and the broker-configuration surface therefore differ
on purpose. The deploy surface skips the affected identity, names the
cause and the remedy in the deployment message and keeps the change. The
broker-configuration surface refuses the change, because the managed
service account is not a test identity for it: the operational fallback
proves that the broker serves the rendered credentials and the generated
service grant, never the policy of a managed user.

### What the activation probe does not prove

- The negative stage of the verifier authenticates an **unknown user**
  and expects the broker to reject it. It does not assert that a topic
  is denied.
- A broker that accepts every subscription therefore still passes.
- Deny rules, pattern rules and the anonymous section are not evaluated
  against a running broker by MCM.

## Security event visibility

MCM records sanitized security events for ACL API changes and ACL API
failures. These events include the timestamp, event category/reason,
source IP when available, HTTP method, and path. They do not include
passwords, JWTs, request bodies, or other secrets.

Recent events are available to authenticated admins through
`GET /api/v1/security/events?limit=100`, which returns newest events
first.

Mosquitto-side authentication and ACL denials are not fully visible in
this first slice. The embedded status/event stream currently observes
MCM broker connectivity, topic traffic, and MCM-ingested broker log
events; it does not parse Mosquitto log files nor subscribe to a broker
`$SYS` topic that reliably exposes per-client auth/ACL denials. A future
integration should prefer a configured, least-privilege Mosquitto log
source or plugin hook and continue to redact client secrets and
payloads.

## Limits

The unit tests in this repository cover the stored model, the rendered
file and the HTTP contract. The runtime behaviour of a real broker is
covered by two integration tests instead:

- `internal/acl` (`go test -tags integration`) starts a Mosquitto broker and
  proves the effective permission table of the broker — in particular the
  interaction between `pattern` lines, `deny` lines and the anonymous
  section. `scripts/tests/test-e2e-acl-semantics.sh` runs it.
- `scripts/tests/test-e2e-acl-scoped-listener.sh` starts the whole stack
  and proves that the scope of a listener reaches the broker: the rules of
  a listener apply to that listener only, and the broker-wide rules apply
  everywhere else.

Two things stay outside what MCM can prove on its own:

- MCM does not discover the running broker version, so a broker older
  than 2.0 is not rejected at creation time (see [Permissions](#permissions)).
- A verdict of a rule is read from the delivery of a message. MQTT 3.1.1
  has no negative acknowledgement for a publish: the broker drops a
  message it refuses and the publishing client sees a successful publish.
  A subscriber is the only client that can tell a granted rule from a
  refused one, which is why both the integration test and the end-to-end
  test assert on delivery.
