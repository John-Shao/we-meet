package migrate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// actionFixture is the orchestration fixture plus the execute lease and the seq=0
// baseline that prepare_local_operation requires. Everything below the lease is reused
// rather than rebuilt: the device, session, grant, binding and active Run are the same
// rows the batch-two tests already prove are reachable through registered transitions.
type actionFixture struct {
	*orchestrationFixture
	leaseID        string
	fence          int64
	checkpointSeq  int64
	checkpointHash string
	grantClass     string
	selectorHash   string
}

func newActionFixtureAtOffer(t *testing.T, org string) *actionFixture {
	t.Helper()
	o := newOrchestrationFixtureAtOffer(t, org)
	// The shared fixture inserts the policy directly, so effective_epoch is still the
	// column default 0. A policy that was actually configured through set_local_policy
	// has epoch >= 1, and request_approval refuses epoch 0 - so the fixture has to
	// represent the configured state, not relax the guard.
	mustExec(t, o.admin, "UPDATE work.local_execution_policy SET effective_epoch = 1 WHERE org_id = "+
		quoteLiteral(o.org)+" AND effective_epoch = 0")
	if o.leaseID == "" {
		t.Fatalf("create_device_run_binding returned no lease_id")
	}
	a := &actionFixture{orchestrationFixture: o, leaseID: o.leaseID,
		selectorHash: strings.Repeat("c", 64)}
	a.fence = int64(a.scalarInt(t, "SELECT fence FROM work.run WHERE id = "+quoteLiteral(o.runID)))
	a.checkpointSeq = int64(a.scalarInt(t, "SELECT checkpoint_seq FROM work.device_checkpoint WHERE org_id = "+
		quoteLiteral(o.org)+" AND run_id = "+quoteLiteral(o.runID)+" ORDER BY checkpoint_seq DESC LIMIT 1"))
	a.checkpointHash = a.scalar(t, "SELECT checkpoint_hash FROM work.device_checkpoint WHERE org_id = "+
		quoteLiteral(o.org)+" AND run_id = "+quoteLiteral(o.runID)+" AND checkpoint_seq = "+
		fmt.Sprintf("%d", a.checkpointSeq))
	a.grantClass = a.scalar(t, "SELECT classification FROM work.workspace_grant WHERE id = "+
		quoteLiteral(o.grantID))
	return a
}

func newActionFixture(t *testing.T, org string) *actionFixture {
	t.Helper()
	a := newActionFixtureAtOffer(t, org)
	callJSON(t, a.workerConn(t), `SELECT work.acknowledge_run_ready($1,$2::uuid,1,$3,$4::jsonb,$5::uuid,$6::uuid)`,
		a.org, a.runID, "req-action-ready",
		`{"binding_hash":"`+strings.Repeat("a", 64)+`","ready_or_reason":"ready","device_signature":"`+strings.Repeat("d", 86)+`"}`,
		a.deviceID, a.sessionID)
	lease := callJSON(t, a.workerConn(t),
		`SELECT work.acquire_device_lease($1,$2::uuid,$3::uuid,$4::uuid,1,'execute',$5::uuid,30)`,
		a.org, a.runID, a.deviceID, a.sessionID, a.nonce)
	if lease["lease_id"] != a.leaseID || lease["run_start"] == nil {
		t.Fatalf("atomic lease start = %#v", lease)
	}
	return a
}

func (a *actionFixture) scalarInt(t *testing.T, sql string) int {
	t.Helper()
	var n int
	if err := a.admin.QueryRow(testContext(t), sql).Scan(&n); err != nil {
		t.Fatalf("scalar int: %v (%s)", err, sql)
	}
	return n
}

// actionBody is the closed action_prepare key set (20 keys). classification is a
// parameter because the cross-check direction is one of the things under test.
func (a *actionFixture) actionBody(t *testing.T, stepKey, classification string) string {
	t.Helper()
	return `{"prepare_id":"` + newUUID(t) + `","step_key":"` + stepKey + `","supersede_no":0,` +
		`"logical_key":"` + stepKey + `#0","supersedes_operation_id":null,"supersede_reason":null,` +
		`"supersede_assertion":null,"checkpoint_hash":"` + a.checkpointHash + `",` +
		`"request_hash":"` + strings.Repeat("1", 64) + `","action_kind":"workspace.read",` +
		`"tool_schema":"read-v1","local_payload_ref":"local/payload","grant_id":"` + a.grantID + `",` +
		`"grant_revision":1,"resource_selector_hash":"` + a.selectorHash + `",` +
		`"classification":"` + classification + `","destination_id":null,` +
		`"byte_upper_bound":1024,"token_upper_bound":64,` +
		`"device_signature":"` + strings.Repeat("2", 86) + `"}`
}

func bareDocHash(t *testing.T, label string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(label))
	return hex.EncodeToString(sum[:])
}

