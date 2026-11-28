package store

import (
	"errors"
	"testing"
	"time"

	"github.com/SecondStack-AI/SecondBox/internal/ports"
	"github.com/SecondStack-AI/SecondBox/pkg/contracts"
)

func TestWorkspaceCapacityPositionFollowsEnqueueAcrossSubjects(t *testing.T) {
	store := openStoreTest(t)
	ctx := t.Context()
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `INSERT INTO secondbox.runner_pools
		(name,state,architectures_json,capabilities_json,ready_runner_count,revision,created_at,updated_at)
		VALUES ('queue-test','active','[]','[]',0,1,now(),now())`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	deadline := now.Add(time.Minute)
	for _, item := range []struct{ id, subject string }{{"older", "subject-a"}, {"younger", "subject-b"}} {
		if err := insertOperation(ctx, tx, "tenant", item.subject, contracts.Operation{
			ID: item.id, SandboxID: item.id, Kind: "start", State: contracts.OperationStatePending,
			CreatedAt: now, UpdatedAt: now, CapacityWaitDeadline: &deadline,
		}); err != nil {
			t.Fatal(err)
		}
		if err := enqueueWorkspaceCapacity(ctx, tx, "queue-test", item.id); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetOperation(ctx, "tenant", "subject-b", "older"); !errors.Is(err, ports.ErrSandboxNotFound) {
		t.Fatalf("read of another Subject's operation: %v", err)
	}
	operation, err := store.GetOperation(ctx, "tenant", "subject-b", "younger")
	if err != nil || operation.WorkspaceCapacityQueue == nil || operation.WorkspaceCapacityQueue.Ahead != 1 {
		t.Fatalf("count before grant: %+v (%v)", operation.WorkspaceCapacityQueue, err)
	}
	for _, reason := range []string{"runner_capacity", "resource_account_quota"} {
		if _, err := store.pool.Exec(ctx, `UPDATE secondbox.operations SET admission_wait_reason=$1 WHERE id='younger'`, reason); err != nil {
			t.Fatal(err)
		}
		updated, err := store.GetOperation(ctx, "tenant", "subject-b", "younger")
		if err != nil || updated.ID != operation.ID || updated.WorkspaceCapacityQueue == nil ||
			updated.WorkspaceCapacityQueue.Ahead != 1 || updated.WorkspaceCapacityQueue.Reason != reason {
			t.Fatalf("reason change for %s: %+v (%v)", reason, updated.WorkspaceCapacityQueue, err)
		}
	}
	if _, err := store.pool.Exec(ctx, `UPDATE secondbox.operations SET admitted_at=clock_timestamp() WHERE id='older'`); err != nil {
		t.Fatal(err)
	}
	operation, err = store.GetOperation(ctx, "tenant", "subject-b", "younger")
	if err != nil || operation.WorkspaceCapacityQueue == nil || operation.WorkspaceCapacityQueue.Ahead != 0 {
		t.Fatalf("count after grant: %+v (%v)", operation.WorkspaceCapacityQueue, err)
	}
}
