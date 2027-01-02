# Contributing to MCM

Thanks for your interest in MCM. The project is public and feedback is welcome, but it is currently maintainer-led. The maintainer decides what fits the roadmap and when changes are merged.

## Governance

- Project direction, roadmap prioritization, and final merge decisions belong to @fgjcarlos.
- Issues and pull requests that do not align with the roadmap may be closed, even if the idea is valid in general.
- Please keep discussions practical, respectful, and focused on MCM's goal: a graphical configuration manager for one Eclipse Mosquitto instance; see [product scope](docs/product-scope.md).

## Before opening an issue

Use issues for actionable work:

- Bug reports with reproduction steps.
- Focused feature proposals.
- Documentation improvements.
- Small implementation tasks from the roadmap.

Please do not use issues for broad support requests, vague ideas, or unrelated MQTT/Mosquitto troubleshooting. Low-context issues may be closed.

## Before opening a pull request

For non-trivial changes, open an issue first and wait for maintainer feedback before investing time.

Pull requests should:

- Target the `main` branch.
- Be small and focused on one topic.
- Reference an issue whenever possible.
- Include tests when behavior changes.
- Update documentation when user-facing behavior changes.
- Avoid unrelated formatting or refactoring.
- Avoid committing secrets, real credentials, private broker URLs, or local machine paths.

## Development workflow

1. Fork the repository.
2. Create a branch from `main`.
3. Make a focused change.
4. Run the relevant checks locally.
5. Open a pull request using the PR template.

For the current Go backend, run:

```bash
task test
```

`task test` runs the backend and frontend suites; `task build` builds the application image. Build the frontend explicitly before standalone Go builds to supply embedded assets. If you use `go test`, `go build`, or `go run` directly, run `npm --prefix frontend run build` first.

### End-to-end scripts

`scripts/e2e-*.sh` and `scripts/quickstart-smoke.sh` need Docker and the `mcm:dev` image. Each one runs in its own Compose project (`mcm-e2e-<name>`, API on `127.0.0.1:18080`) and can be run beside the development stack, one at a time. The steps they share (the `.env` guard, waiting for MCM, login, authenticated requests and teardown) live in `scripts/lib-e2e.sh`, so fix them there.

`e2e-broker-settings.sh`, `e2e-broker-tls.sh` and `e2e-listeners.sh` drive a stack that is already up. Start it with the same name (`source scripts/lib-e2e-stack.sh; use_e2e_stack broker-settings; docker compose up -d`) and pass `MCM_AUTH_TOKEN`; the matching job in `.github/workflows/ci.yml` shows each full setup.

### Nightly fuzzing

The `.github/workflows/fuzz.yml` workflow runs nightly at 02:00 UTC (and on manual dispatch) against the ACL and JSON Schema validators in `internal/acl/` and `internal/schema/`. Locally you can reproduce a single target with `go test -run '^$' -fuzz='^FuzzValidateTopicFilter$' -fuzztime=10s ./internal/acl/` (the `-fuzz` flag rejects multiple packages and multiple targets in one process, so fuzz each target in its own invocation). The targets are crash-detection only — they do not assert correctness on every generated input. Seed corpora live in `internal/<pkg>/testdata/fuzz/<FuzzName>/`; Go fuzzing is incompatible with `-race`, so the harness files use a `//go:build !race` guard and the workflow deliberately omits the race flag.

### Windows notes

On Windows, `go test -race` requires GCC. If you are using TDM-GCC, the test may fail to link. Use MinGW-w64 (via msys2) for `-race` support on Windows.

## Review and merge policy

- All changes to `main` go through pull requests.
- Code owner review is required before merging.
- Stale approvals are dismissed after new commits.
- Conversations must be resolved before merge.
- The maintainer may request changes, re-scope a PR, or close it if it does not fit the roadmap.

## Releasing

1. Run the `release` workflow by hand on the branch you want to rehearse. It
   builds both platforms and the SBOM, and publishes nothing.
2. When CI has passed on the commit of `main` to release, tag it:
   `git tag v0.1.0 && git push origin v0.1.0`. The workflow refuses a tag that
   is not `vMAJOR.MINOR.PATCH[-PRERELEASE]`, is not on `main` or has no
   successful CI run. A prerelease (`v0.1.0-rc.1`) does not move `latest`.
3. The first time only: GitHub creates the `mcm` container package as private.
   Make it public in the package settings, or nobody else can pull it.
4. Before you tag, put the new version in the install command and the image tags
   of `docs/production.md`: the release links to the guide of its own tag.

## Security

Do not report security issues in public issues. See `SECURITY.md`.
