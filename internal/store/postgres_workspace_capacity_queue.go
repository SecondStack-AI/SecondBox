package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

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
	// Include expired entries for cleanup even when another entry is the head.
	rows, err := store.pool.Query(ctx, `WITH waiting AS MATERIALIZED (
		SELECT id,sandbox_id,tenant_ref,subject_ref,admission_pool,admission_sequence,capacity_wait_deadline
		FROM secondbox.operations WHERE admission_sequence IS NOT NULL AND admitted_at IS NULL
		AND state IN ('pending','running')
	), heads AS (
		SELECT DISTINCT ON (admission_pool) * FROM waiting
		WHERE capacity_wait_deadline>statement_timestamp() ORDER BY admission_pool,admission_sequence
	)
	SELECT id,sandbox_id,tenant_ref,subject_ref,admission_pool FROM (
		SELECT * FROM heads UNION ALL SELECT * FROM waiting WHERE capacity_wait_deadline<=statement_timestamp()
	) AS candidates ORDER BY admission_sequence LIMIT $1`, limit)
	if err != nil {
		return err
	}
	var candidates []workspaceCapacityCandidate
	for rows.Next() {
		var candidate workspaceCapacityCandidate
		if err := rows.Scan(&candidate.id, &candidate.sandboxID, &candidate.tenant, &candidate.subject, &candidate.pool); err != nil {
			rows.Close()
			return err
		}
		candidates = append(candidates, candidate)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, candidate := range candidates {
		if err := store.grantWorkspaceCapacity(ctx, candidate); err != nil {
			return fmt.Errorf("SecondBox workspace capacity grant %s: %w", candidate.id, err)
		}
	}
	return nil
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
	if locked.Workspace.Mutation.OperationID != c.id || locked.DesiredState != contracts.SandboxDesiredStateStopped {
		return nil
	}
	var principal contracts.Principal
	var account *contracts.ResourceAccount
	var deadline, now time.Time
	var kind string
	var older bool
	err = tx.QueryRow(ctx, `SELECT kind,admission_principal,admission_resource_account,
		capacity_wait_deadline,statement_timestamp(), EXISTS (
		  SELECT 1 FROM secondbox.operations o WHERE o.admission_pool=$2
		  AND o.admission_sequence<own.admission_sequence AND o.admitted_at IS NULL
		  AND o.state IN ('pending','running') AND o.capacity_wait_deadline>statement_timestamp())
		FROM secondbox.operations own WHERE id=$1 AND state='pending' AND admitted_at IS NULL`, c.id, c.pool).
		Scan(&kind, &principal, &account, &deadline, &now, &older)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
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
	if older {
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
	var profileName, profileState string
	var specJSON []byte
	var egress *string
	if err := tx.QueryRow(ctx, `SELECT r.spec_json,p.name,p.state,t.egress_context FROM secondbox.profile_revisions r
		JOIN secondbox.profiles p ON p.name=r.profile_name JOIN secondbox.tenants t ON t.ref=$2 WHERE r.id=$1`,
		locked.ProfileRevisionID, c.tenant).Scan(&specJSON, &profileName, &profileState, &egress); err != nil {
		return err
	}
	if err := json.Unmarshal(specJSON, &spec); err != nil {
		return err
	}
	if (kind == "create" && profileState != contracts.ProfileStateEnabled) || spec.Pool != c.pool ||
		(locked.EgressContext != nil && (egress == nil || *egress != *locked.EgressContext)) {
		return finish("authorization_denied", "workspace Profile or egress context is no longer allowed")
	}
	if principal.Kind == "service_account" {
		var valid bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(
			SELECT 1 FROM secondbox.application_authorities a JOIN secondbox.tenants t ON t.ref=a.tenant_ref
			WHERE a.id=$1 AND a.tenant_ref=$2 AND a.subject_ref=$3 AND a.state='active'
			AND (a.expires_at IS NULL OR a.expires_at>clock_timestamp())
			AND a.scopes_json ? 'sandbox:lifecycle' AND t.allowed_application_scopes_json ? 'sandbox:lifecycle'
			AND ($4<>'create' OR (a.profile_grants_json ? $5 AND t.allowed_profile_grants_json ? $5))
		)`, principal.ID, c.tenant, c.subject, kind, profileName).Scan(&valid); err != nil {
			return err
		}
		if !valid {
			return finish("authorization_denied", "workspace request authority is no longer active")
		}
	}
	deferWithReason := func(reason string) error {
		if _, err := tx.Exec(ctx, `UPDATE secondbox.operations SET admission_wait_reason=$2 WHERE id=$1 AND admission_wait_reason<>$2`, c.id, reason); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if err := admitResourceAccount(ctx, tx, principal, spec.RequireResourceAccount, account, locked.Resources); err != nil {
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
	if locked.Workspace.Mutation.Kind == "clone" {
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
	if errors.Is(err, ports.ErrHomeRunnerUnavailable) || errors.Is(err, ports.ErrEgressContextUnavailable) {
		return deferWithReason("runner_capacity")
	}
	if err != nil {
		return err
	}
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return err
	}
	if !deadline.After(now) {
		return finish("capacity_wait_expired", "workspace capacity wait expired before grant")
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

func failWorkspaceCapacityIntent(ctx context.Context, tx pgx.Tx, locked rowlock.SandboxWorkspace, id, kind, code, message string, now time.Time) error {
	if kind == "create" {
		if err := finishUnhomedWorkspaceCreate(ctx, tx, locked, "failed", code, message, now); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(ctx, `UPDATE secondbox.workspaces SET mutation_kind='',mutation_id='',mutation_effect_id='',
			mutation_operation_id='',mutation_state='',mutation_expected_generation=NULL,mutation_target_generation=NULL,updated_at=$2 WHERE id=$1`, locked.WorkspaceID, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE secondbox.sandboxes SET revision=revision+1,updated_at=$2 WHERE id=$1`, locked.SandboxID, now); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `UPDATE secondbox.operations SET state='failed',retryable=$2='capacity_wait_expired',
		error_code=$2,error_message=$3,completed_at=$4,updated_at=$4 WHERE id=$1`, id, code, message, now)
	return err
}
