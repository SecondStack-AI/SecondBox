package store

import (
	"context"
	"crypto/rand"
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

func (store *PostgresControlPlaneStore) prepareResidentWorkspaceStarts(ctx context.Context, now time.Time, profileIdleSeconds map[string]int64) error {
	profiles := make([]string, 0, len(profileIdleSeconds))
	for profile := range profileIdleSeconds {
		profiles = append(profiles, profile)
	}
	if len(profiles) == 0 {
		return nil
	}
	// Automatic re-homing shares the explicit Profile opt-in of cold tiering.
	rows, err := store.pool.Query(ctx, `SELECT s.id FROM secondbox.sandboxes s JOIN secondbox.workspaces w ON w.id=s.workspace_id JOIN secondbox.operations o ON o.id=w.mutation_operation_id WHERE s.profile_name=ANY($1) AND s.state='stopped' AND s.desired_state='running' AND s.current_instance_id='' AND w.state='ready' AND w.home_runner_id<>'' AND w.mutation_kind='start' AND w.mutation_state='queued' AND o.kind IN ('start','create') AND o.state IN ('pending','running') AND (o.admission_sequence IS NULL OR o.admitted_at IS NOT NULL) ORDER BY s.id LIMIT 32`, profiles)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		if err := store.prepareResidentWorkspaceStart(ctx, id, now); err != nil {
			failures = append(failures, fmt.Errorf("SecondBox resident start offload %s: %w", id, err))
		}
	}
	return errors.Join(failures...)
}

func (store *PostgresControlPlaneStore) prepareResidentWorkspaceStart(ctx context.Context, sandboxID string, now time.Time) error {
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := rowlock.SandboxQuota(ctx, tx, sandboxID); err != nil {
		return err
	}
	locked, err := rowlock.SandboxWorkspaceByID(ctx, tx, sandboxID)
	if err != nil {
		return err
	}
	w := locked.Workspace
	if locked.SandboxState != "stopped" || locked.DesiredState != "running" || locked.CurrentInstanceID != "" || w.State != "ready" || w.Mutation.Kind != "start" || w.Mutation.State != "queued" {
		return nil
	}
	var operationKind, operationState string
	var deadline, grantedAt *time.Time
	var fifo bool
	if err := tx.QueryRow(ctx, `SELECT kind,state,capacity_wait_deadline,admitted_at,admission_sequence IS NOT NULL FROM secondbox.operations WHERE id=$1`, w.Mutation.OperationID).Scan(&operationKind, &operationState, &deadline, &grantedAt, &fifo); err != nil {
		return err
	}
	if (fifo && grantedAt == nil) || (operationKind != "start" && operationKind != "create") || (operationState != "pending" && operationState != "running") || deadline != nil && !deadline.After(now) {
		return nil
	}
	finishUnauthorized := func() error {
		if err := failWorkspaceCapacityIntent(ctx, tx, locked, w.Mutation.OperationID, "start", "authorization_denied", "workspace request authority is no longer active", now); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if fifo {
		if err := rowlock.AuthorizeWorkspaceCapacityActivation(ctx, tx, locked, w.Mutation.OperationID); errors.Is(err, ports.ErrAuthorizationDenied) {
			return finishUnauthorized()
		} else if err != nil {
			return err
		}
	}
	var specJSON []byte
	if err := tx.QueryRow(ctx, `SELECT spec_json FROM secondbox.profile_revisions WHERE id=$1`, locked.ProfileRevisionID).Scan(&specJSON); err != nil {
		return err
	}
	var spec contracts.ProfileRevisionSpec
	if err := json.Unmarshal(specJSON, &spec); err != nil {
		return err
	}
	if err := queueResidentWorkspaceStartArchive(ctx, tx, locked, spec, now, deadline, fifo); errors.Is(err, ports.ErrAuthorizationDenied) {
		return finishUnauthorized()
	} else if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// queueResidentWorkspaceStartArchive preserves the current activation Operation
// while exporting a stopped Workspace from a connected, unsuitable home.
func queueResidentWorkspaceStartArchive(ctx context.Context, tx pgx.Tx, locked rowlock.SandboxWorkspace, spec contracts.ProfileRevisionSpec, now time.Time, deadline *time.Time, fifo bool) error {
	w := locked.Workspace
	var prohibited bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM secondbox.snapshots WHERE workspace_id=$1 AND state<>'deleted') OR EXISTS(SELECT 1 FROM secondbox.assignments WHERE sandbox_id=$2 AND state NOT IN ('fenced','released','failed_terminal'))`, w.ID, locked.SandboxID).Scan(&prohibited); err != nil {
		return err
	}
	if prohibited {
		return nil
	}
	spec = sandboxPlacementSpec(spec, locked.Resources)
	source, err := scanRunnerPlacementCandidate(tx.QueryRow(ctx, `SELECT id,pool_name,state,drain_phase,active_connection_id,backend_kind,architectures_json,capabilities_json,protocol_versions_json,capacity_json,reserved_capacity_json,artifact_cache_json,supported_egress_contexts_json,COALESCE(storage_pressure_json->>'status','') FROM secondbox.runners WHERE id=$1 FOR UPDATE`, w.HomeRunnerID), "SecondBox resident start home", false)
	if err != nil {
		return err
	}
	if (source.state != "ready" && source.state != "draining") || source.activeConnectionID == "" {
		return nil
	}
	assigned, pending, err := runnerHomeComputeReservations(ctx, tx, source.id, w.Mutation.OperationID)
	if err != nil {
		return err
	}
	// Earlier public starts own the available slots. Later queued starts must
	// not force them to offload; admitted creates/restores keep their reservations.
	reserved := maxRunnerPlacementCapacity(source.reportedReserved, assigned)
	reserved.VCPUCount += pending.VCPUCount
	reserved.MemoryBytes += pending.MemoryBytes
	reserved.Instances += pending.Instances
	reserved.Operations += pending.Operations
	if runnerPlacementCompatible(source, spec, runnerPlacementOptions{residentWorkspace: true, requiredEgressContext: locked.EgressContext}, reserved) {
		return nil
	}
	if deadline != nil {
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
			return err
		}
		if !deadline.After(now) {
			return nil
		}
	}
	if fifo {
		if err := rowlock.AuthorizeWorkspaceCapacityActivation(ctx, tx, locked, w.Mutation.OperationID); err != nil {
			return err
		}
	}
	identifier, err := newWorkspaceArchiveID()
	if err != nil {
		return err
	}
	fence := make([]byte, 32)
	if _, err := rand.Read(fence); err != nil {
		return err
	}
	key := fmt.Sprintf("workspaces/%s/%d/%s.sbx.gz", w.ID, w.Generation, identifier)
	if _, err := imagepreparation.CancelSandboxPreparations(ctx, tx, locked.SandboxID, now); err != nil {
		return err
	}
	adopted, err := tx.Exec(ctx, `UPDATE secondbox.workspaces SET mutation_kind='archive',mutation_id=$2,mutation_effect_id=$2,mutation_expected_generation=generation,mutation_target_generation=generation,updated_at=$3 WHERE id=$1 AND mutation_kind='start' AND mutation_state='queued'`, w.ID, identifier, now)
	if err != nil {
		return err
	}
	if adopted.RowsAffected() != 1 {
		return ports.ErrWorkspaceMutation
	}
	if _, err := tx.Exec(ctx, `INSERT INTO secondbox.workspace_archives(id,operation_id,sandbox_id,workspace_id,source_runner_id,generation,logical_capacity_bytes,archive_key,state,command_id,fencing_token,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,'queued',$1,$9,$10,$10)`, identifier, w.Mutation.OperationID, locked.SandboxID, w.ID, source.id, w.Generation, w.LogicalCapacityBytes, key, fence, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE secondbox.sandboxes SET next_reconcile_at=NULL,reconcile_owner='',reconcile_claim_expires_at=NULL,revision=revision+1,updated_at=$2 WHERE id=$1`, locked.SandboxID, now); err != nil {
		return err
	}
	return nil
}

