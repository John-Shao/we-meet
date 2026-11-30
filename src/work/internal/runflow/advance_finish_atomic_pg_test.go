package runflow_test

import (
	"context"
	"sync"
	"testing"

	"github.com/we-meet/work/internal/runflow"
)

func failAdvanceHeadCommit(t *testing.T, f advanceRecoveryFixture) func() {
	t.Helper()
	ctx := context.Background()
	if _, err := f.admin.Exec(ctx, `
		CREATE FUNCTION work.fail_advance_head_commit_for_test() RETURNS trigger
		LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'injected checkpoint head failure' USING ERRCODE = 'P0001';
		END;
		$$`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.Exec(ctx, `
		CREATE TRIGGER fail_advance_head_commit_for_test
		BEFORE INSERT OR UPDATE ON work.runtime_checkpoint_head
		FOR EACH ROW EXECUTE FUNCTION work.fail_advance_head_commit_for_test()`); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			if _, err := f.admin.Exec(context.Background(), `DROP TRIGGER fail_advance_head_commit_for_test ON work.runtime_checkpoint_head`); err != nil {
				t.Error(err)
			}
			if _, err := f.admin.Exec(context.Background(), `DROP FUNCTION work.fail_advance_head_commit_for_test()`); err != nil {
				t.Error(err)
			}
		})
	}
}

func assertNoAdvanceArtifactPublication(t *testing.T, f advanceRecoveryFixture) {
	t.Helper()
	ctx := context.Background()
	var events, audits int
	if err := f.admin.QueryRow(ctx, `
		SELECT
		  (SELECT count(*) FROM work.task_event WHERE org_id=$1 AND task_id=$2 AND type='artifact.published'),
		  (SELECT count(*) FROM work.audit_event WHERE org_id=$1 AND action='artifact.publish' AND metadata->>'task_id'=$2::text)`,
		flowOrg, flowTask).Scan(&events, &audits); err != nil {
		t.Fatal(err)
	}
	if events != 0 || audits != 0 {
		t.Fatalf("artifact publication events=%d audits=%d, want 0/0", events, audits)
	}
}

func TestAdvanceFinishRollsBackArtifactWhenHeadCommitFails(t *testing.T) {
	f := newAdvanceRecoveryFixture(t)
	restore := failAdvanceHeadCommit(t, f)
	defer restore()

	failed, err := f.finish(f.store)
	if err != nil {
		t.Fatal(err)
	}
	if failed.Status != runflow.AdvanceStatusFailed || failed.ErrCode != "finish_head_conflict" {
		t.Fatalf("finish with failed head commit = %#v", failed)
	}
	f.assertCounts(t, 2, 1, 0, 0, 150)
	f.assertGate(t, true)
	assertNoAdvanceArtifactPublication(t, f)
	head := readAdvanceHeadRow(t, f.pool, flowOrg, flowRun)
	if head.Revision != 0 || head.Ref != f.input.Head.Ref || head.Hash != f.input.Head.Hash {
		t.Fatalf("head after rolled-back finish = %#v", head)
	}

	restore()
	finished, err := f.finish(f.store)
	if err != nil {
		t.Fatal(err)
	}
	f.assertFinished(t, finished)
}

func TestAdvanceAbortAfterRefusedFinishLeavesNoArtifact(t *testing.T) {
	f := newAdvanceRecoveryFixture(t)
	restore := failAdvanceHeadCommit(t, f)
	defer restore()

	failed, err := f.finish(f.store)
	if err != nil {
		t.Fatal(err)
	}
	if failed.Status != runflow.AdvanceStatusFailed || failed.ErrCode != "finish_head_conflict" {
		t.Fatalf("finish with failed head commit = %#v", failed)
	}
	activities := newAdvanceActivities(f.pool, f.store)
	if err := activities.AbortRun(context.Background(), runflow.AbortRunInput{
		RunID: flowRun, OrgID: flowOrg,
		OperationID: f.input.Execution.OperationID, ReservationID: f.input.Execution.ReservationID,
		Outcome: "failed", Reason: "finish_head_conflict",
	}); err != nil {
		t.Fatal(err)
	}
	f.assertCounts(t, 2, 1, 0, 0, 150)
	assertNoAdvanceArtifactPublication(t, f)
	head := readAdvanceHeadRow(t, f.pool, flowOrg, flowRun)
	if head.Revision != 0 || head.Ref != f.input.Head.Ref || head.Hash != f.input.Head.Hash {
		t.Fatalf("head after abort = %#v", head)
	}
	var state string
	if err := f.admin.QueryRow(context.Background(), `SELECT state FROM work.run WHERE id=$1 AND org_id=$2`,
		flowRun, flowOrg).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "failed" {
		t.Fatalf("run state after abort = %q, want failed", state)
	}
}
