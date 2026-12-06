# Contributing

## Requirements

- Go 1.26 or newer (the minimum in `go.mod`; CI also tests the latest release)
- Docker, only for the Redis used by the integration tests

## Everyday commands

| Command | What it does |
|---|---|
| `make test` | Unit, workflow and replay tests with the race detector |
| `make cover` | The same tests with coverage; fails below 85% for the library packages (CI runs this) |
| `make api-check` | Compares the exported API with the last release (gorelease); needs a clean tree, so commit first |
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
Go with at least 85% coverage of the library packages, the API compatibility
check, integration tests and govulncheck. Add an entry under `## [Unreleased]`
in [CHANGELOG.md](CHANGELOG.md) for any user-visible change, and list
breaking changes under **Breaking**.

Exported identifiers get a doc comment; the main entry points also get an
`Example` in the root package's `example*_test.go`. An example with an
`// Output:` comment runs as a test, so prefer one where the code can run
without a server.

## Versioning

The module follows [Semantic Versioning](https://semver.org/). Before v1.0.0,
a minor release (`v0.x.0`) may break the API; patch releases (`v0.x.y`) never
do. From v1.0.0, breaking changes require a new major version and module path
(`/v2`).

The API compatibility check (`make api-check`, run by CI) compares the exported
API with the last release tag using
[gorelease](https://pkg.go.dev/golang.org/x/exp/cmd/gorelease). An incompatible
change (removed or changed identifier, changed signature) fails the check
unless the `[Unreleased]` section of the changelog has a `### Breaking`
heading. Packages under `examples/` are not part of the API and are ignored.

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

3. The release workflow checks the tag is semver, checks the API against the
   previous release (a version with incompatible changes must bump the minor
   version before v1.0.0, the major version after), runs the tests, publishes a
   GitHub release with that version's changelog section, and warms
   proxy.golang.org so `go get github.com/aupv9/temporal-common@vX.Y.Z` works
   immediately. A tag without a matching changelog section fails the release.
