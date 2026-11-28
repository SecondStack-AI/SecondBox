package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	runnerv1 "github.com/SecondStack-AI/SecondBox/gen/runner/v1"
	"github.com/SecondStack-AI/SecondBox/internal/imagepreparation"
	"github.com/SecondStack-AI/SecondBox/internal/ports"
	"github.com/SecondStack-AI/SecondBox/internal/scheduler"
	"github.com/SecondStack-AI/SecondBox/internal/store/lifecycleprojection"
	"github.com/SecondStack-AI/SecondBox/internal/store/rowlock"
	"github.com/SecondStack-AI/SecondBox/pkg/contracts"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"
)

// AssignmentScheduler persists one fenced placement and runner command atomically.
type AssignmentScheduler interface {
	Schedule(context.Context, scheduler.ScheduleRequest) (scheduler.DurableAssignment, bool, error)
}

// ActiveSessionCanceller sends fenced cancellation to in-flight generation operations.
type ActiveSessionCanceller interface {
	CancelSandboxSessions(context.Context, string, int64, string, time.Time) (int64, error)
}

// EffectBrokerConfig contains explicit lifecycle effect bounds.
type EffectBrokerConfig struct {
	AssignmentClaimDuration time.Duration
	AssignmentDeadline      time.Duration
	HeartbeatTimeout        time.Duration
	RetryLimit              int64
	SerializationRetryLimit int
	SessionCanceller        ActiveSessionCanceller
	NewID                   func(string) string
	NewFencingToken         func() ([]byte, error)
	Now                     func() time.Time
}

// PostgresEffectBroker turns lifecycle decisions into durable scheduler and runner commands.
type PostgresEffectBroker struct {
	pool      *pgxpool.Pool
	scheduler AssignmentScheduler
	config    EffectBrokerConfig
}

// NewPostgresEffectBroker validates the durable effect composition.
func NewPostgresEffectBroker(
	ctx context.Context,
	databaseURL string,
	assignmentScheduler AssignmentScheduler,
	config EffectBrokerConfig,
) (*PostgresEffectBroker, error) {
	if databaseURL == "" || assignmentScheduler == nil ||
		config.AssignmentClaimDuration <= 0 || config.AssignmentDeadline <= 0 ||
		config.HeartbeatTimeout <= 0 || config.RetryLimit < 0 ||
		config.SerializationRetryLimit < 0 ||
		config.SessionCanceller == nil || config.NewID == nil || config.NewFencingToken == nil ||
		config.Now == nil {
		return nil, errors.New("SecondBox lifecycle effect broker requires database, scheduler, trust, identity, and retry bounds")
	}
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("SecondBox lifecycle effect PostgreSQL pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("SecondBox lifecycle effect PostgreSQL readiness: %w", err)
	}
	return &PostgresEffectBroker{pool: pool, scheduler: assignmentScheduler, config: config}, nil
}

func (broker *PostgresEffectBroker) Close() {
	broker.pool.Close()
}

// ExecuteLifecycleEffect executes one restart-safe external-effect transition.
func (broker *PostgresEffectBroker) ExecuteLifecycleEffect(
	ctx context.Context,
	claim ports.LifecycleReconcileClaim,
	decision Decision,
	now time.Time,
	nextReconcileAt time.Time,
) error {
	switch decision.Action {
	case ActionStartInstance:
		return broker.scheduleAndStart(ctx, claim, now, nextReconcileAt)
	case ActionStopInstance:
		return broker.queueStop(ctx, claim, decision.TerminationReason, now, nextReconcileAt)
	case ActionDelete:
		return broker.queueWorkspaceDelete(ctx, claim, now, nextReconcileAt)
	default:
		return fmt.Errorf("SecondBox lifecycle effect action %q is unsupported", decision.Action)
	}
}

func (broker *PostgresEffectBroker) queueWorkspaceDelete(
	ctx context.Context,
	claim ports.LifecycleReconcileClaim,
	now time.Time,
	nextReconcileAt time.Time,
) error {
	tx, err := broker.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("SecondBox lifecycle Workspace delete transaction failed: %w", err)
	}
	defer tx.Rollback(ctx)
	locked, err := rowlock.SandboxWorkspaceByID(ctx, tx, claim.SandboxID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ports.ErrRevisionConflict
	}
	if err != nil {
		return fmt.Errorf("SecondBox lifecycle Workspace delete lock failed: %w", err)
	}
	if locked.Revision != claim.Revision ||
		locked.ReconcileOwner != claim.WorkerID ||
		locked.DesiredState != contracts.SandboxDesiredStateDeleted {
		return ports.ErrRevisionConflict
	}
	if locked.CurrentInstanceID != "" {
		return ports.ErrWorkspaceMutation
	}
	workspace := locked.Workspace
	if workspace.State != "ready" && workspace.State != "failed" && workspace.State != "deleting" {
		return ports.ErrWorkspaceMutation
	}
	var pendingRestores int64
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM secondbox.workspace_restores
		WHERE workspace_id=$1 AND state NOT IN ('finalized','failed')`,
		workspace.ID,
	).Scan(&pendingRestores); err != nil {
		return fmt.Errorf("SecondBox lifecycle Workspace delete restore lookup failed: %w", err)
	}
	if pendingRestores != 0 {
		return ports.ErrWorkspaceMutation
	}
	var operationID, requestID string
	if err := tx.QueryRow(ctx, `
		SELECT id,request_id FROM secondbox.operations
		WHERE sandbox_id=$1 AND kind='delete' AND state IN ('pending','running')
		ORDER BY created_at DESC,id DESC LIMIT 1`,
		claim.SandboxID,
	).Scan(&operationID, &requestID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ports.ErrRevisionConflict
		}
		return fmt.Errorf("SecondBox lifecycle Workspace delete Operation lookup failed: %w", err)
	}
	generationText := fmt.Sprintf("%d", locked.Generation)
	effectID := stableEffectID("workspace-delete-effect", claim.SandboxID, generationText)
	initialCommandID := stableEffectID("workspace-delete-command", claim.SandboxID, generationText)
	replaceFailedCreate := (workspace.Mutation.Kind == "create" ||
		workspace.Mutation.Kind == "clone") &&
		workspace.Mutation.State == "failed"
	mutationAcquired := workspace.Mutation.State == "" || replaceFailedCreate
	if mutationAcquired {
		tag, err := tx.Exec(ctx, `
			UPDATE secondbox.workspaces
			SET state='deleting',mutation_kind='workspace_delete',mutation_id=$2,
			    mutation_effect_id=$2,mutation_operation_id=$3,
			    mutation_expected_generation=$4,mutation_target_generation=$4,
			    mutation_state='deleting',updated_at=$5
			WHERE id=$1 AND (
			  mutation_state='' OR
			  (mutation_kind IN ('create','clone') AND mutation_state='failed')
			)`,
			workspace.ID, effectID, operationID, locked.Generation, now.UTC(),
		)
		if err != nil {
			return fmt.Errorf("SecondBox lifecycle Workspace delete mutation acquisition failed: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return ports.ErrWorkspaceMutation
		}
	} else if workspace.Mutation.Kind != "workspace_delete" ||
		workspace.Mutation.ID != effectID ||
		workspace.Mutation.EffectID != effectID ||
		workspace.Mutation.OperationID != operationID ||
		workspace.Mutation.ExpectedGeneration != locked.Generation {
		return ports.ErrWorkspaceMutation
	}
	handled, err := broker.resumeWorkspaceDeleteEffect(
		ctx, tx, claim, locked, effectID, initialCommandID,
		operationID, requestID, now.UTC(), nextReconcileAt.UTC(),
		mutationAcquired,
	)
	if err != nil {
		return err
	}
	if handled {
		return tx.Commit(ctx)
	}
	fencingToken, err := broker.config.NewFencingToken()
	if err != nil {
		return fmt.Errorf("SecondBox lifecycle Workspace delete fencing token generation failed: %w", err)
	}
	if len(fencingToken) < 32 {
		return errors.New("SecondBox lifecycle Workspace delete fencing token must contain at least 32 bytes")
	}
	deadline := now.UTC().Add(broker.config.AssignmentDeadline)
	payload, err := workspaceDeletePayload(
		initialCommandID, operationID, effectID, requestID, locked, fencingToken,
	)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO secondbox.lifecycle_effects (
			id,sandbox_id,generation,kind,state,assignment_id,instance_id,runner_id,
			command_id,storage_object_id,fencing_token,retry_count,retry_limit,
			effect_deadline,claim_owner,claim_expires_at,failure_class,failure_message,
			payload_json,evidence_json,created_at,updated_at
		) VALUES (
			$1,$2,$3,'local_workspace_delete','queued','','',$4,$5,'',$6,0,$7,$8,
			'',$9,'','','{}','{}',$9,$9
		)`,
		effectID, claim.SandboxID, locked.Generation, workspace.HomeRunnerID,
		initialCommandID, fencingToken, broker.config.RetryLimit, deadline, now.UTC(),
	); err != nil {
		return fmt.Errorf("SecondBox lifecycle Workspace delete effect insert failed: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO secondbox.runner_commands (
			id,runner_id,assignment_id,kind,payload,state,target_connection_id,
			delivery_count,created_at,updated_at,delivered_at
		) VALUES ($1,$2,$3,'local-workspace',$4,'pending','',0,$5,$5,NULL)`,
		initialCommandID, workspace.HomeRunnerID, effectID, payload, now.UTC(),
	); err != nil {
		return fmt.Errorf("SecondBox lifecycle Workspace delete command insert failed: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE secondbox.sandboxes
		SET state='deleting',lifecycle_action='delete',next_reconcile_at=$2,
		    reconcile_owner='',reconcile_claim_expires_at=NULL,
		    revision=revision+1,updated_at=$3
		WHERE id=$1 AND revision=$4 AND reconcile_owner=$5`,
		claim.SandboxID, nextReconcileAt.UTC(), now.UTC(), claim.Revision, claim.WorkerID,
	)
	if err != nil {
		return fmt.Errorf("SecondBox lifecycle Workspace delete transition failed: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ports.ErrRevisionConflict
	}
	if err := lifecycleprojection.RecordTeardownStage(
		ctx, tx, claim.SandboxID,
		lifecycleprojection.StageTeardownWorkspaceDeleteDispatched, now,
	); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("SecondBox lifecycle Workspace delete commit failed: %w", err)
	}
	return nil
}

