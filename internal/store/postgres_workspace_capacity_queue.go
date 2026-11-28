package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/SecondStack-AI/SecondBox/internal/imagepreparation"
	"github.com/SecondStack-AI/SecondBox/internal/ports"
	"github.com/SecondStack-AI/SecondBox/internal/store/rowlock"
	"github.com/SecondStack-AI/SecondBox/pkg/contracts"
	"github.com/jackc/pgx/v5"
)

// The transaction must already hold the relevant quota ledgers. Keep the
// pool lock through commit so visible enqueue order follows acceptance order.
func enqueueWorkspaceCapacity(ctx context.Context, tx pgx.Tx, pool, operationID string) error {
	if err := lockWorkspaceCapacityPool(ctx, tx, pool); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE secondbox.operations
		SET admission_pool=$2, admission_sequence=nextval('secondbox.workspace_capacity_sequence')
		WHERE id=$1 AND admission_sequence IS NULL AND capacity_wait_deadline>clock_timestamp()
		  AND kind IN ('create', 'start') AND state IN ('pending', 'running')`, operationID, pool)
	if err != nil {
		return fmt.Errorf("SecondBox workspace enqueue: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("SecondBox workspace enqueue requires a new bounded activation Operation: %s", operationID)
	}
	return nil
}

func lockWorkspaceCapacityPool(ctx context.Context, tx pgx.Tx, pool string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('secondbox-capacity:' || $1,0))`, pool)
	return err
}

func workspaceAccountContention(err error) bool {
	var refusal *ports.ResourceAccountQuotaError
	return errors.As(err, &refusal) && refusal.CanFitAfterRelease()
}

func requireEmptyWorkspaceCapacityQueue(ctx context.Context, tx pgx.Tx, pool string) error {
	if err := lockWorkspaceCapacityPool(ctx, tx, pool); err != nil {
		return err
	}
	var waiting bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM secondbox.operations WHERE admission_pool=$1 AND admitted_at IS NULL
		AND state IN ('pending','running') AND capacity_wait_deadline>clock_timestamp()
	)`, pool).Scan(&waiting)
	if err == nil && waiting {
		return ports.ErrHomeRunnerUnavailable
	}
	return err
}

func recordWorkspaceCapacityIntent(ctx context.Context, tx pgx.Tx, pool, operationID string, principal contracts.Principal, account *contracts.ResourceAccount) error {
	if err := enqueueWorkspaceCapacity(ctx, tx, pool, operationID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE secondbox.operations SET admission_principal=$2,admission_resource_account=$3 WHERE id=$1`, operationID, principal, account)
	return err
}

type workspaceCapacityCandidate struct {
	id, sandboxID, tenant, subject, pool string
}

func (store *PostgresControlPlaneStore) reconcileWorkspaceCapacityQueue(ctx context.Context, limit int) error {
	candidates, err := store.workspaceCapacityCandidates(ctx, limit)
	if err != nil {
		return err
	}
	var failures []error
	for _, candidate := range candidates {
		if err := store.grantWorkspaceCapacity(ctx, candidate); err != nil {
			failures = append(failures, fmt.Errorf("SecondBox workspace capacity grant %s: %w", candidate.id, err))
		}
	}
	return errors.Join(failures...)
}

