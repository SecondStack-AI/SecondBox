// Package store implements PostgreSQL-backed SecondBox control-plane authority.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"

	runnerv1 "github.com/SecondStack-AI/SecondBox/gen/runner/v1"
	"github.com/SecondStack-AI/SecondBox/internal/observability"
	"github.com/SecondStack-AI/SecondBox/internal/ports"
	"github.com/SecondStack-AI/SecondBox/internal/store/rowlock"
	"github.com/SecondStack-AI/SecondBox/internal/workspacearchive"
	"github.com/SecondStack-AI/SecondBox/pkg/contracts"
)

// PostgresControlPlaneStore persists standalone SecondBox authority.
type PostgresControlPlaneStore struct {
	pool                      *pgxpool.Pool
	archiveTransfers          workspacearchive.TransferProvider
	archiveProfileIdleSeconds map[string]int64
	archiveConfigured         bool
	workspaceCapacityScanMu   sync.Mutex
	workspaceCapacityLastPool string
}

// NewPostgresControlPlaneStore connects to the required PostgreSQL authority.
func NewPostgresControlPlaneStore(ctx context.Context, databaseURL string) (*PostgresControlPlaneStore, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("SecondBox PostgreSQL pool creation failed: %w", err)
	}
	controlPlaneStore := &PostgresControlPlaneStore{pool: pool}
	if err := controlPlaneStore.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return controlPlaneStore, nil
}

// Close releases all PostgreSQL connections.
func (store *PostgresControlPlaneStore) Close() {
	store.pool.Close()
}

// Ping proves the PostgreSQL authority is reachable.
func (store *PostgresControlPlaneStore) Ping(ctx context.Context) error {
	if err := store.pool.Ping(ctx); err != nil {
		return fmt.Errorf("SecondBox PostgreSQL readiness failed: %w", err)
	}
	return nil
}

func (store *PostgresControlPlaneStore) CreateProfile(
	ctx context.Context,
	profile contracts.Profile,
	idempotency ports.AdminIdempotencyInput,
) (contracts.Profile, ports.AdminIdempotencyResult, error) {
	specJSON, err := json.Marshal(profile.CurrentRevision.Spec)
	if err != nil {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, fmt.Errorf("SecondBox ProfileRevision spec encoding failed: %w", err)
	}
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, fmt.Errorf("SecondBox Profile create transaction failed: %w", err)
	}
	defer tx.Rollback(ctx)
	var replayed contracts.Profile
	idempotencyResult, found, err := lookupAdminIdempotency(ctx, tx, idempotency, &replayed)
	if err != nil {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, err
	}
	if found {
		if err := tx.Commit(ctx); err != nil {
			return contracts.Profile{}, ports.AdminIdempotencyResult{}, fmt.Errorf("SecondBox Profile idempotency replay commit failed: %w", err)
		}
		return replayed, idempotencyResult, nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO secondbox.profiles (name,state,current_revision_id,revision,created_at,updated_at)
		VALUES ($1,$2,$3,$4,$5,$6)`,
		profile.Name, profile.State, profile.CurrentRevision.ID, profile.Revision, profile.CreatedAt, profile.UpdatedAt,
	); err != nil {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, fmt.Errorf("SecondBox Profile insert failed: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO secondbox.profile_revisions (id,profile_name,revision_number,spec_json,created_at)
		VALUES ($1,$2,$3,$4,$5)`,
		profile.CurrentRevision.ID, profile.Name, profile.CurrentRevision.Number, specJSON, profile.CurrentRevision.CreatedAt,
	); err != nil {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, fmt.Errorf("SecondBox ProfileRevision insert failed: %w", err)
	}
	idempotencyResult, err = insertAdminIdempotency(ctx, tx, idempotency, profile)
	if err != nil {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, fmt.Errorf("SecondBox Profile create commit failed: %w", err)
	}
	return profile, idempotencyResult, nil
}