func (broker *PostgresEffectBroker) resumeWorkspaceDeleteEffect(
	ctx context.Context,
	tx pgx.Tx,
	claim ports.LifecycleReconcileClaim,
	locked rowlock.SandboxWorkspace,
	effectID string,
	initialCommandID string,
	operationID string,
	requestID string,
	now time.Time,
	nextReconcileAt time.Time,
	mutationAcquired bool,
) (bool, error) {
	var state, currentCommandID string
	var retryCount int64
	var effectDeadline time.Time
	var fencingToken []byte
	err := tx.QueryRow(ctx, `
		SELECT state,command_id,retry_count,effect_deadline,fencing_token
		FROM secondbox.lifecycle_effects WHERE id=$1 FOR UPDATE`,
		effectID,
	).Scan(&state, &currentCommandID, &retryCount, &effectDeadline, &fencingToken)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("SecondBox lifecycle Workspace delete retry lookup failed: %w", err)
	}
	if state == "succeeded" {
		// The delete effect finished but its Sandbox was never finalized:
		// durable state disagrees with itself. Failing here would end the
		// reconciler and stop the server, so the row defers with backoff
		// and the anomaly is logged for the operator.
		slog.WarnContext(
			ctx,
			"SecondBox lifecycle Workspace delete succeeded without finalizing its Sandbox",
			"sandboxId", claim.SandboxID,
			"effectId", effectID,
		)
		if err := releaseEffectReconcileClaim(
			ctx, tx, claim, now, nextReconcileAt, "Workspace delete", mutationAcquired,
		); err != nil {
			return false, err
		}
		return true, nil
	}
	if state == "queued" && effectDeadline.After(now) {
		if err := releaseEffectReconcileClaim(
			ctx, tx, claim, now, nextReconcileAt, "Workspace delete", mutationAcquired,
		); err != nil {
			return false, err
		}
		return true, nil
	}
	nextRetryCount := retryCount + 1
	retryCommandID := stableEffectID(
		initialCommandID, fmt.Sprintf("retry-%d", nextRetryCount),
	)
	payload, err := workspaceDeletePayload(
		retryCommandID, operationID, effectID, requestID, locked, fencingToken,
	)
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE secondbox.runner_commands
		SET state=CASE WHEN state='acknowledged' THEN state ELSE 'expired' END,
		    target_connection_id='',updated_at=$2
		WHERE id=$1`,
		currentCommandID, now,
	); err != nil {
		return false, fmt.Errorf("SecondBox lifecycle Workspace delete prior command update failed: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO secondbox.runner_commands (
			id,runner_id,assignment_id,kind,payload,state,target_connection_id,
			delivery_count,created_at,updated_at,delivered_at
		) VALUES ($1,$2,$3,'local-workspace',$4,'pending','',0,$5,$5,NULL)
		ON CONFLICT (id) DO NOTHING`,
		retryCommandID, locked.Workspace.HomeRunnerID, effectID, payload, now,
	); err != nil {
		return false, fmt.Errorf("SecondBox lifecycle Workspace delete retry command insert failed: %w", err)
	}
	deadline := now.Add(broker.config.AssignmentDeadline)
	tag, err := tx.Exec(ctx, `
		UPDATE secondbox.lifecycle_effects
		SET state='queued',command_id=$2,retry_count=$3,effect_deadline=$4,
		    failure_class='',failure_message='',updated_at=$5
		WHERE id=$1 AND retry_count=$6`,
		effectID, retryCommandID, nextRetryCount, deadline, now, retryCount,
	)
	if err != nil {
		return false, fmt.Errorf("SecondBox lifecycle Workspace delete retry update failed: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return false, ports.ErrRevisionConflict
	}
	if _, err := tx.Exec(ctx, `
		UPDATE secondbox.workspaces
		SET mutation_state='deleting',updated_at=$2
		WHERE id=$1 AND mutation_id=$3`,
		locked.WorkspaceID, now, effectID,
	); err != nil {
		return false, fmt.Errorf("SecondBox lifecycle Workspace delete retry mutation update failed: %w", err)
	}
	if err := releaseEffectReconcileClaim(
		ctx, tx, claim, now, nextReconcileAt, "Workspace delete", true,
	); err != nil {
		return false, err
	}
	return true, nil
}

