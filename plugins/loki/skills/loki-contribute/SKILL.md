---
name: loki-contribute
description: Contribute to the Grafana Loki Go codebase. Use when building Loki binaries, running unit or integration tests, linting, managing Go modules, updating docs, or preparing a conventional-commit pull request against grafana/loki.
---

# Contribute to Grafana Loki

Follow the repository's own guides: [CONTRIBUTING.md](../../../../CONTRIBUTING.md),
[AGENTS.md](../../../../AGENTS.md), [CODING_STANDARDS.md](../../../../CODING_STANDARDS.md),
and the PR template under `.github/pull_request_template.md`.

## Prerequisites

- Use at least the Go version in [go.mod](../../../../go.mod). Warn if the local
  Go toolchain is older.
- Docker or Podman for integration tests, docs preview, and some `make` image targets.
- GNU make.

## Build

Preferred builds use `make` from the repository root:

| Command | Output |
| --- | --- |
| `make loki` | `./cmd/loki/loki` |
| `make logcli` | `./cmd/logcli/logcli` |
| `make loki-canary` | `./cmd/loki-canary/loki-canary` |
| `make all` | all of the above |

Single-binary local run (from the README):

```bash
make loki
./cmd/loki/loki -config.file=./cmd/loki/loki-local-config.yaml
```

Or with plain Go:

```bash
go build ./cmd/loki
./loki -config.file=./cmd/loki/loki-local-config.yaml
```

## Test and lint

Fast feedback while editing:

```bash
go test -v ./pkg/...
go test -v ./pkg/<pkg>/...
go test -v -test.run TestName ./pkg/<pkg>/...
```

Full verification (only when requested or before a PR):

```bash
make test
make test-integration   # needs Docker; often ~15 minutes
make lint               # golangci-lint via the project Makefile
```

Integration tests live under `./integration/` and use the `integration` build tag.

## Code style

- Format with `gofmt` / `goimports`.
- Import order: standard library, then external packages, then
  `github.com/grafana/loki/v3/...`, with blank lines between groups.
- Always check errors: `if err != nil { return ... }`.
- Prefer `github.com/stretchr/testify/require` over `assert`.
- Use table-driven tests when appropriate.
- Structured logging with `github.com/go-kit/log` (not the deprecated
  `github.com/go-kit/kit/log` package).
- Document exported functions, types, and variables.

See [references/make-and-checks.md](references/make-and-checks.md) for a compact
command cheat sheet.

## Dependencies

When changing modules, keep `go.mod`, `go.sum`, and `vendor/` in the same commit:

```bash
go get example.com/some/module/pkg@vX.Y.Z
go mod tidy
go mod vendor
```

## Pull requests

- Conventional Commits: `<type>(<scope>): Description` with an imperative,
  sentence-case description. Types such as `chore`, `docs`, `test`, `style`,
  `ci`, `build`, and `refactor` are omitted from the changelog; `feat` / `fix`
  / `perf` appear there. Breaking changes use `!` or a `BREAKING CHANGE:` footer.
- Focus the commit and PR body on *why*, not only what changed.
- Sync the branch with `main` before review.
- Update `docs/sources/setup/upgrade/_index.md` when operators must take action
  (breaking changes, defaults, metrics/labels, config, HTTP/gRPC APIs).
- If deprecating or deleting config, update
  `tools/deprecated-config-checker/deprecated-config.yaml` or
  `deleted-config.yaml`.
- Docs live in `docs/sources/` (CommonMark + Hugo). Preview with `make docs`
  from the `docs/` directory.
- Follow the Grafana [Writers' Toolkit](https://grafana.com/docs/writers-toolkit/)
  for documentation tone and structure.

Do not invent Make targets, flags, or package paths. Prefer reading the
Makefile, existing packages under `pkg/`, and the docs tree when unsure.
