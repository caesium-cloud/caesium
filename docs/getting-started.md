# Getting Started

This is the fastest path from "nothing installed" to "a job ran on a real
Caesium server and I can explain why." Every command below is copy-pasteable.
If you have already done a step from the README quick start, skip ahead.

## 0. Install the CLI

**Nix** — with flakes enabled, run the CLI directly or install it in your profile.
The first build compiles the patched Go toolchain and the web console.
On Intel macOS use [Nix 2.35.6](https://releases.nixos.org/nix/nix-2.35.6/install).
Nix 2.36 and later no longer ship an Intel macOS installer.

```bash
nix run github:caesium-cloud/caesium -- --help
nix profile add github:caesium-cloud/caesium
```

Linux (x86-64 or ARM64) includes the embedded dqlite server. The native macOS
packages (Intel and Apple Silicon) support client and local development commands.
See [building from a checkout](../CONTRIBUTING.md#nix-development) for the
development shell and [running on NixOS](#running-on-nixos) for the service.

**Linux** — download the static binary from the [`v1.0.0` release](https://github.com/caesium-cloud/caesium/releases/tag/v1.0.0) (no shared-library dependencies, so it runs on a bare host):

```bash
curl -LO https://github.com/caesium-cloud/caesium/releases/download/v1.0.0/caesium-linux-amd64   # or caesium-linux-arm64
curl -LO https://github.com/caesium-cloud/caesium/releases/download/v1.0.0/SHA256SUMS
sha256sum --ignore-missing -c SHA256SUMS
chmod +x caesium-linux-amd64
sudo mv caesium-linux-amd64 /usr/local/bin/caesium
```

**macOS** — download the native binary (`caesium-darwin-arm64` for Apple Silicon or `caesium-darwin-amd64` for Intel) from the latest GitHub release.
To build from source with `just build-darwin-cli`, install Nix first (2.35.6
on Intel). The build script enables flakes for that invocation.

```bash
curl -LO https://github.com/caesium-cloud/caesium/releases/latest/download/caesium-darwin-arm64   # or caesium-darwin-amd64
curl -LO https://github.com/caesium-cloud/caesium/releases/latest/download/SHA256SUMS
shasum -a 256 --ignore-missing -c SHA256SUMS
chmod +x caesium-darwin-arm64
sudo mv caesium-darwin-arm64 /usr/local/bin/caesium
```

The native macOS binary runs all client and local-dev commands (`job`, `dev`, `test`, `reproduce`, `why`, `blame`, `receipt`, `login`, etc.) directly on macOS and links only Apple system libraries. Embedded-dqlite `caesium start` is Linux-only; run the server via Docker in step 1 below.

**Container-wrapped fallback (anywhere Docker is available, or releases before native darwin binaries)** — clone the repo and run `just cli`:

```bash
git clone https://github.com/caesium-cloud/caesium.git
cd caesium
just tag=v1.0.0 cli   # installs the native release binary when present, otherwise writes a Docker wrapper to ./.tmp/caesium-cli/caesium
./.tmp/caesium-cli/caesium job lint --path jobs/
```

The Docker engine uses the Moby client and negotiates the API version with the daemon. Use a daemon that supports API 1.40 or later. Named-volume `subPath` mounts require [API 1.45 or later](infrastructure-deployment.md#one-logical-volume-per-physical-store).

When using the Docker wrapper on macOS, address a server running on the Mac as `http://host.docker.internal:8080` rather than `localhost`. (With the native macOS binary, `http://localhost:8080` works directly.)

`caesium dev --once` (step 3) needs the host Docker/Podman socket. The wrapper resolves it at invocation time: `DOCKER_HOST` when it is a `unix://` path, then `CAESIUM_SOCK`, then Docker Desktop's `$HOME/.docker/run/docker.sock` if present, then `/var/run/docker.sock` (or the Podman socket when `CAESIUM_PODMAN=true`). Override with:

```bash
export DOCKER_HOST=unix://$HOME/.docker/run/docker.sock
# or
export CAESIUM_SOCK=$HOME/.docker/run/docker.sock
```

If the socket is missing, `dev` exits with an error rather than starting a CLI container that cannot talk to Docker. `job lint` and `--help` still run without the socket.

Kubernetes jobs also need cluster credentials. If `KUBECONFIG` is set, that file is used; otherwise `CAESIUM_KUBERNETES_CONFIG/.kube/config` or `$HOME/.kube/config`. The wrapper flattens file-referenced certs/keys into the mounted copy and sets `CAESIUM_KUBERNETES_CONFIG=/caesium-kube` so `caesium dev` Kubernetes steps load it. This shares the selected host credentials with the CLI container.

**Host `kubectl` is required when a kubeconfig is selected**; the wrapper uses its offline `config view --raw --flatten` parser, including normal YAML comments and quoting. Without a kubeconfig, host `kubectl` is not needed.

Each invocation mounts its own mode-600 file in a mode-700 temporary directory. The wrapper forwards termination signals and removes that directory after the container exits, including failed commands.

Host socket ownership does not describe the Docker Desktop VM: the wrapper probes the mounted socket from inside the CLI container and falls back to root when your uid cannot write it. On a root-owned Linux `docker.sock` it may run as root or add the socket's group; files written into `$PWD` may then be root-owned.

The `caesiumcloud/caesium:v1.0.0` image used above is also pullable by
digest, if you want to pin exactly what you run: the
[release notes](https://github.com/caesium-cloud/caesium/releases/tag/v1.0.0)
list the per-architecture digests.

> The rest of this walkthrough calls the binary `caesium`; substitute
> `./.tmp/caesium-cli/caesium` if you're on the Docker-wrapped path.

## 1. Run the server

### Running on NixOS

Add `inputs.caesium.url = "github:caesium-cloud/caesium";` to your system
flake. With `caesium` in scope, add the following to your host's modules.

```nix
{
  imports = [ caesium.nixosModules.default ];
  services.caesium = {
    enable = true;
    environment.CAESIUM_PORT = "8080";
    # Optional, provision separately for credentials and other secrets.
    # environmentFile = "/run/secrets/caesium.env";
  };
}
```

The service runs as `caesium`. Systemd creates `/var/lib/caesium` and its
`dqlite` subdirectory before the first start. If you override
`CAESIUM_DATABASE_PATH`, provision that directory with write access for the
service user. The module leaves the
firewall and engine permissions unchanged. Configure [authentication](identity-and-access.md)
before exposing the API. For a local Docker daemon, granting
`users.users.caesium.extraGroups = [ "docker" ];` gives the scheduler
root-equivalent access to the host. For Kubernetes, provide a readable
kubeconfig instead. Keep secrets out of the Nix store and use the runtime
environment file for sensitive values. Inspect startup with
`journalctl -u caesium`.

### Running with Docker

Run the released image directly. It needs the host's container socket
mounted so it can launch task containers, and a named volume so the
embedded dqlite database survives a restart (see `build/Dockerfile`'s
`release` stage for the image's `ENTRYPOINT` and `pkg/env/env.go` for the
env vars below):

```bash
docker run -d --name caesium-server \
  -p 8080:8080 \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -e DOCKER_HOST=unix:///var/run/docker.sock \
  -e CAESIUM_AUTH_MODE=none \
  -v caesium-data:/var/lib/caesium \
  --user 0:0 \
  caesiumcloud/caesium:v1.0.0 start
```

`CAESIUM_AUTH_MODE=none` is the default (fine for a local walkthrough);
`CAESIUM_DATABASE_PATH` defaults to `/var/lib/caesium/dqlite`, which is why
the volume above is mounted at `/var/lib/caesium`. `--user 0:0` matches
`just run`'s convention so the container can read `/var/run/docker.sock`.

If you've cloned the repo instead, `just run` builds and starts the same
thing from source:

```bash
just run
```

Either way, confirm it's up:

```bash
curl http://localhost:8080/health
```

### Using Podman instead of Docker

Set `CAESIUM_PODMAN=true` before `just run`. Caesium then defaults to the
rootless Podman socket at `$XDG_RUNTIME_DIR/podman/podman.sock` (or
`/run/user/$UID/podman/podman.sock` when `XDG_RUNTIME_DIR` is unset), uses the
`podman` CLI, and prefixes image references with `localhost/` for Podman's
local image store. Override the socket or CLI if your setup differs:

| Variable | Default | Description |
|---|---|---|
| `CAESIUM_PODMAN` | `false` | Use Podman conventions (socket, CLI, `localhost/` image prefix). |
| `CAESIUM_CONTAINER_CLI` | `docker`, or `podman` when `CAESIUM_PODMAN=true` | Container CLI used by the `just` recipes. |
| `CAESIUM_SOCK` | `/var/run/docker.sock`, or the Podman socket when `CAESIUM_PODMAN=true` | Host-side container socket to mount into the container. |
| `CAESIUM_PORT` | `8080` | Host port to expose the server on. |

## 2. Write your first job

Save this as `nightly-etl.job.yaml` — it's [`docs/examples/minimal.job.yaml`](examples/minimal.job.yaml) in the repo, three sequential steps on the pinned `alpine:3.25` image:

```yaml
apiVersion: v1
kind: Job
metadata:
  alias: nightly-etl
trigger:
  type: cron
  configuration:
    cron: "0 2 * * *"
    timezone: "UTC"
steps:
  - name: extract
    image: alpine:3.25
    command: ["sh", "-c", "echo extracting data"]
  - name: transform
    image: alpine:3.25
    command: ["sh", "-c", "echo transforming data"]
  - name: load
    image: alpine:3.25
    command: ["sh", "-c", "echo loading data"]
```

## 3. Run it locally first

Before touching the server, validate and execute the DAG against your local
Docker daemon — no server, no apply:

```bash
caesium dev --once --path nightly-etl.job.yaml
```

`caesium dev` without `--once` watches the file and re-runs on save.

Repeat `--param key=value` when a step reads `${CAESIUM_PARAM_...}`. Each flag
overrides one `trigger.defaultParams` entry; keys you omit keep the manifest
default, including defaults written only under `trigger.configuration`:

```bash
caesium dev --once --path nightly-etl.job.yaml --param date=2026-09-15
```

## 4. Apply it to the server

```bash
caesium job apply --path nightly-etl.job.yaml --server http://localhost:8080
```

Stdout keeps the line `Applied N job definition(s)`, then one `<alias> <id>`
line per applied job. `caesium job apply --json` prints only that result as
JSON on stdout (ids, aliases, the applied count, and warnings). Warnings stay
on stderr either way.

## 5. Trigger a run and read it back

```bash
JOB_ID=$(caesium job apply --path nightly-etl.job.yaml --json --server http://localhost:8080 | jq -r '.jobs[0].id')
RUN_ID=$(caesium run start --job-id "$JOB_ID" --server http://localhost:8080)
echo "job $JOB_ID run $RUN_ID"
```

`--alias` resolves the job through the jobs API when you do not have the id
yet. Do not pass `--job-id` and `--alias` together:

```bash
RUN_ID=$(caesium run start --alias nightly-etl --server http://localhost:8080)
```

`nightly-etl`'s steps finish in a couple of seconds. `run wait` polls until
the run is terminal and prints that status. It exits 0 when the run succeeded,
and non-zero when the run or a task failed or `--timeout` elapsed (the default
is 5m). `run get` is the status read — there is no separate `run status`
command — and prints the status, the job alias or id, and a task summary.
`run logs` prints each task's logs, including partition instances when the API
lists them, and stops after a bounded amount of output. It prints the text the
API returned, redaction included. Add `--json` to any of the three for
machine-readable stdout; diagnostics stay on stderr.

```bash
caesium run wait --run-id "$RUN_ID" --job-id "$JOB_ID" --timeout 30s --server http://localhost:8080
caesium run get --run-id "$RUN_ID" --job-id "$JOB_ID" --server http://localhost:8080
caesium run logs --run-id "$RUN_ID" --job-id "$JOB_ID" --server http://localhost:8080
caesium run cancel --run-id "$RUN_ID" --job-id "$JOB_ID" --server http://localhost:8080
```

`run cancel` stops one running run. A run that has already finished is left unchanged and the command exits non-zero. `--json` prints only that run on stdout.

## 6. Ask Caesium why

This is the payoff — Caesium remembers every run, so you can interrogate it
instead of re-reading logs:

```bash
caesium why "$RUN_ID" --task extract --job-id "$JOB_ID" --server http://localhost:8080
```

## 7. Get a reproducibility receipt

```bash
caesium receipt get --job-id "$JOB_ID" --run-id "$RUN_ID" --server http://localhost:8080
```

Commit the receipt into git next to the pipeline and `caesium verify
<receipt-file>` can later prove exactly what ran. Verify re-derives the
receipt from the run's persisted task rows. It reports `image_changed` and
`command_changed` when those rows' image reference or command differ from the
committed receipt — distinct from `image_digest_mismatch`, which is a moved
content digest. Re-applying a job definition does not rewrite a completed
run's task rows, so that alone does not produce image or command drift. Each
task on a newly built receipt records its `command`; the field is not part of
the receipt digest, and a receipt committed before commands were recorded
still verifies without a false command drift.

## Where next

- The rest of the run-query surface (`blame`, `run diff`, `run replay`,
  `reproduce`, `contract check|graph`, `dataset status|list|advance`,
  `backfill`, `incident`) is summarised in the README's
  ["Ask it what happened"](../README.md#ask-it-what-happened) section, each
  linked to its guide or design record.
- [job-definitions.md](job-definitions.md) — the full authoring reference:
  DAG wiring, caching, contracts, freshness, volumes, secrets, Git sync.
- [rest-api.md](rest-api.md) — every endpoint the CLI and console use.
- [backfill.md](backfill.md) — replaying a cron job over a date range.
- [kubernetes-deployment.md](kubernetes-deployment.md) — the Helm chart and a
  three-node Raft cluster.
- [README.md](README.md) — the full documentation index.