func workspaceDeletePayload(
	commandID string,
	operationID string,
	effectID string,
	requestID string,
	locked rowlock.SandboxWorkspace,
	fencingToken []byte,
) ([]byte, error) {
	command := &runnerv1.LocalWorkspaceCommand{
		MessageId: commandID, CommandVersion: 1,
		Kind:        runnerv1.LocalWorkspaceCommandKind_LOCAL_WORKSPACE_COMMAND_KIND_DELETE,
		OperationId: operationID, EffectId: effectID,
		SandboxId: locked.SandboxID, WorkspaceId: locked.WorkspaceID,
		ExpectedGeneration:   uint64(locked.Generation),
		NextGeneration:       uint64(locked.Generation),
		LogicalCapacityBytes: uint64(locked.Workspace.LogicalCapacityBytes),
		FencingToken:         append([]byte(nil), fencingToken...),
		Correlation: &runnerv1.Correlation{
			RequestId: requestID, OperationId: operationID,
			SandboxId: locked.SandboxID, SandboxGeneration: uint64(locked.Generation),
			RunnerId: locked.Workspace.HomeRunnerID,
		},
	}
	payload, err := proto.Marshal(&runnerv1.ControlPlaneToRunner{
		Message: &runnerv1.ControlPlaneToRunner_LocalWorkspace{
			LocalWorkspace: command,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("SecondBox lifecycle Workspace delete command encoding failed: %w", err)
	}
	return payload, nil
}

type startPlan struct {
	resources         contracts.SandboxResources
	tenantRef         string
	subjectRef        string
	workspaceID       string
	mutationID        string
	generation        int64
	profileRevisionID string
	operationID       string
	requestID         string
	// capacityWaitDeadline is when the originating start Operation stops
	// waiting for placement. Nil waits until the home Runner places it.
	capacityWaitDeadline *time.Time
	egressContext        *string
	spec                 contracts.ProfileRevisionSpec
	image                contracts.PublicExecutionImage
}

func (broker *PostgresEffectBroker) scheduleAndStart(
	ctx context.Context,
	claim ports.LifecycleReconcileClaim,
	now time.Time,
	nextReconcileAt time.Time,
) error {
	effectStartedAt, err := broker.observeAtOrAfter(now)
	if err != nil {
		return err
	}
	plan, err := broker.loadStartPlan(ctx, claim)
	if err != nil {
		return err
	}
	// A start whose waiter has given up must never boot compute later, so the
	// deadline is checked before every placement attempt, including the one
	// that would follow a selected image's preparation.
	if plan.capacityWaitDeadline != nil && !now.Before(*plan.capacityWaitDeadline) {
		return broker.expireStartCapacityWait(ctx, claim, plan, now.UTC())
	}
	deferUntil := nextReconcileAt.UTC()
	if plan.capacityWaitDeadline != nil && plan.capacityWaitDeadline.Before(deferUntil) {
		deferUntil = plan.capacityWaitDeadline.UTC()
	}
	assignmentID := broker.config.NewID("assignment")
	instanceID := broker.config.NewID("instance")
	startMutationID := plan.mutationID
	if startMutationID == "" {
		startMutationID = stableEffectID(
			"workspace-start", claim.SandboxID, fmt.Sprintf("%d", plan.generation),
		)
	}
	commandID := broker.config.NewID("assignment-command")
	fencingToken, err := broker.config.NewFencingToken()
	if err != nil {
		return fmt.Errorf("SecondBox lifecycle fencing token generation failed: %w", err)
	}
	if len(fencingToken) < 32 {
		return errors.New("SecondBox lifecycle fencing token must contain at least 32 bytes")
	}
	networkPolicy, err := assignmentNetworkPolicy(plan.spec.Network)
	if err != nil {
		return broker.failInvalidProfileStart(ctx, claim, plan, err, now.UTC())
	}
	// A default-image start carries no assets: the home Runner boots the
	// bundle it has installed, so a Sandbox survives release upgrades. Only a
	// client-selected image names its components.
	var assets []*runnerv1.AssetReference
	resolvedArtifacts := map[string]string{}
	selectedReference := ""
	if plan.image.RequestedReference != "" {
		var prepared bool
		assets, selectedReference, prepared, err = broker.prepareStartImage(ctx, claim, plan, now.UTC())
		if err != nil {
			if errors.Is(err, ports.ErrAuthorizationDenied) {
				return broker.failStartPreparation(ctx, claim, plan, err, now.UTC(), "authorization_denied", "Workspace request authority is no longer active")
			}
			if errors.Is(err, ports.ErrRevisionConflict) || errors.Is(err, ports.ErrWorkspaceMutation) {
				return err
			}
			return broker.failStartPreparation(ctx, claim, plan, err, now.UTC(), "image_preparation_failed", "Selected execution image could not be prepared")
		}
		if !prepared {
			return broker.deferUnavailableHomeRunnerStart(ctx, claim, plan.generation, deferUntil)
		}
		resolvedArtifacts = map[string]string{
			"runtime": assets[0].ManifestDigest, "toolchain": assets[1].ManifestDigest,
		}
	}
	// The Runner is told which backend prerequisites its Assignment needs. The
	// startup mode travels separately, as its own field, because a Runner decides
	// whether it can honour a mode from its own start paths rather than from a
	// capability string the control plane echoed back at it.
	requiredCapabilities := []string{"network-policy", "storage", "cleanup", "local-workspace"}
	if selectedReference != "" {
		requiredCapabilities = append(requiredCapabilities, contracts.RunnerCapabilityClientSelectedImage)
	}
	if plan.spec.AttributedExecution != nil {
		requiredCapabilities = append(requiredCapabilities, contracts.RunnerCapabilityPerExecAttribution)
	}
	// Placement additionally requires advertised resume capacity for a
	// snapshot_resume revision. There is no cold-boot substitution, so this is a
	// hard admission filter rather than a preference, and it is a control-plane
	// requirement rather than something the Runner is asked to self-assess.
	placementCapabilities := requiredCapabilities
	if plan.spec.Startup.Mode == contracts.StartupModeSnapshotResume {
		placementCapabilities = append(
			append([]string{}, requiredCapabilities...),
			contracts.RunnerCapabilitySnapshotResume,
		)
	}
	deadline := now.UTC().Add(broker.config.AssignmentDeadline)
	assignmentCommand := &runnerv1.AssignmentCommand{
		Fence: &runnerv1.AssignmentFence{
			AssignmentId: assignmentID, SandboxId: claim.SandboxID, InstanceId: instanceID,
			SandboxGeneration: uint64(plan.generation), FencingToken: fencingToken,
		},
		ProfileRevisionId: plan.profileRevisionID,
		Requirements: &runnerv1.ProfileRequirements{
			VcpuCount:                   uint32(plan.resources.VCPUCount),
			MemoryBytes:                 uint64(plan.resources.MemoryBytes),
			DiskBytes:                   uint64(plan.resources.WorkspaceBytes),
			Architecture:                plan.spec.Architecture,
			RequiredCapabilities:        requiredCapabilities,
			StartupMode:                 plan.spec.Startup.Mode,
			MaximumOperationMs:          uint64(plan.spec.Execution.MaximumDeadlineMilliseconds),
			MaximumOutputBytes:          uint64(plan.spec.Execution.MaximumBufferedOutputBytes),
			RequiresTenantEgressContext: *plan.spec.Network.RequiresTenantEgressContext,
		},
		Assets:         assets,
		WorkspaceId:    plan.workspaceID,
		DeadlineUnixMs: uint64(deadline.UnixMilli()),
		Correlation: &runnerv1.Correlation{
			RequestId: plan.requestID, OperationId: plan.operationID, SandboxId: claim.SandboxID,
			SandboxGeneration: uint64(plan.generation),
		},
		NetworkPolicy:  networkPolicy,
		ExecutionImage: &runnerv1.ExecutionImage{Reference: selectedReference},
	}
	if selectedReference == "" {
		assignmentCommand.ExecutionImage = nil
	}
	if plan.egressContext != nil {
		assignmentCommand.EgressContext = *plan.egressContext
	}
	if policy := plan.spec.AttributedExecution; policy != nil {
		// The scheduler resolves only MaximumConnections from current numeric
		// policy when it commits a new Assignment. The gateway stays pinned.
		assignmentCommand.AttributedExecutionPermission = &runnerv1.AttributedExecutionPermission{
			Gateway: policy.Gateway, MaximumConnections: uint32(policy.MaximumConnections),
		}
	}
	planReadyAt, err := broker.observeAtOrAfter(effectStartedAt)
	if err != nil {
		return err
	}
	assignment, created, err := broker.scheduler.Schedule(ctx, scheduler.ScheduleRequest{
		AssignmentID: assignmentID, AssignmentCommandID: commandID,
		InstanceID: instanceID, SandboxID: claim.SandboxID,
		WorkspaceID: plan.workspaceID, StartMutationID: startMutationID,
		ProfileRevisionID: plan.profileRevisionID,
		Requirements: scheduler.Requirements{
			PoolName:     plan.spec.Pool,
			Architecture: plan.spec.Architecture, RequiredCapabilities: placementCapabilities,
			EgressContext: plan.egressContext,
			Capacity: scheduler.Capacity{
				VCPUCount:   plan.resources.VCPUCount,
				MemoryBytes: plan.resources.MemoryBytes,
				DiskBytes:   plan.resources.WorkspaceBytes,
				Instances:   1, Operations: plan.spec.Resources.ConcurrentOperations,
			},
		},
		AssignmentCommand: assignmentCommand, FencingToken: fencingToken,
		ResolvedArtifacts:    resolvedArtifacts,
		ClaimExpiresAt:       now.UTC().Add(broker.config.AssignmentClaimDuration),
		CapacityWaitDeadline: plan.capacityWaitDeadline,
		OperationDeadline:    deadline, RetryLimit: broker.config.RetryLimit,
		SerializationRetryLimit: broker.config.SerializationRetryLimit,
		HeartbeatTimeout:        broker.config.HeartbeatTimeout, Now: now.UTC(),
		EffectStartedAt: effectStartedAt, PlanReadyAt: planReadyAt,
		LifecycleClaimOwner: claim.WorkerID,
	})
	if err != nil {
		if errors.Is(err, ports.ErrAuthorizationDenied) {
			return broker.failStartPreparation(ctx, claim, plan, err, now.UTC(), "authorization_denied", "Workspace request authority is no longer active")
		}
		if errors.Is(err, scheduler.ErrProfileRevisionMismatch) {
			return ports.ErrRevisionConflict
		}
		if errors.Is(err, scheduler.ErrCapacityWaitExpired) {
			expiredAt, err := broker.observeAtOrAfter(now)
			if err != nil {
				return err
			}
			return broker.expireStartCapacityWait(ctx, claim, plan, expiredAt)
		}
		if errors.Is(err, scheduler.ErrHomeRunnerUnavailable) ||
			errors.Is(err, scheduler.ErrEgressContextUnavailable) {
			return broker.deferUnavailableHomeRunnerStart(
				ctx, claim, plan.generation, deferUntil,
			)
		}
		return err
	}
	if created {
		// The new Assignment's transaction already released this claim.
		return nil
	}
	// The Sandbox generation already had an Assignment, which Schedule replayed.
	// Release this claim and schedule the Sandbox as a new Assignment would.
	tx, err := broker.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("SecondBox lifecycle start completion transaction failed: %w", err)
	}
	defer tx.Rollback(ctx)
	// Completion changes only the schedule and claim, never quota usage, so it
	// takes no quota ledger lock.
	tag, err := tx.Exec(ctx, `
		UPDATE secondbox.sandboxes
		SET lifecycle_action='start_instance',
		    next_reconcile_at=CASE WHEN desired_state='running' THEN $4 ELSE $3 END,
		    reconcile_owner='',
		    reconcile_claim_expires_at=NULL,revision=revision+1,updated_at=$3
		WHERE id=$1 AND generation=$2 AND current_instance_id=$5
		  AND reconcile_owner=$6`,
		claim.SandboxID, plan.generation, now.UTC(), assignment.OperationDeadline.UTC(),
		assignment.InstanceID, claim.WorkerID,
	)
	if err != nil {
		return fmt.Errorf("SecondBox lifecycle start claim completion failed: %w", err)
	}
	if tag.RowsAffected() == 0 {
		var currentInstanceID string
		if err := tx.QueryRow(ctx, `
			SELECT current_instance_id FROM secondbox.sandboxes
			WHERE id=$1 AND generation=$2`, claim.SandboxID, plan.generation,
		).Scan(&currentInstanceID); err != nil {
			return fmt.Errorf("SecondBox lifecycle start completion lookup failed: %w", err)
		}
		if currentInstanceID != assignment.InstanceID {
			return ports.ErrRevisionConflict
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("SecondBox lifecycle start completion commit failed: %w", err)
	}
	return nil
}

func (broker *PostgresEffectBroker) observeAtOrAfter(previous time.Time) (time.Time, error) {
	observedAt := broker.config.Now().UTC()
	if observedAt.IsZero() {
		return time.Time{}, errors.New("SecondBox lifecycle effect clock returned zero time")
	}
	if observedAt.Before(previous) {
		return previous.UTC(), nil
	}
	return observedAt, nil
}

// failInvalidProfileStart terminally quarantines a pinned Profile that cannot
// be represented by the trusted asset catalog or network-policy contract.
// This is durable incompatibility, not a transient scheduling condition. It
// must release the Workspace start mutation and fail the originating
// Operation before any Assignment or Instance exists, otherwise reconciliation
// retries forever and even an operator-requested delete remains blocked.
func (broker *PostgresEffectBroker) failInvalidProfileStart(
	ctx context.Context,
	claim ports.LifecycleReconcileClaim,
	plan startPlan,
	cause error,
	now time.Time,
) error {
	return broker.failStartPreparation(ctx, claim, plan, cause, now, "profile_unavailable", "Pinned Profile cannot be resolved to qualified execution assets")
}

func (broker *PostgresEffectBroker) failStartPreparation(ctx context.Context, claim ports.LifecycleReconcileClaim, plan startPlan, cause error, now time.Time, errorCode, safeMessage string) error {
	slog.WarnContext(
		ctx,
		"SecondBox lifecycle start preparation failed",
		"errorCode", errorCode,
		"sandboxId", claim.SandboxID,
		"profileRevisionId", plan.profileRevisionID,
		"error", cause,
	)
	tx, err := broker.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("SecondBox lifecycle invalid Profile failure transaction: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := rowlock.SandboxQuota(ctx, tx, claim.SandboxID); err != nil {
		return fmt.Errorf("SecondBox lifecycle invalid Profile quota lock failed: %w", err)
	}
	locked, err := rowlock.SandboxWorkspaceByID(ctx, tx, claim.SandboxID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ports.ErrRevisionConflict
	}
	if err != nil {
		return fmt.Errorf("SecondBox lifecycle invalid Profile lock failed: %w", err)
	}
	if locked.Revision != claim.Revision || locked.Generation != plan.generation ||
		locked.CurrentInstanceID != "" || locked.ReconcileOwner != claim.WorkerID {
		return ports.ErrRevisionConflict
	}
	if _, err := imagepreparation.CancelSandboxPreparations(ctx, tx, claim.SandboxID, now); err != nil {
		return err
	}
	if locked.Workspace.Mutation.State != "" {
		if locked.Workspace.Mutation.Kind != "start" ||
			locked.Workspace.Mutation.ExpectedGeneration != plan.generation {
			return ports.ErrWorkspaceMutation
		}
		if _, err := tx.Exec(ctx, `
			UPDATE secondbox.workspaces
			SET mutation_kind='',mutation_id='',mutation_effect_id='',
			    mutation_operation_id='',mutation_expected_generation=NULL,
			    mutation_target_generation=NULL,mutation_state='',updated_at=$2
			WHERE id=$1 AND mutation_kind='start'
			  AND mutation_expected_generation=$3`,
			locked.WorkspaceID, now, plan.generation,
		); err != nil {
			return fmt.Errorf("SecondBox lifecycle invalid Profile Workspace release failed: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE secondbox.sandboxes
		SET state='failed',desired_state=CASE WHEN $4='authorization_denied' THEN 'stopped' ELSE desired_state END,lifecycle_action='fail',
		    lifecycle_termination_reason='startup_failed',
		    lifecycle_failure_class='compatibility',
		    lifecycle_failure_message=$2,next_reconcile_at=NULL,
		    reconcile_owner='',reconcile_claim_expires_at=NULL,
		    revision=revision+1,updated_at=$3
		WHERE id=$1`, claim.SandboxID, safeMessage, now, errorCode,
	); err != nil {
		return fmt.Errorf("SecondBox lifecycle invalid Profile Sandbox failure failed: %w", err)
	}
	if plan.operationID != "" {
		if _, err := tx.Exec(ctx, `
			UPDATE secondbox.operations
			SET state='failed',error_code=$4,error_message=$2,
			    retryable=false,started_at=COALESCE(started_at,$3),
			    completed_at=$3,updated_at=$3
			WHERE id=$1 AND state IN ('pending','running')`,
			plan.operationID, safeMessage, now, errorCode,
		); err != nil {
			return fmt.Errorf("SecondBox lifecycle invalid Profile Operation failure failed: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("SecondBox lifecycle invalid Profile failure commit: %w", err)
	}
	return nil
}

// expireStartCapacityWait fails a start Operation whose capacity wait ended
// before placement. It releases the Workspace start mutation and returns the
// Sandbox's desired state to stopped: leaving it wanted running would turn the
// abandoned start into an automatic one that still boots compute nobody waits
// for. The Sandbox keeps its observed state and Workspace, so the caller can
// start it again with a new request.
func (broker *PostgresEffectBroker) expireStartCapacityWait(
	ctx context.Context,
	claim ports.LifecycleReconcileClaim,
	plan startPlan,
	now time.Time,
) error {
	tx, err := broker.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("SecondBox lifecycle capacity wait expiry transaction failed: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := rowlock.SandboxQuota(ctx, tx, claim.SandboxID); err != nil {
		return fmt.Errorf("SecondBox lifecycle capacity wait expiry quota lock failed: %w", err)
	}
	locked, err := rowlock.SandboxWorkspaceByID(ctx, tx, claim.SandboxID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ports.ErrRevisionConflict
	}
	if err != nil {
		return fmt.Errorf("SecondBox lifecycle capacity wait expiry lock failed: %w", err)
	}
	if locked.Revision != claim.Revision || locked.Generation != plan.generation ||
		locked.CurrentInstanceID != "" || locked.ReconcileOwner != claim.WorkerID ||
		locked.DesiredState != contracts.SandboxDesiredStateRunning {
		return ports.ErrRevisionConflict
	}
	if locked.Workspace.Mutation.Kind != "start" ||
		locked.Workspace.Mutation.OperationID != plan.operationID ||
		locked.Workspace.Mutation.ExpectedGeneration != plan.generation {
		return ports.ErrWorkspaceMutation
	}
	if _, err := tx.Exec(ctx, `
		UPDATE secondbox.workspaces
		SET mutation_kind='',mutation_id='',mutation_effect_id='',
		    mutation_operation_id='',mutation_expected_generation=NULL,
		    mutation_target_generation=NULL,mutation_state='',updated_at=$2
		WHERE id=$1 AND mutation_kind='start' AND mutation_operation_id=$3
		  AND mutation_expected_generation=$4`,
		locked.WorkspaceID, now, plan.operationID, plan.generation,
	); err != nil {
		return fmt.Errorf("SecondBox lifecycle capacity wait expiry Workspace release failed: %w", err)
	}
	// Stopped or failed under a stopped desired state is at rest, so the
	// Sandbox leaves the reconciliation schedule until a new intent wakes it.
	if _, err := tx.Exec(ctx, `
		UPDATE secondbox.sandboxes
		SET desired_state='stopped',lifecycle_action='capacity_wait_expired',
		    next_reconcile_at=NULL,reconcile_owner='',reconcile_claim_expires_at=NULL,
		    revision=revision+1,updated_at=$2
		WHERE id=$1`, claim.SandboxID, now,
	); err != nil {
		return fmt.Errorf("SecondBox lifecycle capacity wait expiry Sandbox update failed: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE secondbox.operations
		SET state='failed',error_code='capacity_wait_expired',error_message=$2,
		    retryable=true,started_at=COALESCE(started_at,$3),
		    completed_at=$3,updated_at=$3
		WHERE id=$1 AND state IN ('pending','running')`,
		plan.operationID, "Sandbox start was not placed before its capacity wait ended", now,
	); err != nil {
		return fmt.Errorf("SecondBox lifecycle capacity wait expiry Operation failure failed: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("SecondBox lifecycle capacity wait expiry commit failed: %w", err)
	}
	return nil
}

// deferUnavailableHomeRunnerStart defers a start whose home Runner cannot
// currently take it. The Sandbox is wanted running, so it keeps its poll
// deadline and starts as soon as the Runner is placeable again, and it holds
// the public revision and updated_at for the same reason the invalid-Profile
// deferral does: nothing a caller can observe changed.
func (broker *PostgresEffectBroker) deferUnavailableHomeRunnerStart(
	ctx context.Context,
	claim ports.LifecycleReconcileClaim,
	generation int64,
	nextReconcileAt time.Time,
) error {
	tx, err := broker.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("SecondBox lifecycle unavailable home Runner deferral transaction failed: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := rowlock.SandboxQuota(ctx, tx, claim.SandboxID); err != nil {
		return fmt.Errorf("SecondBox lifecycle unavailable home Runner deferral quota lock failed: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE secondbox.sandboxes
		SET next_reconcile_at=$2,reconcile_owner='',reconcile_claim_expires_at=NULL
		WHERE id=$1 AND generation=$3 AND current_instance_id=''
		  AND revision=$4 AND reconcile_owner=$5`,
		claim.SandboxID, nextReconcileAt, generation, claim.Revision, claim.WorkerID,
	)
	if err != nil {
		return fmt.Errorf("SecondBox lifecycle unavailable home Runner deferral failed: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ports.ErrRevisionConflict
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("SecondBox lifecycle unavailable home Runner deferral commit failed: %w", err)
	}
	return nil
}

func (broker *PostgresEffectBroker) loadStartPlan(
	ctx context.Context,
	claim ports.LifecycleReconcileClaim,
) (startPlan, error) {
	var plan startPlan
	var specJSON []byte
	var metadataJSON []byte
	var imageReference, imageDigest string
	err := broker.pool.QueryRow(ctx, `
		SELECT sandbox.tenant_ref,sandbox.subject_ref,sandbox.lifecycle_request_metadata_json,
		       sandbox.workspace_id,sandbox.generation,sandbox.profile_revision_id,
		       sandbox.egress_context,sandbox.vcpu_count,sandbox.memory_bytes,sandbox.workspace_bytes,
		       revision.spec_json,workspace.mutation_id,
		       COALESCE(operation.id,''),COALESCE(operation.request_id,''),
		       operation.capacity_wait_deadline,
		       sandbox.execution_image_reference,sandbox.execution_image_digest
		FROM secondbox.sandboxes AS sandbox
		JOIN secondbox.workspaces AS workspace ON workspace.id=sandbox.workspace_id
		JOIN secondbox.profile_revisions AS revision ON revision.id=sandbox.profile_revision_id
		LEFT JOIN secondbox.operations AS operation
		  ON operation.id=workspace.mutation_operation_id
		WHERE sandbox.id=$1 AND sandbox.reconcile_owner=$2`,
		claim.SandboxID, claim.WorkerID,
	).Scan(
		&plan.tenantRef, &plan.subjectRef, &metadataJSON,
		&plan.workspaceID, &plan.generation, &plan.profileRevisionID, &plan.egressContext,
		&plan.resources.VCPUCount, &plan.resources.MemoryBytes, &plan.resources.WorkspaceBytes,
		&specJSON, &plan.mutationID, &plan.operationID, &plan.requestID,
		&plan.capacityWaitDeadline,
		&imageReference, &imageDigest,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return startPlan{}, ports.ErrRevisionConflict
	}
	if err != nil {
		return startPlan{}, fmt.Errorf("SecondBox lifecycle start plan lookup failed: %w", err)
	}
	if err := json.Unmarshal(specJSON, &plan.spec); err != nil {
		return startPlan{}, fmt.Errorf("SecondBox lifecycle start Profile decoding failed: %w", err)
	}
	var metadata map[string]string
	if len(metadataJSON) != 0 {
		if err := json.Unmarshal(metadataJSON, &metadata); err != nil {
			return startPlan{}, fmt.Errorf("SecondBox lifecycle start binding decoding failed: %w", err)
		}
	}
	if metadata["executionImageReference"] != "" {
		plan.image, err = contracts.ParseExecutionImageMetadata(metadata)
		if err != nil {
			return startPlan{}, err
		}
	}
	if plan.spec.Network.RequiresTenantEgressContext == nil {
		return startPlan{}, errors.New("SecondBox lifecycle start Profile egress-context requirement is absent")
	}
	if *plan.spec.Network.RequiresTenantEgressContext {
		if plan.egressContext == nil {
			return startPlan{}, errors.New("SecondBox lifecycle start required Sandbox egress-context pin is absent")
		}
		if err := contracts.ValidateEgressContextName(*plan.egressContext); err != nil {
			return startPlan{}, fmt.Errorf("SecondBox lifecycle start Sandbox egress context is invalid: %w", err)
		}
	} else if plan.egressContext != nil {
		return startPlan{}, errors.New("SecondBox lifecycle start isolated Sandbox has an unexpected egress-context pin")
	}
	if plan.operationID == "" {
		if imageDigest != "" {
			plan.image = contracts.PublicExecutionImage{RequestedReference: contracts.ExecutionImageDigestReference(imageReference, imageDigest), ResolvedDigest: imageDigest}
		}
		plan.operationID = stableEffectID(
			"automatic-start",
			claim.SandboxID,
			fmt.Sprintf("%d", plan.generation),
		)
		plan.requestID = "request-" + plan.operationID
	}
	return plan, nil
}

func (broker *PostgresEffectBroker) queueStop(
	ctx context.Context,
	claim ports.LifecycleReconcileClaim,
	terminationReason string,
	now time.Time,
	nextReconcileAt time.Time,
) error {
	tx, err := broker.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("SecondBox lifecycle stop transaction failed: %w", err)
	}
	defer tx.Rollback(ctx)
	locked, err := rowlock.SandboxWorkspaceByID(ctx, tx, claim.SandboxID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ports.ErrRevisionConflict
	}
	if err != nil {
		return fmt.Errorf("SecondBox lifecycle stop Sandbox/Workspace lock failed: %w", err)
	}
	if locked.Revision != claim.Revision {
		return ports.ErrRevisionConflict
	}
	var assignmentID, instanceID, runnerID, operationID, requestID string
	var generation int64
	var fencingToken []byte
	if err := tx.QueryRow(ctx, `
		SELECT assignment.id,assignment.instance_id,assignment.runner_id,
		       assignment.generation,assignment.fencing_token,
		       COALESCE((
		         SELECT operation.id FROM secondbox.operations AS operation
		         WHERE operation.sandbox_id=sandbox.id
		           AND operation.state IN ('pending','running')
		         ORDER BY operation.created_at DESC,operation.id DESC LIMIT 1
		       ),''),
		       COALESCE((
		         SELECT operation.request_id FROM secondbox.operations AS operation
		         WHERE operation.sandbox_id=sandbox.id
		           AND operation.state IN ('pending','running')
		         ORDER BY operation.created_at DESC,operation.id DESC LIMIT 1
		       ),'')
		FROM secondbox.assignments AS assignment
		JOIN secondbox.sandboxes AS sandbox ON sandbox.id=assignment.sandbox_id
		WHERE sandbox.id=$1 AND sandbox.reconcile_owner=$2
		  AND sandbox.revision=$3 AND assignment.generation=sandbox.generation
		  AND assignment.instance_id=sandbox.current_instance_id
		  AND assignment.state IN ('assigned','accepted','starting','ready','uncertain','fencing','failed_terminal','released')
		ORDER BY assignment.created_at DESC,assignment.id DESC LIMIT 1
		FOR UPDATE OF assignment`,
		claim.SandboxID, claim.WorkerID, claim.Revision,
	).Scan(
		&assignmentID, &instanceID, &runnerID, &generation, &fencingToken,
		&operationID, &requestID,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ports.ErrRevisionConflict
		}
		return fmt.Errorf("SecondBox lifecycle stop Assignment lookup failed: %w", err)
	}
	generationText := fmt.Sprintf("%d", generation)
	effectID := stableEffectID("stop-effect", claim.SandboxID, generationText)
	commandID := stableEffectID("stop-command", claim.SandboxID, generationText)
	// Retry exhaustion releases the Workspace mutation, but the existing
	// effect still owns its command history and retry counter. Recover it from
	// durable generation authority, including Assignment-created runner-loss
	// effects, before acquiring a new mutation.
	var mutationEffectID, existingEffectID string
	if locked.Workspace.Mutation.Kind == "stop" {
		mutationEffectID = locked.Workspace.Mutation.EffectID
	}
	err = tx.QueryRow(ctx, `
		SELECT id FROM secondbox.lifecycle_effects
		WHERE sandbox_id=$1 AND generation=$2 AND assignment_id=$3 AND kind='stop'
		  AND ($4='' OR id=$4)
		ORDER BY created_at DESC,id DESC LIMIT 1 FOR UPDATE`,
		claim.SandboxID, generation, assignmentID, mutationEffectID,
	).Scan(&existingEffectID)
	if err == nil {
		effectID = existingEffectID
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("SecondBox lifecycle stop effect authority lookup failed: %w", err)
	}
	operationID, requestID = stopCorrelation(operationID, requestID, effectID)
	workspace := locked.Workspace
	if workspace.State != "ready" || workspace.Generation != generation ||
		locked.Generation != generation {
		return ports.ErrGenerationFenced
	}
	// An explicit retry may already hold a queued start for this failed
	// generation. finish_stop rebinds its pending Operation to the successor.
	// Stop exhaustion can leave the Assignment ready, so the Sandbox failure
	// and exact queued mutation establish recovery authority here.
	replaceFailedStart := locked.SandboxState == contracts.SandboxStateFailed &&
		workspace.Mutation.Kind == "start" && workspace.Mutation.State == "queued" &&
		workspace.Mutation.OperationID == operationID &&
		workspace.Mutation.ExpectedGeneration == generation &&
		workspace.Mutation.TargetGeneration == generation
	mutationAcquired := workspace.Mutation.State == "" || replaceFailedStart
	if mutationAcquired {
		tag, err := tx.Exec(ctx, `
			UPDATE secondbox.workspaces
			SET mutation_kind='stop',mutation_id=$2,mutation_effect_id=$2,
			    mutation_operation_id=$2,mutation_expected_generation=$3,
			    mutation_target_generation=$4,mutation_state='stopping',updated_at=$5
			WHERE id=$1 AND (mutation_state='' OR $6)`,
			workspace.ID, effectID, generation, generation+1, now.UTC(), replaceFailedStart,
		)
		if err != nil {
			return fmt.Errorf("SecondBox lifecycle stop Workspace mutation acquisition failed: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return ports.ErrWorkspaceMutation
		}
	} else if workspace.Mutation.Kind != "stop" ||
		workspace.Mutation.ID != effectID ||
		workspace.Mutation.EffectID != effectID ||
		workspace.Mutation.ExpectedGeneration != generation ||
		workspace.Mutation.TargetGeneration != generation+1 {
		return ports.ErrWorkspaceMutation
	}
	deadline := now.UTC().Add(broker.config.AssignmentDeadline)
	command := &runnerv1.FenceCommand{
		Fence: &runnerv1.AssignmentFence{
			AssignmentId: assignmentID, SandboxId: claim.SandboxID, InstanceId: instanceID,
			SandboxGeneration: uint64(generation), FencingToken: fencingToken,
		},
		Reason:         runnerv1.FenceReason_FENCE_REASON_OPERATOR_REQUEST,
		DeadlineUnixMs: uint64(deadline.UnixMilli()),
		Correlation: &runnerv1.Correlation{
			RequestId: requestID, OperationId: operationID, SandboxId: claim.SandboxID,
			InstanceId: instanceID, SandboxGeneration: uint64(generation),
			AssignmentId: assignmentID, RunnerId: runnerID,
		},
	}
	payload, err := proto.Marshal(&runnerv1.ControlPlaneToRunner{
		Message: &runnerv1.ControlPlaneToRunner_Fence{Fence: command},
	})
	if err != nil {
		return fmt.Errorf("SecondBox lifecycle Fence command encoding failed: %w", err)
	}
	handled, err := broker.resumeStopEffect(
		ctx, tx, claim, effectID, commandID, runnerID, assignmentID,
		workspace.ID, payload, deadline, now.UTC(), nextReconcileAt.UTC(),
		mutationAcquired || locked.SandboxState == contracts.SandboxStateFailed,
	)
	if err != nil {
		return err
	}
	if handled {
		if locked.SandboxState == contracts.SandboxStateFailed {
			if _, err := tx.Exec(ctx, `
				UPDATE secondbox.sandboxes
				SET state='stopping',lifecycle_action='stop_instance'
				WHERE id=$1`, claim.SandboxID); err != nil {
				return fmt.Errorf("SecondBox lifecycle stop recovery transition failed: %w", err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		return broker.cancelStopSessions(ctx, claim.SandboxID, generation, now)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO secondbox.lifecycle_effects (
			id,sandbox_id,generation,kind,state,assignment_id,instance_id,runner_id,
			command_id,storage_object_id,fencing_token,retry_count,retry_limit,
			effect_deadline,claim_owner,claim_expires_at,failure_class,failure_message,
			payload_json,evidence_json,created_at,updated_at
		) VALUES (
			$1,$2,$3,'stop','queued',$4,$5,$6,$7,'',$8,0,$9,$10,'',$11,
			'','','{}','{}',$12,$12
		) ON CONFLICT (id) DO NOTHING`,
		effectID, claim.SandboxID, generation, assignmentID, instanceID, runnerID,
		commandID, fencingToken, broker.config.RetryLimit, deadline, now.UTC(), now.UTC(),
	); err != nil {
		return fmt.Errorf("SecondBox lifecycle stop effect insert failed: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO secondbox.runner_commands (
			id,runner_id,assignment_id,kind,payload,state,target_connection_id,
			delivery_count,created_at,updated_at,delivered_at
		) VALUES ($1,$2,$3,'lifecycle_fence',$4,'pending','',0,$5,$5,NULL)
		ON CONFLICT (id) DO NOTHING`,
		commandID, runnerID, assignmentID, payload, now.UTC(),
	); err != nil {
		return fmt.Errorf("SecondBox lifecycle Fence command insert failed: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE secondbox.sandboxes
		SET state='stopping',lifecycle_action='stop_instance',
		    lifecycle_termination_reason=CASE WHEN $4='' THEN lifecycle_termination_reason ELSE $4 END,
		    next_reconcile_at=$5,reconcile_owner='',reconcile_claim_expires_at=NULL,
		    revision=revision+1,updated_at=$6
		WHERE id=$1 AND generation=$2 AND revision=$3 AND reconcile_owner=$7`,
		claim.SandboxID, generation, claim.Revision, terminationReason,
		nextReconcileAt.UTC(), now.UTC(), claim.WorkerID,
	)
	if err != nil {
		return fmt.Errorf("SecondBox lifecycle stop transition failed: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ports.ErrRevisionConflict
	}
	if err := lifecycleprojection.RecordTeardownStage(
		ctx, tx, claim.SandboxID,
		lifecycleprojection.StageTeardownFenceDispatched, now,
	); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("SecondBox lifecycle stop commit failed: %w", err)
	}
	return broker.cancelStopSessions(ctx, claim.SandboxID, generation, now)
}

func (broker *PostgresEffectBroker) cancelStopSessions(
	ctx context.Context,
	sandboxID string,
	generation int64,
	now time.Time,
) error {
	if _, err := broker.config.SessionCanceller.CancelSandboxSessions(
		ctx, sandboxID, generation, "Sandbox drain grace expired", now.UTC(),
	); err != nil {
		return fmt.Errorf("SecondBox lifecycle forced session cancellation failed: %w", err)
	}
	return nil
}

func stopCorrelation(operationID string, requestID string, effectID string) (string, string) {
	if operationID == "" {
		operationID = effectID
	}
	if requestID == "" {
		requestID = "request-" + operationID
	}
	return operationID, requestID
}

func (broker *PostgresEffectBroker) resumeStopEffect(
	ctx context.Context,
	tx pgx.Tx,
	claim ports.LifecycleReconcileClaim,
	effectID string,
	initialCommandID string,
	runnerID string,
	assignmentID string,
	workspaceID string,
	commandPayload []byte,
	nextDeadline time.Time,
	now time.Time,
	nextReconcileAt time.Time,
	recoveryChanged bool,
) (bool, error) {
	var state, currentCommandID string
	var retryCount, retryLimit int64
	var effectDeadline time.Time
	err := tx.QueryRow(ctx, `
		SELECT state,command_id,retry_count,retry_limit,effect_deadline
		FROM secondbox.lifecycle_effects WHERE id=$1 FOR UPDATE`,
		effectID,
	).Scan(&state, &currentCommandID, &retryCount, &retryLimit, &effectDeadline)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("SecondBox lifecycle stop retry lookup failed: %w", err)
	}
	if state == "runner_failed" && claim.ObservedState == contracts.SandboxStateFailed {
		// Only a newly claimed recovery intent renews an exhausted effect.
		// Keep the counter monotonic so command identities are never reused.
		retryLimit = retryCount + broker.config.RetryLimit + 1
		if _, err := tx.Exec(ctx, `
			UPDATE secondbox.lifecycle_effects
			SET state='queued',retry_limit=$2,effect_deadline=$3,
			    failure_class='',failure_message='',updated_at=$3
			WHERE id=$1`, effectID, retryLimit, now); err != nil {
			return false, fmt.Errorf("SecondBox lifecycle stop recovery renewal failed: %w", err)
		}
		state, effectDeadline = "queued", now
	}
	if state != "queued" || effectDeadline.After(now) {
		if err := releaseEffectReconcileClaim(
			ctx, tx, claim, now, nextReconcileAt, "stop", recoveryChanged,
		); err != nil {
			return false, err
		}
		return true, nil
	}
	if retryCount >= retryLimit {
		const failureMessage = "stop command exhausted its delivery deadline retry bound"
		tag, err := tx.Exec(ctx, `
			UPDATE secondbox.lifecycle_effects
			SET state='runner_failed',failure_class='stop_retry_exhausted',
			    failure_message=$2,updated_at=$3
			WHERE id=$1 AND state='queued' AND retry_count=$4`,
			effectID, failureMessage, now, retryCount,
		)
		if err != nil {
			return false, fmt.Errorf("SecondBox lifecycle stop retry exhaustion failed: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return false, ports.ErrRevisionConflict
		}
		// The command may already be terminal (acknowledged, expired, or
		// failed); the exhaustion transition only requires that it can no
		// longer be delivered, so zero affected rows is an acceptable
		// outcome rather than a fault.
		if _, err := tx.Exec(ctx, `
			UPDATE secondbox.runner_commands
			SET state='failed',target_connection_id='',updated_at=$2
			WHERE id=$1 AND state IN ('pending','delivering','delivered')`,
			currentCommandID, now,
		); err != nil {
			return false, fmt.Errorf("SecondBox lifecycle stop exhausted command failed: %w", err)
		}
		// An exhausted stop can never reach finish_stop (that requires the
		// mutation to be runner_succeeded), so nothing downstream releases
		// the Workspace stop mutation. Leaving it held would block every
		// later Workspace mutation, including the restart that recovers a
		// failed Sandbox.
		if _, err := tx.Exec(ctx, `
			UPDATE secondbox.workspaces
			SET mutation_kind='',mutation_id='',mutation_effect_id='',
			    mutation_operation_id='',mutation_expected_generation=NULL,
			    mutation_target_generation=NULL,mutation_state='',updated_at=$3
			WHERE id=$1 AND mutation_kind='stop' AND mutation_id=$2`,
			workspaceID, effectID, now,
		); err != nil {
			return false, fmt.Errorf("SecondBox lifecycle stop exhausted Workspace mutation release failed: %w", err)
		}
		if err := releaseEffectReconcileClaim(
			ctx, tx, claim, now, nextReconcileAt, "stop", true,
		); err != nil {
			return false, err
		}
		return true, nil
	}
	nextRetryCount := retryCount + 1
	retryCommandID := stableEffectID(
		initialCommandID, fmt.Sprintf("retry-%d", nextRetryCount),
	)
	// Once the Runner has fenced compute, retry the local generation advance
	// itself. Replacing it with another fence would lose the receipt boundary.
	var commandKind, commandAssignmentID string
	var persistedPayload []byte
	if err := tx.QueryRow(ctx, `
		SELECT kind,assignment_id,payload FROM secondbox.runner_commands WHERE id=$1`,
		currentCommandID,
	).Scan(&commandKind, &commandAssignmentID, &persistedPayload); err != nil {
		return false, fmt.Errorf("SecondBox lifecycle stop retry command lookup failed: %w", err)
	}
	if commandKind == "local-workspace" {
		if commandAssignmentID != effectID {
			return false, errors.New("SecondBox lifecycle generation retry command authority is invalid")
		}
		commandPayload = persistedPayload
		if _, err := tx.Exec(ctx, `
			UPDATE secondbox.workspaces SET mutation_state='advancing',updated_at=$3
			WHERE id=$1 AND mutation_kind='stop' AND mutation_id=$2`,
			workspaceID, effectID, now); err != nil {
			return false, fmt.Errorf("SecondBox lifecycle stop generation retry failed: %w", err)
		}
	} else if commandKind != "lifecycle_fence" || commandAssignmentID != assignmentID {
		return false, errors.New("SecondBox lifecycle stop retry command authority is invalid")
	}
	if _, err := tx.Exec(ctx, `
		UPDATE secondbox.runner_commands
		SET state='expired',target_connection_id='',updated_at=$2
		WHERE id=$1 AND state IN ('pending','delivering','delivered')`,
		currentCommandID, now,
	); err != nil {
		return false, fmt.Errorf("SecondBox lifecycle stop expired command update failed: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO secondbox.runner_commands (
			id,runner_id,assignment_id,kind,payload,state,target_connection_id,
			delivery_count,created_at,updated_at,delivered_at
		) VALUES ($1,$2,$3,$6,$4,'pending','',0,$5,$5,NULL)`,
		retryCommandID, runnerID, commandAssignmentID, commandPayload, now, commandKind,
	); err != nil {
		return false, fmt.Errorf("SecondBox lifecycle stop retry command insert failed: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE secondbox.lifecycle_effects
		SET command_id=$2,retry_count=$3,effect_deadline=$4,
		    failure_class='stop_deadline_retry',
		    failure_message='stop command delivery deadline expired; retry queued',
		    updated_at=$5
		WHERE id=$1 AND state='queued' AND retry_count=$6`,
		effectID, retryCommandID, nextRetryCount, nextDeadline, now, retryCount,
	)
	if err != nil {
		return false, fmt.Errorf("SecondBox lifecycle stop retry evidence update failed: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return false, ports.ErrRevisionConflict
	}
	if err := releaseEffectReconcileClaim(
		ctx, tx, claim, now, nextReconcileAt, "stop", true,
	); err != nil {
		return false, err
	}
	return true, nil
}

// Pure waits retain the public revision and timestamp. Callers must include
// changes in the enclosing transaction (mutation acquisition and failed-state
// recovery), not just changes to the effect. Retries and exhaustion advance.
// The Sandbox/Workspace and effect rows remain locked until commit; releasing
// the non-empty owner rejects replay until another claim. The worker consumes
// claims sequentially, never replaying an old claim after reacquiring the row.
func releaseEffectReconcileClaim(
	ctx context.Context,
	tx pgx.Tx,
	claim ports.LifecycleReconcileClaim,
	now time.Time,
	nextReconcileAt time.Time,
	effectKind string,
	advanceRevision bool,
) error {
	tag, err := tx.Exec(ctx, `
		UPDATE secondbox.sandboxes
		SET next_reconcile_at=$2,reconcile_owner='',reconcile_claim_expires_at=NULL,
		    revision=revision+CASE WHEN $6 THEN 1 ELSE 0 END,
		    updated_at=CASE WHEN $6 THEN $3 ELSE updated_at END
		WHERE id=$1 AND revision=$4 AND reconcile_owner=$5`,
		claim.SandboxID, nextReconcileAt, now, claim.Revision, claim.WorkerID, advanceRevision,
	)
	if err != nil {
		return fmt.Errorf("SecondBox lifecycle %s reconcile release failed: %w", effectKind, err)
	}
	if tag.RowsAffected() != 1 {
		return ports.ErrRevisionConflict
	}
	return nil
}

func assignmentNetworkPolicy(policy contracts.NetworkPolicy) (*runnerv1.NetworkPolicy, error) {
	resolved := &runnerv1.NetworkPolicy{}
	switch policy.Mode {
	case "deny_all":
		resolved.Mode = runnerv1.NetworkPolicyMode_NETWORK_POLICY_MODE_DENY_ALL
	case "allow_list":
		resolved.Mode = runnerv1.NetworkPolicyMode_NETWORK_POLICY_MODE_ALLOW_LIST
	default:
		return nil, errors.New("SecondBox lifecycle Profile network mode is invalid")
	}
	for _, destination := range policy.Destinations {
		item := &runnerv1.NetworkDestination{Port: uint32(destination.Port)}
		switch destination.Protocol {
		case "tcp":
			item.Protocol = runnerv1.NetworkDestinationProtocol_NETWORK_DESTINATION_PROTOCOL_TCP
		case "http":
			item.Protocol = runnerv1.NetworkDestinationProtocol_NETWORK_DESTINATION_PROTOCOL_HTTP
		case "https":
			item.Protocol = runnerv1.NetworkDestinationProtocol_NETWORK_DESTINATION_PROTOCOL_HTTPS
		default:
			return nil, errors.New("SecondBox lifecycle Profile network protocol is invalid")
		}
		switch {
		case destination.Domain != "":
			item.Target = &runnerv1.NetworkDestination_Domain{Domain: destination.Domain}
		case destination.CIDR != "":
			item.Target = &runnerv1.NetworkDestination_Cidr{Cidr: destination.CIDR}
		default:
			return nil, errors.New("SecondBox lifecycle Profile network target is absent")
		}
		resolved.Destinations = append(resolved.Destinations, item)
	}
	return resolved, nil
}

func stableEffectID(kind string, components ...string) string {
	hasher := sha256.New()
	hasher.Write([]byte(kind))
	for _, component := range components {
		hasher.Write([]byte{0})
		hasher.Write([]byte(component))
	}
	return kind + "-" + hex.EncodeToString(hasher.Sum(nil))[:32]
}