func (store *PostgresControlPlaneStore) ReviseProfile(
	ctx context.Context,
	name string,
	revision contracts.ProfileRevision,
	expectedRevision int64,
	now time.Time,
	idempotency ports.AdminIdempotencyInput,
) (contracts.Profile, ports.AdminIdempotencyResult, error) {
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, fmt.Errorf("SecondBox Profile revise transaction failed: %w", err)
	}
	defer tx.Rollback(ctx)
	var replayed contracts.Profile
	idempotencyResult, found, err := lookupAdminIdempotency(ctx, tx, idempotency, &replayed)
	if err != nil {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, err
	}
	if found {
		if err := tx.Commit(ctx); err != nil {
			return contracts.Profile{}, ports.AdminIdempotencyResult{}, fmt.Errorf("SecondBox Profile idempotency replay commit failed: %w", err)
		}
		return replayed, idempotencyResult, nil
	}
	profile, err := scanProfile(tx.QueryRow(ctx, profileSelect+` WHERE profile.name=$1 FOR UPDATE OF profile`, name))
	if err != nil {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, mapNotFound(err, ports.ErrProfileNotFound)
	}
	if expectedRevision > 0 && expectedRevision != profile.Revision {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, ports.ErrRevisionConflict
	}
	revision.Number = profile.CurrentRevision.Number + 1
	specJSON, err := json.Marshal(revision.Spec)
	if err != nil {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, fmt.Errorf("SecondBox ProfileRevision spec encoding failed: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO secondbox.profile_revisions (id,profile_name,revision_number,spec_json,created_at)
		VALUES ($1,$2,$3,$4,$5)`, revision.ID, name, revision.Number, specJSON, revision.CreatedAt,
	); err != nil {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, fmt.Errorf("SecondBox ProfileRevision append failed: %w", err)
	}
	profile.CurrentRevision = revision
	profile.Revisions = append(profile.Revisions, revision)
	profile.Revision++
	profile.UpdatedAt = now.UTC()
	if _, err := tx.Exec(ctx, `
		UPDATE secondbox.profiles SET current_revision_id=$2,revision=$3,updated_at=$4 WHERE name=$1`,
		name, revision.ID, profile.Revision, profile.UpdatedAt,
	); err != nil {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, fmt.Errorf("SecondBox Profile head update failed: %w", err)
	}
	idempotencyResult, err = insertAdminIdempotency(ctx, tx, idempotency, profile)
	if err != nil {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, fmt.Errorf("SecondBox Profile revise commit failed: %w", err)
	}
	return profile, idempotencyResult, nil
}

func (store *PostgresControlPlaneStore) DisableProfile(
	ctx context.Context,
	name string,
	expectedRevision int64,
	now time.Time,
	idempotency ports.AdminIdempotencyInput,
) (contracts.Profile, ports.AdminIdempotencyResult, error) {
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, fmt.Errorf("SecondBox Profile disable transaction failed: %w", err)
	}
	defer tx.Rollback(ctx)
	var replayed contracts.Profile
	idempotencyResult, found, err := lookupAdminIdempotency(ctx, tx, idempotency, &replayed)
	if err != nil {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, err
	}
	if found {
		if err := tx.Commit(ctx); err != nil {
			return contracts.Profile{}, ports.AdminIdempotencyResult{}, fmt.Errorf("SecondBox Profile idempotency replay commit failed: %w", err)
		}
		return replayed, idempotencyResult, nil
	}
	profile, err := scanProfile(tx.QueryRow(ctx, profileSelect+` WHERE profile.name=$1 FOR UPDATE OF profile`, name))
	if err != nil {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, mapNotFound(err, ports.ErrProfileNotFound)
	}
	if expectedRevision > 0 && expectedRevision != profile.Revision {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, ports.ErrRevisionConflict
	}
	if profile.State != contracts.ProfileStateDisabled {
		profile.State = contracts.ProfileStateDisabled
		profile.Revision++
		profile.UpdatedAt = now.UTC()
		if _, err := tx.Exec(ctx, `
			UPDATE secondbox.profiles SET state=$2,revision=$3,updated_at=$4 WHERE name=$1`,
			name, profile.State, profile.Revision, profile.UpdatedAt,
		); err != nil {
			return contracts.Profile{}, ports.AdminIdempotencyResult{}, fmt.Errorf("SecondBox Profile disable failed: %w", err)
		}
	}
	idempotencyResult, err = insertAdminIdempotency(ctx, tx, idempotency, profile)
	if err != nil {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return contracts.Profile{}, ports.AdminIdempotencyResult{}, fmt.Errorf("SecondBox Profile disable commit failed: %w", err)
	}
	return profile, idempotencyResult, nil
}

func (store *PostgresControlPlaneStore) GetProfile(ctx context.Context, name string) (contracts.Profile, error) {
	profile, err := scanProfile(store.pool.QueryRow(ctx, profileSelect+` WHERE profile.name=$1`, name))
	return profile, mapNotFound(err, ports.ErrProfileNotFound)
}

func (store *PostgresControlPlaneStore) ListProfiles(
	ctx context.Context,
	limit int,
	cursor string,
) (contracts.ProfilePage, error) {
	boundary, err := store.resolvePostgresListCursor(
		ctx,
		profileListCursorResource,
		"",
		cursor,
		`SELECT created_at FROM secondbox.profiles WHERE name=$1`,
	)
	if err != nil {
		return contracts.ProfilePage{}, err
	}
	rows, err := store.pool.Query(ctx, profileSelect+`
		WHERE NOT $1 OR (profile.created_at,profile.name) > ($2,$3)
		ORDER BY profile.created_at,profile.name
		LIMIT $4`,
		boundary.Active, boundary.CreatedAt, boundary.ItemKey, limit+1)
	if err != nil {
		return contracts.ProfilePage{}, fmt.Errorf("SecondBox Profile list failed: %w", err)
	}
	defer rows.Close()
	page := contracts.ProfilePage{Items: make([]contracts.Profile, 0)}
	for rows.Next() {
		profile, scanErr := scanProfile(rows)
		if scanErr != nil {
			return contracts.ProfilePage{}, fmt.Errorf("SecondBox Profile list scan failed: %w", scanErr)
		}
		page.Items = append(page.Items, profile)
	}
	if err := rows.Err(); err != nil {
		return contracts.ProfilePage{}, fmt.Errorf("SecondBox Profile list rows failed: %w", err)
	}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		page.NextCursor, err = encodePostgresListNextCursor(
			profileListCursorResource, "", page.Items[limit-1].Name,
		)
		if err != nil {
			return contracts.ProfilePage{}, err
		}
	}
	return page, nil
}

func (store *PostgresControlPlaneStore) RegisterRunnerPool(
	ctx context.Context,
	pool contracts.RunnerPool,
) error {
	architecturesJSON, err := json.Marshal(pool.Architectures)
	if err != nil {
		return fmt.Errorf("SecondBox runner-pool architectures encoding failed: %w", err)
	}
	capabilitiesJSON, err := json.Marshal(pool.Capabilities)
	if err != nil {
		return fmt.Errorf("SecondBox runner-pool capabilities encoding failed: %w", err)
	}
	if _, err := store.pool.Exec(ctx, `
		INSERT INTO secondbox.runner_pools (
			name,state,architectures_json,capabilities_json,
			ready_runner_count,revision,created_at,updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT (name) DO UPDATE SET
			state=EXCLUDED.state,architectures_json=EXCLUDED.architectures_json,
			capabilities_json=EXCLUDED.capabilities_json,
			ready_runner_count=EXCLUDED.ready_runner_count,
			revision=secondbox.runner_pools.revision+1,updated_at=EXCLUDED.updated_at`,
		pool.Name, pool.State, architecturesJSON, capabilitiesJSON,
		pool.ReadyRunnerCount, pool.Revision, pool.CreatedAt, pool.UpdatedAt,
	); err != nil {
		return fmt.Errorf("SecondBox RunnerPool registration failed: %w", err)
	}
	return nil
}

func (store *PostgresControlPlaneStore) CreateSandbox(
	ctx context.Context,
	input ports.CreateSandboxInput,
) (contracts.Sandbox, contracts.Operation, bool, error) {
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, fmt.Errorf("SecondBox Sandbox create transaction failed: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := rowlock.TenantAndSubjectQuota(
		ctx, tx, input.Principal.TenantRef, input.Principal.SubjectRef,
	); err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, fmt.Errorf("SecondBox Sandbox quota lock failed: %w", err)
	}
	lockKey := input.Principal.TenantRef + "\x1f" + input.Principal.SubjectRef +
		"\x1fcreate-sandbox\x1f" + input.IdempotencyKey
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, lockKey); err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, fmt.Errorf("SecondBox Sandbox idempotency lock failed: %w", err)
	}
	var priorHash, priorSandboxID string
	var expiresAt time.Time
	idempotencyErr := tx.QueryRow(ctx, `
		SELECT request_hash,response_resource_id,expires_at
		FROM secondbox.idempotency_records
		WHERE tenant_ref=$1 AND subject_ref=$2
		  AND operation='sandbox.create' AND target_id='' AND idempotency_key=$3`,
		input.Principal.TenantRef, input.Principal.SubjectRef, input.IdempotencyKey,
	).Scan(&priorHash, &priorSandboxID, &expiresAt)
	if idempotencyErr == nil {
		expired, err := deleteExpiredIdempotencyRecord(
			ctx, tx, input.Principal.TenantRef, input.Principal.SubjectRef,
			"sandbox.create", "", input.IdempotencyKey, expiresAt, input.Sandbox.CreatedAt,
		)
		if err != nil {
			return contracts.Sandbox{}, contracts.Operation{}, false, fmt.Errorf("SecondBox expired Sandbox idempotency cleanup failed: %w", err)
		}
		if expired {
			idempotencyErr = pgx.ErrNoRows
		} else {
			sandbox, err := getSandboxWithQuerier(
				ctx, tx, input.Principal.TenantRef, input.Principal.SubjectRef, priorSandboxID,
			)
			if err != nil {
				return contracts.Sandbox{}, contracts.Operation{}, false, err
			}
			operation, err := getCreateOperationWithQuerier(
				ctx, tx, input.Principal.TenantRef, input.Principal.SubjectRef, priorSandboxID,
			)
			if err != nil {
				return contracts.Sandbox{}, contracts.Operation{}, false, err
			}
			if err := verifySandboxReplayHash(priorHash, input.RequestHash, input.LegacyCapacityWaitHash, operation); err != nil {
				return contracts.Sandbox{}, contracts.Operation{}, false, err
			}
			if err := tx.Commit(ctx); err != nil {
				return contracts.Sandbox{}, contracts.Operation{}, false, fmt.Errorf("SecondBox Sandbox idempotency replay commit failed: %w", err)
			}
			return sandbox, operation, false, nil
		}
	}
	if !errors.Is(idempotencyErr, pgx.ErrNoRows) {
		return contracts.Sandbox{}, contracts.Operation{}, false, fmt.Errorf("SecondBox Sandbox idempotency lookup failed: %w", idempotencyErr)
	}
	tenantQuota, subjectQuota, err := lockTenantAndSubjectQuotaForAdmission(
		ctx, tx, input.Principal.TenantRef, input.Principal.SubjectRef, input.Sandbox.CreatedAt,
	)
	if err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, err
	}

	profile, err := scanProfile(tx.QueryRow(ctx, profileSelect+`
		WHERE profile.name=$1 FOR SHARE OF profile`, input.Sandbox.Profile))
	if err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, mapNotFound(err, ports.ErrProfileNotFound)
	}
	if profile.State != contracts.ProfileStateEnabled {
		return contracts.Sandbox{}, contracts.Operation{}, false, ports.ErrProfileDisabled
	}
	resolvedResources, err := resolveSandboxResources(profile.CurrentRevision.Spec, input.Resources)
	if err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, err
	}
	selection, err := readSubjectSandboxSelection(ctx, tx, input.Principal.TenantRef, input.Principal.SubjectRef, input.Sandbox.Profile)
	if err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, err
	}
	var selectedLifecycle *contracts.SandboxLifecycleLimits
	if selection != nil {
		selectedLifecycle = &selection.Lifecycle
	}
	resolvedLifecycle, err := profile.CurrentRevision.Spec.ResolveLifecycle(selectedLifecycle)
	if err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, fmt.Errorf("%w: %w", ports.ErrProfilePolicyCeilingExceeded, err)
	}
	lifecycleJSON, err := json.Marshal(resolvedLifecycle)
	if err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, err
	}
	runningCreate := profile.CurrentRevision.Spec.Lifecycle.InitialState == contracts.SandboxDesiredStateRunning
	queuedCreate := runningCreate && input.CapacityWaitNotAfter != nil
	pool := profile.CurrentRevision.Spec.Pool
	if runningCreate && !queuedCreate {
		if err := requireEmptyWorkspaceCapacityQueue(ctx, tx, pool); err != nil {
			return contracts.Sandbox{}, contracts.Operation{}, false, err
		}
	}
	resourceAccountKey := ""
	if runningCreate {
		if err := admitResourceAccount(ctx, tx, input.Principal, profile.CurrentRevision.Spec.RequireResourceAccount, input.ResourceAccount, resolvedResources); err != nil && !(queuedCreate && workspaceAccountContention(err)) {
			return contracts.Sandbox{}, contracts.Operation{}, false, err
		}
		resourceAccountKey = input.ResourceAccount.AccountKey()
	}
	placementSpec := sandboxPlacementSpec(profile.CurrentRevision.Spec, resolvedResources)
	var tenantEgressContext *string
	if err := tx.QueryRow(ctx, `SELECT egress_context FROM secondbox.tenants WHERE ref=$1`, input.Principal.TenantRef).Scan(&tenantEgressContext); err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, fmt.Errorf("SecondBox Tenant egress-context lookup failed: %w", err)
	}
	if profile.CurrentRevision.Spec.Network.RequiresTenantEgressContext == nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, errors.New("SecondBox Profile egress-context requirement is absent")
	}
	if *profile.CurrentRevision.Spec.Network.RequiresTenantEgressContext {
		if tenantEgressContext == nil {
			return contracts.Sandbox{}, contracts.Operation{}, false, ports.ErrTenantEgressContextRequired
		}
		if err := contracts.ValidateEgressContextName(*tenantEgressContext); err != nil {
			return contracts.Sandbox{}, contracts.Operation{}, false, fmt.Errorf("SecondBox persisted Tenant egress context is invalid: %w", err)
		}
	} else {
		tenantEgressContext = nil
	}
	if err := applySandboxCapacityNotAfter(ctx, tx, &input.Operation, input.CapacityWaitNotAfter); err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, err
	}
	waitForInitialCapacity := queuedCreate ||
		(input.SourceSnapshotID == "" && input.Operation.CapacityWaitDeadline != nil && store.archiveTransfers != nil)
	if err := ensureCompatibleRunnerPool(ctx, tx, profile.CurrentRevision.Spec, waitForInitialCapacity); err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, err
	}
	homeRunnerID := ""
	switch {
	case queuedCreate:
		if input.SourceSnapshotID != "" {
			// The clone effect retains the source Snapshot while no Runner is bound.
			if _, err := lockSnapshotCloneHome(ctx, tx, input.Principal, input.SourceSnapshotID, placementSpec, input.Sandbox.CreatedAt); err != nil {
				return contracts.Sandbox{}, contracts.Operation{}, false, err
			}
		}
	case input.SourceSnapshotID == "":
		homeRunnerID, err = selectInitialHomeRunner(ctx, tx, placementSpec, tenantEgressContext)
	default:
		homeRunnerID, err = selectSnapshotCloneHomeRunner(
			ctx,
			tx,
			input.Principal,
			input.SourceSnapshotID,
			placementSpec,
			tenantEgressContext,
			input.Sandbox.CreatedAt,
		)
	}
	if err != nil {
		if !(errors.Is(err, ports.ErrHomeRunnerUnavailable) && waitForInitialCapacity) {
			return contracts.Sandbox{}, contracts.Operation{}, false, err
		}
	}
	subjectUsage, err := readSubjectQuotaUsage(ctx, tx, input.Principal.TenantRef, input.Principal.SubjectRef, input.Sandbox.CreatedAt)
	if err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, err
	}
	tenantUsage, err := readTenantQuotaUsage(ctx, tx, input.Principal.TenantRef, input.Sandbox.CreatedAt)
	if err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, err
	}
	requestedCPU := int64(0)
	requestedMemory := int64(0)
	requestedActiveInstances := int64(0)
	if profile.CurrentRevision.Spec.Lifecycle.InitialState == contracts.SandboxDesiredStateRunning {
		requestedActiveInstances = 1
		requestedCPU = resolvedResources.VCPUCount
		requestedMemory = resolvedResources.MemoryBytes
	}
	tenantDelta := quotaUsage{
		sandboxes: 1, activeInstances: requestedActiveInstances,
		vcpuCount: requestedCPU, memoryBytes: requestedMemory,
	}
	if quotaWouldExceed(
		subjectQuota, subjectUsage, requestedCPU, requestedMemory, requestedActiveInstances,
	) || tenantDataPlaneQuotaWouldExceed(tenantQuota, tenantUsage, tenantDelta) {
		if subjectDurableQuotaWouldExceed(subjectQuota, subjectUsage) ||
			tenantDurableQuotaWouldExceed(tenantQuota, tenantUsage, tenantDelta) ||
			!computeQuotaCanFit(subjectQuota, tenantQuota, tenantDelta) {
			return contracts.Sandbox{}, contracts.Operation{}, false, ports.ErrQuotaExceeded
		}
		if !queuedCreate {
			return contracts.Sandbox{}, contracts.Operation{}, false, ports.ErrComputeQuotaExceeded
		}
	}

	sandbox := input.Sandbox
	sandbox.Lifecycle = resolvedLifecycle
	sandbox.Resources = resolvedResources
	sandbox.ResourceAccountKey = resourceAccountKey
	sandbox.TenantRef = input.Principal.TenantRef
	sandbox.SubjectRef = input.Principal.SubjectRef
	sandbox.EgressContext = clonePostgresOptionalString(tenantEgressContext)
	sandbox.ProfileRevisionID = profile.CurrentRevision.ID
	sandbox.Workspace.TenantRef = input.Principal.TenantRef
	sandbox.Workspace.SubjectRef = input.Principal.SubjectRef
	sandbox.Workspace.Generation = sandbox.Generation
	sandbox.Workspace.State = "creating"
	sandbox.Workspace.SizeBytes = resolvedResources.WorkspaceBytes
	if input.WorkspaceEffectID == "" || input.WorkspaceCommandID == "" || len(input.FencingToken) < 32 {
		return contracts.Sandbox{}, contracts.Operation{}, false,
			errors.New("SecondBox Workspace create effect identity and fence are required")
	}
	sandbox.DesiredState = profile.CurrentRevision.Spec.Lifecycle.InitialState
	if queuedCreate {
		sandbox.DesiredState = contracts.SandboxDesiredStateStopped
	}
	sandbox.State = contracts.SandboxStateCreating
	input.Operation.State = contracts.OperationStatePending
	initialLifecycleIntent := "create_workspace"
	workspaceMutationKind := "create"
	workspaceEffectKind := "local_workspace_create"
	workspaceCommandKind := runnerv1.LocalWorkspaceCommandKind_LOCAL_WORKSPACE_COMMAND_KIND_CREATE
	if input.SourceSnapshotID != "" {
		workspaceMutationKind = "clone"
		workspaceEffectKind = "local_workspace_clone"
		workspaceCommandKind =
			runnerv1.LocalWorkspaceCommandKind_LOCAL_WORKSPACE_COMMAND_KIND_CLONE_FROM_SNAPSHOT
	}
	metadataJSON, err := json.Marshal(sandbox.Metadata)
	if err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, fmt.Errorf("SecondBox Sandbox metadata encoding failed: %w", err)
	}
	lifecycleRequestMetadataJSON, err := json.Marshal(input.LifecycleRequestMetadata)
	if err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, fmt.Errorf("SecondBox lifecycle request metadata encoding failed: %w", err)
	}
	compatibilityJSON, err := json.Marshal(map[string]any{
		"pool": profile.CurrentRevision.Spec.Pool, "architecture": profile.CurrentRevision.Spec.Architecture,
	})
	if err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, fmt.Errorf("SecondBox Sandbox compatibility encoding failed: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO secondbox.workspaces (
			id,tenant_ref,subject_ref,sandbox_id,home_runner_id,state,logical_capacity_bytes,
			generation,mutation_kind,mutation_id,mutation_effect_id,mutation_operation_id,
			mutation_expected_generation,mutation_target_generation,mutation_state,local_receipt_json,
			created_at,updated_at
		) VALUES (
			$1,$2,$3,$4,$5,'creating',$6,$7,
			$12,$8,$8,$9,$7,$7,'queued','{}',
			$10,$11
		)`,
		sandbox.Workspace.ID, sandbox.TenantRef, sandbox.SubjectRef,
		sandbox.ID, homeRunnerID, resolvedResources.WorkspaceBytes,
		sandbox.Workspace.Generation, input.WorkspaceEffectID, input.Operation.ID,
		sandbox.Workspace.CreatedAt, sandbox.Workspace.UpdatedAt,
		workspaceMutationKind,
	); err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, fmt.Errorf("SecondBox Workspace insert failed: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO secondbox.sandboxes (
			id,tenant_ref,subject_ref,profile_name,profile_revision_id,state,desired_state,generation,workspace_id,
			current_instance_id,egress_context,metadata_json,compatibility_summary_json,last_activity_at,revision,
			lifecycle_termination_reason,lifecycle_failure_class,lifecycle_failure_message,lifecycle_intent_kind,
			reconcile_owner,reconcile_claim_expires_at,next_reconcile_at,reconcile_retry_count,
			reconcile_retry_limit,created_at,updated_at,deleted_at,vcpu_count,memory_bytes,workspace_bytes,lifecycle_policy_json,
			lifecycle_request_metadata_json,execution_image_reference,resource_account_key
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,$32,$33,NULLIF($34,''))`,
		sandbox.ID, sandbox.TenantRef, sandbox.SubjectRef,
		sandbox.Profile, sandbox.ProfileRevisionID, sandbox.State,
		sandbox.DesiredState, sandbox.Generation, sandbox.Workspace.ID, "", sandbox.EgressContext, metadataJSON,
		compatibilityJSON, sandbox.LastActivityAt, sandbox.Revision, "", "", "", initialLifecycleIntent,
		"", nil, nil, 0, 8, sandbox.CreatedAt, sandbox.UpdatedAt, sandbox.DeletedAt,
		sandbox.Resources.VCPUCount, sandbox.Resources.MemoryBytes, sandbox.Resources.WorkspaceBytes, lifecycleJSON,
		lifecycleRequestMetadataJSON, input.LifecycleRequestMetadata["executionImageReference"], resourceAccountKey,
	); err != nil {
		if isSandboxNameConflict(err) {
			return contracts.Sandbox{}, contracts.Operation{}, false, ports.ErrSandboxNameConflict
		}
		return contracts.Sandbox{}, contracts.Operation{}, false, fmt.Errorf("SecondBox Sandbox insert failed: %w", err)
	}
	input.Operation.SandboxID = sandbox.ID
	if err := insertOperation(
		ctx, tx, sandbox.TenantRef, sandbox.SubjectRef, input.Operation,
	); err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, err
	}
	if queuedCreate {
		if err := recordWorkspaceCapacityIntent(ctx, tx, pool, input.Operation.ID, input.Principal, input.ResourceAccount); err != nil {
			return contracts.Sandbox{}, contracts.Operation{}, false, err
		}
	}
	localCommand := &runnerv1.LocalWorkspaceCommand{
		CommandVersion: 1,
		Kind:           workspaceCommandKind,
		OperationId:    input.Operation.ID, EffectId: input.WorkspaceEffectID,
		SandboxId: sandbox.ID, WorkspaceId: sandbox.Workspace.ID,
		SnapshotId:           input.SourceSnapshotID,
		ExpectedGeneration:   uint64(sandbox.Generation),
		NextGeneration:       uint64(sandbox.Generation),
		LogicalCapacityBytes: uint64(resolvedResources.WorkspaceBytes),
		FencingToken:         append([]byte(nil), input.FencingToken...),
		Correlation: &runnerv1.Correlation{
			RequestId: input.Operation.RequestID, OperationId: input.Operation.ID,
			SandboxId: sandbox.ID, SandboxGeneration: uint64(sandbox.Generation),
			RunnerId: homeRunnerID,
		},
	}
	commandPayload, err := proto.Marshal(&runnerv1.ControlPlaneToRunner{
		Message: &runnerv1.ControlPlaneToRunner_LocalWorkspace{LocalWorkspace: localCommand},
	})
	if err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false,
			fmt.Errorf("SecondBox Workspace create command encoding failed: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO secondbox.lifecycle_effects (
			id,sandbox_id,generation,kind,state,assignment_id,instance_id,runner_id,
			command_id,storage_object_id,fencing_token,retry_count,retry_limit,
			effect_deadline,claim_owner,claim_expires_at,failure_class,failure_message,
			payload_json,evidence_json,created_at,updated_at
		) VALUES (
			$1,$2,$3,$9,'queued','','',$4,$5,$10,$6,0,8,
			$7,'',$8,'','','{}','{}',$8,$8
		)`,
		input.WorkspaceEffectID, sandbox.ID, sandbox.Generation, homeRunnerID,
		input.WorkspaceCommandID, input.FencingToken, input.Operation.CreatedAt.Add(10*time.Minute),
		input.Operation.CreatedAt, workspaceEffectKind, input.SourceSnapshotID,
	); err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false,
			fmt.Errorf("SecondBox Workspace create effect insert failed: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO secondbox.runner_commands (
			id,runner_id,assignment_id,kind,payload,state,target_connection_id,
			delivery_count,created_at,updated_at,delivered_at
		) VALUES ($1,$2,$3,'local-workspace',$4,'pending','',0,$5,$5,NULL)`,
		input.WorkspaceCommandID, homeRunnerID, input.WorkspaceEffectID,
		commandPayload, input.Operation.CreatedAt,
	); err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false,
			fmt.Errorf("SecondBox Workspace create command insert failed: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO secondbox.idempotency_records (
			tenant_ref,subject_ref,operation,target_id,idempotency_key,
			request_hash,response_resource_id,created_at,expires_at
		) VALUES ($1,$2,'sandbox.create','',$3,$4,$5,$6,$7)`,
		sandbox.TenantRef, sandbox.SubjectRef,
		input.IdempotencyKey, input.RequestHash, sandbox.ID,
		sandbox.CreatedAt, input.IdempotencyEnds,
	); err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, fmt.Errorf("SecondBox Sandbox idempotency insert failed: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, fmt.Errorf("SecondBox Sandbox create commit failed: %w", err)
	}
	return sandbox, input.Operation, true, nil
}