func (store *PostgresControlPlaneStore) workspaceCapacityCandidates(ctx context.Context, limit int) ([]workspaceCapacityCandidate, error) {
	// The cursor rotates which pools this worker visits. PostgreSQL still
	// owns ordering within each pool, and the grant transaction rechecks it.
	// Serialize cursor updates only, releasing this lock before any grants.
	store.workspaceCapacityScanMu.Lock()
	defer store.workspaceCapacityScanMu.Unlock()
	lastPool := store.workspaceCapacityLastPool
	rows, err := store.pool.Query(ctx, `WITH waiting AS MATERIALIZED (
		SELECT id,sandbox_id,tenant_ref,subject_ref,admission_pool,admission_sequence,capacity_wait_deadline
		FROM secondbox.operations WHERE admission_sequence IS NOT NULL AND admitted_at IS NULL
		AND state IN ('pending','running')
	), heads AS (
		SELECT DISTINCT ON (admission_pool) * FROM waiting
		WHERE capacity_wait_deadline>statement_timestamp() ORDER BY admission_pool,admission_sequence
	), live AS (
		SELECT * FROM heads ORDER BY (admission_pool<=$2),admission_pool LIMIT $1
	), expired AS (
		SELECT o.id,o.sandbox_id,o.tenant_ref,o.subject_ref,o.admission_pool,o.admission_sequence,o.capacity_wait_deadline
		FROM secondbox.operations o
		WHERE o.admission_sequence IS NOT NULL AND o.state IN ('pending','running')
		  AND o.capacity_wait_deadline<=statement_timestamp()
		  AND (o.admitted_at IS NULL OR EXISTS (
		    SELECT 1 FROM secondbox.workspaces w WHERE w.sandbox_id=o.sandbox_id
		    AND w.mutation_operation_id=o.id AND w.mutation_kind IN ('create','clone') AND w.state='creating'
		  ))
		ORDER BY o.capacity_wait_deadline,o.admission_sequence LIMIT $1
	)
	SELECT id,sandbox_id,tenant_ref,subject_ref,admission_pool,expired FROM (
		SELECT live.*,false AS expired FROM live UNION ALL SELECT expired.*,true AS expired FROM expired
	) AS candidates ORDER BY expired DESC,(admission_pool<=$2),admission_pool`, limit, lastPool)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []workspaceCapacityCandidate
	for rows.Next() {
		var candidate workspaceCapacityCandidate
		var expired bool
		if err := rows.Scan(&candidate.id, &candidate.sandboxID, &candidate.tenant, &candidate.subject, &candidate.pool, &expired); err != nil {
			return nil, err
		}
		candidates = append(candidates, candidate)
		if !expired {
			lastPool = candidate.pool
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	store.workspaceCapacityLastPool = lastPool
	return candidates, nil
}

func (store *PostgresControlPlaneStore) grantWorkspaceCapacity(ctx context.Context, c workspaceCapacityCandidate) error {
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := rowlock.TenantAndSubjectQuota(ctx, tx, c.tenant, c.subject); err != nil {
		return err
	}
	locked, err := lockSandboxWorkspace(ctx, tx, c.tenant, c.subject, c.sandboxID)
	if err != nil {
		return err
	}
	if err := lockWorkspaceCapacityPool(ctx, tx, c.pool); err != nil {
		return err
	}
	if locked.Workspace.Mutation.OperationID != c.id || locked.CurrentInstanceID != "" {
		return nil
	}
	var principal contracts.Principal
	var account *contracts.ResourceAccount
	var deadline, now time.Time
	var admittedAt *time.Time
	var kind string
	var older bool
	err = tx.QueryRow(ctx, `SELECT kind,admission_principal,admission_resource_account,
		capacity_wait_deadline,admitted_at,statement_timestamp(), EXISTS (
		  SELECT 1 FROM secondbox.operations o WHERE o.admission_pool=$2
		  AND o.admission_sequence<own.admission_sequence AND o.admitted_at IS NULL
		  AND o.state IN ('pending','running') AND o.capacity_wait_deadline>statement_timestamp())
		FROM secondbox.operations own WHERE id=$1 AND state IN ('pending','running')`, c.id, c.pool).
		Scan(&kind, &principal, &account, &deadline, &admittedAt, &now, &older)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if admittedAt != nil {
		if deadline.After(now) || locked.Workspace.State != "creating" || (locked.Workspace.Mutation.Kind != "create" && locked.Workspace.Mutation.Kind != "clone") {
			return nil
		}
		if err := expireGrantedWorkspaceCreate(ctx, tx, locked, c.id, now); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if locked.DesiredState != contracts.SandboxDesiredStateStopped {
		return nil
	}
	finish := func(code, message string) error {
		if err := failWorkspaceCapacityIntent(ctx, tx, locked, c.id, kind, code, message, now); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if !deadline.After(now) {
		return finish("capacity_wait_expired", "workspace capacity wait expired before grant")
	}
	if older || locked.Workspace.Mutation.Kind == "archive" {
		return nil
	}
	tenantQuota, subjectQuota, err := lockTenantAndSubjectQuotaForAdmission(ctx, tx, c.tenant, c.subject, now)
	if errors.Is(err, ports.ErrResourceExpired) || errors.Is(err, ports.ErrTenantSuspended) || errors.Is(err, ports.ErrInvalidLifecycleTransition) {
		return finish("authorization_denied", "workspace request authority is no longer active")
	}
	if err != nil {
		return err
	}
	var spec contracts.ProfileRevisionSpec
	var profileName string
	var specJSON []byte
	if err := tx.QueryRow(ctx, `SELECT r.spec_json,r.profile_name FROM secondbox.profile_revisions r
		WHERE r.id=$1`, locked.ProfileRevisionID).Scan(&specJSON, &profileName); err != nil {
		return err
	}
	if err := json.Unmarshal(specJSON, &spec); err != nil {
		return err
	}
	if err := rowlock.AuthorizeWorkspaceCapacityActivation(ctx, tx, locked, c.id); errors.Is(err, ports.ErrAuthorizationDenied) {
		return finish("authorization_denied", "workspace request authority is no longer active")
	} else if err != nil {
		return err
	}
	if spec.Pool != c.pool {
		return finish("authorization_denied", "workspace Profile no longer uses its admission pool")
	}
	deferWithReason := func(reason string) error {
		if _, err := tx.Exec(ctx, `UPDATE secondbox.operations SET admission_wait_reason=$2 WHERE id=$1 AND admission_wait_reason<>$2`, c.id, reason); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	_, accountRequired, err := rowlock.SandboxResourceAccountPolicy(ctx, tx, locked.SandboxID)
	if err != nil {
		return err
	}
	if accountRequired && account == nil {
		return finish("invalid_request", "resourceAccount is now required by the workspace Profile")
	}
	if err := admitResourceAccount(ctx, tx, principal, accountRequired, account, locked.Resources); err != nil {
		if workspaceAccountContention(err) {
			return deferWithReason("resource_account_quota")
		}
		if errors.Is(err, ports.ErrResourceAccountQuotaExceeded) {
			return finish("resource_account_quota_exceeded", "workspace exceeds its resource account quota")
		}
		return err
	}
	subjectUsage, err := readSubjectQuotaUsage(ctx, tx, c.tenant, c.subject, now)
	if err != nil {
		return err
	}
	tenantUsage, err := readTenantQuotaUsage(ctx, tx, c.tenant, now)
	if err != nil {
		return err
	}
	delta := quotaUsage{activeInstances: 1, vcpuCount: locked.Resources.VCPUCount, memoryBytes: locked.Resources.MemoryBytes}
	if !computeQuotaCanFit(subjectQuota, tenantQuota, delta) {
		return finish("quota_exceeded", "workspace exceeds shared compute quota")
	}
	if !subjectQuota.MaxActiveInstances.Allows(subjectUsage.activeInstances+1) ||
		!subjectQuota.MaxVCPUCount.Allows(subjectUsage.vcpuCount+delta.vcpuCount) ||
		!subjectQuota.MaxMemoryBytes.Allows(subjectUsage.memoryBytes+delta.memoryBytes) ||
		tenantDataPlaneQuotaWouldExceed(tenantQuota, tenantUsage, delta) {
		return deferWithReason("shared_quota")
	}
	placement := sandboxPlacementSpec(spec, locked.Resources)
	var home string
	if kind == "start" && locked.Workspace.State == "archived" {
		if store.archiveTransfers == nil {
			return deferWithReason("runner_capacity")
		}
		err = queueArchivedWorkspaceStartRestore(ctx, tx, locked, spec, now, &deadline)
		if errors.Is(err, errWorkspaceRestoreWaitExpired) || errors.Is(err, ports.ErrAuthorizationDenied) {
			// Re-enter the terminal path with a fresh observation on the next sweep.
			return nil
		}
	} else if locked.Workspace.Mutation.Kind == "clone" {
		var snapshotID string
		if err := tx.QueryRow(ctx, `SELECT storage_object_id FROM secondbox.lifecycle_effects WHERE id=$1`,
			locked.Workspace.Mutation.EffectID).Scan(&snapshotID); err != nil {
			return err
		}
		home, err = selectSnapshotCloneHomeRunner(ctx, tx, principal, snapshotID, placement, locked.EgressContext, now)
		if errors.Is(err, ports.ErrSnapshotNotFound) || errors.Is(err, ports.ErrSnapshotUnavailable) {
			return finish("snapshot_unavailable", "source Snapshot is no longer available to clone")
		}
	} else {
		home, err = selectRunnerForPlacement(ctx, tx, placement, runnerPlacementOptions{
			exactRunnerID: locked.Workspace.HomeRunnerID, residentWorkspace: kind == "start",
			unavailable: ports.ErrHomeRunnerUnavailable, errorPrefix: "SecondBox workspace queue Runner",
			requiredEgressContext: locked.EgressContext,
		})
	}
	if errors.Is(err, ports.ErrHomeRunnerUnavailable) || errors.Is(err, ports.ErrEgressContextUnavailable) ||
		errors.Is(err, ports.ErrRelocationTargetUnavailable) {
		if kind == "start" && locked.SandboxState == "stopped" && locked.Workspace.State == "ready" {
			if _, enabled := store.archiveProfileIdleSeconds[profileName]; enabled && store.archiveTransfers != nil {
				if err := queueResidentWorkspaceStartArchive(ctx, tx, locked, spec, now, &deadline, true); errors.Is(err, ports.ErrAuthorizationDenied) {
					return finish("authorization_denied", "workspace request authority is no longer active")
				} else if err != nil {
					return err
				}
			}
		}
		return deferWithReason("runner_capacity")
	}
	if err != nil {
		return err
	}
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return err
	}
	if !deadline.After(now) {
		// A restore target may already have been staged in this transaction.
		// Roll it back and let the next sweep expire the original intent.
		return nil
	}
	if err := rowlock.AuthorizeWorkspaceCapacityActivation(ctx, tx, locked, c.id); errors.Is(err, ports.ErrAuthorizationDenied) {
		// Roll back any staged restore. The next pass can fail the original intent.
		return nil
	} else if err != nil {
		return err
	}
	if kind == "create" {
		if err := bindUnhomedWorkspaceCreate(ctx, tx, locked, home, now); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE secondbox.sandboxes SET desired_state='running',resource_account_key=NULLIF($2,''),
		next_reconcile_at=CASE WHEN $3='start' THEN $4::timestamptz END,revision=revision+1,updated_at=$4 WHERE id=$1`,
		c.sandboxID, account.AccountKey(), kind, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE secondbox.operations SET admitted_at=$2,updated_at=$2 WHERE id=$1`, c.id, now); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// expireGrantedWorkspaceCreate releases compute even when a Runner has not
// returned its Workspace receipt. A never-delivered command can be withdrawn
// locally. Otherwise the home stays authoritative until its storage effect settles.
func expireGrantedWorkspaceCreate(ctx context.Context, tx pgx.Tx, locked rowlock.SandboxWorkspace, id string, now time.Time) error {
	tag, err := tx.Exec(ctx, `UPDATE secondbox.runner_commands SET runner_id='',state='expired',updated_at=$2
		WHERE assignment_id=$1 AND kind='local-workspace' AND state='pending' AND delivery_count=0`,
		locked.Workspace.Mutation.EffectID, now)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		if _, err := tx.Exec(ctx, `UPDATE secondbox.lifecycle_effects SET runner_id='' WHERE id=$1`, locked.Workspace.Mutation.EffectID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE secondbox.workspaces SET home_runner_id='' WHERE id=$1`, locked.WorkspaceID); err != nil {
			return err
		}
		locked.Workspace.HomeRunnerID = ""
	}
	return failWorkspaceCapacityIntent(ctx, tx, locked, id, "create", "capacity_wait_expired", "workspace capacity wait expired before compute placement", now)
}

func failWorkspaceCapacityIntent(ctx context.Context, tx pgx.Tx, locked rowlock.SandboxWorkspace, id, kind, code, message string, now time.Time) error {
	if kind == "create" && locked.Workspace.HomeRunnerID == "" {
		if err := rowlock.FinishUnhomedWorkspaceCreate(ctx, tx, locked, "deleted", code, message, now); err != nil {
			return err
		}
	} else {
		if locked.Workspace.Mutation.Kind == "start" {
			if _, err := imagepreparation.CancelSandboxPreparations(ctx, tx, locked.SandboxID, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE secondbox.workspaces SET mutation_kind='',mutation_id='',mutation_effect_id='',
				mutation_operation_id='',mutation_state='',mutation_expected_generation=NULL,mutation_target_generation=NULL,updated_at=$2 WHERE id=$1`, locked.WorkspaceID, now); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE secondbox.sandboxes
			SET desired_state=CASE WHEN desired_state='deleted' THEN 'deleted' ELSE 'stopped' END,
			    next_reconcile_at=CASE WHEN desired_state='deleted' THEN next_reconcile_at END,
			    resource_account_key=NULL,reconcile_owner='',reconcile_claim_expires_at=NULL,
			    revision=revision+1,updated_at=$2
			WHERE id=$1`, locked.SandboxID, now); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `UPDATE secondbox.operations SET state='failed',retryable=$2='capacity_wait_expired',
		error_code=$2,error_message=$3,completed_at=$4,updated_at=$4 WHERE id=$1`, id, code, message, now)
	return err
}