func (a *actionFixture) supersedeBody(
	t *testing.T,
	oldOperationID, reason, requestHash string,
	changedFields []string,
) string {
	t.Helper()
	stepKey := a.scalar(t, "SELECT step_key FROM work.operation WHERE org_id = "+
		quoteLiteral(a.org)+" AND id = "+quoteLiteral(oldOperationID))
	supersedeNo := a.scalarInt(t, "SELECT supersede_no FROM work.operation WHERE org_id = "+
		quoteLiteral(a.org)+" AND id = "+quoteLiteral(oldOperationID)) + 1
	oldHash := a.scalar(t, "SELECT request_hash FROM work.operation WHERE org_id = "+
		quoteLiteral(a.org)+" AND id = "+quoteLiteral(oldOperationID))
	var body map[string]any
	if err := json.Unmarshal([]byte(a.actionBody(t, stepKey, a.grantClass)), &body); err != nil {
		t.Fatal(err)
	}
	body["prepare_id"] = newUUID(t)
	body["supersede_no"] = supersedeNo
	body["logical_key"] = fmt.Sprintf("%s#%d", stepKey, supersedeNo)
	body["supersedes_operation_id"] = oldOperationID
	body["supersede_reason"] = reason
	body["request_hash"] = requestHash
	body["supersede_assertion"] = map[string]any{
		"v":                1,
		"run_id":           a.runID,
		"old_operation_id": oldOperationID,
		"new_operation_id": newUUID(t),
		"old_request_hash": oldHash,
		"new_request_hash": requestHash,
		"reason":           reason,
		"changed_fields":   changedFields,
		"device_id":        a.deviceID,
		"session_id":       a.sessionID,
		"auth_plane":       "bearer",
		"auth_epoch":       "0",
		"nonce":            newUUID(t),
		"expires_at":       time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339),
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func (a *actionFixture) prepareSupersede(
	t *testing.T,
	worker *pgx.Conn,
	oldOperationID, reason string,
	changedFields []string,
) map[string]any {
	t.Helper()
	body := a.supersedeBody(t, oldOperationID, reason,
		bareDocHash(t, oldOperationID+reason+strings.Join(changedFields, ",")), changedFields)
	var shapeOK bool
	if err := a.admin.QueryRow(testContext(t),
		`SELECT work.local_action_prepare_valid($1::jsonb)`, body).Scan(&shapeOK); err != nil {
		t.Fatal(err)
	}
	if !shapeOK {
		t.Fatalf("supersede body failed the closed shape: %s", body)
	}
	var maxCheckpoint int64
	if err := a.admin.QueryRow(testContext(t),
		`SELECT COALESCE(max(checkpoint_seq),-1) FROM work.device_checkpoint
		 WHERE org_id=$1 AND run_id=$2::uuid AND state='recorded'`, a.org, a.runID,
	).Scan(&maxCheckpoint); err != nil {
		t.Fatal(err)
	}
	if maxCheckpoint != a.checkpointSeq {
		t.Fatalf("checkpoint moved: fixture=%d db=%d", a.checkpointSeq, maxCheckpoint)
	}
	var checkpointHash string
	if err := a.admin.QueryRow(testContext(t),
		`SELECT checkpoint_hash FROM work.device_checkpoint
		 WHERE org_id=$1 AND run_id=$2::uuid AND checkpoint_seq=$3`,
		a.org, a.runID, a.checkpointSeq).Scan(&checkpointHash); err != nil {
		t.Fatal(err)
	}
	if checkpointHash != a.checkpointHash {
		t.Fatalf("checkpoint hash moved: fixture=%s db=%s", a.checkpointHash, checkpointHash)
	}
	var raw []byte
	if err := worker.QueryRow(testContext(t),
		`SELECT work.prepare_local_operation($1,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6,$7,$8::jsonb)`,
		a.org, a.runID, a.deviceID, a.sessionID, a.leaseID, a.fence, a.checkpointSeq, body,
	).Scan(&raw); err != nil {
		t.Fatalf("supersede %s as %s: %v; body=%s", oldOperationID, reason, err, body)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (a *actionFixture) rebindWorkspace(t *testing.T) string {
	t.Helper()
	api := a.apiConn(t)
	root := a.scalar(t, "SELECT root_identity_hash FROM work.workspace_grant WHERE org_id = "+
		quoteLiteral(a.org)+" AND id = "+quoteLiteral(a.grantID))
	registered := callJSON(t, api,
		`SELECT work.register_workspace_grant($1,$2,'bearer',7,$3::uuid,$4::uuid,$5,$6::jsonb)`,
		a.org, a.subject, a.deviceID, a.sessionID, "req-rebind-grant-"+newUUID(t),
		`{"root_identity_hash":"`+root+`","allowed_tools":["workspace.read"],`+
			`"matched_rule_index":0,"user_selected_ttl_seconds":3600}`)
	newGrant := idOf(t, registered, "grant_id")
	oldGrant := a.grantID
	mustExec(t, a.admin, "UPDATE work.run SET state = 'waiting', wait_reason = 'input' WHERE id = "+quoteLiteral(a.runID))
	proof := `{"old_grant_id":"` + oldGrant + `","new_grant_id":"` + newGrant +
		`","run_id":"` + a.runID + `","root_identity_hash":"` + root +
		`","session_id":"` + a.sessionID + `","auth_plane":"bearer","auth_epoch":"7",` +
		`"nonce":"` + newUUID(t) + `","expires_at":"` +
		time.Now().Add(4*time.Minute).UTC().Format(time.RFC3339) +
		`","signature":"` + strings.Repeat("e", 86) + `"}`
	rebound := callJSON(t, api,
		`SELECT work.rebind_run_workspace($1,$2,'bearer',7,$3::uuid,$4,$5::uuid,$6::uuid,$7::jsonb)`,
		a.org, a.subject, a.runID, "req-rebind-"+newUUID(t), oldGrant, newGrant, proof)
	if rebound["binding_revision"] != float64(2) || rebound["state"] != "active" {
		t.Fatalf("workspace rebind = %#v", rebound)
	}
	worker := a.workerConn(t)
	callJSON(t, worker, `SELECT work.acknowledge_run_ready($1,$2::uuid,2,$3,$4::jsonb,$5::uuid,$6::uuid)`,
		a.org, a.runID, "req-action-ready-rebound-"+newUUID(t),
		`{"binding_hash":"`+strings.Repeat("a", 64)+`","ready_or_reason":"ready","device_signature":"`+strings.Repeat("d", 86)+`"}`,
		a.deviceID, a.sessionID)
	startNonce := a.scalar(t, "SELECT start_nonce::text FROM work.execution_lease WHERE org_id = "+
		quoteLiteral(a.org)+" AND run_id = "+quoteLiteral(a.runID)+
		" AND binding_revision = 2 AND state = 'active' ORDER BY created_at DESC LIMIT 1")
	lease := callJSON(t, worker,
		`SELECT work.acquire_device_lease($1,$2::uuid,$3::uuid,$4::uuid,2,'execute',$5::uuid,30)`,
		a.org, a.runID, a.deviceID, a.sessionID, startNonce)
	if lease["lease_id"] == nil || lease["run_start"] == nil {
		t.Fatalf("rebound lease start = %#v", lease)
	}
	a.grantID = newGrant
	a.leaseID = idOf(t, lease, "lease_id")
	a.fence = int64(a.scalarInt(t, "SELECT fence FROM work.run WHERE id = "+quoteLiteral(a.runID)))
	return newGrant
}

func (a *actionFixture) prepare(t *testing.T, worker *pgx.Conn, stepKey, classification string) map[string]any {
	t.Helper()
	return a.prepareBody(t, worker, a.actionBody(t, stepKey, classification))
}

func (a *actionFixture) prepareBody(t *testing.T, worker *pgx.Conn, body string) map[string]any {
	t.Helper()
	return callJSON(t, worker,
		`SELECT work.prepare_local_operation($1,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6,$7,$8::jsonb)`,
		a.org, a.runID, a.deviceID, a.sessionID, a.leaseID, a.fence, a.checkpointSeq, body)
}

func (a *actionFixture) refusePrepareBody(t *testing.T, worker *pgx.Conn, body, wantCode string) refusal {
	t.Helper()
	return expectRefused(t, worker, wantCode, "P0001",
		`SELECT work.prepare_local_operation($1,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6,$7,$8::jsonb)`,
		a.org, a.runID, a.deviceID, a.sessionID, a.leaseID, a.fence, a.checkpointSeq, body)
}

// modelActionBody is actionBody reshaped into one of the two model kinds. They are the
// only actions allowed to carry a destination (0042:789), so they are the only shape the
// (A) destination gate can look at. Both rewrites are asserted: a body that quietly stayed
// a workspace.read would still refuse, but for a reason that has nothing to do with the
// branch under test.
func (a *actionFixture) modelActionBody(t *testing.T, stepKey, actionKind, destination string) string {
	t.Helper()
	base := a.actionBody(t, stepKey, a.grantClass)
	body := strings.Replace(base, `"action_kind":"workspace.read"`,
		`"action_kind":"`+actionKind+`"`, 1)
	if body == base {
		t.Fatalf("actionBody no longer contains the workspace.read needle, so no model action was built")
	}
	prev := body
	body = strings.Replace(body, `"destination_id":null`, `"destination_id":"`+destination+`"`, 1)
	if body == prev {
		t.Fatalf("actionBody no longer contains a null destination_id, so the destination was never set")
	}
	return body
}

// runTaint is the destination gate's own input set, read the way the gate reads it: the
// content-taking actions of this Run and the classification of the grant each referenced
// (workspace.list excluded, J11). Both EV97 tests pin it because their premise is the
// taint, not the body: without this reading a refusal could come from the gate, and a
// missing taint could equally be the reason the positive control passed, and neither test
// would be able to tell which of the two it measured.
func (a *actionFixture) runTaint(t *testing.T) string {
	t.Helper()
	return a.scalar(t, `SELECT coalesce(string_agg(la.action_kind || ':' || g.classification, ',' `+
		`ORDER BY la.action_kind || ':' || g.classification), 'none') `+
		`FROM work.local_action la `+
		`JOIN work.operation o ON o.id = la.operation_id AND o.org_id = la.org_id `+
		`JOIN work.workspace_grant g ON g.id = la.grant_id AND g.org_id = la.org_id `+
		`WHERE la.org_id = `+quoteLiteral(a.org)+` AND o.run_id = `+quoteLiteral(a.runID)+
		` AND la.action_kind IN ('workspace.read', 'workspace.search', 'artifact.write')`)
}

func TestR0bResumeBaselineAllowsNewerCheckpointHead(t *testing.T) {
	a := newActionFixture(t, "org_r0b_resume_progress")
	worker := a.workerConn(t)
	mustExec(t, a.admin, "UPDATE work.execution_lease SET state='revoked', revision=revision+1 WHERE org_id = "+
		quoteLiteral(a.org)+" AND id = "+quoteLiteral(a.leaseID))
	mustExec(t, a.admin, "UPDATE work.run SET state='waiting', wait_reason='input' WHERE org_id = "+
		quoteLiteral(a.org)+" AND id = "+quoteLiteral(a.runID))
	a.offer(t, worker, 2, "req-resume-progress-offer")
	callJSON(t, worker, `SELECT work.acknowledge_run_ready($1,$2::uuid,2,$3,$4::jsonb,$5::uuid,$6::uuid)`,
		a.org, a.runID, "req-resume-progress-ready",
		`{"binding_hash":"`+strings.Repeat("a", 64)+`","ready_or_reason":"ready","device_signature":"`+strings.Repeat("d", 86)+`"}`,
		a.deviceID, a.sessionID)
	lease := callJSON(t, worker,
		`SELECT work.acquire_device_lease($1,$2::uuid,$3::uuid,$4::uuid,2,'execute',$5::uuid,30)`,
		a.org, a.runID, a.deviceID, a.sessionID, a.nonce)
	a.leaseID, _ = lease["lease_id"].(string)
	if a.leaseID == "" || lease["run_start"] == nil {
		t.Fatalf("resume lease start = %v", lease)
	}
	baseline := a.checkpointSeq
	next := baseline + 1
	nextHash := bareDocHash(t, "resume-progress-checkpoint")
	recorded := callJSON(t, worker,
		`SELECT work.record_device_checkpoint($1,$2::uuid,2,$3,$4,$5::jsonb,$6::uuid,$7::uuid)`,
		a.org, a.runID, a.fence, "req-resume-progress-cp",
		checkpointBody(int(next), nextHash, 0), a.deviceID, a.sessionID)
	if recorded["state"] != "recorded" {
		t.Fatalf("recorded resumed checkpoint = %v", recorded)
	}
	a.checkpointSeq = next
	a.checkpointHash = nextHash
	prepared := a.prepare(t, worker, "tool:resume-progress", a.grantClass)
	if prepared["replayed"] != false || prepared["checkpoint_seq"] != float64(next) {
		t.Fatalf("prepare after resume progress = %v", prepared)
	}
	if got := a.scalar(t, "SELECT expected_checkpoint_seq::text FROM work.device_run_binding WHERE org_id = "+
		quoteLiteral(a.org)+" AND run_id = "+quoteLiteral(a.runID)+" AND binding_revision = 2"); got != fmt.Sprintf("%d", baseline) {
		t.Fatalf("resume baseline moved to %s, want immutable %d", got, baseline)
	}
}

// authorizeAction moves a prepared Operation to authorized the way a decided approval
// does, including resuming the Run: decide_local_approval calls resume_run when the Run is
// waiting on approval (0042:2436-2437), and the command claim only dispatches actions of an
// ACTIVE Run. Both writes are needed: consume_device_permit refuses an Approval that is not
// approved or has expired, and that check sits before the destination gate, so a
// half-moved action tests the approval gate instead.
func (a *actionFixture) authorizeAction(t *testing.T, operationID string) {
	t.Helper()
	mustExec(t, a.admin, "UPDATE work.operation SET state = 'authorized' WHERE id = "+quoteLiteral(operationID))
	mustExec(t, a.admin, "UPDATE work.approval SET status = 'approved', revision = revision + 1 WHERE id IN "+
		"(SELECT approval_id FROM work.approval_operation WHERE operation_id = "+quoteLiteral(operationID)+")")
	// resume_run RETURNS void, so it is executed rather than decoded.
	if _, err := a.workerConn(t).Exec(testContext(t),
		`SELECT work.resume_run($1,$2::uuid)`, a.org, a.runID); err != nil {
		t.Fatalf("resume_run: %v", err)
	}
}

func (a *actionFixture) decideRememberReadonly(t *testing.T, operationID, approvalID string) map[string]any {
	t.Helper()
	var approvalRevision int
	var paramsHash string
	if err := a.admin.QueryRow(testContext(t), `
		SELECT revision, params_hash FROM work.approval WHERE org_id = $1 AND id = $2`,
		a.org, approvalID).Scan(&approvalRevision, &paramsHash); err != nil {
		t.Fatal(err)
	}
	proof := fmt.Sprintf(`{
		"v":1,"org_id":%q,"subject_id":%q,"auth_plane":"bearer","auth_epoch":%q,
		"device_id":%q,"session_id":%q,"approval_id":%q,"operation_id":%q,
		"params_hash":%q,"expected_revision":%q,"decision":"approved","remember_readonly":true,
		"readonly_scope":{"tool_set":["workspace.read"],"resource_selector_hash":%q,
		                  "grant_id":%q,"grant_revision":1},
		"readonly_expires_at":%q,"policy_epoch":%q,"access_epoch":%q,
		"nonce":%q,"expires_at":%q,"signature":%q}`,
		a.org, a.subject,
		a.scalar(t, "SELECT auth_epoch::text FROM work.device WHERE id = "+quoteLiteral(a.deviceID)),
		a.deviceID, a.sessionID, approvalID, operationID, paramsHash, fmt.Sprintf("%d", approvalRevision),
		a.selectorHash, a.grantID, time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		a.scalar(t, "SELECT effective_epoch::text FROM work.local_execution_policy WHERE org_id = "+quoteLiteral(a.org)),
		a.scalar(t, "SELECT admission_access_epoch::text FROM work.run WHERE id = "+quoteLiteral(a.runID)),
		newUUID(t), time.Now().UTC().Add(10*time.Minute).Format(time.RFC3339), strings.Repeat("5", 86))
	return callJSON(t, a.apiConn(t),
		`SELECT work.decide_local_approval($1,$2,'bearer',$3,$4::uuid,$5,$6::jsonb)`,
		a.org, a.subject,
		a.scalarInt(t, "SELECT auth_epoch FROM work.device WHERE id = "+quoteLiteral(a.deviceID)),
		approvalID, "req-remember-"+newUUID(t), proof)
}

// permitTestKid stands in for the gateway's independent permit signing key id. 0055 made
// consume MINT the permit, so the caller supplies only the kid; every other field is a
// server fact the command reads itself.
const permitTestKid = "permit-kid-gw14"

func (a *actionFixture) consumePermit(t *testing.T, worker *pgx.Conn, opID, attemptID string) map[string]any {
	t.Helper()
	return callJSON(t, worker,
		`SELECT work.consume_device_permit($1,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6::uuid,$7,$8,$9)`,
		a.org, opID, attemptID, a.deviceID, a.sessionID, a.leaseID, a.fence,
		strings.Repeat("1", 64), permitTestKid)
}

func (a *actionFixture) refuseConsume(t *testing.T, worker *pgx.Conn, opID, attemptID, wantCode string) refusal {
	t.Helper()
	return expectRefused(t, worker, wantCode, "P0001",
		`SELECT work.consume_device_permit($1,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6::uuid,$7,$8,$9)`,
		a.org, opID, attemptID, a.deviceID, a.sessionID, a.leaseID, a.fence,
		strings.Repeat("1", 64), permitTestKid)
}

// idOf is the one assertion every prepare answer needs before it is used as a premise:
// callJSON does not fail on a success-shaped body that is missing the id.
func idOf(t *testing.T, out map[string]any, key string) string {
	t.Helper()
	id, _ := out[key].(string)
	if id == "" {
		t.Fatalf("%s returned no %s: %#v", t.Name(), key, out)
	}
	return id
}

// The carrier ruling (bing) exists so both predicates have a per-action input set. This
// pins that prepare writes it, that the classification stored is the SERVER's value, and
// that a device claiming a less strict one is refused rather than believed.
func TestR0bPrepareLandsTheActionCarrierWithTheServerClassification(t *testing.T) {
	a := newActionFixture(t, "org_b3_carrier")
	worker := a.workerConn(t)

	out := a.prepare(t, worker, "tool:1", a.grantClass)
	opID, _ := out["operation_id"].(string)
	if opID == "" {
		t.Fatalf("prepare returned no operation_id: %#v", out)
	}
	if out["attempt_id"] == nil || out["attempt_id"] == "" {
		t.Fatalf("prepare must return the attempt_id consume_device_permit needs: %#v", out)
	}
	if got := a.scalar(t, "SELECT classification FROM work.local_action WHERE operation_id = "+
		quoteLiteral(opID)); got != a.grantClass {
		t.Fatalf("local_action classification = %q, want the grant's %q", got, a.grantClass)
	}
	if got := a.scalar(t, "SELECT action_kind FROM work.local_action WHERE operation_id = "+
		quoteLiteral(opID)); got != "workspace.read" {
		t.Fatalf("action_kind = %q, want workspace.read", got)
	}
	// A replay of the same logical_key and hash returns the same operation and attempt.
	replay := a.prepare(t, worker, "tool:1", a.grantClass)
	if replay["operation_id"] != opID || replay["replayed"] != true {
		t.Fatalf("replay = %#v, want the original operation %s", replay, opID)
	}

	// The cross-check is one-directional: a LESS strict claim than the server's value is
	// refused. With a local_only grant, remote_excerpt_allowed is that less strict claim.
	// A grant already at remote_excerpt_allowed has nothing less strict to claim, so the
	// negative case is only constructible on the local_only side.
	if a.grantClass == "local_only" {
		expectCode(t, worker, "classification_floor_required",
			`SELECT work.prepare_local_operation($1,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6,$7,$8::jsonb)`,
			a.org, a.runID, a.deviceID, a.sessionID, a.leaseID, a.fence, a.checkpointSeq,
			a.actionBody(t, "tool:2", "remote_excerpt_allowed"))
	}
}

// TestR0bPrepareRejectsThePlaceholderSignatureShape proves 0054 reconciled device_signature with
// the real device signature exactly as 0046/0048/0050/0052/0053 did: the internal sha256
// placeholder is now invalid_request and nothing is written. The accepted form is covered by
// every other prepare test in this file, which all sign with the 86-character ES256 shape.
func TestR0bPrepareRejectsThePlaceholderSignatureShape(t *testing.T) {
	a := newActionFixture(t, "org_gw13_prepare_shape")
	worker := a.workerConn(t)
	body := strings.Replace(a.actionBody(t, "tool:shape", a.grantClass),
		`"device_signature":"`+strings.Repeat("2", 86)+`"`,
		`"device_signature":"sha256:`+strings.Repeat("2", 64)+`"`, 1)
	expectCode(t, worker, "invalid_request",
		`SELECT work.prepare_local_operation($1,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6,$7,$8::jsonb)`,
		a.org, a.runID, a.deviceID, a.sessionID, a.leaseID, a.fence, a.checkpointSeq, body)
	if got := a.scalarInt(t, "SELECT count(*) FROM work.local_action WHERE org_id = "+
		quoteLiteral(a.org)); got != 0 {
		t.Fatalf("a shape refusal wrote %d action rows, want 0", got)
	}
}

// Invariant 3, first enforcement point: an unreconciled Operation in this Run blocks a
// new action, and the code is run_has_unreconciled_operation, not execution_unknown.
func TestR0bPrepareBlocksOnAnUnreconciledOperation(t *testing.T) {
	a := newActionFixture(t, "org_b3_unknown")
	worker := a.workerConn(t)
	other := newUUID(t)
	mustExec(t, a.admin, "INSERT INTO work.operation (id, org_id, run_id, logical_key, kind, request_hash, state) VALUES ("+
		quoteLiteral(other)+", "+quoteLiteral(a.org)+", "+quoteLiteral(a.runID)+", 'tool:9#0', 'tool', '"+
		strings.Repeat("7", 64)+"', 'unknown')")

	expectCode(t, worker, "run_has_unreconciled_operation",
		`SELECT work.prepare_local_operation($1,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6,$7,$8::jsonb)`,
		a.org, a.runID, a.deviceID, a.sessionID, a.leaseID, a.fence, a.checkpointSeq,
		a.actionBody(t, "tool:1", a.grantClass))
	// Refused with zero side effects: no Operation, no action row, no Approval.
	if got := a.scalarInt(t, "SELECT count(*) FROM work.local_action WHERE org_id = "+
		quoteLiteral(a.org)); got != 0 {
		t.Fatalf("local_action rows after a refused prepare = %d, want 0", got)
	}
	if got := a.scalarInt(t, "SELECT count(*) FROM work.operation WHERE org_id = "+
		quoteLiteral(a.org)+" AND logical_key = 'tool:1#0'"); got != 0 {
		t.Fatalf("the refused prepare still created an Operation (%d rows)", got)
	}
}

// The single-use authority is the dispatch primary key plus the authorized -> dispatching
// CAS. 0055 made the permit server-minted, so a replay returns the ORIGINAL document and
// jti (§3.3 forbids minting a second jti for the same action), and the CAS can only be spent
// once per (operation, attempt).
func TestR0bPermitIsSingleUseAndOnlyTheCASWinnerDispatches(t *testing.T) {
	a := newActionFixture(t, "org_b3_permit")
	worker := a.workerConn(t)
	out := a.prepare(t, worker, "tool:1", a.grantClass)
	opID, _ := out["operation_id"].(string)
	attemptID, _ := out["attempt_id"].(string)
	// The approval path is exercised separately; here the Operation is authorized so the
	// permit CAS is the thing under test.
	a.authorizeAction(t, opID)

	first := a.consumePermit(t, worker, opID, attemptID)
	if first["command_id"] == nil || first["delivery_state"] != "not_applicable" {
		t.Fatalf("first permit = %#v", first)
	}
	permit, _ := first["permit"].(map[string]any)
	if len(permit) != 28 {
		t.Fatalf("minted permit = %#v, want the closed 28 keys", permit)
	}
	if permit["kid"] != permitTestKid || permit["aud"] != "device-tool" {
		t.Fatalf("minted kid/aud = %#v, want the supplied kid and the tool audience", permit)
	}
	if permit["approval_id"] == nil || permit["decision_revision"] == nil {
		t.Fatalf("an approved action must carry its Approval identity: %#v", permit)
	}
	if permit["destination_id"] != nil {
		t.Fatalf("a workspace.read permit must carry a null destination: %#v", permit)
	}
	// The uint64 fields cross as decimal strings (§3.1), and the timestamps as RFC3339.
	for _, key := range []string{"fence", "generation", "policy_epoch", "access_epoch",
		"grant_revision", "max_bytes"} {
		if _, ok := permit[key].(string); !ok {
			t.Fatalf("permit %s = %#v, want a decimal string", key, permit[key])
		}
	}
	for _, key := range []string{"issued_at", "expires_at"} {
		value, _ := permit[key].(string)
		if _, err := time.Parse(time.RFC3339, value); err != nil {
			t.Fatalf("permit %s = %q, want RFC3339: %v", key, value, err)
		}
	}
	// scope_hash is the server's own recomputation, not a device claim.
	scope := `{"action_kind":"workspace.read","grant_id":"` + a.grantID + `","grant_revision":1,` +
		`"resource_selector_hash":"` + a.selectorHash + `","classification":"` + a.grantClass +
		`","destination_id":null}`
	if got := a.scalar(t, "SELECT work.sha256_text("+quoteLiteral(scope)+")"); permit["scope_hash"] != got {
		t.Fatalf("minted scope_hash = %v, want the recomputed %s", permit["scope_hash"], got)
	}
	// The stored signature is the INTERNAL placeholder; the gateway signs the wire document.
	if sig, _ := permit["signature"].(string); !strings.HasPrefix(sig, "sha256:") || len(sig) != 71 {
		t.Fatalf("stored signature = %q, want the internal sha256 placeholder", sig)
	}

	replay := a.consumePermit(t, worker, opID, attemptID)
	if replay["command_id"] != first["command_id"] || replay["replayed"] != true {
		t.Fatalf("replay = %#v, want the original command %v", replay, first["command_id"])
	}
	if replay["permit_jti"] != first["permit_jti"] {
		t.Fatalf("replay minted a second jti: %v vs %v", replay["permit_jti"], first["permit_jti"])
	}
	replayed, _ := replay["permit"].(map[string]any)
	if replayed["jti"] != permit["jti"] || replayed["signature"] != permit["signature"] {
		t.Fatalf("replay returned a different permit document: %#v", replayed)
	}
	// The stored document is the one the replay returns, byte for byte.
	if got := a.scalar(t, "SELECT (permit = (SELECT permit FROM work.device_dispatch WHERE org_id = "+
		quoteLiteral(a.org)+" AND operation_id = "+quoteLiteral(opID)+"))::text FROM work.device_dispatch "+
		"WHERE org_id = "+quoteLiteral(a.org)+" AND operation_id = "+quoteLiteral(opID)); got != "true" {
		t.Fatalf("stored permit differs from the returned one: %s", got)
	}
	// The CAS is the only door to dispatching: an action that is no longer authorized
	// cannot be dispatched even with its approval decided. A still-pending approval is
	// refused earlier by the approval gate, so it would not measure the CAS at all.
	canceled := a.prepare(t, worker, "tool:2", a.grantClass)
	canceledOp := idOf(t, canceled, "operation_id")
	canceledAttempt := idOf(t, canceled, "attempt_id")
	a.authorizeAction(t, canceledOp)
	mustExec(t, a.admin, "UPDATE work.operation SET state = 'canceled' WHERE id = "+quoteLiteral(canceledOp))
	a.refuseConsume(t, worker, canceledOp, canceledAttempt, "operation_not_authorizable")
	if got := a.scalarInt(t, "SELECT count(*) FROM work.device_dispatch WHERE operation_id = "+
		quoteLiteral(opID)); got != 1 {
		t.Fatalf("dispatch rows = %d, want exactly 1", got)
	}
}

// finish must recompute the operation-set hash itself (O-16) and refuse a mismatch
// without writing any terminal state. The ack carries the server's own expected value.
func TestR0bFinishRefusesAMismatchedOperationSetHash(t *testing.T) {
	a := newActionFixture(t, "org_b3_finish")
	worker := a.workerConn(t)
	finishID := newUUID(t)
	body := `{"outcome":"failed","reason_code":"model_error","final_checkpoint_seq":` +
		fmt.Sprintf("%d", a.checkpointSeq) + `,"final_checkpoint_hash":"` + a.checkpointHash +
		`","receipt_through_seq":0,"final_operation_set_hash":"` + strings.Repeat("e", 64) +
		`","deliverable_versions":[],"device_signature":"` + strings.Repeat("4", 86) + `"}`
	out := callJSON(t, worker,
		`SELECT work.finish_local_run($1,$2::uuid,$3::uuid,$4::uuid,1,$5,$6::jsonb,$7::uuid,$8::uuid)`,
		a.org, a.runID, finishID, a.leaseID, a.fence, body, a.deviceID, a.sessionID)
	if out["state"] != "rejected" || out["code"] != "finish_state_mismatch" {
		t.Fatalf("finish = %#v, want rejected/finish_state_mismatch", out)
	}
	expected := a.scalar(t, "SELECT work.local_operation_set_hash("+quoteLiteral(a.org)+", "+
		quoteLiteral(a.runID)+")")
	if out["expected_operation_set_hash"] != expected {
		t.Fatalf("ack expected hash = %v, want the recomputed %s", out["expected_operation_set_hash"], expected)
	}
	if got := a.scalar(t, "SELECT state FROM work.run WHERE id = "+quoteLiteral(a.runID)); got != "active" {
		t.Fatalf("Run state after a refused finish = %q, want active (no terminal write)", got)
	}
	if got := a.scalarInt(t, "SELECT count(*) FROM work.device_run_finish WHERE run_id = "+
		quoteLiteral(a.runID)+" AND state = 'rejected'"); got != 1 {
		t.Fatalf("rejected finish rows = %d, want 1 (the refusal is evidence too)", got)
	}
	// Replaying the same finish_id returns the same verdict, not a second row.
	replay := callJSON(t, worker,
		`SELECT work.finish_local_run($1,$2::uuid,$3::uuid,$4::uuid,1,$5,$6::jsonb,$7::uuid,$8::uuid)`,
		a.org, a.runID, finishID, a.leaseID, a.fence, body, a.deviceID, a.sessionID)
	if replay["replayed"] != true || replay["state"] != "rejected" {
		t.Fatalf("finish replay = %#v", replay)
	}
}

// The nonce is consumed atomically and is single-use across the organization, so a
// signature for "approve once" cannot be replayed under a different client_request_id.
func TestR0bApprovalDecisionConsumesItsNonceOnce(t *testing.T) {
	a := newActionFixture(t, "org_b3_nonce")
	api := a.apiConn(t)
	worker := a.workerConn(t)
	out := a.prepare(t, worker, "tool:1", a.grantClass)
	opID, _ := out["operation_id"].(string)
	approvalID, _ := out["approval_id"].(string)
	if approvalID == "" {
		t.Fatalf("ask_each prepare produced no approval: %#v", out)
	}
	nonce := "nonce-b3-0001"
	proof := func(approval, op, decision string) string {
		return `{"v":1,"org_id":"` + a.org + `","subject_id":"` + a.subject +
			`","auth_plane":"bearer","auth_epoch":"` +
			a.scalar(t, "SELECT auth_epoch::text FROM work.device WHERE id = "+quoteLiteral(a.deviceID)) +
			`","device_id":"` + a.deviceID + `","session_id":"` + a.sessionID +
			`","approval_id":"` + approval + `","operation_id":"` + op +
			`","params_hash":"` + a.scalar(t, "SELECT params_hash FROM work.approval WHERE id = "+quoteLiteral(approval)) + `","expected_revision":"0",` +
			`"decision":"` + decision + `","remember_readonly":false,"readonly_scope":null,` +
			`"readonly_expires_at":null,"policy_epoch":"` +
			a.scalar(t, "SELECT effective_epoch::text FROM work.local_execution_policy WHERE org_id = "+quoteLiteral(a.org)) +
			`","access_epoch":"` + a.scalar(t, "SELECT admission_access_epoch::text FROM work.run WHERE id = "+quoteLiteral(a.runID)) +
			`","nonce":"` + nonce + `","expires_at":"` +
			time.Now().UTC().Add(10*time.Minute).Format(time.RFC3339) +
			`","signature":"` + strings.Repeat("5", 86) + `"}`
	}
	// Capture the exact proof bytes once: proof() stamps expires_at from time.Now() at
	// second precision, so regenerating it for the replay below could cross a second
	// boundary and change the request_hash, turning the ordinary retry into a false
	// idempotency_key_conflict. The replay must send the identical payload.
	firstProof := proof(approvalID, opID, "approved")
	if !json.Valid([]byte(firstProof)) {
		t.Fatalf("invalid approval proof JSON: %s", firstProof)
	}
	decided := callJSON(t, api,
		`SELECT work.decide_local_approval($1,$2,'bearer',$3,$4::uuid,$5,$6::jsonb)`,
		a.org, a.subject,
		a.scalarInt(t, "SELECT auth_epoch FROM work.device WHERE id = "+quoteLiteral(a.deviceID)),
		approvalID, "req-b3-decide-1", firstProof)
	if decided["decision"] != "approved" {
		t.Fatalf("decision = %#v", decided)
	}
	if got := a.scalar(t, "SELECT state FROM work.operation WHERE id = "+quoteLiteral(opID)); got != "authorized" {
		t.Fatalf("operation state after approval = %q, want authorized", got)
	}
	if got := a.scalar(t, "SELECT nonce FROM work.approval_decision WHERE approval_id = "+
		quoteLiteral(approvalID)); got != nonce {
		t.Fatalf("stored nonce = %q, want %q", got, nonce)
	}
	// The nonce is single-use across the ORGANIZATION, not per approval: a second,
	// still-pending approval decided with the same nonce is a replayed signature.
	second := a.prepare(t, worker, "tool:2", a.grantClass)
	op2, _ := second["operation_id"].(string)
	approval2, _ := second["approval_id"].(string)
	if approval2 == "" {
		t.Fatalf("second prepare produced no approval: %#v", second)
	}
	expectCode(t, api, "approval_nonce_reused",
		`SELECT work.decide_local_approval($1,$2,'bearer',$3,$4::uuid,$5,$6::jsonb)`,
		a.org, a.subject,
		a.scalarInt(t, "SELECT auth_epoch FROM work.device WHERE id = "+quoteLiteral(a.deviceID)),
		approval2, "req-b3-decide-2", proof(approval2, op2, "approved"))
	// The same client_request_id is the ordinary retry and returns the original answer.
	replay := callJSON(t, api,
		`SELECT work.decide_local_approval($1,$2,'bearer',$3,$4::uuid,$5,$6::jsonb)`,
		a.org, a.subject,
		a.scalarInt(t, "SELECT auth_epoch FROM work.device WHERE id = "+quoteLiteral(a.deviceID)),
		approvalID, "req-b3-decide-1", firstProof)
	if replay["replayed"] != true {
		t.Fatalf("same-request replay = %#v", replay)
	}
}

// EV97, first of the two named cases for card (A).
//
// The gate at 0042:932 is implemented-but-unreachable in production today (card E=B left
// device_local as the only destination), which is exactly why it needs a named test rather
// than a prose claim: nothing else exercises the branch, so a regression that deletes or
// inverts it is silent. The three cells here are pairwise, so the refusal names its own
// cause - (no taint, remote) passes and (taint, device_local) passes, and only
// (taint, remote) is refused.
func TestR0bPrepareRefusesANonDeviceDestinationOnceTheRunHasLocalOnlyInput(t *testing.T) {
	a := newActionFixture(t, "org_b3_dest_prepare")
	worker := a.workerConn(t)
	// The predicate is a rank comparison against local_only. With the less strict grant
	// there is no taint that can trip it, so the premise is checked rather than assumed.
	if a.grantClass != "local_only" {
		t.Fatalf("grant classification = %q, want local_only", a.grantClass)
	}
	if got := a.runTaint(t); got != "none" {
		t.Fatalf("a fresh Run already has content-taking actions: %q", got)
	}

	// Cell (no taint, remote): the body shape is acceptable, so a later refusal of the
	// same shape can only be about the taint.
	out := a.prepareBody(t, worker, a.modelActionBody(t, "model:remote:1",
		"model.send_remote", "org_remote"))
	firstOp := idOf(t, out, "operation_id")
	if got := a.scalar(t, "SELECT destination_id FROM work.local_action WHERE org_id = "+
		quoteLiteral(a.org)+" AND operation_id = "+quoteLiteral(firstOp)); got != "org_remote" {
		t.Fatalf("stored destination = %q, want org_remote", got)
	}

	// Land the taint, then re-check it from the gate's own input set.
	a.prepare(t, worker, "tool:1", a.grantClass)
	if got := a.runTaint(t); got != "workspace.read:local_only" {
		t.Fatalf("run taint = %q, want the local_only workspace.read to be visible", got)
	}

	actions := countRows(t, a.admin, "SELECT count(*) FROM work.local_action WHERE org_id = "+
		quoteLiteral(a.org))
	ops := countRows(t, a.admin, "SELECT count(*) FROM work.operation WHERE org_id = "+
		quoteLiteral(a.org))
	refused := a.refusePrepareBody(t, worker, a.modelActionBody(t, "model:remote:2",
		"model.send_remote", "org_remote"), "destination_not_allowed_for_local_only")
	if refused.code != "destination_not_allowed_for_local_only" {
		t.Fatalf("refusal code = %q", refused.code)
	}
	// Zero side effects: gate (A) sits before every write in prepare, so a refusal may
	// not leave an Operation, an action carrier or an Approval behind.
	if got := countRows(t, a.admin, "SELECT count(*) FROM work.local_action WHERE org_id = "+
		quoteLiteral(a.org)); got != actions {
		t.Fatalf("local_action rows moved %d -> %d on a refused prepare", actions, got)
	}
	if got := countRows(t, a.admin, "SELECT count(*) FROM work.operation WHERE org_id = "+
		quoteLiteral(a.org)); got != ops {
		t.Fatalf("operation rows moved %d -> %d on a refused prepare", ops, got)
	}
	if got := countRows(t, a.admin, "SELECT count(*) FROM work.operation WHERE org_id = "+
		quoteLiteral(a.org)+" AND logical_key = 'model:remote:2#0'"); got != 0 {
		t.Fatalf("the refused action still created %d Operation rows", got)
	}

	// Cell (taint, device_local): the destination is what the gate objects to, not the
	// model kind, not the grant and not the Run state the first refusal left behind.
	ctrl := a.prepareBody(t, worker, a.modelActionBody(t, "model:local:1",
		"model.send_device_local", "device_local"))
	ctrlOp := idOf(t, ctrl, "operation_id")
	if ctrl["replayed"] == true {
		t.Fatalf("the device_local control replayed an earlier action: %#v", ctrl)
	}
	if got := a.scalar(t, "SELECT destination_id FROM work.local_action WHERE org_id = "+
		quoteLiteral(a.org)+" AND operation_id = "+quoteLiteral(ctrlOp)); got != "device_local" {
		t.Fatalf("control stored destination = %q, want device_local", got)
	}
}

// EV97, second of the two. The same predicate is re-evaluated at 0042:1462 from the
// stored action row, because the taint can arrive after prepare: the device may hold an
// authorized, un-dispatched action across a workspace.read. This test is the only thing
// that proves the second reading is a reading - 0055 mints the permit from the server's
// own row, so nothing device-claimed is consulted here.
func TestR0bPermitConsumptionReChecksTheDestinationFromServerFacts(t *testing.T) {
	a := newActionFixture(t, "org_b3_dest_permit")
	worker := a.workerConn(t)
	if a.grantClass != "local_only" {
		t.Fatalf("grant classification = %q, want local_only", a.grantClass)
	}
	if got := a.scalar(t, `SELECT has_function_privilege('work_worker',
		'work.consume_device_permit_unfiltered(text,uuid,uuid,uuid,uuid,uuid,bigint,text,text)', 'EXECUTE')::text`); got != "false" {
		t.Fatalf("work_worker can bypass the destination wrapper through the unfiltered function")
	}

	// Prepare the remote model action while the Run is clean: gate (A) at prepare does not
	// fire, which is the whole reason a second enforcement point exists.
	out := a.prepareBody(t, worker, a.modelActionBody(t, "model:remote:1",
		"model.send_remote", "org_remote"))
	opID := idOf(t, out, "operation_id")
	attemptID := idOf(t, out, "attempt_id")
	reservationID := reserveDeviceModelQuota(t, a, opID)
	if got := a.runTaint(t); got != "none" {
		t.Fatalf("the remote action should not have tainted its own Run: %q", got)
	}

	a.prepare(t, worker, "tool:1", a.grantClass)
	if got := a.runTaint(t); got != "workspace.read:local_only" {
		t.Fatalf("run taint = %q, want the local_only workspace.read to be visible", got)
	}

	a.authorizeAction(t, opID)
	refused := callJSON(t, worker,
		`SELECT work.consume_device_permit($1,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6::uuid,$7,$8,$9)`,
		a.org, opID, attemptID, a.deviceID, a.sessionID, a.leaseID, a.fence,
		strings.Repeat("1", 64), permitTestKid)
	if refused["status"] != "refused" ||
		refused["code"] != "destination_not_allowed_for_local_only" ||
		refused["operation_id"] != opID || refused["dispatch_attempt_id"] != attemptID {
		t.Fatalf("destination refusal = %#v", refused)
	}

	// EV118 R12A-14: the refusal is durable, not a heartbeat retry. No dispatch is
	// written, the Operation is canceled, and its held reservation is released.
	if got := countRows(t, a.admin, "SELECT count(*) FROM work.device_dispatch WHERE org_id = "+
		quoteLiteral(a.org)+" AND operation_id = "+quoteLiteral(opID)); got != 0 {
		t.Fatalf("a refused permit still wrote %d dispatch rows", got)
	}
	if got := a.scalar(t, "SELECT state FROM work.operation WHERE org_id = "+
		quoteLiteral(a.org)+" AND id = "+quoteLiteral(opID)); got != "canceled" {
		t.Fatalf("operation state after the refused permit = %q, want canceled", got)
	}
	if got := a.scalar(t, "SELECT state FROM work.quota_reservation WHERE org_id = "+
		quoteLiteral(a.org)+" AND id = "+quoteLiteral(reservationID)); got != "released" {
		t.Fatalf("reservation state after the refused permit = %q, want released", got)
	}
	claimed := callJSON(t, worker,
		`SELECT work.claim_pending_device_commands($1,$2::uuid,$3::uuid,$4)`,
		a.org, a.deviceID, a.sessionID, permitTestKid)
	if commands, _ := claimed["commands"].([]any); len(commands) != 0 {
		t.Fatalf("destination-refused action remained claimable: %#v", claimed)
	}

	// Positive control: with the same taint and the same lease, a device_local model action
	// does get its command. Without this, an unconditional RAISE earlier in the function
	// would make the negative case pass for the wrong reason.
	ctrl := a.prepareBody(t, worker, a.modelActionBody(t, "model:local:1",
		"model.send_device_local", "device_local"))
	ctrlOp := idOf(t, ctrl, "operation_id")
	ctrlAttempt := idOf(t, ctrl, "attempt_id")
	a.authorizeAction(t, ctrlOp)
	got := a.consumePermit(t, worker, ctrlOp, ctrlAttempt)
	if idOf(t, got, "command_id") == "" || got["delivery_state"] != "not_applicable" {
		t.Fatalf("device_local permit under the same taint = %#v", got)
	}
	if n := countRows(t, a.admin, "SELECT count(*) FROM work.device_dispatch WHERE org_id = "+
		quoteLiteral(a.org)+" AND operation_id = "+quoteLiteral(ctrlOp)); n != 1 {
		t.Fatalf("dispatch rows for the control = %d, want exactly 1", n)
	}
}

func TestR0bSupersedeBucketsAreIndependentAndSixthActiveIsRefused(t *testing.T) {
	a := newActionFixture(t, "org_r0b_supersede_buckets")
	worker := a.workerConn(t)
	old := idOf(t, a.prepare(t, worker, "tool:budget", a.grantClass), "operation_id")
	reservationID := reserveDeviceModelQuota(t, a, old)
	reasons := []string{
		"approval_expired", "approval_expired", "approval_expired",
		"reauthorized", "reauthorized",
		"tool_params_changed", "tool_params_changed", "tool_params_changed",
		"tool_params_changed", "tool_params_changed",
	}
	for index, reason := range reasons {
		fields := []string{"none"}
		switch reason {
		case "reauthorized":
			fields = []string{"grant"}
		case "tool_params_changed":
			fields = []string{"params"}
		}
		out := a.prepareSupersede(t, worker, old, reason, fields)
		newOperation := idOf(t, out, "operation_id")
		if newOperation == old {
			t.Fatalf("supersede %d reused old Operation %s", index, old)
		}
		if got := a.scalar(t, "SELECT state FROM work.operation WHERE org_id = "+
			quoteLiteral(a.org)+" AND id = "+quoteLiteral(old)); got != "canceled" {
			t.Fatalf("supersede %d old Operation state = %q, want canceled", index, got)
		}
		if got := a.scalar(t, "SELECT status FROM work.approval a JOIN work.approval_operation ao "+
			"ON ao.org_id=a.org_id AND ao.approval_id=a.id WHERE ao.org_id = "+
			quoteLiteral(a.org)+" AND ao.operation_id = "+quoteLiteral(old)); got != "expired" {
			t.Fatalf("supersede %d old Approval state = %q, want expired", index, got)
		}
		if index == 0 {
			if got := a.scalar(t, "SELECT state FROM work.quota_reservation WHERE org_id = "+
				quoteLiteral(a.org)+" AND id = "+quoteLiteral(reservationID)); got != "released" {
				t.Fatalf("held reservation after supersede = %q, want released", got)
			}
		}
		if got := a.scalarInt(t, "SELECT supersede_no FROM work.operation WHERE org_id = "+
			quoteLiteral(a.org)+" AND id = "+quoteLiteral(newOperation)); got != index+1 {
			t.Fatalf("supersede %d number = %d, want %d", index, got, index+1)
		}
		old = newOperation
	}
	for reason, want := range map[string]int{
		"tool_params_changed": 5,
		"approval_expired":    3,
		"reauthorized":        2,
		"source_changed":      0,
		"resend_undelivered":  0,
		"workspace_rebound":   0,
	} {
		if got := a.scalarInt(t, "SELECT count(*) FROM work.operation WHERE org_id = "+
			quoteLiteral(a.org)+" AND run_id = "+quoteLiteral(a.runID)+
			" AND supersede_reason = "+quoteLiteral(reason)); got != want {
			t.Fatalf("%s count = %d, want %d", reason, got, want)
		}
	}
	before := a.scalarInt(t, "SELECT count(*) FROM work.operation WHERE org_id = "+
		quoteLiteral(a.org)+" AND run_id = "+quoteLiteral(a.runID))
	body := a.supersedeBody(t, old, "tool_params_changed", bareDocHash(t, "sixth"), []string{"params"})
	overflow := a.prepareBody(t, worker, body)
	if overflow["error"] != "supersede_limit_exceeded" || overflow["wait_reason"] != "input" {
		t.Fatalf("active overflow result = %#v", overflow)
	}
	if after := a.scalarInt(t, "SELECT count(*) FROM work.operation WHERE org_id = "+
		quoteLiteral(a.org)+" AND run_id = "+quoteLiteral(a.runID)); after != before {
		t.Fatalf("sixth active supersede created an Operation: before=%d after=%d", before, after)
	}
	if got := a.scalar(t, "SELECT state || '/' || wait_reason FROM work.run WHERE org_id = "+
		quoteLiteral(a.org)+" AND id = "+quoteLiteral(a.runID)); got != "waiting/input" {
		t.Fatalf("Run after active overflow = %q, want waiting/input", got)
	}
}

func TestR0bPassiveSupersedeLimitsDoNotConsumeTheActiveBucket(t *testing.T) {
	for _, reason := range []string{"approval_expired", "source_changed"} {
		t.Run(reason, func(t *testing.T) {
			a := newActionFixture(t, "org_r0b_passive_"+reason)
			worker := a.workerConn(t)
			old := idOf(t, a.prepare(t, worker, "tool:passive", a.grantClass), "operation_id")
			fields := []string{"none"}
			if reason == "source_changed" {
				fields = []string{"source_identity"}
			}
			for range 3 {
				old = idOf(t, a.prepareSupersede(t, worker, old, reason, fields), "operation_id")
			}
			body := a.supersedeBody(t, old, reason, bareDocHash(t, reason+"overflow"), fields)
			a.refusePrepareBody(t, worker, body, "supersede_not_allowed")
			if got := a.scalarInt(t, "SELECT count(*) FROM work.operation WHERE org_id = "+
				quoteLiteral(a.org)+" AND run_id = "+quoteLiteral(a.runID)+
				" AND supersede_reason IN ('workspace_rebound','tool_params_changed')"); got != 0 {
				t.Fatalf("passive overflow consumed the active bucket: %d", got)
			}
		})
	}

	t.Run("resend_undelivered", func(t *testing.T) {
		a := newActionFixture(t, "org_r0b_passive_resend")
		worker := a.workerConn(t)
		old := idOf(t, a.prepare(t, worker, "tool:resend", a.grantClass), "operation_id")
		a.authorizeAction(t, old)
		mustExec(t, a.admin, "UPDATE work.operation SET state='dispatching' WHERE org_id = "+
			quoteLiteral(a.org)+" AND id = "+quoteLiteral(old))
		mustExec(t, a.admin, "UPDATE work.operation SET state='succeeded' WHERE org_id = "+
			quoteLiteral(a.org)+" AND id = "+quoteLiteral(old))
		withoutProof := a.supersedeBody(t, old, "resend_undelivered",
			bareDocHash(t, "resend-without-proof"), []string{"none"})
		a.refusePrepareBody(t, worker, withoutProof, "supersede_not_allowed")
		mustExec(t, a.admin, fmt.Sprintf(`
			INSERT INTO work.device_dispatch
			  (org_id,operation_id,attempt_id,device_id,session_id,journal_epoch,
			   command_id,permit_jti,request_hash,fence,expires_at,delivery_state,permit)
			SELECT la.org_id,la.operation_id,la.attempt_id,%s,%s,
			       s.journal_epoch,gen_random_uuid(),gen_random_uuid(),la.request_hash,%d,
			       now() + interval '1 minute','undelivered',
			       (SELECT jsonb_object_agg(k, null) FROM unnest(ARRAY[
			         'v','aud','kid','jti','org_id','subject_id','device_id','session_id',
			         'agent_instance_id','boot_id','generation','run_id','operation_id',
			         'dispatch_attempt_id','request_hash','fence','policy_epoch','access_epoch',
			         'grant_id','grant_revision','approval_id','decision_revision','scope_hash',
			         'destination_id','max_bytes','issued_at','expires_at','signature']) AS k)
			FROM work.local_action la
			JOIN work.device_session s ON s.org_id=la.org_id AND s.id=%s
			WHERE la.org_id=%s AND la.operation_id=%s
		`, quoteLiteral(a.deviceID), quoteLiteral(a.sessionID), a.fence,
			quoteLiteral(a.sessionID), quoteLiteral(a.org), quoteLiteral(old)))
		original := old
		old = idOf(t, a.prepareSupersede(t, worker, old, "resend_undelivered", []string{"none"}),
			"operation_id")
		if got := a.scalar(t, "SELECT state FROM work.operation WHERE org_id = "+
			quoteLiteral(a.org)+" AND id = "+quoteLiteral(original)); got != "succeeded" {
			t.Fatalf("resend changed the settled old Operation to %q", got)
		}
		body := a.supersedeBody(t, old, "resend_undelivered", bareDocHash(t, "resend-overflow"),
			[]string{"none"})
		a.refusePrepareBody(t, worker, body, "supersede_not_allowed")
		if got := a.scalarInt(t, "SELECT count(*) FROM work.operation WHERE org_id = "+
			quoteLiteral(a.org)+" AND run_id = "+quoteLiteral(a.runID)+
			" AND supersede_reason IN ('workspace_rebound','tool_params_changed')"); got != 0 {
			t.Fatalf("resend overflow consumed the active bucket: %d", got)
		}
	})
}

func TestR0bSupersedeAssertionRejectsChangedFieldsOutsideTheClosedSet(t *testing.T) {
	cases := []struct {
		name   string
		reason string
		fields []string
	}{
		{"destination is not a changed field", "tool_params_changed", []string{"destination"}},
		{"unknown field", "tool_params_changed", []string{"provider"}},
		{"empty set", "tool_params_changed", []string{}},
		{"duplicate field", "tool_params_changed", []string{"params", "params"}},
		{"reason mismatch", "source_changed", []string{"params"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newActionFixture(t, "org_r0b_changed_"+newUUID(t))
			worker := a.workerConn(t)
			old := idOf(t, a.prepare(t, worker, "tool:changed", a.grantClass), "operation_id")
			before := a.scalarInt(t, "SELECT count(*) FROM work.operation WHERE org_id = "+
				quoteLiteral(a.org)+" AND run_id = "+quoteLiteral(a.runID))
			body := a.supersedeBody(t, old, tc.reason, bareDocHash(t, tc.name), tc.fields)
			a.refusePrepareBody(t, worker, body, "supersede_not_allowed")
			if got := a.scalarInt(t, "SELECT count(*) FROM work.operation WHERE org_id = "+
				quoteLiteral(a.org)+" AND run_id = "+quoteLiteral(a.runID)); got != before {
				t.Fatalf("refused assertion created Operations: before=%d after=%d", before, got)
			}
		})
	}
}

func TestR0bWorkspaceReboundRequiresSuccessionAndRejectsReauthorizedMislabel(t *testing.T) {
	a := newActionFixture(t, "org_r0b_rebound_label")
	worker := a.workerConn(t)
	old := idOf(t, a.prepare(t, worker, "tool:rebound", a.grantClass), "operation_id")
	newGrant := newUUID(t)
	mustExec(t, a.admin, fmt.Sprintf(`
		INSERT INTO work.workspace_grant
		  (org_id,id,device_id,session_id,owner_subject_id,boot_id,root_ref,root_identity_hash,
		   allowed_tools,classification,matched_rule_index,grant_revision,expires_at,state,
		   client_request_id,request_hash,revision)
		SELECT org_id,%s,device_id,session_id,owner_subject_id,boot_id,gen_random_uuid(),
		       root_identity_hash,allowed_tools,classification,matched_rule_index,grant_revision+1,
		       expires_at,state,client_request_id || '-' || %s,request_hash,revision+1
		FROM work.workspace_grant WHERE org_id=%s AND id=%s;
		INSERT INTO work.workspace_grant_succession
		  (org_id,run_id,old_grant_id,new_grant_id,proof_hash,binding_revision,client_request_id,request_hash)
		VALUES (%s,%s,%s,%s,%s,2,%s,%s);
	`, quoteLiteral(newGrant), quoteLiteral(newGrant), quoteLiteral(a.org), quoteLiteral(a.grantID),
		quoteLiteral(a.org), quoteLiteral(a.runID), quoteLiteral(a.grantID), quoteLiteral(newGrant),
		quoteLiteral(strings.Repeat("a", 64)), quoteLiteral("req-succession-"+newGrant),
		quoteLiteral(strings.Repeat("b", 64))))

	mislabeled := a.supersedeBody(t, old, "reauthorized", bareDocHash(t, "mislabel"), []string{"grant"})
	var mislabeledBody map[string]any
	if err := json.Unmarshal([]byte(mislabeled), &mislabeledBody); err != nil {
		t.Fatal(err)
	}
	mislabeledBody["grant_id"] = newGrant
	mislabeledBody["grant_revision"] = "2"
	mislabeledJSON, err := json.Marshal(mislabeledBody)
	if err != nil {
		t.Fatal(err)
	}
	a.refusePrepareBody(t, worker, string(mislabeledJSON), "supersede_not_allowed")

	valid := a.supersedeBody(t, old, "workspace_rebound", bareDocHash(t, "rebound"),
		[]string{"grant", "entry_ref"})
	var validBody map[string]any
	if err := json.Unmarshal([]byte(valid), &validBody); err != nil {
		t.Fatal(err)
	}
	validBody["grant_id"] = newGrant
	validBody["grant_revision"] = "2"
	validJSON, err := json.Marshal(validBody)
	if err != nil {
		t.Fatal(err)
	}
	out := a.prepareBody(t, worker, string(validJSON))
	if got := a.scalar(t, "SELECT supersede_reason FROM work.operation WHERE org_id = "+
		quoteLiteral(a.org)+" AND id = "+quoteLiteral(idOf(t, out, "operation_id"))); got != "workspace_rebound" {
		t.Fatalf("valid rebound reason = %q", got)
	}
}

func TestR0bSupersedeNeverConsumesReadonlyAutoApproval(t *testing.T) {
	a := newActionFixture(t, "org_r0b_supersede_readonly")
	worker := a.workerConn(t)
	old := idOf(t, a.prepare(t, worker, "tool:readonly", a.grantClass), "operation_id")
	readonlyID := newUUID(t)
	mustExec(t, a.admin, `INSERT INTO work.readonly_approval_grant
		(org_id,id,owner_subject_id,run_id,device_id,workspace_grant_id,grant_revision,
		 tool_set,resource_selector_hash,policy_epoch,access_epoch,expires_at,status)
		VALUES (`+quoteLiteral(a.org)+`, `+quoteLiteral(readonlyID)+`, `+quoteLiteral(a.subject)+`, `+
		quoteLiteral(a.runID)+`, `+quoteLiteral(a.deviceID)+`, `+quoteLiteral(a.grantID)+`, 1,
		 ARRAY['workspace.read'], `+quoteLiteral(a.selectorHash)+`, 1, 0,
		 now() + interval '1 hour', 'active')`)
	out := a.prepareSupersede(t, worker, old, "tool_params_changed", []string{"params"})
	if out["auto_approved"] != false || out["state"] != "waiting_approval" || out["approval_id"] == nil {
		t.Fatalf("supersede bypassed fresh approval through readonly grant: %#v", out)
	}
	if got := a.scalarInt(t, "SELECT consumed_count FROM work.readonly_approval_grant WHERE org_id = "+
		quoteLiteral(a.org)+" AND id = "+quoteLiteral(readonlyID)); got != 0 {
		t.Fatalf("supersede consumed readonly grant %d times", got)
	}
}

func TestR0bReadonlyGrantMissesReturnToAskEach(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(policyEpoch, accessEpoch int, selector string) (string, string, string)
	}{
		{
			name: "matching positive control",
			mutate: func(policyEpoch, accessEpoch int, selector string) (string, string, string) {
				return selector, fmt.Sprint(policyEpoch), fmt.Sprint(accessEpoch)
			},
		},
		{
			name: "selector subtree mismatch",
			mutate: func(policyEpoch, accessEpoch int, _ string) (string, string, string) {
				return strings.Repeat("d", 64), fmt.Sprint(policyEpoch), fmt.Sprint(accessEpoch)
			},
		},
		{
			name: "policy epoch mismatch",
			mutate: func(policyEpoch, accessEpoch int, selector string) (string, string, string) {
				return selector, fmt.Sprint(policyEpoch + 1), fmt.Sprint(accessEpoch)
			},
		},
		{
			name: "access epoch mismatch",
			mutate: func(policyEpoch, accessEpoch int, selector string) (string, string, string) {
				return selector, fmt.Sprint(policyEpoch), fmt.Sprint(accessEpoch + 1)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newActionFixture(t, "org_r0b_readonly_miss_"+newUUID(t))
			worker := a.workerConn(t)
			policyEpoch := a.scalarInt(t, "SELECT effective_epoch FROM work.local_execution_policy WHERE org_id = "+quoteLiteral(a.org))
			accessEpoch := a.scalarInt(t, "SELECT admission_access_epoch FROM work.run WHERE id = "+quoteLiteral(a.runID))
			selector, grantPolicyEpoch, grantAccessEpoch := tc.mutate(policyEpoch, accessEpoch, a.selectorHash)
			readonlyID := newUUID(t)
			mustExec(t, a.admin, fmt.Sprintf(`
				INSERT INTO work.readonly_approval_grant
				  (org_id,id,owner_subject_id,run_id,device_id,workspace_grant_id,grant_revision,
				   tool_set,resource_selector_hash,policy_epoch,access_epoch,expires_at,status)
				VALUES (%s,%s,%s,%s,%s,%s,1,ARRAY['workspace.read'],%s,%s,%s,
				        now() + interval '1 hour','active');
			`, quoteLiteral(a.org), quoteLiteral(readonlyID), quoteLiteral(a.subject),
				quoteLiteral(a.runID), quoteLiteral(a.deviceID), quoteLiteral(a.grantID),
				quoteLiteral(selector), grantPolicyEpoch, grantAccessEpoch))

			out := a.prepare(t, worker, "tool:readonly", a.grantClass)
			opID := idOf(t, out, "operation_id")
			if tc.name == "matching positive control" {
				if out["auto_approved"] != true || out["state"] != "authorized" || out["approval_id"] != nil {
					t.Fatalf("matching readonly grant did not auto-approve: %#v", out)
				}
				if got := a.scalarInt(t, "SELECT consumed_count FROM work.readonly_approval_grant WHERE org_id = "+
					quoteLiteral(a.org)+" AND id = "+quoteLiteral(readonlyID)); got != 1 {
					t.Fatalf("matching grant consumed_count = %d, want 1", got)
				}
				if got := a.scalarInt(t, "SELECT count(*) FROM work.audit_event WHERE org_id = "+
					quoteLiteral(a.org)+" AND action = 'operation.auto_approved' AND target_id = "+quoteLiteral(opID)); got != 1 {
					t.Fatalf("matching auto-approval audits = %d, want 1", got)
				}
				return
			}

			if out["auto_approved"] != false || out["state"] != "waiting_approval" || out["approval_id"] == nil {
				t.Fatalf("readonly miss did not return to ask-each: %#v", out)
			}
			if got := a.scalarInt(t, "SELECT consumed_count FROM work.readonly_approval_grant WHERE org_id = "+
				quoteLiteral(a.org)+" AND id = "+quoteLiteral(readonlyID)); got != 0 {
				t.Fatalf("readonly miss consumed grant %d times", got)
			}
			if got := a.scalarInt(t, "SELECT count(*) FROM work.audit_event WHERE org_id = "+
				quoteLiteral(a.org)+" AND action = 'operation.auto_approved' AND target_id = "+quoteLiteral(opID)); got != 0 {
				t.Fatalf("readonly miss wrote %d auto-approval audits", got)
			}
			if got := a.scalar(t, "SELECT state || '/' || wait_reason FROM work.run WHERE id = "+quoteLiteral(a.runID)); got != "waiting/approval" {
				t.Fatalf("readonly miss Run = %s, want waiting/approval", got)
			}
		})
	}

	t.Run("expired", func(t *testing.T) {
		a := newActionFixture(t, "org_r0b_readonly_expired")
		worker := a.workerConn(t)
		policyEpoch := a.scalarInt(t, "SELECT effective_epoch FROM work.local_execution_policy WHERE org_id = "+quoteLiteral(a.org))
		accessEpoch := a.scalarInt(t, "SELECT admission_access_epoch FROM work.run WHERE id = "+quoteLiteral(a.runID))
		readonlyID := newUUID(t)
		mustExec(t, a.admin, fmt.Sprintf(`
			INSERT INTO work.readonly_approval_grant
			  (org_id,id,owner_subject_id,run_id,device_id,workspace_grant_id,grant_revision,
			   tool_set,resource_selector_hash,policy_epoch,access_epoch,expires_at,status,created_at)
			VALUES (%s,%s,%s,%s,%s,%s,1,ARRAY['workspace.read'],%s,%s,%s,
			        now() - interval '1 hour','active',now() - interval '2 hours');
		`, quoteLiteral(a.org), quoteLiteral(readonlyID), quoteLiteral(a.subject),
			quoteLiteral(a.runID), quoteLiteral(a.deviceID), quoteLiteral(a.grantID),
			quoteLiteral(a.selectorHash), fmt.Sprint(policyEpoch), fmt.Sprint(accessEpoch)))
		out := a.prepare(t, worker, "tool:readonly", a.grantClass)
		if out["auto_approved"] != false || out["state"] != "waiting_approval" || out["approval_id"] == nil {
			t.Fatalf("expired readonly grant did not return to ask-each: %#v", out)
		}
		if got := a.scalarInt(t, "SELECT consumed_count FROM work.readonly_approval_grant WHERE org_id = "+
			quoteLiteral(a.org)+" AND id = "+quoteLiteral(readonlyID)); got != 0 {
			t.Fatalf("expired grant consumed_count = %d, want 0", got)
		}
	})
}

func TestR0bWorkspaceRebindLeavesDispatchedStepForReceiptReconciliation(t *testing.T) {
	a := newActionFixture(t, "org_r0b_rebind_dispatched")
	worker := a.workerConn(t)
	out := a.prepare(t, worker, "tool:dispatched", a.grantClass)
	operation := idOf(t, out, "operation_id")
	attempt := idOf(t, out, "attempt_id")
	a.authorizeAction(t, operation)
	a.consumePermit(t, worker, operation, attempt)
	oldGrant := a.grantID

	newGrant := a.rebindWorkspace(t)
	if got := a.scalar(t, "SELECT state FROM work.operation WHERE id = "+quoteLiteral(operation)); got != "dispatching" {
		t.Fatalf("rebind changed dispatched Operation to %s", got)
	}
	if got := a.scalar(t, "SELECT grant_id::text FROM work.local_action WHERE operation_id = "+
		quoteLiteral(operation)); got != oldGrant {
		t.Fatalf("rebind rewrote historical dispatch grant to %s", got)
	}
	body := a.supersedeBody(t, operation, "workspace_rebound", bareDocHash(t, "dispatched-rebound"),
		[]string{"grant", "entry_ref"})
	a.refusePrepareBody(t, worker, body, "supersede_not_allowed")
	if got := a.scalarInt(t, "SELECT count(*) FROM work.operation WHERE org_id = "+
		quoteLiteral(a.org)+" AND supersedes_operation_id = "+quoteLiteral(operation)); got != 0 {
		t.Fatalf("dispatched rebind fabricated %d replacements", got)
	}

	receipt, journal := reviewReceipt(t, a, operation, attempt, a.sessionID)
	recorded := reviewRecord(t, a, a.deviceID, journal, receipt)
	if conflicts, ok := recorded["conflicts"].([]any); !ok || len(conflicts) != 0 {
		t.Fatalf("late post-rebind receipt conflicts = %#v", recorded)
	}
	if rows, ok := recorded["recorded"].([]any); !ok || len(rows) != 1 {
		t.Fatalf("late post-rebind receipt recorded = %#v", recorded)
	}
	if got := a.scalar(t, "SELECT state FROM work.operation WHERE id = "+quoteLiteral(operation)); got != "succeeded" {
		t.Fatalf("late receipt Operation state = %s, want succeeded", got)
	}
	if got := a.scalarInt(t, "SELECT count(*) FROM work.device_dispatch WHERE operation_id = "+
		quoteLiteral(operation)); got != 1 {
		t.Fatalf("historical dispatch rows = %d, want 1", got)
	}
	if got := a.scalar(t, "SELECT state FROM work.workspace_grant WHERE id = "+quoteLiteral(oldGrant)); got != "succeeded" {
		t.Fatalf("old grant after reconciliation = %s", got)
	}
	if got := a.scalar(t, "SELECT state FROM work.workspace_grant WHERE id = "+quoteLiteral(newGrant)); got != "active" {
		t.Fatalf("new grant after reconciliation = %s", got)
	}
}

func TestR0bWorkspaceRebindThreeStateChainAndReadonlySuccession(t *testing.T) {
	a := newActionFixture(t, "org_r0b_rebind_three_state")
	worker := a.workerConn(t)
	oldGrant := a.grantID
	oldReadonlyID := newUUID(t)

	authorizedOld := idOf(t, a.prepare(t, worker, "tool:authorized", a.grantClass), "operation_id")
	a.authorizeAction(t, authorizedOld)
	pendingOut := a.prepare(t, worker, "tool:pending", a.grantClass)
	pendingOld := idOf(t, pendingOut, "operation_id")
	pendingApproval := idOf(t, pendingOut, "approval_id")
	if got := a.scalar(t, "SELECT state FROM work.operation WHERE id = "+quoteLiteral(authorizedOld)); got != "authorized" {
		t.Fatalf("authorized premise = %s", got)
	}
	if got := a.scalar(t, "SELECT state FROM work.operation WHERE id = "+quoteLiteral(pendingOld)); got != "waiting_approval" {
		t.Fatalf("pending premise = %s", got)
	}
	mustExec(t, a.admin, fmt.Sprintf(`
		INSERT INTO work.readonly_approval_grant
		  (org_id,id,owner_subject_id,run_id,device_id,workspace_grant_id,grant_revision,
		   tool_set,resource_selector_hash,policy_epoch,access_epoch,expires_at,status)
		VALUES (%s,%s,%s,%s,%s,%s,1,ARRAY['workspace.read'],%s,1,0,
		        now() + interval '1 hour','active');
	`, quoteLiteral(a.org), quoteLiteral(oldReadonlyID), quoteLiteral(a.subject),
		quoteLiteral(a.runID), quoteLiteral(a.deviceID), quoteLiteral(oldGrant),
		quoteLiteral(a.selectorHash)))

	newGrant := a.rebindWorkspace(t)
	if got := a.scalar(t, "SELECT state FROM work.operation WHERE id = "+quoteLiteral(authorizedOld)); got != "authorized" {
		t.Fatalf("rebind changed authorized Operation to %s", got)
	}
	if got := a.scalar(t, "SELECT state FROM work.operation WHERE id = "+quoteLiteral(pendingOld)); got != "waiting_approval" {
		t.Fatalf("rebind changed pending Operation to %s", got)
	}
	if got := a.scalar(t, "SELECT status FROM work.approval WHERE id = "+quoteLiteral(pendingApproval)); got != "pending" {
		t.Fatalf("rebind changed pending Approval to %s", got)
	}
	if got := a.scalar(t, "SELECT state FROM work.workspace_grant WHERE id = "+quoteLiteral(oldGrant)); got != "succeeded" {
		t.Fatalf("old grant state = %s, want succeeded", got)
	}
	if got := a.scalar(t, "SELECT state FROM work.workspace_grant WHERE id = "+quoteLiteral(newGrant)); got != "active" {
		t.Fatalf("new grant state = %s, want active", got)
	}
	if got := a.scalar(t, "SELECT status FROM work.readonly_approval_grant WHERE id = "+quoteLiteral(oldReadonlyID)); got != "invalidated" {
		t.Fatalf("old readonly grant status = %s, want invalidated", got)
	}
	if got := a.scalarInt(t, "SELECT count(*) FROM work.workspace_grant_succession WHERE org_id = "+
		quoteLiteral(a.org)+" AND run_id = "+quoteLiteral(a.runID)+" AND old_grant_id = "+
		quoteLiteral(oldGrant)+" AND new_grant_id = "+quoteLiteral(newGrant)); got != 1 {
		t.Fatalf("server-written succession rows = %d, want 1", got)
	}

	authorizedOut := a.prepareSupersede(t, worker, authorizedOld,
		"workspace_rebound", []string{"grant", "entry_ref"})
	authorizedReplacement := idOf(t, authorizedOut, "operation_id")
	authorizedApproval := idOf(t, authorizedOut, "approval_id")
	pendingReplacement := idOf(t, a.prepareSupersede(t, worker, pendingOld,
		"workspace_rebound", []string{"grant", "entry_ref"}), "operation_id")
	for _, oldOperation := range []string{authorizedOld, pendingOld} {
		if got := a.scalar(t, "SELECT state FROM work.operation WHERE id = "+quoteLiteral(oldOperation)); got != "canceled" {
			t.Fatalf("old Operation %s state = %s, want canceled", oldOperation, got)
		}
	}
	for _, replacement := range []string{authorizedReplacement, pendingReplacement} {
		if got := a.scalar(t, "SELECT state || '/' || supersede_reason || '/' || supersede_no::text FROM work.operation WHERE id = "+
			quoteLiteral(replacement)); got != "waiting_approval/workspace_rebound/1" {
			t.Fatalf("replacement %s shape = %s", replacement, got)
		}
		if got := a.scalar(t, "SELECT grant_id::text FROM work.local_action WHERE operation_id = "+
			quoteLiteral(replacement)); got != newGrant {
			t.Fatalf("replacement %s grant = %s, want %s", replacement, got, newGrant)
		}
		if got := a.scalarInt(t, "SELECT count(*) FROM work.approval_operation ao JOIN work.approval a ON a.id = ao.approval_id WHERE ao.operation_id = "+
			quoteLiteral(replacement)+" AND a.status = 'pending'"); got != 1 {
			t.Fatalf("replacement %s pending Approvals = %d, want 1", replacement, got)
		}
		if got := a.scalarInt(t, "SELECT count(*) FROM work.device_dispatch WHERE operation_id = "+
			quoteLiteral(replacement)); got != 0 {
			t.Fatalf("replacement %s fabricated %d dispatches", replacement, got)
		}
	}
	if got := a.scalar(t, "SELECT status FROM work.approval WHERE id = "+quoteLiteral(pendingApproval)); got != "expired" {
		t.Fatalf("superseded pending Approval status = %s, want expired", got)
	}

	decided := a.decideRememberReadonly(t, authorizedReplacement, authorizedApproval)
	if decided["decision"] != "approved" || decided["readonly_grant_id"] == nil {
		t.Fatalf("remember-readonly decision = %#v", decided)
	}
	newReadonlyID := idOf(t, decided, "readonly_grant_id")
	if got := a.scalar(t, "SELECT workspace_grant_id::text FROM work.readonly_approval_grant WHERE id = "+
		quoteLiteral(newReadonlyID)); got != newGrant {
		t.Fatalf("remembered readonly grant points at %s, want new grant %s", got, newGrant)
	}
	next := a.prepare(t, worker, "tool:next-readonly", a.grantClass)
	nextOperation := idOf(t, next, "operation_id")
	if next["auto_approved"] != true || next["state"] != "authorized" || next["approval_id"] != nil {
		t.Fatalf("new-grant readonly succession did not auto-approve: %#v", next)
	}
	if got := a.scalarInt(t, "SELECT consumed_count FROM work.readonly_approval_grant WHERE id = "+
		quoteLiteral(newReadonlyID)); got != 1 {
		t.Fatalf("new readonly grant consumed_count = %d, want 1", got)
	}
	if got := a.scalarInt(t, "SELECT count(*) FROM work.approval_operation WHERE operation_id = "+
		quoteLiteral(nextOperation)); got != 0 {
		t.Fatalf("auto-approved successor wrote %d Approval links", got)
	}
	if got := a.scalar(t, "SELECT grant_id::text FROM work.local_action WHERE operation_id = "+
		quoteLiteral(nextOperation)); got != newGrant {
		t.Fatalf("auto-approved successor grant = %s, want %s", got, newGrant)
	}
}

func TestR0bDispatchingSupersedeIsRefusedBeforeTheUniqueIndex(t *testing.T) {
	a := newActionFixture(t, "org_r0b_supersede_dispatching")
	worker := a.workerConn(t)
	old := idOf(t, a.prepare(t, worker, "tool:dispatching", a.grantClass), "operation_id")
	a.authorizeAction(t, old)
	mustExec(t, a.admin, "UPDATE work.operation SET state='dispatching' WHERE org_id = "+
		quoteLiteral(a.org)+" AND id = "+quoteLiteral(old))
	before := a.scalarInt(t, "SELECT count(*) FROM work.operation WHERE org_id = "+
		quoteLiteral(a.org)+" AND run_id = "+quoteLiteral(a.runID))
	body := a.supersedeBody(t, old, "tool_params_changed", bareDocHash(t, "dispatching"),
		[]string{"params"})
	a.refusePrepareBody(t, worker, body, "supersede_not_allowed")
	if got := a.scalarInt(t, "SELECT count(*) FROM work.operation WHERE org_id = "+
		quoteLiteral(a.org)+" AND run_id = "+quoteLiteral(a.runID)); got != before {
		t.Fatalf("dispatching supersede created an Operation: before=%d after=%d", before, got)
	}
	if got := a.scalar(t, "SELECT state FROM work.operation WHERE org_id = "+
		quoteLiteral(a.org)+" AND id = "+quoteLiteral(old)); got != "dispatching" {
		t.Fatalf("refused dispatching supersede changed old state to %q", got)
	}
}

func TestR0bConcurrentSupersedeHasExactlyOneWinner(t *testing.T) {
	a := newActionFixture(t, "org_r0b_supersede_race")
	old := idOf(t, a.prepare(t, a.workerConn(t), "tool:race", a.grantClass), "operation_id")
	before := a.scalarInt(t, "SELECT count(*) FROM work.operation WHERE org_id = "+
		quoteLiteral(a.org)+" AND run_id = "+quoteLiteral(a.runID))
	first := workerConn(t, a.dbName, a.org)
	second := workerConn(t, a.dbName, a.org)
	bodies := []string{
		a.supersedeBody(t, old, "tool_params_changed", bareDocHash(t, "race-a"), []string{"params"}),
		a.supersedeBody(t, old, "tool_params_changed", bareDocHash(t, "race-b"), []string{"params"}),
	}
	conns := []*pgx.Conn{first, second}
	start := make(chan struct{})
	ctx := testContext(t)
	var wg sync.WaitGroup
	results := make([]map[string]any, 2)
	errs := make([]error, 2)
	for index := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			var raw []byte
			errs[i] = conns[i].QueryRow(ctx,
				`SELECT work.prepare_local_operation($1,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6,$7,$8::jsonb)`,
				a.org, a.runID, a.deviceID, a.sessionID, a.leaseID, a.fence, a.checkpointSeq, bodies[i],
			).Scan(&raw)
			if errs[i] == nil {
				errs[i] = json.Unmarshal(raw, &results[i])
			}
		}(index)
	}
	close(start)
	wg.Wait()
	wins := 0
	for index := range results {
		if errs[index] == nil {
			wins++
			continue
		}
		var pgErr *pgconn.PgError
		if !errors.As(errs[index], &pgErr) || pgErr.Code != "P0001" {
			t.Fatalf("concurrent supersede %d error = %v", index, errs[index])
		}
	}
	if wins != 1 {
		t.Fatalf("concurrent supersede winners = %d, results=%#v errors=%#v", wins, results, errs)
	}
	if got := a.scalarInt(t, "SELECT count(*) FROM work.operation WHERE org_id = "+
		quoteLiteral(a.org)+" AND run_id = "+quoteLiteral(a.runID)); got != before+1 {
		t.Fatalf("Operations after concurrent supersede = %d, want %d", got, before+1)
	}
	if got := a.scalarInt(t, "SELECT count(*) FROM work.operation WHERE org_id = "+
		quoteLiteral(a.org)+" AND supersedes_operation_id = "+quoteLiteral(old)); got != 1 {
		t.Fatalf("supersede children after race = %d, want 1", got)
	}
}