func (store *PostgresControlPlaneStore) GetSandbox(
	ctx context.Context,
	tenantRef string,
	subjectRef string,
	sandboxID string,
) (contracts.Sandbox, error) {
	return getSandboxWithQuerier(ctx, store.pool, tenantRef, subjectRef, sandboxID)
}

// GetSubjectUsage reads one subject's current quota and aggregate reservations.
func (store *PostgresControlPlaneStore) GetSubjectUsage(
	ctx context.Context,
	tenantRef string,
	subjectRef string,
) (contracts.SubjectUsage, error) {
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		return contracts.SubjectUsage{}, fmt.Errorf("SecondBox subject usage transaction failed: %w", err)
	}
	defer tx.Rollback(ctx)
	limits, err := readSubjectQuota(ctx, tx, tenantRef, subjectRef)
	if err != nil {
		return contracts.SubjectUsage{}, err
	}
	usage, err := readSubjectQuotaUsage(ctx, tx, tenantRef, subjectRef, time.Now())
	if err != nil {
		return contracts.SubjectUsage{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return contracts.SubjectUsage{}, fmt.Errorf("SecondBox subject usage commit failed: %w", err)
	}
	return contracts.SubjectUsage{
		TenantRef: tenantRef, SubjectRef: subjectRef, Limits: limits,
		Usage: contracts.QuotaUsage{
			Sandboxes: usage.sandboxes, ActiveInstances: usage.activeInstances,
			VCPUCount: usage.vcpuCount, MemoryBytes: usage.memoryBytes,
			Snapshots: usage.snapshots, PortSessions: usage.portSessions,
			ConcurrentOperations: usage.concurrentOperations,
		},
	}, nil
}

