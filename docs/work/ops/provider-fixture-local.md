# Local provider fixture full-stack orchestrator

## Purpose

`scripts/work-provider-fixture-e2e.py` runs the existing `work-e2e-provider`
acceptance verifier twice against a fresh, disposable local stack:

1. fixture `success` with the `deepseek` fixture route;
2. fixture `timeout` with the `aliyun` fixture route.

It does not implement another acceptance verifier. The Go runner remains the
only component that asserts operation, dispatch, receipt, usage, artifact, and
provider-hit evidence. Receipt-loss and real-provider execution are out of
scope.

## Run

From the repository root:

```sh
python scripts/work-provider-fixture-e2e.py --local-fixture
```

Prerequisites:

- Python 3.11 or newer;
- Docker Engine/Desktop with Compose v2 or newer;
- a **local** Docker context whose endpoint is a Unix socket or Docker Desktop
  named pipe;
- OpenSSL on `PATH`;
- registry access for the digest-pinned PostgreSQL, Temporal, Go, and Node base
  images, plus Go module and npm registry access for the first image build.

Select a local context before running and unset `DOCKER_CONTEXT` and
`DOCKER_HOST`. For example, a Docker Desktop host normally uses its
`desktop-linux` context. SSH, TCP, and other remote contexts are rejected even
when their address happens to look reachable. The validated context is pinned in
every sanitized Docker child environment, so a later default-context change cannot
redirect build, execution or cleanup.

The script rejects, rather than overrides, ambient `WORK_DATABASE_URL`, any
`WORK_TEMPORAL_*`, fixture-owned Work settings, provider API-key variables, and
`H02_ALLOW_PRODUCTION_SECRET`. Real-mode flags are not accepted. Start the
command from a clean shell environment.

## Isolation and lifecycle

The orchestrator generates a random Compose project and image tag. It creates a
private temporary directory containing:

- a fresh ephemeral CA, server certificates, client certificates, and the authz
  workload registry;
- a random Content Store/provider master key and CSRF secret;
- fresh PostgreSQL role/database initialization SQL;
- a project-owned named Content Store volume shared by the Work services.

The CA private key, CSRs, and OpenSSL configs are deleted before containers can
mount the PKI. No committed private key or existing database is used.

The Compose network has `internal: true`; no service publishes a host port. The
image build context is limited to `src/work` and excludes dependencies, private
keys, certificates, environment files and logs. The
runner, authorization, content, egress, runtime, relay, worker, and API containers
share the runner's network namespace. This keeps the Go runner's loopback HTTPS
fixture reachable by egress without exposing it to the host or an external
network. PostgreSQL and Temporal use the internal network only. Temporal uses
fresh databases and mutual TLS.

Startup performs these steps:

1. Build the current Go commands and install the locked Node dependency tree
   with `npm ci --omit=dev`.
2. Start fresh PostgreSQL 16 and Temporal 1.25.0.
3. Run the current embedded `work-migrate apply` chain and require
   `work-migrate status -require-up-to-date` to pass.
4. Apply the fixture-only read grants required by the acceptance runner:
   `GRANT SELECT ON work.operation_usage_fact, work.usage_daily TO work_worker`.
5. Wait for application-level readiness: authenticated PostgreSQL SQL,
   authenticated Temporal CLI requests, mTLS/bearer-rejecting Work routes, the
   Node runtime route, API authentication behavior, relay metrics, and an actual
   Temporal task-queue poller. A listening port alone is never considered ready.
6. Seed a new organization and owner for each leg, then invoke
   `work-e2e-provider -mode fixture` for `success` and `timeout`.
7. Compare egress metrics before and after each leg: every leg adds exactly one
   `work_provider_requests_total`; only `success` adds exactly one
   `work_model_ttft_seconds_count`. The timeout leg must add zero TTFT samples.
8. Require `work_outbox_lag_seconds_count` to increase by at least one after
   `success`; the timeout leg must never decrease the counter.

The script prints only fixed status lines and a small summary of the runner's
validated JSON evidence. Child stdout/stderr, Compose output, database URLs,
secret values, private keys, prompts, and provider bodies are never printed.

## Cleanup

Normal completion, failure, timeout, `SIGINT`, and `SIGTERM` all enter cleanup.
Cleanup runs:

```sh
docker compose ... down --volumes --remove-orphans
```

against the random owned project, removes the unique owned image tag if it was
created, and removes only the orchestrator's temporary directory. It never runs
a broad Docker prune and never removes unrelated containers, images, networks,
or volumes. Docker's shared build cache and previously cached base images are
not deleted.

If cleanup itself fails, the command exits non-zero with `cleanup_failed`. A
failure before Compose creation does not invent a stack to remove.

## Docker-free checks

```sh
python -m py_compile scripts/work-provider-fixture-e2e.py
python scripts/work-provider-fixture-e2e.py --self-test
```

The self-tests cover required flags, real-mode/unknown-flag refusal, ambient
environment refusal, local Docker endpoint classification, random project-name
validation, internal-only Compose networking, exact cleanup flag construction,
and strict runner-evidence schema handling. They do not require Docker and do
not claim full-stack success.

## Limitations

- First use requires image/module network access. A registry mirror or module
  proxy outage is an environment failure, not a provider E2E result.
- The harness is intentionally local-only and has no real credential, quota, or
  outbound-provider acceptance path.
- Timeout evidence is the runner's fail-closed waiting/reconcile shape; the
  disposable database is then destroyed rather than retained for operator
  reconciliation.
- Container logs and the temporary database are intentionally not retained. Use
  the runner's sanitized summary as evidence; do not enable raw child logging to
  debug this fixture.
- `SIGKILL`, a Docker daemon crash, or host power loss cannot run Python cleanup;
  inspect and remove only the matching random fixture project/resources in that
  exceptional case.

See also: [Provider E2E operator runner](provider-e2e.md).
