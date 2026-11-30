# Provider E2E operator runner

**Staging only. Never run this against production.** `real` mode makes billable provider calls and consumes staging quota. There is no provider-probe or grant-minting path here: the runner configures a credential and active provider config, then exercises the actual seeded `RunWorkflowAdvance` workflow.

## Prerequisites

- An isolated staging organization with an active owner/work seat, `auto_readonly` allowed by organization policy, quota available, and no concurrent runs for the same organization/actor/provider/model.
- PostgreSQL migrated through the current chain, including `work.egress_output_recovery`; a staging login permitted to use `work_api` and `SET ROLE work_worker`; shared Content Store; running Temporal, relay, worker, authorization, content, and egress services.
- The current chain does not grant `work_worker` direct SELECT on `work.operation_usage_fact`. A staging DBA must apply this read-only prerequisite before running the E2E; the runner preflights it before changing credentials/config or calling a provider:

```sql
GRANT SELECT ON work.operation_usage_fact TO work_worker;
```

`work.content_reference` is intentionally read through its security-definer domain resolver instead of widening table privileges.
- For fixture mode only, start the staging egress with `WORK_EGRESS_ALLOW_INSECURE_LOOPBACK_TLS=1`. The runner requires the same explicit opt-in and generates a loopback HTTPS endpoint; the egress factory refuses this bypass for every non-loopback URL. Never set this flag in production.
- Build the reusable commands into the directory named by `WORK_E2E_BIN_DIR`; the runner never builds or finds them elsewhere:

```sh
export WORK_E2E_BIN_DIR=/absolute/staging/bin
mkdir -p "$WORK_E2E_BIN_DIR"
go build -o "$WORK_E2E_BIN_DIR/work-e2e-seed" ./cmd/work-e2e-seed
go build -o "$WORK_E2E_BIN_DIR/work-provider-setup" ./cmd/work-provider-setup
go build -o "$WORK_E2E_BIN_DIR/work-reconcile" ./cmd/work-reconcile
```

Use `.exe` suffixes on Windows. Set all of these staging values:

```sh
export WORK_DATABASE_URL='postgres://STAGING_LOGIN@STAGING_HOST/STAGING_DB'
export WORK_CONTENT_MASTER_KEY='32-byte hex or base64 staging key'
export WORK_CONTENT_DIR=/absolute/shared/staging/content
export WORK_RUNTIME_VERSION=runtime-provider-e2e
export WORK_TEMPORAL_ADDRESS=STAGING_HOST:7233
export WORK_TEMPORAL_NAMESPACE=work-staging
export WORK_TEMPORAL_TASK_QUEUE=work-staging-run
export WORK_TEMPORAL_WORKFLOW_TYPE=RunWorkflowAdvance
export WORK_TEMPORAL_CERT=/absolute/staging/temporal.crt
export WORK_TEMPORAL_KEY=/absolute/staging/temporal.key
export WORK_TEMPORAL_CA=/absolute/staging/temporal-ca.crt
export WORK_TEMPORAL_SERVER_NAME=temporal-server
# Fixture mode only; never set this in production.
export WORK_EGRESS_ALLOW_INSECURE_LOOPBACK_TLS=1
```

`H02_ALLOW_PRODUCTION_SECRET` is rejected whenever present. Child commands receive only the listed `WORK_*` values plus minimal OS process variables; no `H02_*`, provider API-key variables, runner opt-ins, or secret values are inherited.

## Fixture runs

Fixture mode creates a restrictive temporary fake secret and a loopback HTTPS OpenAI-compatible server. It makes no real provider call. Success and receipt-loss return deterministic usage with matching cached-token evidence; timeout returns 504 after a short fixture deadline and records exactly one simulated cancellation. This does not claim that a client disconnected: egress intentionally keeps provider calls alive after a child vanishes so a late receipt can still attach.

```sh
go run ./cmd/work-e2e-provider \
  -mode fixture -provider deepseek -fault success \
  -org ORG -actor SUBJECT -model fixture-model -region global -timeout 10m

go run ./cmd/work-e2e-provider \
  -mode fixture -provider aliyun -fault timeout \
  -org ORG -actor SUBJECT -model fixture-model -region cn-beijing -timeout 10m
```

`-endpoint` is optional. A supplied fixture endpoint must be loopback HTTPS, without userinfo, query, or fragment, and must be the full chat-completions URL.

### Receipt-loss injection

The fixture provider always returns success for `-fault receipt-loss`; it does **not** inject receipt loss. An external staging fault harness must crash/kill egress after `stage_egress_output` commits and before `attach_dispatch_receipt`, while leaving the Content Store and recovery manifest reachable.

```sh
go run ./cmd/work-e2e-provider \
  -mode fixture -provider volcengine -fault receipt-loss \
  -org ORG -actor SUBJECT -model fixture-model -region cn-beijing -timeout 10m
```