func (store *PostgresControlPlaneStore) ListSandboxes(
	ctx context.Context,
	tenantRef string,
	subjectRef string,
	limit int,
	cursor string,
	selection contracts.SandboxListFilter,
) (contracts.SandboxPage, error) {
	normalized, err := selection.Normalize()
	if err != nil {
		field := &ports.InvalidFieldError{Field: "id", Reason: "must name Sandbox IDs and repeat at most 64 times"}
		if _, stateErr := (contracts.SandboxListFilter{States: selection.States}).Normalize(); stateErr != nil {
			field = &ports.InvalidFieldError{Field: "state", Reason: "must name Sandbox states and repeat at most 9 times"}
		}
		return contracts.SandboxPage{}, errors.Join(field, err)
	}
	selection = normalized
	filter, err := encodeSandboxMetadataFilter(selection.Metadata)
	if err != nil {
		return contracts.SandboxPage{}, err
	}
	// The filter joins the cursor scope so a cursor issued for one filter can
	// never be replayed against a different one.
	encodedSelection, err := json.Marshal(selection)
	if err != nil {
		return contracts.SandboxPage{}, err
	}
	scope := "tenant=" + tenantRef + "\x1fsubject=" + subjectRef +
		"\x1ffilter=" + string(encodedSelection)
	boundary, err := store.resolvePostgresListCursor(
		ctx,
		sandboxListCursorResource,
		scope,
		cursor,
		`SELECT created_at FROM secondbox.sandboxes
		 WHERE tenant_ref=$1 AND subject_ref=$2 AND id=$3`,
		tenantRef,
		subjectRef,
	)
	if err != nil {
		return contracts.SandboxPage{}, err
	}
	var filterArgument any
	if filter != nil {
		filterArgument = string(filter)
	}
	rows, err := store.pool.Query(ctx, sandboxSelect+`
		WHERE sandbox.tenant_ref=$1 AND sandbox.subject_ref=$2
		  AND (NOT $3 OR (sandbox.created_at,sandbox.id) > ($4,$5))
		  AND ($7::jsonb IS NULL OR sandbox.metadata_json @> $7::jsonb)
		  AND (cardinality($8::text[])=0 OR sandbox.state=ANY($8::text[]))
		  AND (cardinality($9::text[])=0 OR sandbox.id=ANY($9::text[]))
		ORDER BY sandbox.created_at,sandbox.id
		LIMIT $6`,
		tenantRef, subjectRef, boundary.Active, boundary.CreatedAt, boundary.ItemKey,
		limit+1, filterArgument, append([]string{}, selection.States...), append([]string{}, selection.IDs...))
	if err != nil {
		return contracts.SandboxPage{}, fmt.Errorf("SecondBox Sandbox list failed: %w", err)
	}
	defer rows.Close()
	page := contracts.SandboxPage{Items: make([]contracts.Sandbox, 0)}
	for rows.Next() {
		sandbox, scanErr := scanSandbox(rows)
		if scanErr != nil {
			return contracts.SandboxPage{}, fmt.Errorf("SecondBox Sandbox list scan failed: %w", scanErr)
		}
		page.Items = append(page.Items, sandbox)
	}
	if err := rows.Err(); err != nil {
		return contracts.SandboxPage{}, fmt.Errorf("SecondBox Sandbox list rows failed: %w", err)
	}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		page.NextCursor, err = encodePostgresListNextCursor(
			sandboxListCursorResource, scope, page.Items[limit-1].ID,
		)
		if err != nil {
			return contracts.SandboxPage{}, err
		}
	}
	return page, nil
}

// encodeSandboxMetadataFilter renders a containment filter, or nil when the
// caller requested no filter.
func encodeSandboxMetadataFilter(metadata map[string]string) ([]byte, error) {
	if len(metadata) == 0 {
		return nil, nil
	}
	// json.Marshal sorts map keys, so the encoding is stable across requests and
	// safe to embed in a page cursor scope.
	filter, err := json.Marshal(metadata)
	if err != nil {
		return nil, fmt.Errorf("SecondBox Sandbox metadata filter encode failed: %w", err)
	}
	return filter, nil
}

// isSandboxNameConflict reports a violation of the reserved-name unique index.
func isSandboxNameConflict(err error) bool {
	var postgresError *pgconn.PgError
	return errors.As(err, &postgresError) &&
		postgresError.Code == "23505" &&
		postgresError.ConstraintName == sandboxNameIndexName
}

const sandboxNameIndexName = "sandboxes_subject_name_idx"

func (store *PostgresControlPlaneStore) GetOperation(
	ctx context.Context,
	tenantRef string,
	subjectRef string,
	operationID string,
) (contracts.Operation, error) {
	return getOperationWithQuerier(
		ctx, store.pool, tenantRef, subjectRef, `id=$3`, operationID,
	)
}

// GetTenantOperation returns one Operation without accepting a caller-supplied Subject assertion.
func (store *PostgresControlPlaneStore) GetTenantOperation(
	ctx context.Context,
	tenantRef string,
	operationID string,
) (contracts.Operation, error) {
	var subjectRef string
	if err := store.pool.QueryRow(ctx, `
		SELECT subject_ref FROM secondbox.operations WHERE tenant_ref=$1 AND id=$2`,
		tenantRef, operationID,
	).Scan(&subjectRef); err != nil {
		return contracts.Operation{}, mapNotFound(err, ports.ErrSandboxNotFound)
	}
	return getOperationWithQuerier(ctx, store.pool, tenantRef, subjectRef, `id=$3`, operationID)
}

// Earlier servers included a positive capacity wait in the recorded hash.
// Only the original admitted bound can reproduce that identity during an
// upgrade. A caller's new remaining wait never changes an accepted deadline.
func verifySandboxReplayHash(recorded, stable string, legacyHash func(contracts.CapacityWaitBound) (string, error), operation contracts.Operation) error {
	if recorded == stable {
		return nil
	}
	if legacyHash != nil && operation.CapacityWaitDeadline != nil {
		originalWait := operation.CapacityWaitDeadline.Sub(operation.CreatedAt).Milliseconds()
		hash, err := legacyHash(contracts.CapacityWaitBound(originalWait))
		if err != nil {
			return err
		}
		if recorded == hash {
			return nil
		}
	}
	return ports.ErrIdempotencyConflict
}

func getCreateOperationWithQuerier(
	ctx context.Context,
	querier queryRower,
	tenantRef string,
	subjectRef string,
	sandboxID string,
) (contracts.Operation, error) {
	return getOperationWithQuerier(
		ctx, querier, tenantRef, subjectRef,
		`sandbox_id=$3 AND kind='create'`, sandboxID,
	)
}

func getOperationWithQuerier(
	ctx context.Context,
	querier queryRower,
	tenantRef string,
	subjectRef string,
	predicate string,
	identifier string,
) (contracts.Operation, error) {
	queries := map[string]string{
		"id=$3": `WHERE tenant_ref=$1 AND subject_ref=$2 AND id=$3`,
		"sandbox_id=$3 AND kind='create'": `WHERE tenant_ref=$1 AND subject_ref=$2
			AND sandbox_id=$3 AND kind='create'`,
	}
	where, ok := queries[predicate]
	if !ok {
		return contracts.Operation{}, errors.New("SecondBox Operation lookup predicate is invalid")
	}
	var operation contracts.Operation
	var errorCode, errorMessage, snapshotID string
	var retryable bool
	var requestMetadataJSON []byte
	var queueAhead *int64
	var queueReason string
	var observedAt time.Time
	err := querier.QueryRow(ctx, `
		SELECT id,tenant_ref,subject_ref,sandbox_id,snapshot_id,kind,state,request_id,request_metadata_json,error_code,error_message,retryable,
		       created_at,started_at,completed_at,updated_at,capacity_wait_deadline,
		       CASE WHEN current_operation.admission_sequence IS NOT NULL
		         AND current_operation.admitted_at IS NULL AND current_operation.state IN ('pending','running')
		         AND current_operation.capacity_wait_deadline > statement_timestamp()
		       THEN (SELECT count(*) FROM secondbox.operations AS older
		         WHERE older.admission_pool=current_operation.admission_pool
		           AND older.admission_sequence<current_operation.admission_sequence
		           AND older.admitted_at IS NULL AND older.state IN ('pending','running')
		           AND older.capacity_wait_deadline>statement_timestamp()) END,
		       admission_wait_reason,statement_timestamp()
		FROM secondbox.operations AS current_operation `+where+` ORDER BY created_at LIMIT 1`,
		tenantRef, subjectRef, identifier,
	).Scan(
		&operation.ID, &operation.TenantRef, &operation.SubjectRef,
		&operation.SandboxID, &snapshotID, &operation.Kind, &operation.State, &operation.RequestID,
		&requestMetadataJSON,
		&errorCode, &errorMessage, &retryable, &operation.CreatedAt, &operation.StartedAt,
		&operation.CompletedAt, &operation.UpdatedAt, &operation.CapacityWaitDeadline,
		&queueAhead, &queueReason, &observedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return contracts.Operation{}, ports.ErrSandboxNotFound
	}
	if err != nil {
		return contracts.Operation{}, fmt.Errorf("SecondBox Operation lookup failed: %w", err)
	}
	if queueAhead != nil {
		operation.WorkspaceCapacityQueue = &contracts.WorkspaceCapacityQueuePosition{Ahead: *queueAhead, Reason: queueReason, DeadlineAt: *operation.CapacityWaitDeadline, ObservedAt: observedAt}
	}
	if errorCode != "" {
		operation.Error = &contracts.Problem{
			Type:  "https://secondbox.dev/problems/" + errorCode,
			Title: errorMessage, Status: 503, Code: errorCode,
			RequestID: operation.RequestID, Retryable: retryable,
		}
	}
	if len(requestMetadataJSON) > 0 {
		if err := json.Unmarshal(requestMetadataJSON, &operation.RequestMetadata); err != nil {
			return contracts.Operation{}, fmt.Errorf("SecondBox Operation request metadata decoding failed: %w", err)
		}
	}
	if snapshotID != "" {
		snapshot, err := scanSnapshot(querier.QueryRow(
			ctx, snapshotSelect+` WHERE id=$1 AND tenant_ref=$2 AND subject_ref=$3`,
			snapshotID, tenantRef, subjectRef,
		))
		if err != nil {
			return contracts.Operation{}, fmt.Errorf("SecondBox Operation Snapshot projection failed: %w", err)
		}
		operation.Snapshot = &snapshot
	}
	if operation.Kind == "prepare_image" {
		preparation := contracts.ImagePreparation{Image: contracts.PublicExecutionImage{RequestedReference: operation.RequestMetadata["executionImageReference"]}}
		// Admission captures the target set on the resolve effect, so a poll
		// before resolution reports that count instead of an empty preparation.
		var capturedTargets int
		if err := querier.QueryRow(ctx, `SELECT count(*) FILTER (WHERE payload_json->>'role'='prepare'),count(*) FILTER (WHERE payload_json->>'role'='prepare' AND state='completed'),COALESCE(max(evidence_json->>'resolved_digest') FILTER (WHERE payload_json->>'role'='resolve'),''),COALESCE(max(jsonb_array_length(payload_json->'targets')) FILTER (WHERE payload_json->>'role'='resolve'),0) FROM secondbox.lifecycle_effects WHERE assignment_id=$1 AND kind='prepare_image'`, operation.ID).Scan(&preparation.TargetRunners, &preparation.PreparedRunners, &preparation.Image.ResolvedDigest, &capturedTargets); err != nil {
			return contracts.Operation{}, err
		}
		if preparation.TargetRunners == 0 {
			preparation.TargetRunners = capturedTargets
		}
		operation.ImagePreparation = &preparation
	}
	return operation, nil
}

