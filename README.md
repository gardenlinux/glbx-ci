# glbx-ci

Distributed CI coordination for [glbx](https://github.com/gardenlinux/glbx)
builds. glbx-ci executes a glbx artifact graph of thousands of targets on a
variable population of ephemeral workers (GitHub Actions jobs first), with
cache-locality-aware scheduling, and serves a live graph/log viewer.

## Components

| Binary | Role | Lifetime |
| --- | --- | --- |
| `glbx-ci-rdzv` | Rendezvous: in-memory sessions and worker records, atomic whole-record replacement, heartbeats, SSE change notifications. Knows nothing about graphs. | always on |
| `glbx-ci-ui` | Frontend: embedded viewer, persisted per-run snapshots, OCI log proxy. | always on |
| `glbx-ci-scheduler` | Owns one run: resolves target inputs, assigns targets to workers (labels, affinity, Bloom-filter locality), retires workers, publishes snapshots, writes the result. | one per run |
| `glbx-ci-worker` | Registers with its local-cache Bloom filter; executes assignments (build → staged publish → reproducibility rebuild → alias publish) through the glbx CLI. | many per run |
| `glbx-ci-gha` | GitHub Actions adapter: `setup` (graph evaluation, plan, capacity matrices, session), `login` (OIDC → run token), `check-attempt`, `job-url`, `report`. | per job |

Only the scheduler writes graph state; the UI never talks to rendezvous or
workers; workers and the scheduler share no state except through rendezvous
records and the shared OCI object store.

```
             setup ──creates session──▶ rdzv ◀──records/SSE──▶ workers ──▶ OCI registry
               │                         ▲                                    ▲
               └──plan──▶ scheduler ─────┘                                    │
                              │ snapshots                                     │ logs
                              ▼                                               │
                           glbx-ci-ui ◀── browser                  (proxy) ───┘
```

## Building

Go ≥ 1.25, standard library only, no cgo.

    make build     # bin/glbx-ci-*
    make cross     # dist/{amd64,arm64}/glbx-ci-*
    make test      # go test ./...
    make vet

The glbx CLI must provide the machine-readable interface glbx-ci relies on
(`glbx ci-interface` reports interface 1: `graph --inputs`, `build --result`,
`publish --blob`, graph node `arch`). That interface lives on glbx's `glbx-ci`
branch until merged.

## Running the services

Both services are plain HTTP by default (put them behind a TLS proxy) or serve
TLS with `--tls-cert/--tls-key`.

    glbx-ci-rdzv --listen :8080 --allow-repos 'gardenlinux/*' \
        --signing-key-file /var/lib/glbx-ci-rdzv/signing.key
    glbx-ci-ui serve --listen :8081 --data-dir /var/lib/glbx-ci-ui --allow-repos 'gardenlinux/*' \
        --log-source ghcr.io/gardenlinux/glbf-staging/objstore
    glbx-ci-ui gc --data-dir /var/lib/glbx-ci-ui --older-than 2160h   # deliberate GC only

Authentication: GitHub Actions jobs exchange their OIDC identity token
(audience `glbx-ci`, issuer `https://token.actions.githubusercontent.com`) at
`POST /v1/auth/exchange` for a run-scoped token. Setup's exchange binds a new
run ID to its (repository, workflow run, attempt); scheduler and worker jobs are
admitted only with an identity of exactly that run and attempt. Static admin
tokens (`--admin-tokens-file`) serve other substrates, local runs and tests.
Browser reads (snapshots, logs) are anonymous. `--insecure` disables
authentication for local development.

The UI fetches log blobs only from the configured `--log-source` locations
(registry/repository prefixes); public GHCR packages need no credentials,
otherwise use `--registry-user`/`--registry-password-file`.

Rendezvous state is in RAM by design: a restart loses active sessions and those
runs fail. UI snapshots are files (`<data-dir>/runs/<id>.json.gz`, atomically
replaced) and survive restarts.

## GitHub Actions

The consuming repository statically defines: the binary builds, `setup`, one
`scheduler`, one worker matrix job per runner type and a final `report` job
(see glbf-staging's `.github/workflows/build.yml` and `glbx-ci-workers.yml`).
Only matrix sizes are dynamic. `.github/glbx-ci.json` holds:

```json
{
  "arches": ["amd64", "arm64"],
  "labels": [{"match": "debian-pkg-build:linux:*", "label": "large"}],
  "runners": [
    {"id": "amd64", "arch": "amd64", "runs_on": "ubuntu-latest"},
    {"id": "amd64-large", "arch": "amd64", "label": "large", "runs_on": "ubuntu-latest-8core", "max": 2}
  ],
  "matrix_limit": 256
}
```

`setup` outputs `run-id`, `run-attempt`, `rdzv-url`, `ui-url`, `ui-link`,
`residual`, and per runner type `<id>-count`, `<id>-matrix` (JSON index list),
`<id>-runs-on` (JSON), `<id>-arch`, `<id>-label`.

## Local end-to-end run

`hack/local-run.sh` runs the whole system on one machine against a real glbx
and a local registry: rdzv, ui, setup, scheduler and N workers, then the report.

    podman run -d -p 127.0.0.1:5000:5000 --name glbx-test-registry docker.io/library/registry:2
    CONF=path/to/glbx-config GLBX=path/to/glbx WORKERS=3 \
        REGISTRY=127.0.0.1:5000/glbx-ci-local hack/local-run.sh
    # KEEP=1 leaves the services running to inspect http://127.0.0.1:18081/#<run>

`hack/ui-demo` publishes a synthetic in-progress snapshot of a real graph (e.g.
the full gl-packages graph) to a running UI for visual and load checks.

## Tests

- unit tests per package (Bloom vectors, token/OIDC verification with a local
  JWKS, rendezvous semantics incl. SSE and expiry, plan/capacity, layout
  constraints, scheduler core incl. a 3000-target random DAG, UI store/server,
  GitHub adapter);
- `internal/e2e`: the real rendezvous server, real scheduler loop and real
  workers over HTTP with a fake glbx, covering a 600-target run with failure
  injection, worker death, no-worker grace, late workers and cancellation
  (`go test -race ./internal/e2e`).