The runner waits for durable staged-output/unknown-or-missing-receipt evidence, then invokes:

```sh
work-reconcile -org ORG -operation OPERATION_ID -run RUN_ID \
  -finish-from-receipt -resume
```

It never writes arbitrary database state or infers success. If the workflow completes normally or reaches reconciliation without staged output, the runner fails with `receipt_loss_injection_required` rather than reporting receipt-loss success.

## Real staging run

Restart the staging egress without `WORK_EGRESS_ALLOW_INSECURE_LOOPBACK_TLS` before any real call; the fixture bypass intentionally refuses non-loopback endpoints. Use a dedicated staging credential file readable only by the operator (`0600` on POSIX; the runner rejects group/other-readable files). The secret value must never appear in argv, environment, logs, or shell history. Real calls cost provider quota.

```sh
export WORK_E2E_ALLOW_REAL=1
export WORK_E2E_SECRET_FILE=/absolute/secure/staging/provider.key
go run ./cmd/work-e2e-provider \
  -mode real -provider deepseek -fault success \
  -org ORG -actor SUBJECT -model deepseek-chat -region global \
  -endpoint https://api.deepseek.com/chat/completions -timeout 10m
```

The real endpoint may be omitted for the provider default. Volcengine defaults to `https://ark.<region>.volces.com/api/v3/chat/completions`. Explicit real endpoints must be absolute HTTPS with no userinfo, query, or fragment. Receipt-loss in real mode has the same external injection requirement.

## 2026-11-30 DeepSeek real result

An isolated nonproduction stack ran `deepseek-chat` in real mode successfully: provider HTTP 200, `run_state=succeeded`, `operation_state=succeeded`, one receipt, one usage fact, one artifact, and one artifact version. The egress metrics recorded one provider request and one TTFT sample; relay recorded one `start_workflow` and six `task_event` lag observations. Sanitized evidence and provenance are archived in [provider-real-2026-11-30](../../plan/assets/work-r0a-design-2026-10-25/provider-real-2026-11-30/evidence.json).

This was not a production rollout and does not close production Runtime isolation, production SLO, or customer-data admission requirements. Real mode intentionally reports `provider_hits=0`; operation/receipt/usage/artifact facts are authoritative.

## Evidence and failures

Success writes exactly one sanitized JSON object to stdout:

```json
{"mode":"fixture","provider":"deepseek","fault":"success","org":"ORG","actor":"SUBJECT","model":"fixture-model","region":"global","run_id":"UUID","task_id":"UUID","operation_id":"UUID","provider_hits":1,"run_state":"succeeded","operation_state":"succeeded","receipt_count":1,"usage_fact_count":1,"artifact_count":1,"artifact_version_count":1,"reconciled":false}
```

The assertions cover exactly one model operation and dispatch gate, one registered and cryptographically verified receipt for successful faults, exactly one usage fact, and one published artifact/version. When usage is available, the fact must be counted once, `usage_daily.run_count` must increase by exactly one, and the token delta must equal that fact exactly; when usage is unavailable, token fields must remain null and usage-daily row/token/run-count totals must not change. Fixture mode also requires exactly one provider hit. Receipt-loss evidence has `reconciled:true`. Real-mode `provider_hits` is `0` because no external hit counter is claimed; operation/gate/receipt facts remain authoritative.

Timeout evidence has zero receipts, usage facts, published artifacts, and unchanged usage-daily row/token/run-count totals. Its normal fail-closed shape is `run_state:"waiting"` with `wait_reason:"reconcile"` and Temporal `Running`; `operation_state` can truthfully remain `dispatching` until operator reconciliation. A terminal failed workflow is also accepted only with the same no-success-evidence predicate.

Failures emit only an enumeration code on stderr and no evidence object. Prompts, bodies, auth headers, endpoints, secret paths, database URLs, and raw child stderr are never printed.

## Cleanup and reconciliation cautions

- The runner removes its temporary fixture secret but intentionally retains run, receipt, usage, artifact, and audit evidence. It does not delete Content Store objects or database rows.
- The real secret file is operator-managed and is not removed. Revoke or rotate staging credentials through `work-provider-setup` under normal change control.
- Credential creation is not a reusable mint API: repeated runs for the same provider can fail with `provider_credential_failed` (the child error is intentionally not echoed). Prefer a fresh isolated staging organization or explicitly rotate/revoke the old credential.
- A timed-out run is still waiting for reconciliation and can hold quota. Inspect it with `work-reconcile -org ORG -scan`. Use `-finish-from-receipt` only when trusted receipt/staged-output evidence exists; never fabricate `sent_succeeded`, mark an unknown call successful, or resend the model request.
- Successful runs finish at `awaiting_acceptance`; artifact publication is not task acceptance. Retire staging tasks/orgs through the normal lifecycle rather than ad hoc SQL deletion.
