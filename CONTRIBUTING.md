# Contributing

## Requirements

- Go 1.26 or newer (the minimum in `go.mod`; CI also tests the latest release)
- Docker, only for the Redis used by the integration tests

## Everyday commands

| Command | What it does |
|---|---|
| `make test` | Unit, workflow and replay tests with the race detector |
| `make lint` | golangci-lint, same version and config (`.golangci.yml`) as CI |
| `make fmt` | Format code and group imports |
| `make redis-up` then `make test-integration` | Tests against a real Temporal dev server and Redis |
| `make vuln` | govulncheck on reachable code |
| `make record-histories` | Re-record replay fixtures after an intentional, versioned workflow change |

The Temporal dev server used by integration and recording tests is the Temporal
CLI, downloaded on first use by `testsuite.StartDevServer`; nothing needs to be
installed.

## Tests

Every change follows the testing requirements in [CLAUDE.md](CLAUDE.md):

- **Unit / workflow / failure-scenario tests** run in `make test`, using the SDK
  test environment, miniredis and mocks. They are fast and need no services.
- **Replay tests** replay recorded histories from
  `examples/*/testdata/histories` against the current workflow code. If one
  fails, the change is not safe for running executions: guard it with
  `workflow.GetVersion` (see `references/versioning.md`).
- **Integration tests** (`integration/`, build tag `integration`) cover what
  the test environment cannot: Update validators, schedules, real history
  length, encrypted payloads in stored history, worker shutdown, metrics and
  the Redis store. Redis tests are skipped without `REDIS_ADDR`; CI sets
  `INTEGRATION_REQUIRE_REDIS=1` so they cannot be skipped there.

## Pull requests

CI must pass: lint (including `go mod tidy`), tests on Go 1.26 and the latest
Go, integration tests and govulncheck. Add an entry under `## [Unreleased]` in
[CHANGELOG.md](CHANGELOG.md) for any user-visible change, and list breaking
changes under **Breaking**.

## Versioning

The module follows [Semantic Versioning](https://semver.org/). Before v1.0.0,
a minor release (`v0.x.0`) may break the API; patch releases (`v0.x.y`) never
do. From v1.0.0, breaking changes require a new major version and module path
(`/v2`).

Changing a workflow's behaviour for running executions is a breaking change
for users even when the Go API is unchanged; it must be versioned with
`GetVersion` and called out in the changelog.

## Releasing

1. In `CHANGELOG.md`, rename `## [Unreleased]` to `## [X.Y.Z] - YYYY-MM-DD`
   and add a new empty `## [Unreleased]` section above it. Commit to `main`.
2. Tag and push:

   ```sh
   git tag -a vX.Y.Z -m "vX.Y.Z"
   git push origin vX.Y.Z
   ```

3. The release workflow checks the tag is semver, runs the tests, publishes a
   GitHub release with that version's changelog section, and warms
   proxy.golang.org so `go get github.com/aupv9/temporal-common@vX.Y.Z` works
   immediately. A tag without a matching changelog section fails the release.