func (store *PostgresControlPlaneStore) ListAuditEvents(
	ctx context.Context,
	tenantRef string,
	limit int,
) ([]contracts.AuditEvent, error) {
	rows, err := store.pool.Query(ctx, `
		SELECT id,tenant_ref,subject_ref,actor_kind,actor_id,action,resource_kind,resource_id,
		       outcome,request_id,details_json,created_at
		FROM secondbox.audit_events
		WHERE ($1='' OR tenant_ref=$1)
		ORDER BY created_at DESC,id DESC LIMIT $2`, tenantRef, limit)
	if err != nil {
		return nil, fmt.Errorf("SecondBox audit list failed: %w", err)
	}
	defer rows.Close()
	events := make([]contracts.AuditEvent, 0)
	for rows.Next() {
		var event contracts.AuditEvent
		var detailsJSON []byte
		if err := rows.Scan(
			&event.ID, &event.TenantRef, &event.SubjectRef,
			&event.ActorKind, &event.ActorID, &event.Action,
			&event.ResourceKind, &event.ResourceID, &event.Outcome, &event.RequestID,
			&detailsJSON, &event.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("SecondBox audit list scan failed: %w", err)
		}
		if err := json.Unmarshal(detailsJSON, &event.Details); err != nil {
			return nil, fmt.Errorf("SecondBox audit details decoding failed: %w", err)
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

// AppendAuditEvent persists service-layer mutation evidence.
func (store *PostgresControlPlaneStore) AppendAuditEvent(
	ctx context.Context,
	event contracts.AuditEvent,
) error {
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("SecondBox audit transaction failed: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := insertAuditEvent(ctx, tx, event); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("SecondBox audit commit failed: %w", err)
	}
	return nil
}

func (store *PostgresControlPlaneStore) ReadMetricsSnapshot(
	ctx context.Context,
) (contracts.MetricsSnapshot, error) {
	snapshot := contracts.MetricsSnapshot{
		SandboxStates: map[string]int64{
			contracts.SandboxStateCreating: 0, contracts.SandboxStateStopped: 0,
			contracts.SandboxStateStarting: 0, contracts.SandboxStateReady: 0,
			contracts.SandboxStateDraining: 0, contracts.SandboxStateStopping: 0,
			contracts.SandboxStateFailed: 0, contracts.SandboxStateDeleting: 0,
			contracts.SandboxStateDeleted: 0,
		},
		OperationStates: map[string]int64{
			contracts.OperationStatePending: 0, contracts.OperationStateRunning: 0,
			contracts.OperationStateSucceeded: 0, contracts.OperationStateFailed: 0,
			contracts.OperationStateCancelled: 0,
		},
	}
	snapshot.ResourceAccountAllocationStates = maps.Clone(snapshot.SandboxStates)
	for query, destination := range map[string]map[string]int64{
		`SELECT state,count(*) FROM secondbox.sandboxes WHERE resource_account_key IS NOT NULL AND secondbox.sandbox_quota_active(state,desired_state,current_instance_id) GROUP BY state`: snapshot.ResourceAccountAllocationStates,
		`SELECT state,count(*) FROM secondbox.sandboxes GROUP BY state`:  snapshot.SandboxStates,
		`SELECT state,count(*) FROM secondbox.operations GROUP BY state`: snapshot.OperationStates,
	} {
		rows, err := store.pool.Query(ctx, query)
		if err != nil {
			return contracts.MetricsSnapshot{}, fmt.Errorf("SecondBox metrics projection failed: %w", err)
		}
		for rows.Next() {
			var state string
			var count int64
			if err := rows.Scan(&state, &count); err != nil {
				rows.Close()
				return contracts.MetricsSnapshot{}, fmt.Errorf("SecondBox metrics projection scan failed: %w", err)
			}
			if _, fixed := destination[state]; fixed {
				destination[state] = count
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return contracts.MetricsSnapshot{}, fmt.Errorf("SecondBox metrics projection iteration failed: %w", err)
		}
		rows.Close()
	}
	rows, err := store.pool.Query(ctx, `
		SELECT kind,state,count(*),
		       COALESCE(sum(EXTRACT(EPOCH FROM (completed_at-created_at))),0),
		       count(*) FILTER (WHERE completed_at-created_at <= interval '5 milliseconds'),
		       count(*) FILTER (WHERE completed_at-created_at <= interval '10 milliseconds'),
		       count(*) FILTER (WHERE completed_at-created_at <= interval '25 milliseconds'),
		       count(*) FILTER (WHERE completed_at-created_at <= interval '50 milliseconds'),
		       count(*) FILTER (WHERE completed_at-created_at <= interval '100 milliseconds'),
		       count(*) FILTER (WHERE completed_at-created_at <= interval '250 milliseconds'),
		       count(*) FILTER (WHERE completed_at-created_at <= interval '500 milliseconds'),
		       count(*) FILTER (WHERE completed_at-created_at <= interval '1 second'),
		       count(*) FILTER (WHERE completed_at-created_at <= interval '2.5 seconds'),
		       count(*) FILTER (WHERE completed_at-created_at <= interval '5 seconds'),
		       count(*) FILTER (WHERE completed_at-created_at <= interval '10 seconds'),
		       count(*) FILTER (WHERE completed_at-created_at <= interval '30 seconds'),
		       count(*) FILTER (WHERE completed_at-created_at <= interval '60 seconds'),
		       count(*) FILTER (WHERE completed_at-created_at <= interval '120 seconds')
		FROM secondbox.operations
		WHERE completed_at IS NOT NULL
		  AND state IN ('succeeded','failed','cancelled')
		  AND kind IN (
		      'create','start','drain','stop','delete',
		      'snapshot_create','snapshot_delete','snapshot_restore',
		      'cancel_exec','cancel_terminal'
		  )
		GROUP BY kind,state
		ORDER BY kind,state`)
	if err != nil {
		return contracts.MetricsSnapshot{}, fmt.Errorf("SecondBox Operation duration metrics projection failed: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var metric contracts.OperationDurationMetric
		var bucketCounts [len(observability.DurationBucketsSeconds)]uint64
		destinations := []any{
			&metric.Kind, &metric.TerminalState, &metric.Histogram.Count,
			&metric.Histogram.SumSeconds,
		}
		for index := range bucketCounts {
			destinations = append(destinations, &bucketCounts[index])
		}
		if err := rows.Scan(destinations...); err != nil {
			return contracts.MetricsSnapshot{}, fmt.Errorf("SecondBox Operation duration metrics scan failed: %w", err)
		}
		metric.Histogram.BucketCounts = append([]uint64(nil), bucketCounts[:]...)
		snapshot.OperationDurations = append(snapshot.OperationDurations, metric)
	}
	if err := rows.Err(); err != nil {
		return contracts.MetricsSnapshot{}, fmt.Errorf("SecondBox Operation duration metrics iteration failed: %w", err)
	}
	rows.Close()
	if err := store.readTimingMetrics(ctx, &snapshot); err != nil {
		return contracts.MetricsSnapshot{}, err
	}
	return snapshot, nil
}

type rowScanner interface {
	Scan(...any) error
}

type queryRower interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

const profileSelect = `
	SELECT profile.name,profile.state,profile.revision,profile.created_at,profile.updated_at,
	       revision.id,revision.revision_number,revision.spec_json,revision.created_at,
	       (SELECT jsonb_agg(jsonb_build_object(
	           'id',history.id,'number',history.revision_number,
	           'spec',history.spec_json,'createdAt',history.created_at
	       ) ORDER BY history.revision_number)
	        FROM secondbox.profile_revisions AS history
	        WHERE history.profile_name=profile.name)
	FROM secondbox.profiles AS profile
	JOIN secondbox.profile_revisions AS revision ON revision.id=profile.current_revision_id`

func scanProfile(row rowScanner) (contracts.Profile, error) {
	var profile contracts.Profile
	var specJSON []byte
	var revisionsJSON []byte
	if err := row.Scan(
		&profile.Name, &profile.State, &profile.Revision, &profile.CreatedAt, &profile.UpdatedAt,
		&profile.CurrentRevision.ID, &profile.CurrentRevision.Number, &specJSON,
		&profile.CurrentRevision.CreatedAt, &revisionsJSON,
	); err != nil {
		return contracts.Profile{}, err
	}
	if err := json.Unmarshal(specJSON, &profile.CurrentRevision.Spec); err != nil {
		return contracts.Profile{}, fmt.Errorf("SecondBox ProfileRevision spec decoding failed: %w", err)
	}
	if err := json.Unmarshal(revisionsJSON, &profile.Revisions); err != nil {
		return contracts.Profile{}, fmt.Errorf("SecondBox ProfileRevision lineage decoding failed: %w", err)
	}
	return profile, nil
}

const sandboxSelect = `
	SELECT sandbox.id,sandbox.tenant_ref,sandbox.subject_ref,
	       sandbox.profile_name,sandbox.profile_revision_id,sandbox.egress_context,
	       sandbox.vcpu_count,sandbox.memory_bytes,sandbox.workspace_bytes,
	       sandbox.state,sandbox.desired_state,sandbox.generation,sandbox.metadata_json,
	       sandbox.last_activity_at,sandbox.revision,sandbox.created_at,sandbox.updated_at,sandbox.deleted_at,
	       workspace.id,workspace.tenant_ref,workspace.subject_ref,
	       workspace.generation,workspace.state,workspace.logical_capacity_bytes,
	       workspace.created_at,workspace.updated_at,
	       workspace.storage_observation_json,home_runner.storage_pressure_json,
	       CASE WHEN workspace.state='restoring' THEN 'restoring' WHEN workspace.state='archived' THEN 'archived' WHEN workspace.mutation_kind='archive' THEN 'archiving' ELSE 'resident' END,
	       (workspace.archive_descriptor_json->>'archive_bytes')::bigint,
 COALESCE(sandbox.lifecycle_policy_json,pinned_profile.spec_json->'lifecycle'),
	       instance.id,instance.state,COALESCE(instance.guest_liveness,''),instance.termination_reason,
	       instance.created_at,instance.updated_at,instance.ready_at,instance.guest_heartbeat_at,instance.stopped_at,instance.guest_features,
	       instance.requested_image_reference,instance.resolved_image_digest,
	       sandbox.execution_image_reference,sandbox.execution_image_digest,
 COALESCE(CASE WHEN secondbox.sandbox_quota_active(sandbox.state,sandbox.desired_state,sandbox.current_instance_id) THEN sandbox.resource_account_key END,''),
 COALESCE((SELECT o.id FROM secondbox.operations o WHERE o.id=workspace.mutation_operation_id
  AND o.admission_sequence IS NOT NULL AND o.state IN ('pending','running')
  AND sandbox.current_instance_id=''),'')
	FROM secondbox.sandboxes AS sandbox
	JOIN secondbox.workspaces AS workspace ON workspace.id=sandbox.workspace_id
 JOIN secondbox.profile_revisions AS pinned_profile ON pinned_profile.id=sandbox.profile_revision_id
	LEFT JOIN secondbox.runners AS home_runner ON home_runner.id=workspace.home_runner_id
	LEFT JOIN secondbox.instances AS instance ON instance.id=sandbox.current_instance_id`

func scanSandbox(row rowScanner) (contracts.Sandbox, error) {
	var sandbox contracts.Sandbox
	var metadataJSON []byte
	var storageJSON, pressureJSON, lifecycleJSON []byte
	var instanceID, instanceState, guestLiveness, terminationReason sql.NullString
	var requestedImageReference, resolvedImageDigest sql.NullString
	var pinnedImage contracts.PublicExecutionImage
	var guestFeatures []string
	var instanceCreatedAt, instanceUpdatedAt sql.NullTime
	var readyAt, guestHeartbeatAt, stoppedAt sql.NullTime
	if err := row.Scan(
		&sandbox.ID, &sandbox.TenantRef, &sandbox.SubjectRef,
		&sandbox.Profile, &sandbox.ProfileRevisionID, &sandbox.EgressContext,
		&sandbox.Resources.VCPUCount, &sandbox.Resources.MemoryBytes, &sandbox.Resources.WorkspaceBytes,
		&sandbox.State, &sandbox.DesiredState, &sandbox.Generation, &metadataJSON,
		&sandbox.LastActivityAt, &sandbox.Revision, &sandbox.CreatedAt, &sandbox.UpdatedAt,
		&sandbox.DeletedAt, &sandbox.Workspace.ID,
		&sandbox.Workspace.TenantRef, &sandbox.Workspace.SubjectRef,
		&sandbox.Workspace.Generation, &sandbox.Workspace.State, &sandbox.Workspace.SizeBytes,
		&sandbox.Workspace.CreatedAt, &sandbox.Workspace.UpdatedAt,
		&storageJSON, &pressureJSON, &sandbox.Workspace.Residency, &sandbox.Workspace.ArchivedBytes, &lifecycleJSON,
		&instanceID, &instanceState, &guestLiveness, &terminationReason,
		&instanceCreatedAt, &instanceUpdatedAt, &readyAt, &guestHeartbeatAt, &stoppedAt, &guestFeatures,
		&requestedImageReference, &resolvedImageDigest,
		&pinnedImage.RequestedReference, &pinnedImage.ResolvedDigest, &sandbox.ResourceAccountKey, &sandbox.PendingActivationOperationID,
	); err != nil {
		return contracts.Sandbox{}, err
	}
	if pinnedImage.RequestedReference != "" {
		sandbox.Image = &pinnedImage
	}
	if err := json.Unmarshal(lifecycleJSON, &sandbox.Lifecycle); err != nil {
		return contracts.Sandbox{}, fmt.Errorf("SecondBox Sandbox lifecycle decoding failed: %w", err)
	}
	if len(storageJSON) != 0 {
		if err := json.Unmarshal(storageJSON, &sandbox.Workspace.StorageObservation); err != nil {
			return contracts.Sandbox{}, fmt.Errorf("SecondBox Workspace storage observation decoding failed: %w", err)
		}
	} else {
		sandbox.Workspace.StorageObservation = contracts.WorkspaceStorageObservation{Status: "unavailable", Reason: "not_observed"}
	}
	sandbox.Workspace.StorageObservation.Pressure = contracts.StoragePressureObservation{Status: "unavailable"}
	if len(pressureJSON) != 0 {
		if err := json.Unmarshal(pressureJSON, &sandbox.Workspace.StorageObservation.Pressure); err != nil {
			return contracts.Sandbox{}, fmt.Errorf("SecondBox storage pressure observation decoding failed: %w", err)
		}
	}
	if sandbox.Workspace.State == "deleted" {
		sandbox.Workspace.StorageObservation = contracts.WorkspaceStorageObservation{Status: "unavailable", Reason: "deleted", Pressure: contracts.StoragePressureObservation{Status: "unavailable"}}
	}
	if sandbox.Workspace.Residency == "archived" || sandbox.Workspace.Residency == "restoring" {
		sandbox.Workspace.StorageObservation = contracts.WorkspaceStorageObservation{Status: "unavailable", Reason: "not_observed", Pressure: contracts.StoragePressureObservation{Status: "unavailable"}}
	}
	if sandbox.EgressContext != nil {
		if err := contracts.ValidateEgressContextName(*sandbox.EgressContext); err != nil {
			return contracts.Sandbox{}, fmt.Errorf("SecondBox persisted Sandbox egress context is invalid: %w", err)
		}
	}
	if err := json.Unmarshal(metadataJSON, &sandbox.Metadata); err != nil {
		return contracts.Sandbox{}, fmt.Errorf("SecondBox Sandbox metadata decoding failed: %w", err)
	}
	if instanceID.Valid {
		sandbox.Instance = &contracts.Instance{
			ID: instanceID.String, SandboxID: sandbox.ID, Generation: sandbox.Generation,
			State: instanceState.String, GuestLiveness: guestLiveness.String, GuestFeatures: guestFeatures,
			TerminationReason: terminationReason.String, CreatedAt: instanceCreatedAt.Time,
			UpdatedAt: instanceUpdatedAt.Time,
			Image: contracts.PublicExecutionImage{
				RequestedReference: requestedImageReference.String,
				ResolvedDigest:     resolvedImageDigest.String,
			},
		}
		if readyAt.Valid {
			sandbox.Instance.ReadyAt = &readyAt.Time
		}
		if guestHeartbeatAt.Valid {
			sandbox.Instance.GuestHeartbeatAt = &guestHeartbeatAt.Time
		}
		if stoppedAt.Valid {
			sandbox.Instance.StoppedAt = &stoppedAt.Time
		}
	}
	return sandbox, nil
}

func getSandboxWithQuerier(
	ctx context.Context,
	querier queryRower,
	tenantRef string,
	subjectRef string,
	sandboxID string,
) (contracts.Sandbox, error) {
	sandbox, err := scanSandbox(querier.QueryRow(ctx, sandboxSelect+`
		WHERE sandbox.tenant_ref=$1 AND sandbox.subject_ref=$2 AND sandbox.id=$3`,
		tenantRef, subjectRef, sandboxID))
	if errors.Is(err, pgx.ErrNoRows) {
		return contracts.Sandbox{}, ports.ErrSandboxNotFound
	}
	if err != nil {
		return contracts.Sandbox{}, fmt.Errorf("SecondBox Sandbox lookup failed: %w", err)
	}
	return sandbox, nil
}

func insertAuditEvent(ctx context.Context, tx pgx.Tx, event contracts.AuditEvent) error {
	if event.TenantRef == "" {
		event.TenantRef = "secondbox"
	}
	if event.SubjectRef == "" {
		event.SubjectRef = event.ActorID
	}
	if event.SubjectRef == "" {
		event.SubjectRef = "secondbox"
	}
	if event.Details == nil {
		event.Details = map[string]string{}
	}
	detailsJSON, err := json.Marshal(event.Details)
	if err != nil {
		return fmt.Errorf("SecondBox audit details encoding failed: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO secondbox.audit_events (
			id,tenant_ref,subject_ref,actor_kind,actor_id,action,resource_kind,resource_id,
			outcome,request_id,details_json,created_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		event.ID, event.TenantRef, event.SubjectRef,
		event.ActorKind, event.ActorID, event.Action,
		event.ResourceKind, event.ResourceID, event.Outcome, event.RequestID,
		detailsJSON, event.CreatedAt,
	); err != nil {
		return fmt.Errorf("SecondBox audit insert failed: %w", err)
	}
	return nil
}

func insertOperation(
	ctx context.Context,
	tx pgx.Tx,
	tenantRef string,
	subjectRef string,
	operation contracts.Operation,
) error {
	var errorCode, errorMessage string
	var retryable bool
	if operation.Error != nil {
		errorCode = operation.Error.Code
		errorMessage = operation.Error.Title
		retryable = operation.Error.Retryable
	}
	requestMetadataJSON, err := json.Marshal(operation.RequestMetadata)
	if err != nil {
		return fmt.Errorf("SecondBox Operation request metadata encoding failed: %w", err)
	}
	completedAt := operation.CompletedAt
	if completedAt == nil && (operation.State == contracts.OperationStateSucceeded || operation.State == contracts.OperationStateFailed) {
		value := operation.UpdatedAt
		completedAt = &value
	}
	if _, err := tx.Exec(ctx, `
		WITH inserted_operation AS (
			INSERT INTO secondbox.operations (
				id,tenant_ref,subject_ref,sandbox_id,snapshot_id,kind,state,request_id,
				request_metadata_json,error_code,error_message,retryable,created_at,
				started_at,completed_at,updated_at,capacity_wait_deadline
			) VALUES (
				$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17
			)
			RETURNING id,sandbox_id,kind,created_at
		)
		INSERT INTO secondbox.operation_stage_timings (
			operation_id,sandbox_id,stage,observed_at
		)
		SELECT id,sandbox_id,'durable_admission',created_at
		FROM inserted_operation
		WHERE kind IN ('create','start','drain','stop','delete')
		UNION ALL
		SELECT id,sandbox_id,'workspace_ready',created_at
		FROM inserted_operation
		WHERE kind='start'
		ON CONFLICT (operation_id,stage) DO NOTHING`,
		operation.ID, tenantRef, subjectRef,
		operation.SandboxID, operationSnapshotID(operation), operation.Kind, operation.State, operation.RequestID,
		requestMetadataJSON, errorCode, errorMessage, retryable, operation.CreatedAt,
		operation.StartedAt, completedAt, operation.UpdatedAt, operation.CapacityWaitDeadline,
	); err != nil {
		return fmt.Errorf("SecondBox Operation insert failed: %w", err)
	}
	return nil
}

func operationSnapshotID(operation contracts.Operation) string {
	if operation.Snapshot == nil {
		return ""
	}
	return operation.Snapshot.ID
}

func ensureCompatibleRunnerPool(ctx context.Context, tx pgx.Tx, spec contracts.ProfileRevisionSpec, waitForCapacity bool) error {
	var state string
	var architecturesJSON, capabilitiesJSON []byte
	if err := tx.QueryRow(ctx, `
		SELECT state,architectures_json,capabilities_json
		FROM secondbox.runner_pools WHERE name=$1 AND (ready_runner_count>0 OR $2)`, spec.Pool, waitForCapacity).Scan(
		&state, &architecturesJSON, &capabilitiesJSON,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ports.ErrRunnerPoolUnavailable
		}
		return fmt.Errorf("SecondBox runner-pool compatibility lookup failed: %w", err)
	}
	if state != contracts.RunnerPoolStateReady {
		return ports.ErrRunnerPoolUnavailable
	}
	var architectures, capabilities []string
	if err := json.Unmarshal(architecturesJSON, &architectures); err != nil {
		return fmt.Errorf("SecondBox runner-pool architectures decoding failed: %w", err)
	}
	if err := json.Unmarshal(capabilitiesJSON, &capabilities); err != nil {
		return fmt.Errorf("SecondBox runner-pool capabilities decoding failed: %w", err)
	}
	requiredCapabilities := []string{"compute", "local-workspace"}
	if !contains(architectures, spec.Architecture) || !isScopeSubset(requiredCapabilities, capabilities) {
		return ports.ErrRunnerPoolUnavailable
	}
	// The pool's declaration is the operator's statement of what the pool serves.
	// A snapshot_resume Profile aimed at a pool that never declares resume
	// capacity is a standing incompatibility, not a transient shortage, so it is
	// refused non-retryably and distinctly from an empty or draining pool.
	if spec.Startup.Mode == contracts.StartupModeSnapshotResume &&
		!contains(capabilities, contracts.RunnerCapabilitySnapshotResume) {
		return ports.ErrStartupModeUnsupported
	}
	return nil
}

func selectInitialHomeRunner(
	ctx context.Context,
	tx pgx.Tx,
	spec contracts.ProfileRevisionSpec,
	egressContexts ...*string,
) (string, error) {
	var egressContext *string
	if len(egressContexts) != 0 {
		egressContext = egressContexts[0]
	}
	return selectRunnerForPlacement(ctx, tx, spec, runnerPlacementOptions{
		unavailable:           ports.ErrHomeRunnerUnavailable,
		errorPrefix:           "SecondBox initial home Runner",
		requiredEgressContext: egressContext,
	})
}

type runnerCapacity struct {
	VCPUCount   int64
	MemoryBytes int64
	DiskBytes   int64
	Instances   int64
	Operations  int64
}

func selectSnapshotCloneHomeRunner(
	ctx context.Context,
	tx pgx.Tx,
	principal contracts.Principal,
	snapshotID string,
	spec contracts.ProfileRevisionSpec,
	egressContext *string,
	now time.Time,
) (string, error) {
	homeRunnerID, err := lockSnapshotCloneHome(ctx, tx, principal, snapshotID, spec, now)
	if err != nil {
		return "", err
	}
	return selectRunnerForPlacement(ctx, tx, spec, runnerPlacementOptions{
		exactRunnerID:         homeRunnerID,
		unavailable:           ports.ErrHomeRunnerUnavailable,
		errorPrefix:           "SecondBox Snapshot home Runner",
		requiredEgressContext: egressContext,
	})
}

func lockSnapshotCloneHome(
	ctx context.Context,
	tx pgx.Tx,
	principal contracts.Principal,
	snapshotID string,
	spec contracts.ProfileRevisionSpec,
	now time.Time,
) (string, error) {
	var (
		homeRunnerID  string
		homePool      string
		snapshotState string
		snapshotSize  int64
		retainUntil   *time.Time
	)
	if err := tx.QueryRow(ctx, `
		SELECT snapshot.home_runner_id,COALESCE(runner.pool_name,''),snapshot.size_bytes,snapshot.state,snapshot.retain_until
		FROM secondbox.snapshots AS snapshot
		LEFT JOIN secondbox.runners AS runner ON runner.id=snapshot.home_runner_id
		WHERE snapshot.id=$1 AND snapshot.tenant_ref=$2 AND snapshot.subject_ref=$3
		FOR UPDATE OF snapshot`,
		snapshotID, principal.TenantRef, principal.SubjectRef,
	).Scan(
		&homeRunnerID, &homePool, &snapshotSize, &snapshotState, &retainUntil,
	); err != nil {
		return "", mapNotFound(err, ports.ErrSnapshotNotFound)
	}
	if homeRunnerID == "" || snapshotState != "ready" || retainUntil != nil && !retainUntil.After(now.UTC()) ||
		snapshotSize != spec.Resources.WorkspaceBytes {
		return "", ports.ErrSnapshotUnavailable
	}
	if homePool != spec.Pool {
		return "", fmt.Errorf("%w: Snapshot home Runner is outside the target Profile's Runner pool", ports.ErrSnapshotUnavailable)
	}
	return homeRunnerID, nil
}

type quotaUsage struct {
	sandboxes, activeInstances, vcpuCount, memoryBytes int64
	snapshots, portSessions                            int64
	concurrentOperations                               int64
}

func ensureSubjectQuota(
	ctx context.Context,
	tx pgx.Tx,
	tenantRef string,
	subjectRef string,
	quota contracts.QuotaLimits,
	now time.Time,
) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO secondbox.subject_quotas (
			tenant_ref,subject_ref,max_sandboxes,max_active_instances,max_vcpu_count,max_memory_bytes,
			max_snapshots,max_port_sessions,max_concurrent_operations,updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		ON CONFLICT (tenant_ref,subject_ref) DO NOTHING`,
		tenantRef, subjectRef, quota.MaxSandboxes, quota.MaxActiveInstances,
		quota.MaxVCPUCount, quota.MaxMemoryBytes, quota.MaxSnapshots,
		quota.MaxPortSessions, quota.MaxConcurrentOperations, now.UTC(),
	); err != nil {
		return fmt.Errorf("SecondBox subject quota initialization failed: %w", err)
	}
	return nil
}

func readSubjectQuota(
	ctx context.Context,
	tx pgx.Tx,
	tenantRef string,
	subjectRef string,
) (contracts.QuotaLimits, error) {
	var quota contracts.QuotaLimits
	if err := tx.QueryRow(ctx, `
		SELECT max_sandboxes,max_active_instances,max_vcpu_count,max_memory_bytes,
		       max_snapshots,max_port_sessions,max_concurrent_operations
		FROM secondbox.subject_quotas
		WHERE tenant_ref=$1 AND subject_ref=$2`, tenantRef, subjectRef).Scan(
		&quota.MaxSandboxes, &quota.MaxActiveInstances, &quota.MaxVCPUCount,
		&quota.MaxMemoryBytes, &quota.MaxSnapshots, &quota.MaxPortSessions,
		&quota.MaxConcurrentOperations,
	); err != nil {
		return contracts.QuotaLimits{}, fmt.Errorf("SecondBox quota lookup failed: %w", err)
	}
	return quota, nil
}

func lockTenantQuota(
	ctx context.Context,
	tx pgx.Tx,
	tenantRef string,
) (contracts.TenantQuota, error) {
	if err := rowlock.TenantQuota(ctx, tx, tenantRef); err != nil {
		return contracts.TenantQuota{}, err
	}
	return readTenantQuota(ctx, tx, tenantRef)
}

func readTenantQuota(
	ctx context.Context,
	tx pgx.Tx,
	tenantRef string,
) (contracts.TenantQuota, error) {
	var quota contracts.TenantQuota
	if err := tx.QueryRow(ctx, `
		SELECT max_sandboxes,max_active_instances,max_vcpu_count,max_memory_bytes,
		       max_snapshots,max_port_sessions,max_concurrent_operations,
		       max_active_subjects,max_application_authorities
		FROM secondbox.tenant_quotas
		WHERE tenant_ref=$1`, tenantRef).Scan(
		&quota.MaxSandboxes, &quota.MaxActiveInstances, &quota.MaxVCPUCount,
		&quota.MaxMemoryBytes, &quota.MaxSnapshots, &quota.MaxPortSessions,
		&quota.MaxConcurrentOperations, &quota.MaxActiveSubjects,
		&quota.MaxApplicationAuthorities,
	); err != nil {
		return contracts.TenantQuota{}, fmt.Errorf("SecondBox Tenant quota lookup failed: %w", err)
	}
	return quota, nil
}

func lockTenantAndSubjectQuota(
	ctx context.Context,
	tx pgx.Tx,
	tenantRef string,
	subjectRef string,
) (contracts.TenantQuota, contracts.QuotaLimits, error) {
	if err := rowlock.TenantAndSubjectQuota(ctx, tx, tenantRef, subjectRef); err != nil {
		return contracts.TenantQuota{}, contracts.QuotaLimits{}, err
	}
	tenantQuota, err := readTenantQuota(ctx, tx, tenantRef)
	if err != nil {
		return contracts.TenantQuota{}, contracts.QuotaLimits{}, err
	}
	subjectQuota, err := readSubjectQuota(ctx, tx, tenantRef, subjectRef)
	if err != nil {
		return contracts.TenantQuota{}, contracts.QuotaLimits{}, err
	}
	return tenantQuota, subjectQuota, nil
}

func lockTenantAndSubjectQuotaForAdmission(
	ctx context.Context,
	tx pgx.Tx,
	tenantRef string,
	subjectRef string,
	now time.Time,
) (contracts.TenantQuota, contracts.QuotaLimits, error) {
	tenantQuota, subjectQuota, err := lockTenantAndSubjectQuota(ctx, tx, tenantRef, subjectRef)
	if err != nil {
		return contracts.TenantQuota{}, contracts.QuotaLimits{}, err
	}
	var state string
	var expiresAt *time.Time
	if err := tx.QueryRow(ctx, `
		SELECT state,expires_at FROM secondbox.tenants WHERE ref=$1 FOR UPDATE`, tenantRef,
	).Scan(&state, &expiresAt); err != nil {
		return contracts.TenantQuota{}, contracts.QuotaLimits{}, fmt.Errorf("SecondBox Tenant quota admission lookup failed: %w", err)
	}
	if state == contracts.TenantStateSuspended {
		return contracts.TenantQuota{}, contracts.QuotaLimits{}, ports.ErrTenantSuspended
	}
	if state == contracts.TenantStateExpired || expiresAt != nil && !expiresAt.After(now.UTC()) {
		return contracts.TenantQuota{}, contracts.QuotaLimits{}, ports.ErrResourceExpired
	}
	if state != contracts.TenantStateActive {
		return contracts.TenantQuota{}, contracts.QuotaLimits{}, ports.ErrInvalidLifecycleTransition
	}
	if err := rowlock.ActiveSubject(ctx, tx, tenantRef, subjectRef, now); err != nil {
		return contracts.TenantQuota{}, contracts.QuotaLimits{}, err
	}
	return tenantQuota, subjectQuota, nil
}

func readSubjectQuotaUsage(
	ctx context.Context,
	tx pgx.Tx,
	tenantRef string,
	subjectRef string,
	observedAt time.Time,
) (quotaUsage, error) {
	// Compute reservations (active instances, CPU, memory) include accepted
	// running intent as well as live or pending Instances. A stopped Sandbox
	// with no accepted start holds no compute.
	// Durable reservations (Sandbox count and Snapshots) persist until deletion.
	var usage quotaUsage
	if err := tx.QueryRow(ctx, `
		SELECT count(*),
		       count(*) FILTER (WHERE secondbox.sandbox_quota_active(sandbox.state,sandbox.desired_state,sandbox.current_instance_id)),
		       COALESCE(sum(sandbox.vcpu_count)
		         FILTER (WHERE secondbox.sandbox_quota_active(sandbox.state,sandbox.desired_state,sandbox.current_instance_id)),0),
		       COALESCE(sum(sandbox.memory_bytes)
		         FILTER (WHERE secondbox.sandbox_quota_active(sandbox.state,sandbox.desired_state,sandbox.current_instance_id)),0),
		       (SELECT count(*) FROM secondbox.snapshots
		        WHERE tenant_ref=$1 AND subject_ref=$2
		          AND state IN ('creating','ready','deleting')),
		       (SELECT count(*) FROM secondbox.port_sessions
		        WHERE tenant_ref=$1 AND subject_ref=$2 AND state IN ('open','closing') AND expires_at>$3),
		       (SELECT count(*) FROM secondbox.data_plane_sessions
		        WHERE tenant_ref=$1 AND subject_ref=$2 AND state IN ('pending','running','cancelling'))
		       + (SELECT count(*) FROM secondbox.operations WHERE tenant_ref=$1 AND subject_ref=$2 AND kind='prepare_image' AND state IN ('pending','running'))
		FROM secondbox.sandboxes AS sandbox
		JOIN secondbox.workspaces AS workspace ON workspace.id=sandbox.workspace_id
		WHERE sandbox.tenant_ref=$1 AND sandbox.subject_ref=$2 AND sandbox.state<>'deleted'`,
		tenantRef, subjectRef, observedAt.UTC()).Scan(
		&usage.sandboxes, &usage.activeInstances, &usage.vcpuCount, &usage.memoryBytes,
		&usage.snapshots, &usage.portSessions,
		&usage.concurrentOperations,
	); err != nil {
		return quotaUsage{}, fmt.Errorf("SecondBox quota usage lookup failed: %w", err)
	}
	return usage, nil
}

func readTenantQuotaUsage(
	ctx context.Context,
	tx pgx.Tx,
	tenantRef string,
	now time.Time,
) (contracts.TenantQuotaUsage, error) {
	var usage contracts.TenantQuotaUsage
	if err := tx.QueryRow(ctx, `
		SELECT count(*),
		       count(*) FILTER (WHERE secondbox.sandbox_quota_active(sandbox.state,sandbox.desired_state,sandbox.current_instance_id)),
		       COALESCE(sum(sandbox.vcpu_count)
		         FILTER (WHERE secondbox.sandbox_quota_active(sandbox.state,sandbox.desired_state,sandbox.current_instance_id)),0),
		       COALESCE(sum(sandbox.memory_bytes)
		         FILTER (WHERE secondbox.sandbox_quota_active(sandbox.state,sandbox.desired_state,sandbox.current_instance_id)),0),
		       (SELECT count(*) FROM secondbox.snapshots
		        WHERE tenant_ref=$1 AND state IN ('creating','ready','deleting')),
		       (SELECT count(*) FROM secondbox.port_sessions
		        WHERE tenant_ref=$1 AND state IN ('open','closing') AND expires_at>$2),
		       (SELECT count(*) FROM secondbox.data_plane_sessions
		        WHERE tenant_ref=$1 AND state IN ('pending','running','cancelling'))
		       + (SELECT count(*) FROM secondbox.operations WHERE tenant_ref=$1 AND kind='prepare_image' AND state IN ('pending','running')),
		       (SELECT count(*) FROM secondbox.subjects
		        WHERE tenant_ref=$1 AND state='active'
		          AND (expires_at IS NULL OR expires_at>$2)),
		       (SELECT count(*) FROM secondbox.application_authorities
		        WHERE tenant_ref=$1 AND state='active'
		          AND (expires_at IS NULL OR expires_at>$2))
		FROM secondbox.sandboxes AS sandbox
		WHERE sandbox.tenant_ref=$1 AND sandbox.state<>'deleted'`, tenantRef, now.UTC()).Scan(
		&usage.Sandboxes, &usage.ActiveInstances, &usage.VCPUCount, &usage.MemoryBytes,
		&usage.Snapshots, &usage.PortSessions, &usage.ConcurrentOperations,
		&usage.ActiveSubjects, &usage.ApplicationAuthorities,
	); err != nil {
		return contracts.TenantQuotaUsage{}, fmt.Errorf("SecondBox Tenant quota usage lookup failed: %w", err)
	}
	return usage, nil
}

func readDeploymentQuotaUsage(
	ctx context.Context,
	tx pgx.Tx,
	now time.Time,
) (contracts.TenantQuotaUsage, error) {
	var usage contracts.TenantQuotaUsage
	if err := tx.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM secondbox.sandboxes WHERE state<>'deleted'),
		       (SELECT count(*) FROM secondbox.sandboxes
		        WHERE secondbox.sandbox_quota_active(state,desired_state,current_instance_id)),
		       (SELECT COALESCE(sum(sandbox.vcpu_count),0)
		        FROM secondbox.sandboxes AS sandbox
		        WHERE secondbox.sandbox_quota_active(sandbox.state,sandbox.desired_state,sandbox.current_instance_id)),
		       (SELECT COALESCE(sum(sandbox.memory_bytes),0)
		        FROM secondbox.sandboxes AS sandbox
		        WHERE secondbox.sandbox_quota_active(sandbox.state,sandbox.desired_state,sandbox.current_instance_id)),
		       (SELECT count(*) FROM secondbox.snapshots
		        WHERE state IN ('creating','ready','deleting')),
		       (SELECT count(*) FROM secondbox.port_sessions
		        WHERE state IN ('open','closing') AND expires_at>$1),
		       (SELECT count(*) FROM secondbox.data_plane_sessions
		        WHERE state IN ('pending','running','cancelling')),
		       (SELECT count(*) FROM secondbox.subjects
		        WHERE state='active' AND (expires_at IS NULL OR expires_at>$1)),
		       (SELECT count(*) FROM secondbox.application_authorities
		        WHERE state='active' AND (expires_at IS NULL OR expires_at>$1))`, now.UTC()).Scan(
		&usage.Sandboxes, &usage.ActiveInstances, &usage.VCPUCount, &usage.MemoryBytes,
		&usage.Snapshots, &usage.PortSessions, &usage.ConcurrentOperations,
		&usage.ActiveSubjects, &usage.ApplicationAuthorities,
	); err != nil {
		return contracts.TenantQuotaUsage{}, fmt.Errorf("SecondBox Deployment quota usage lookup failed: %w", err)
	}
	return usage, nil
}

func subjectQuotaCoversUsage(quota contracts.QuotaLimits, usage quotaUsage) bool {
	return quota.MaxSandboxes.Allows(usage.sandboxes) &&
		quota.MaxActiveInstances.Allows(usage.activeInstances) &&
		quota.MaxVCPUCount.Allows(usage.vcpuCount) &&
		quota.MaxMemoryBytes.Allows(usage.memoryBytes) &&
		quota.MaxSnapshots.Allows(usage.snapshots) &&
		quota.MaxPortSessions.Allows(usage.portSessions) &&
		quota.MaxConcurrentOperations.Allows(usage.concurrentOperations)
}

func tenantDataPlaneQuotaWouldExceed(
	quota contracts.TenantQuota,
	usage contracts.TenantQuotaUsage,
	delta quotaUsage,
) bool {
	return !quota.MaxSandboxes.Allows(usage.Sandboxes+delta.sandboxes) ||
		!quota.MaxActiveInstances.Allows(usage.ActiveInstances+delta.activeInstances) ||
		!quota.MaxVCPUCount.Allows(usage.VCPUCount+delta.vcpuCount) ||
		!quota.MaxMemoryBytes.Allows(usage.MemoryBytes+delta.memoryBytes) ||
		!quota.MaxSnapshots.Allows(usage.Snapshots+delta.snapshots) ||
		!quota.MaxPortSessions.Allows(usage.PortSessions+delta.portSessions) ||
		!quota.MaxConcurrentOperations.Allows(usage.ConcurrentOperations+delta.concurrentOperations)
}

// tenantDurableQuotaWouldExceed reports the Tenant axes that only deletion or
// an operator frees. A refusal on any other axis is a compute refusal.
func tenantDurableQuotaWouldExceed(
	quota contracts.TenantQuota,
	usage contracts.TenantQuotaUsage,
	delta quotaUsage,
) bool {
	return !quota.MaxSandboxes.Allows(usage.Sandboxes+delta.sandboxes) ||
		!quota.MaxSnapshots.Allows(usage.Snapshots+delta.snapshots) ||
		!quota.MaxPortSessions.Allows(usage.PortSessions+delta.portSessions)
}

// subjectDurableQuotaWouldExceed is the Subject counterpart for one new
// Sandbox, mirroring the durable terms of quotaWouldExceed.
func subjectDurableQuotaWouldExceed(quota contracts.QuotaLimits, usage quotaUsage) bool {
	return !quota.MaxSandboxes.Allows(usage.sandboxes+1) ||
		!quota.MaxSnapshots.Allows(usage.snapshots) ||
		!quota.MaxPortSessions.Allows(usage.portSessions)
}

// computeQuotaCanFit reports whether the request fits the compute axes once
// all other work has ended. A request larger than a compute limit never does,
// so its refusal is not a compute refusal.
func computeQuotaCanFit(
	subject contracts.QuotaLimits,
	tenant contracts.TenantQuota,
	delta quotaUsage,
) bool {
	return subject.MaxActiveInstances.Allows(delta.activeInstances) &&
		subject.MaxVCPUCount.Allows(delta.vcpuCount) &&
		subject.MaxMemoryBytes.Allows(delta.memoryBytes) &&
		subject.MaxConcurrentOperations.Allows(delta.concurrentOperations) &&
		tenant.MaxActiveInstances.Allows(delta.activeInstances) &&
		tenant.MaxVCPUCount.Allows(delta.vcpuCount) &&
		tenant.MaxMemoryBytes.Allows(delta.memoryBytes) &&
		tenant.MaxConcurrentOperations.Allows(delta.concurrentOperations)
}

func quotaWouldExceed(
	quota contracts.QuotaLimits,
	usage quotaUsage,
	requestedCPU int64,
	requestedMemory int64,
	requestedActiveInstances int64,
) bool {
	return !quota.MaxSandboxes.Allows(usage.sandboxes+1) ||
		!quota.MaxActiveInstances.Allows(usage.activeInstances+requestedActiveInstances) ||
		!quota.MaxVCPUCount.Allows(usage.vcpuCount+requestedCPU) ||
		!quota.MaxMemoryBytes.Allows(usage.memoryBytes+requestedMemory) ||
		!quota.MaxSnapshots.Allows(usage.snapshots) ||
		!quota.MaxPortSessions.Allows(usage.portSessions) ||
		!quota.MaxConcurrentOperations.Allows(usage.concurrentOperations)
}

func mapNotFound(err error, notFound error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return notFound
	}
	return err
}

func contains(values []string, candidate string) bool {
	for _, value := range values {
		if value == candidate {
			return true
		}
	}
	return false
}

func isScopeSubset(subset []string, superset []string) bool {
	for _, candidate := range subset {
		if !contains(superset, candidate) {
			return false
		}
	}
	return true
}
