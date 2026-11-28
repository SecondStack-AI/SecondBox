package rowlock

import (
	"context"
	"errors"

	"github.com/SecondStack-AI/SecondBox/internal/ports"
	"github.com/jackc/pgx/v5"
)

// RunnerWorkspaceCapacityGrants returns compute reserved by FIFO activations
// that have yet to receive an Assignment. Hold the Runner row through placement
// so a grant and a competing Assignment cannot claim the same slot.
func RunnerWorkspaceCapacityGrants(ctx context.Context, tx pgx.Tx, runnerID, exceptOperationID string) (vcpu, memory, instances, operations int64, err error) {
	err = tx.QueryRow(ctx, `
		SELECT COALESCE(sum(s.vcpu_count),0),COALESCE(sum(s.memory_bytes),0),count(*),
		       COALESCE(sum((p.spec_json->'resources'->>'concurrentOperations')::bigint),0)
		FROM secondbox.operations o
		JOIN secondbox.sandboxes s ON s.id=o.sandbox_id
		JOIN secondbox.profile_revisions p ON p.id=s.profile_revision_id
		JOIN secondbox.workspaces w ON w.id=s.workspace_id
		WHERE o.admitted_at IS NOT NULL AND o.state IN ('pending','running') AND o.id<>$2
		  AND s.desired_state='running' AND s.current_instance_id='' AND s.lifecycle_failure_class=''
		  AND w.mutation_operation_id=o.id AND w.mutation_kind IN ('create','clone','start','archive_restore')
		  AND (w.home_runner_id=$1 OR EXISTS (
		      SELECT 1 FROM secondbox.workspace_archives a WHERE a.operation_id=o.id
		      AND a.target_runner_id=$1 AND a.state IN ('restore_queued','restore_queued_sent')
		  ))`, runnerID, exceptOperationID).Scan(&vcpu, &memory, &instances, &operations)
	return
}

// IsWorkspaceCapacityActivation identifies Operations that carry a durable FIFO principal.
func IsWorkspaceCapacityActivation(ctx context.Context, tx pgx.Tx, operationID string) (bool, error) {
	var queued bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM secondbox.operations
		WHERE id=$1 AND admission_sequence IS NOT NULL)`, operationID).Scan(&queued)
	return queued, err
}

// AuthorizeWorkspaceCapacityActivation rechecks accepted FIFO authority in the
// preparation or first-assignment transaction. Legacy work has no stored principal.
// The caller holds the quota ledgers and Sandbox/Workspace rows in that order.
func AuthorizeWorkspaceCapacityActivation(ctx context.Context, tx pgx.Tx, sandbox SandboxWorkspace, operationID string) error {
	var valid, granted bool
	err := tx.QueryRow(ctx, `
		SELECT o.state IN ('pending','running')
		  AND t.state='active' AND (t.expires_at IS NULL OR t.expires_at>clock_timestamp())
		  AND s.state='active' AND (s.expires_at IS NULL OR s.expires_at>clock_timestamp())
		  AND (o.kind<>'create' OR p.state='enabled')
		  AND ($3::text IS NULL OR t.egress_context IS NOT DISTINCT FROM $3)
		  AND (o.admission_principal->>'kind'<>'service_account' OR EXISTS(
		    SELECT 1 FROM secondbox.application_authorities a
		    WHERE a.id=o.admission_principal->>'id' AND a.tenant_ref=o.tenant_ref AND a.subject_ref=o.subject_ref
		    AND a.state='active' AND (a.expires_at IS NULL OR a.expires_at>clock_timestamp())
		    AND a.scopes_json ? 'sandbox:lifecycle' AND t.allowed_application_scopes_json ? 'sandbox:lifecycle'
		    AND (o.kind<>'create' OR (a.profile_grants_json ? p.name AND t.allowed_profile_grants_json ? p.name))
		  )), o.admitted_at IS NOT NULL
		FROM secondbox.operations o
		JOIN secondbox.tenants t ON t.ref=o.tenant_ref
		JOIN secondbox.subjects s ON s.tenant_ref=o.tenant_ref AND s.ref=o.subject_ref
		JOIN secondbox.profile_revisions r ON r.id=$2
		JOIN secondbox.profiles p ON p.name=r.profile_name
		WHERE o.id=$1 AND o.sandbox_id=$4 AND o.admission_sequence IS NOT NULL
		FOR SHARE OF t,s,p`, operationID, sandbox.ProfileRevisionID, sandbox.EgressContext, sandbox.SandboxID).Scan(&valid, &granted)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !valid {
		return ports.ErrAuthorizationDenied
	}
	if granted {
		accountKey, required, err := SandboxResourceAccountPolicy(ctx, tx, sandbox.SandboxID)
		if err != nil {
			return err
		}
		if required && accountKey == "" {
			return ports.ErrAuthorizationDenied
		}
	}
	return nil
}