func (store *PostgresControlPlaneStore) expireArchiveStartWaits(ctx context.Context, now time.Time) error {
	rows, err := store.pool.Query(ctx, `SELECT s.id FROM secondbox.sandboxes s JOIN secondbox.workspaces w ON w.id=s.workspace_id JOIN secondbox.operations o ON o.id=w.mutation_operation_id WHERE s.current_instance_id='' AND s.desired_state='running' AND w.mutation_kind IN ('archive','archive_restore') AND o.kind IN ('start','create') AND o.state IN ('pending','running') AND o.capacity_wait_deadline<=$1 ORDER BY s.id LIMIT 32`, now)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		if err := store.expireArchiveStartWait(ctx, id, now); err != nil {
			failures = append(failures, fmt.Errorf("SecondBox archive start expiry %s: %w", id, err))
		}
	}
	return errors.Join(failures...)
}

func (store *PostgresControlPlaneStore) expireArchiveStartWait(ctx context.Context, id string, now time.Time) error {
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	locked, err := rowlock.SandboxWorkspaceByID(ctx, tx, id)
	if err != nil {
		return err
	}
	if locked.CurrentInstanceID != "" || locked.DesiredState != "running" || (locked.Workspace.Mutation.Kind != "archive" && locked.Workspace.Mutation.Kind != "archive_restore") {
		return nil
	}
	if _, err := tx.Exec(ctx, `WITH expired AS(UPDATE secondbox.operations SET state='failed',error_code='capacity_wait_expired',error_message='workspace transfer capacity wait expired before compute admission',retryable=true,completed_at=$2,updated_at=$2 WHERE id=$1 AND state IN ('pending','running') AND capacity_wait_deadline<=$2 RETURNING sandbox_id) UPDATE secondbox.sandboxes SET desired_state='stopped',reconcile_owner='',reconcile_claim_expires_at=NULL,next_reconcile_at=NULL,revision=revision+1,updated_at=$2 WHERE id IN(SELECT sandbox_id FROM expired)`, locked.Workspace.Mutation.OperationID, now); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
