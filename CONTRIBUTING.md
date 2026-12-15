# Contributing to Caesium

Thanks for your interest in contributing. This guide covers everything you need to get the project running locally, understand the codebase, and get a pull request merged.

## Table of Contents

- [Prerequisites](#prerequisites)
- [Nix development](#nix-development)
- [Project Structure](#project-structure)
- [Getting Started](#getting-started)
- [Development Workflow](#development-workflow)
- [Code Conventions](#code-conventions)
- [Testing](#testing)
- [Submitting a Pull Request](#submitting-a-pull-request)
- [Adding a Feature](#adding-a-feature)

---

## Prerequisites

Use [the development shell](#nix-development) to get the build tools below.
Install a container engine separately for image builds and integration tests.

| Tool | Purpose | Install |
|---|---|---|
| Go ≥ 1.27 | Backend development | [go.dev](https://go.dev/dl/) |
| Node.js ≥ 20 | UI development | [nodejs.org](https://nodejs.org/) |
| Docker | Building images, running integration tests | [docs.docker.com](https://docs.docker.com/get-docker/) |
| just | Task runner for all build/test commands | `brew install just` or [casey/just](https://github.com/casey/just) |
| golangci-lint | Go linting | [golangci-lint.run](https://golangci-lint.run/usage/install/) |

---

## Nix development

With Nix and the `nix-command` and `flakes` features enabled, run these from a
checkout. No container daemon is needed to build the native packages.

```bash
nix develop                    # patched Go, Node/npm, just, lint and CI tools
nix build                      # result/bin/caesium with the built console
nix run . -- job lint --path docs/examples/minimal.job.yaml
nix build .#ui .#reagents      # console assets and all four role executables
nix flake check -L             # packages, CLI smoke, UI lint/tests and SQL race test
nix flake check --all-systems --no-build  # evaluate the whole release matrix
nix fmt flake.nix nix/*.nix
```

On Linux, `nix flake check` also boots a fresh NixOS VM and applies a job
to the service. Run just that test with `nix build -L .#checks.aarch64-linux.nixos-service`
on ARM64 or `nix build -L .#checks.x86_64-linux.nixos-service` on x86-64.

Use `nix build .#ui --no-link --print-out-paths` to locate the built assets.
For Go tests in the shell, populate a fresh `ui/dist` with a copy of that
directory first. For UI iteration, run `npm ci` and `npm run dev` in `ui/`.
The [containerized test commands](#testing) still exercise the Linux builders
and the real engines. Keep running them before submitting changes.

Keep the input named `nixpkgs` on 26.05 while supporting Intel macOS.
`nix develop` uses that input to find Bash on every platform. Intel macOS
also uses it for packages. Other platforms build from the `unstable` input.
The flake uses the repository's Go and dqlite fixes. Update the toolchain
and library sources alongside the test builder when changing those patches.
After updating a Go module, replace only its corresponding `vendorHash`
with `lib.fakeHash` (or `pkgs.lib.fakeHash` in the flake), build the target,
review the dependency changes and record the reported hash. For UI lockfile
changes, refresh `npmDepsHash` the same way in `nix/ui.nix`. Rebuild and check
the affected packages. New sources must be tracked by Git to enter the flake.

## Project Structure

```
caesium/
├── cmd/                  # CLI entrypoints (start, job, run, backfill, dev, test)
├── internal/             # Private application packages
│   ├── executor/         # Trigger polling and job queuing
│   ├── worker/           # Task claimer and concurrent worker pool
│   ├── jobdef/           # Manifest parsing, linting, DAG construction
│   ├── atom/             # Container runtime adapters (Docker/Podman/Kubernetes)
│   ├── trigger/          # Trigger interfaces (cron, HTTP)
│   ├── callback/         # Webhook notification execution
│   ├── lineage/          # OpenLineage event emission
│   ├── models/           # GORM ORM models
│   └── event/            # Internal event bus
├── pkg/                  # Public, reusable packages
│   ├── jobdef/           # Exported job definition schema
│   ├── db/               # Database connection pooling
│   ├── dqlite/           # dqlite consensus wrapper
│   └── log/              # Structured logging (Zap)
├── api/                  # HTTP server, REST controllers
├── ui/                   # React + TypeScript + Vite frontend
├── build/                # Dockerfiles for builder and runtime images
├── helm/                 # Kubernetes Helm chart
├── test/                 # Integration tests (build tag: integration)
├── reagents/             # Images for infrastructure deployment (git-source, tf-*)
└── docs/                 # Guides, design records, execution plans (index: docs/README.md)
```

Key files:

- `caesium.go` — binary entry point
- `justfile` — all build, test, and dev commands
- `.golangci.yml` — Go linter configuration
- `.github/workflows/ci.yml` — CI/CD pipeline (GitHub Actions; see `docs/ci.md`)
- `AGENTS.md` — the repository conventions in one page, read by humans and coding agents alike; `CLAUDE.md` links to it

---

## Getting Started

### 1. Fork and clone

```bash
git clone https://github.com/<your-fork>/caesium.git
cd caesium
git remote add upstream https://github.com/caesium-cloud/caesium.git
```

### 2. Install UI dependencies

```bash
cd ui && npm install && cd ..
```

### 3. Build the project

```bash
# Build the Docker image for the host platform
just build
```

### 4. Run the server

```bash
just run
```

The server starts on `http://localhost:8080`. The web UI is at the root path.

### 5. Seed example jobs

```bash
just hydrate
```

---

## Development Workflow

Branch from `master`:

```bash
git fetch upstream
git checkout -b feat/my-feature upstream/master
```

`master` is the primary branch, with `release-X.Y` maintenance branches for patch releases when needed. Every PR squash-merges through the merge queue once `ci-ok` and `pr-conventions` are green and a code owner has approved. PR titles must follow [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/) (`feat:`, `fix:`, `docs:`, etc.) because `release-please` derives releases and [CHANGELOG.md](CHANGELOG.md) from them (see [RELEASING.md](RELEASING.md)).

### Useful commands

| Command | Description |
|---|---|
| `just run` | Start the server (Docker, port 8080) |
| `just rm` | Stop and remove the server container |
| `just unit-test` | Run Go unit tests (race detector + coverage) |
| `just ui-test` | Run React unit tests (Vitest) |
| `just ui-e2e` | Run Playwright against the embedded UI and a real Caesium server |
| `just lint` | Run `go fmt`, `go vet`, and `golangci-lint` |
| `just ui-lint` | Run ESLint on the React codebase |
| `just integration-test` | Run integration tests (requires Docker-in-Docker) |
| `just helm-lint` | Validate the Helm chart |
| `just helm-template` | Render Helm manifests for inspection |

---

## Code Conventions

### Go

- Format all code with `gofmt` (enforced by `just lint`).
- Package names are short, lowercase, single words — no underscores or camelCase.
- Unit tests live alongside the code they test in `_test.go` files.
- Integration tests live under `test/` and use the build tag `//go:build integration`.
- Use the structured logger from `pkg/log` — avoid `fmt.Println` or the standard `log` package.
- Configuration is read from environment variables via `pkg/env`. Do not hard-code values.
- Do not commit secrets. Use environment variables or reference a secrets manager.

### TypeScript / React

- All UI code lives under `ui/src/`.
- Components use Radix UI primitives and Tailwind CSS for styling.
- State management uses TanStack Query for server state and React state for local UI state.
- Routing uses TanStack Router.
- Run `just ui-lint` before committing — ESLint errors will fail CI.

### Git

- Use the imperative mood for commit subjects: `Add cron trigger validation`, not `Added...`
- Keep the subject under 72 characters.
- Reference related issues in the PR description, not necessarily in every commit.
- Squash fixup commits before requesting review.

---

## Testing

### Unit tests

```bash
just unit-test      # Go (with race detector)
just ui-test        # React (Vitest)
just ui-e2e         # Playwright against the embedded UI
```

Aim for unit tests on any new logic in `internal/` or `pkg/`. Tests should not require external processes; mock or stub at the boundary.

### Integration tests

```bash
just integration-test
```

Integration tests start a real server and require Docker to be running. They use the `-tags=integration` build tag and live under `test/`. Add integration tests for anything that touches the database, container runtimes, or the HTTP API.

### Linting

```bash
just lint       # Go
just ui-lint    # React/TypeScript
just helm-lint  # Helm chart
```

All lint checks must pass before a PR can merge. The CI pipeline runs them automatically.

---

## Submitting a Pull Request

1. **Open an issue first** for non-trivial changes. Describe the problem and your proposed approach. This avoids wasted effort if the direction needs adjustment.

2. **Branch from `master`** (see [Development Workflow](#development-workflow)).

3. **Write tests** for your changes. PRs without tests for new behavior will be asked to add them.

4. **Run the full check suite locally** before pushing:

   ```bash
   just lint && just ui-lint && just unit-test && just ui-test
   ```

5. **Open a PR against `master`.** Include:
   - A clear description of what the change does and why
   - A link to the related issue (if applicable)
   - Evidence of testing (test output, screenshots for UI changes)

6. **Respond to review feedback** promptly. Maintainers will typically respond within a few days.

---

## Adding a Feature

Here is a walkthrough for common contribution types.

### Adding a new trigger type

1. Define the trigger interface in `internal/trigger/`.
2. Implement the new type (e.g., `internal/trigger/webhook/`).
3. Register the trigger in the executor (`internal/executor/executor.go`).
4. Add the trigger type to the job definition schema (`pkg/jobdef/`).
5. Regenerate the schema reference: edit `internal/jobdef/report/report.go` and run `caesium job schema --doc > docs/job-schema-reference.md` (a test fails if the file is stale).
6. Add unit tests alongside the implementation and an integration test under `test/`.

### Adding a new container runtime (atom)

1. Implement the atom interface in `internal/atom/<runtime>/`.
2. Register the runtime in the worker's runtime executor (`internal/worker/runtime_executor.go`).
3. Add any new configuration fields to `pkg/env/`.
4. Document the new runtime in `docs/job-definitions.md`.
5. Add integration tests that exercise the runtime end-to-end.

### Adding a REST API endpoint

1. Add the handler in `api/rest/controller/<resource>/`.
2. Bind the route in `api/rest/bind/bind.go`.
3. Add integration tests in `test/`.

### Adding a UI page or component

1. Add the component under `ui/src/`.
2. Register any new routes in `ui/src/router.tsx`.
3. Use TanStack Query for data fetching and Radix UI primitives for accessible components.
4. Run `just ui-lint` and `just ui-test` before pushing.

---

## Documentation

`docs/README.md` indexes everything. Guides at the top of `docs/` describe current behavior; `docs/design/` holds one design record per feature; `docs/exec-plans/` holds the execution plans; `docs/archive/` holds shipped or superseded records. A guardrail test fails when a new doc is not indexed, so add new guides to `docs/README.md` in the same PR. `docs/job-schema-reference.md` is generated and must not be edited by hand. The full rules are in `AGENTS.md`.

---

## Questions

If something in this guide is unclear or you run into a problem not covered here, open a [GitHub Discussion](https://github.com/caesium-cloud/caesium/discussions) or file an issue. We are happy to help.
