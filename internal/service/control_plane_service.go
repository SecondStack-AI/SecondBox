// Package service validates and coordinates standalone SecondBox authority.
package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/SecondStack-AI/SecondBox/internal/ports"
	"github.com/SecondStack-AI/SecondBox/internal/runnercontrol"
	"github.com/SecondStack-AI/SecondBox/pkg/contracts"
	"github.com/SecondStack-AI/SecondBox/pkg/networkpolicycontract"
)

const defaultIdempotencyRetention = 24 * time.Hour

var (
	profileNamePattern    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,79}$`)
	idempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._~:+/=-]+$`)
)

// HealthStore exposes only readiness authority.
type HealthStore interface {
	Ping(ctx context.Context) error
}

// ProfileStore owns immutable Profile revisions.
type ProfileStore interface {
	CreateProfile(ctx context.Context, profile contracts.Profile, idempotency ports.AdminIdempotencyInput) (contracts.Profile, ports.AdminIdempotencyResult, error)
	ReviseProfile(ctx context.Context, name string, revision contracts.ProfileRevision, expectedRevision int64, now time.Time, idempotency ports.AdminIdempotencyInput) (contracts.Profile, ports.AdminIdempotencyResult, error)
	DisableProfile(ctx context.Context, name string, expectedRevision int64, now time.Time, idempotency ports.AdminIdempotencyInput) (contracts.Profile, ports.AdminIdempotencyResult, error)
	GetProfile(ctx context.Context, name string) (contracts.Profile, error)
	ListProfiles(ctx context.Context, limit int, cursor string) (contracts.ProfilePage, error)
}

// RunnerAdminStore owns runner-pool and runner administration.
type RunnerAdminStore interface {
	CreateRunnerPool(ctx context.Context, pool contracts.RunnerPool) (contracts.RunnerPool, error)
	UpdateRunnerPool(ctx context.Context, name string, request contracts.UpdateRunnerPoolRequest, expectedRevision int64, now time.Time) (contracts.RunnerPool, error)
	UnsealRunnerPoolBackend(ctx context.Context, name string, expectedRevision int64, audit contracts.AuditEvent, now time.Time) (contracts.RunnerPool, error)
	GetRunnerPool(ctx context.Context, name string) (contracts.RunnerPool, error)
	ListRunnerPools(ctx context.Context, limit int, cursor string) (contracts.RunnerPoolPage, error)
	GetRunner(ctx context.Context, runnerID string) (contracts.Runner, error)
	ListRunners(ctx context.Context, poolName string, limit int, cursor string) (contracts.RunnerPage, error)
	ReadEgressContextPreflight(ctx context.Context) (contracts.EgressContextPreflight, error)
}

// SandboxStore owns public Sandbox and Operation records.
type SandboxStore interface {
	CreateSandbox(ctx context.Context, input ports.CreateSandboxInput) (contracts.Sandbox, contracts.Operation, bool, error)
	UpdateSandboxMetadata(ctx context.Context, input ports.UpdateSandboxMetadataInput) (contracts.Sandbox, error)
	GetSandbox(ctx context.Context, tenantRef, subjectRef, sandboxID string) (contracts.Sandbox, error)
	ListSandboxes(ctx context.Context, tenantRef, subjectRef string, limit int, cursor string, filter contracts.SandboxListFilter) (contracts.SandboxPage, error)
	GetOperation(ctx context.Context, tenantRef, subjectRef, operationID string) (contracts.Operation, error)
	GetTenantOperation(ctx context.Context, tenantRef, operationID string) (contracts.Operation, error)
	GetResourceAccountUsage(ctx context.Context, tenantRef, subjectRef, key string) (contracts.ResourceAccountUsage, error)
	GetSubjectUsage(ctx context.Context, tenantRef, subjectRef string) (contracts.SubjectUsage, error)
	GetSubjectSandboxPolicy(context.Context, string, string, string, time.Time) (contracts.SubjectSandboxPolicyObservation, error)
	UpdateSubjectSandboxPolicy(context.Context, string, string, contracts.SubjectSandboxPolicy, int64, time.Time, ports.AdminIdempotencyInput) (contracts.SubjectSandboxPolicyObservation, ports.AdminIdempotencyResult, error)
	GetSubjectCapacity(ctx context.Context, tenantRef, subjectRef string, observedAt time.Time) (contracts.SubjectCapacity, error)
	GetPoolCapacity(ctx context.Context, scope ports.PoolCapacityScope, observedAt time.Time) (contracts.PoolCapacityObservation, error)
	RelocateSandbox(ctx context.Context, input ports.WorkspaceRelocationInput) (contracts.Operation, error)
	SwitchSandboxProfile(ctx context.Context, input ports.SwitchSandboxProfileInput) (contracts.Sandbox, bool, error)
}

// ActivityStore owns lifecycle intent, leases, and useful-activity evidence.
type ActivityStore interface {
	GetSandboxLifecyclePolicy(ctx context.Context, tenantRef, subjectRef, sandboxID string) (contracts.LifecyclePolicy, contracts.RetentionPolicy, error)
	SetSandboxDesiredState(ctx context.Context, input ports.LifecycleIntentInput) (contracts.Operation, error)
	AcquireLease(ctx context.Context, input ports.LeaseInput) (contracts.Lease, error)
	GetLeaseByID(ctx context.Context, tenantRef, subjectRef, leaseID string) (contracts.Lease, error)
	RenewLease(ctx context.Context, input ports.LeaseInput) (contracts.Lease, error)
	ReleaseLease(ctx context.Context, input ports.LeaseInput) (contracts.Lease, error)
	PingGuest(ctx context.Context, input ports.GenerationInput, serviceAccountID string) (contracts.Instance, error)
	ReadSandboxInspection(ctx context.Context, input ports.GenerationInput) (contracts.SandboxInspection, error)
	TouchActivity(ctx context.Context, input ports.ActivityInput) (time.Time, error)
	OpenActivitySession(ctx context.Context, input ports.ActivityInput) (contracts.ActivitySession, error)
	CloseActivitySession(ctx context.Context, input ports.ActivityInput) (contracts.ActivitySession, error)
}

// SnapshotStore owns durable user snapshots.
type SnapshotStore interface {
	CreateSnapshot(ctx context.Context, input ports.SnapshotCreationInput) (contracts.Operation, error)
	DeleteSnapshot(ctx context.Context, input ports.SnapshotDeletionInput) (contracts.Operation, error)
	RestoreSnapshot(ctx context.Context, input ports.SnapshotRestoreInput) (contracts.Operation, error)
	ListSnapshots(ctx context.Context, tenantRef, subjectRef, sandboxID string, limit int, cursor string, now time.Time) (contracts.SnapshotPage, error)
	GetSnapshot(ctx context.Context, tenantRef, subjectRef, snapshotID string, now time.Time) (contracts.Snapshot, error)
}

// ObservabilityStore owns audit and metrics reads/writes.
type ObservabilityStore interface {
	AppendAuditEvent(ctx context.Context, event contracts.AuditEvent) error
	ReadMetricsSnapshot(ctx context.Context) (contracts.MetricsSnapshot, error)
	ReadSandboxTiming(ctx context.Context, tenantRef, subjectRef, sandboxID string, limit int) (contracts.SandboxTiming, error)
	ReadOperationTiming(ctx context.Context, tenantRef, subjectRef, operationID string) (contracts.OperationTiming, error)
	ReadDeploymentTiming(ctx context.Context, since, until time.Time) (contracts.DeploymentTimingSummary, error)
}

// ManagementStore owns durable delegated tenant management resources.
type ManagementStore interface {
	CreateManagedTenant(context.Context, contracts.Tenant, ports.AdminIdempotencyInput) (contracts.Tenant, ports.AdminIdempotencyResult, error)
	GetTenant(context.Context, string) (contracts.Tenant, error)
	ListTenants(context.Context, int, string) (contracts.TenantPage, error)
	SetTenantState(context.Context, string, string, int64, time.Time, ports.AdminIdempotencyInput) (contracts.Tenant, ports.AdminIdempotencyResult, error)
	UpdateManagedTenantEgressContext(context.Context, string, *string, int64, time.Time, ports.AdminIdempotencyInput) (contracts.Tenant, ports.AdminIdempotencyResult, error)
	UpdateManagedTenantQuota(context.Context, string, contracts.TenantQuota, int64, time.Time, ports.AdminIdempotencyInput) (contracts.Tenant, ports.AdminIdempotencyResult, error)
	ExtendManagedTenantCeiling(context.Context, string, []string, []string, int64, time.Time, ports.AdminIdempotencyInput) (contracts.Tenant, ports.AdminIdempotencyResult, error)
	CreateManagedSubject(context.Context, contracts.Subject, ports.AdminIdempotencyInput) (contracts.Subject, ports.AdminIdempotencyResult, error)
	GetSubject(context.Context, string, string) (contracts.Subject, error)
	ListSubjects(context.Context, string, int, string) (contracts.SubjectPage, error)
	UpdateManagedSubjectQuota(context.Context, string, string, contracts.QuotaLimits, int64, time.Time, ports.AdminIdempotencyInput) (contracts.Subject, ports.AdminIdempotencyResult, error)
	CloseManagedSubject(context.Context, string, string, int64, time.Time, ports.AdminIdempotencyInput) (contracts.Subject, ports.AdminIdempotencyResult, error)
	CreateManagedSubjectCleanup(context.Context, string, string, contracts.Operation, int64, time.Time, ports.AdminIdempotencyInput) (contracts.Operation, ports.AdminIdempotencyResult, error)
	CreateManagedTenantControllerAuthority(context.Context, contracts.TenantControllerAuthority, ports.AdminIdempotencyInput) (contracts.TenantControllerCredentialResponse, ports.AdminIdempotencyResult, error)
	ListTenantControllerAuthorities(context.Context, string, int, string) (contracts.TenantControllerAuthorityPage, error)
	RotateManagedTenantControllerAuthority(context.Context, string, string, int64, time.Time, ports.AdminIdempotencyInput) (contracts.TenantControllerCredentialResponse, ports.AdminIdempotencyResult, error)
	RevokeManagedTenantControllerAuthority(context.Context, string, string, int64, time.Time, ports.AdminIdempotencyInput) (contracts.TenantControllerAuthority, ports.AdminIdempotencyResult, error)
	CreateManagedApplicationAuthority(context.Context, contracts.ApplicationAuthority, ports.AdminIdempotencyInput) (contracts.ApplicationCredentialResponse, ports.AdminIdempotencyResult, error)
	ListApplicationAuthorities(context.Context, string, string, int, string) (contracts.ApplicationAuthorityPage, error)
	RotateManagedApplicationAuthority(context.Context, string, string, int64, time.Time, ports.AdminIdempotencyInput) (contracts.ApplicationCredentialResponse, ports.AdminIdempotencyResult, error)
	RevokeManagedApplicationAuthority(context.Context, string, string, int64, time.Time, ports.AdminIdempotencyInput) (contracts.ApplicationAuthority, ports.AdminIdempotencyResult, error)
	ExtendManagedApplicationAuthority(context.Context, string, string, []string, []string, int64, time.Time, ports.AdminIdempotencyInput) (contracts.ApplicationAuthority, ports.AdminIdempotencyResult, error)
	GetTenantControllerAuthority(context.Context, string, string) (contracts.TenantControllerAuthority, error)
	GetApplicationAuthority(context.Context, string, string) (contracts.ApplicationAuthority, error)
	GetTenantUsage(context.Context, string, int, string, time.Time) (contracts.TenantUsage, error)
	GetDeploymentUsage(context.Context, int, string, time.Time) (contracts.DeploymentUsage, error)
}

// ControlPlaneStore is the service's composite consumer-side store contract.
type ControlPlaneStore interface {
	HealthStore
	ProfileStore
	RunnerAdminStore
	SandboxStore
	ActivityStore
	SnapshotStore
	ObservabilityStore
	ManagementStore
}

// ControlPlaneConfig contains explicit authority, time, and identity dependencies.
type ControlPlaneConfig struct {
	Store                 ControlPlaneStore
	PlatformToken         string
	Now                   func() time.Time
	NewID                 func(string) string
	NewCredentialMaterial func() string
	DataPlaneStore        DataPlaneStore
	LiveDataPlane         *runnercontrol.LiveDataPlaneBroker
	DataPlanePollInterval time.Duration
	IdempotencyRetention  time.Duration
	PortSessionStore      runnercontrol.PortSessionStore
	PublicBaseURL         string
}

// ControlPlaneService owns validation, authentication, and transaction inputs.
type ControlPlaneService struct {
	store                 ControlPlaneStore
	credentialSealSecret  []byte
	now                   func() time.Time
	newID                 func(string) string
	newCredentialMaterial func() string
	dataPlaneStore        DataPlaneStore
	liveDataPlane         *runnercontrol.LiveDataPlaneBroker
	dataPlanePollInterval time.Duration
	idempotencyRetention  time.Duration
	portSessionStore      runnercontrol.PortSessionStore
	publicBaseURL         string
}

// SystemClock returns the current time for production control-plane wiring.
func SystemClock() time.Time {
	return time.Now()
}

// NewControlPlaneService constructs the standalone SecondBox coordinator.
func NewControlPlaneService(config ControlPlaneConfig) (*ControlPlaneService, error) {
	if config.Store == nil {
		return nil, errors.New("SecondBox ControlPlaneStore is required")
	}
	if len(config.PlatformToken) < 24 {
		return nil, errors.New("SecondBox platform token must contain at least 24 bytes")
	}
	if config.Now == nil || config.NewID == nil || config.NewCredentialMaterial == nil {
		return nil, errors.New("SecondBox clock, identifier, and credential generators are required")
	}
	controlPlane := &ControlPlaneService{
		store:                config.Store,
		credentialSealSecret: []byte(config.PlatformToken),
		now:                  config.Now, newID: config.NewID, newCredentialMaterial: config.NewCredentialMaterial,
		dataPlaneStore: config.DataPlaneStore, dataPlanePollInterval: config.DataPlanePollInterval,
		idempotencyRetention: config.IdempotencyRetention,
		liveDataPlane:        config.LiveDataPlane,
		portSessionStore:     config.PortSessionStore, publicBaseURL: config.PublicBaseURL,
	}
	if config.DataPlaneStore != nil && config.DataPlanePollInterval <= 0 {
		return nil, errors.New("SecondBox data-plane poll interval is required with the store")
	}
	if config.IdempotencyRetention < 0 {
		return nil, errors.New("SecondBox idempotency retention must be positive")
	}
	if config.PortSessionStore != nil {
		if _, err := validatedPublicBaseURL(config.PublicBaseURL); err != nil {
			return nil, err
		}
	}
	return controlPlane, nil
}

func (service *ControlPlaneService) idempotencyExpiration(now time.Time) time.Time {
	retention := service.idempotencyRetention
	if retention == 0 {
		retention = defaultIdempotencyRetention
	}
	return now.UTC().Add(retention)
}

// NewOpaqueID returns a random, prefix-qualified public identifier.
func NewOpaqueID(prefix string) string {
	random := make([]byte, 18)
	if _, err := rand.Read(random); err != nil {
		panic(fmt.Sprintf("SecondBox random identifier generation failed: %v", err))
	}
	return prefix + "_" + base64.RawURLEncoding.EncodeToString(random)
}

// NewCredentialMaterial returns high-entropy plaintext used exactly once.
func NewCredentialMaterial() string {
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		panic(fmt.Sprintf("SecondBox credential material generation failed: %v", err))
	}
	return base64.RawURLEncoding.EncodeToString(random)
}

// CreateProfileIdempotent creates or replays one exact Profile response.
func (service *ControlPlaneService) CreateProfileIdempotent(
	ctx context.Context,
	principal contracts.Principal,
	idempotencyKey string,
	request contracts.CreateProfileRequest,
) (contracts.Profile, bool, error) {
	if err := validateIdempotencyKey(idempotencyKey); err != nil {
		return contracts.Profile{}, false, err
	}
	if !profileNamePattern.MatchString(request.Name) {
		return contracts.Profile{}, false, invalidField("name", "must match ^[a-z][a-z0-9-]{0,79}$")
	}
	if err := validateProfileRevisionSpec(request.Spec); err != nil {
		return contracts.Profile{}, false, err
	}
	now := service.now().UTC()
	idempotency, err := service.adminIdempotency(
		principal, "profile.create", principal.ID, idempotencyKey, request, now,
	)
	if err != nil {
		return contracts.Profile{}, false, err
	}
	profile := contracts.Profile{
		Name: request.Name, State: contracts.ProfileStateEnabled, Revision: 1,
		CreatedAt: now, UpdatedAt: now,
		CurrentRevision: contracts.ProfileRevision{
			ID: service.newID("prv"), Number: 1, Spec: request.Spec, CreatedAt: now,
		},
	}
	profile.Revisions = []contracts.ProfileRevision{profile.CurrentRevision}
	audit := service.newAudit(ctx, principal, "profile.created", "profile", profile.Name, "", now)
	idempotency.AuditEvent = auditEventPointer(audit)
	profile, result, err := service.store.CreateProfile(
		ctx, profile, idempotency,
	)
	if err != nil {
		return contracts.Profile{}, false, err
	}
	return profile, result.Replayed, nil
}

// ReviseProfileAtRevisionIdempotent appends or replays one exact immutable Profile revision.
// Existing Sandboxes retain their pinned revisions.
func (service *ControlPlaneService) ReviseProfileAtRevisionIdempotent(
	ctx context.Context,
	principal contracts.Principal,
	name string,
	idempotencyKey string,
	request contracts.ReviseProfileRequest,
	expectedRevision int64,
) (contracts.Profile, bool, error) {
	if err := validateIdempotencyKey(idempotencyKey); err != nil {
		return contracts.Profile{}, false, err
	}
	if err := validateProfileRevisionSpec(request.Spec); err != nil {
		return contracts.Profile{}, false, err
	}
	now := service.now().UTC()
	idempotency, err := service.adminIdempotency(
		principal, "profile.revise", name, idempotencyKey,
		struct {
			Request          contracts.ReviseProfileRequest `json:"request"`
			ExpectedRevision int64                          `json:"expectedRevision"`
		}{Request: request, ExpectedRevision: expectedRevision},
		now,
	)
	if err != nil {
		return contracts.Profile{}, false, err
	}
	revision := contracts.ProfileRevision{
		ID: service.newID("prv"), Spec: request.Spec, CreatedAt: now,
	}
	audit := service.newAudit(ctx, principal, "profile.revised", "profile", name, "", now)
	idempotency.AuditEvent = auditEventPointer(audit)
	profile, result, err := service.store.ReviseProfile(
		ctx, name, revision, expectedRevision, now, idempotency,
	)
	if err != nil {
		return contracts.Profile{}, false, err
	}
	return profile, result.Replayed, nil
}

// DisableProfileAtRevisionIdempotent disables or replays one exact fenced Profile response.
// Disabling blocks future creation without rewriting pinned Sandboxes.
func (service *ControlPlaneService) DisableProfileAtRevisionIdempotent(
	ctx context.Context,
	principal contracts.Principal,
	name string,
	idempotencyKey string,
	expectedRevision int64,
) (contracts.Profile, bool, error) {
	if err := validateIdempotencyKey(idempotencyKey); err != nil {
		return contracts.Profile{}, false, err
	}
	now := service.now().UTC()
	idempotency, err := service.adminIdempotency(
		principal, "profile.disable", name, idempotencyKey,
		struct {
			ExpectedRevision int64 `json:"expectedRevision"`
		}{ExpectedRevision: expectedRevision},
		now,
	)
	if err != nil {
		return contracts.Profile{}, false, err
	}
	audit := service.newAudit(ctx, principal, "profile.disabled", "profile", name, "", now)
	idempotency.AuditEvent = auditEventPointer(audit)
	profile, result, err := service.store.DisableProfile(
		ctx, name, expectedRevision, now, idempotency,
	)
	if err != nil {
		return contracts.Profile{}, false, err
	}
	return profile, result.Replayed, nil
}

// GetProfile returns a Profile head and its current immutable revision.
func (service *ControlPlaneService) GetProfile(
	ctx context.Context,
	principal contracts.Principal,
	name string,
) (contracts.Profile, error) {
	return service.store.GetProfile(ctx, name)
}

// ListProfiles returns a bounded stable Profile page.
func (service *ControlPlaneService) ListProfiles(
	ctx context.Context,
	principal contracts.Principal,
	limit int,
	cursor string,
) (contracts.ProfilePage, error) {
	return service.store.ListProfiles(ctx, boundedLimit(limit), cursor)
}

// CreateSandbox transactionally resolves authorization, compatibility, quota, and idempotency.
func (service *ControlPlaneService) CreateSandbox(
	ctx context.Context,
	principal contracts.Principal,
	idempotencyKey string,
	request contracts.CreateSandboxRequest,
) (contracts.Sandbox, bool, error) {
	sandbox, _, created, err := service.createSandboxOperation(ctx, principal, idempotencyKey, request)
	return sandbox, created, err
}

// CreateSandboxOperation creates durable Sandbox intent and returns its observable operation.
func (service *ControlPlaneService) CreateSandboxOperation(
	ctx context.Context,
	principal contracts.Principal,
	idempotencyKey string,
	request contracts.CreateSandboxRequest,
) (contracts.Operation, bool, error) {
	_, operation, created, err := service.createSandboxOperation(ctx, principal, idempotencyKey, request)
	return operation, created, err
}

func (service *ControlPlaneService) createSandboxOperation(
	ctx context.Context,
	principal contracts.Principal,
	idempotencyKey string,
	request contracts.CreateSandboxRequest,
) (contracts.Sandbox, contracts.Operation, bool, error) {
	if principal.TenantRef == "" || principal.SubjectRef == "" {
		return contracts.Sandbox{}, contracts.Operation{}, false, ports.ErrAuthorizationDenied
	}
	if err := validateIdempotencyKey(idempotencyKey); err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, err
	}
	if err := validateResourceAccount(request.ResourceAccount); err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, err
	}
	if !profileNamePattern.MatchString(request.Profile) {
		return contracts.Sandbox{}, contracts.Operation{}, false, invalidField("profile", "must match ^[a-z][a-z0-9-]{0,79}$")
	}
	if err := validateSandboxMetadata(request.Metadata); err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, err
	}
	if request.Image.Reference != "" {
		if err := request.Image.Validate(); err != nil {
			return contracts.Sandbox{}, contracts.Operation{}, false, errors.Join(executionImageFieldError(), err)
		}
	}
	if len(request.SourceSnapshotID) > 128 {
		return contracts.Sandbox{}, contracts.Operation{}, false,
			invalidField("sourceSnapshotId", "must not exceed 128 bytes")
	}
	if request.CapacityWaitMilliseconds < 0 ||
		int64(request.CapacityWaitMilliseconds) > contracts.MaximumCapacityWaitMilliseconds {
		return contracts.Sandbox{}, contracts.Operation{}, false,
			invalidField("capacityWaitMilliseconds", "must be an integer between 1 and 3600000")
	}
	// Wait and policy limits are evaluated on first admission. The account
	// key and the rest of the request identify the durable operation.
	account := request.ResourceAccount
	requestHashWithWait := func(wait contracts.CapacityWaitBound) (string, error) {
		identity := request
		identity.ResourceAccount = nil
		identity.CapacityWaitMilliseconds = wait
		return hashCanonicalRequest(struct {
			contracts.CreateSandboxRequest
			ResourceAccountKey string `json:"resourceAccountKey,omitempty"`
		}{identity, account.AccountKey()})
	}
	hashWait := contracts.CapacityWaitBound(0)
	if request.CapacityWaitNotAfter != nil {
		hashWait = request.CapacityWaitMilliseconds
	}
	requestHash, err := requestHashWithWait(hashWait)
	legacyCapacityWaitHash := requestHashWithWait
	if request.CapacityWaitNotAfter != nil {
		legacyCapacityWaitHash = nil
	}
	if err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, err
	}
	now := service.now().UTC()
	sandboxID := service.newID("sbx")
	workspaceID := service.newID("wsp")
	operationID := service.newID("op")
	workspaceEffectID := service.newID("effect")
	workspaceCommandID := service.newID("command")
	workspaceFence := []byte(service.newCredentialMaterial())
	requestID := service.requestID(ctx)
	sandbox := contracts.Sandbox{
		ID: sandboxID, Profile: request.Profile, State: contracts.SandboxStateCreating,
		DesiredState: contracts.SandboxDesiredStateStopped, Generation: 1,
		Workspace: contracts.Workspace{
			ID: workspaceID, Generation: 1, State: "creating",
			CreatedAt: now, UpdatedAt: now,
		},
		Metadata: cloneMetadata(request.Metadata), Revision: 1, CreatedAt: now, UpdatedAt: now,
	}
	operation := contracts.Operation{
		ID: operationID, SandboxID: sandboxID, Kind: "create", State: contracts.OperationStatePending,
		RequestID: requestID, CreatedAt: now, UpdatedAt: now,
	}
	// A running-initial Profile hands the Workspace from its create mutation to
	// a start mutation that keeps this Operation, so the bound covers that start.
	if request.CapacityWaitMilliseconds > 0 {
		deadline := now.Add(time.Duration(request.CapacityWaitMilliseconds) * time.Millisecond)
		operation.CapacityWaitDeadline = &deadline
	}
	audit := service.newAudit(ctx, principal, "sandbox.created", "sandbox", sandboxID, principal.TenantRef, now)
	storedSandbox, storedOperation, created, err := service.store.CreateSandbox(ctx, ports.CreateSandboxInput{
		Principal: principal, ResourceAccount: account,
		Sandbox: sandbox, Operation: operation,
		IdempotencyKey: idempotencyKey, RequestHash: requestHash, LegacyCapacityWaitHash: legacyCapacityWaitHash, CapacityWaitNotAfter: request.CapacityWaitNotAfter,
		IdempotencyEnds:   service.idempotencyExpiration(now),
		WorkspaceEffectID: workspaceEffectID, WorkspaceCommandID: workspaceCommandID,
		FencingToken: workspaceFence, SourceSnapshotID: request.SourceSnapshotID, Resources: request.Resources,
		LifecycleRequestMetadata: request.Image.LifecycleMetadata(),
	})
	if err != nil {
		return contracts.Sandbox{}, contracts.Operation{}, false, service.auditResourceAccountRefusal(ctx, audit, err)
	}
	if created {
		if storedSandbox.ResourceAccountKey != "" {
			audit.Details["resourceAccountKey"] = storedSandbox.ResourceAccountKey
		}
		if storedSandbox.EgressContext != nil {
			audit.Details["egressContext"] = *storedSandbox.EgressContext
		}
		if err := service.store.AppendAuditEvent(ctx, audit); err != nil {
			return contracts.Sandbox{}, contracts.Operation{}, false, err
		}
	}
	return storedSandbox, storedOperation, created, nil
}

// GetSandbox enforces non-enumerating Project isolation.
func (service *ControlPlaneService) GetSandbox(
	ctx context.Context,
	principal contracts.Principal,
	sandboxID string,
) (contracts.Sandbox, error) {
	if principal.TenantRef == "" || principal.SubjectRef == "" {
		return contracts.Sandbox{}, ports.ErrAuthorizationDenied
	}
	return service.store.GetSandbox(ctx, principal.TenantRef, principal.SubjectRef, sandboxID)
}

// UpdateSandboxMetadata replaces bounded consumer correlation metadata without
// changing lifecycle, workspace, generation, placement, or profile authority.
func (service *ControlPlaneService) UpdateSandboxMetadata(
	ctx context.Context,
	principal contracts.Principal,
	sandboxID string,
	expectedRevision int64,
	request contracts.UpdateSandboxMetadataRequest,
) (contracts.Sandbox, error) {
	if principal.TenantRef == "" || principal.SubjectRef == "" {
		return contracts.Sandbox{}, ports.ErrAuthorizationDenied
	}
	if expectedRevision < 1 {
		return contracts.Sandbox{}, invalidField("If-Match", "must contain a positive revision ETag")
	}
	if err := validateSandboxMetadata(request.Metadata); err != nil {
		return contracts.Sandbox{}, err
	}
	now := service.now().UTC()
	sandbox, err := service.store.UpdateSandboxMetadata(ctx, ports.UpdateSandboxMetadataInput{
		Principal: principal, SandboxID: sandboxID,
		Metadata: cloneMetadata(request.Metadata), ExpectedRevision: expectedRevision,
		Now: now,
	})
	if err != nil {
		return contracts.Sandbox{}, err
	}
	audit := service.newAudit(
		ctx,
		principal,
		"sandbox.metadata.updated",
		"sandbox",
		sandboxID,
		principal.TenantRef,
		now,
	)
	if err := service.store.AppendAuditEvent(ctx, audit); err != nil {
		return contracts.Sandbox{}, err
	}
	return sandbox, nil
}

// ListSandboxes returns only the authenticated Project projection.
func (service *ControlPlaneService) ListSandboxes(
	ctx context.Context,
	principal contracts.Principal,
	limit int,
	cursor string,
	filter contracts.SandboxListFilter,
) (contracts.SandboxPage, error) {
	if principal.TenantRef == "" || principal.SubjectRef == "" {
		return contracts.SandboxPage{}, ports.ErrAuthorizationDenied
	}
	return service.store.ListSandboxes(
		ctx, principal.TenantRef, principal.SubjectRef, boundedLimit(limit), cursor, filter,
	)
}

func (service *ControlPlaneService) GetResourceAccountUsage(ctx context.Context, principal contracts.Principal, key string) (contracts.ResourceAccountUsage, error) {
	if principal.TenantRef == "" || principal.SubjectRef == "" {
		return contracts.ResourceAccountUsage{}, ports.ErrAuthorizationDenied
	}
	if !contracts.ValidResourceAccountKey(key) {
		return contracts.ResourceAccountUsage{}, invalidField("key", "must be a URL-safe resource account key of at most 256 characters")
	}
	return service.store.GetResourceAccountUsage(ctx, principal.TenantRef, principal.SubjectRef, key)
}

// GetSubjectUsage returns aggregate quota reservations for the asserted subject.
func (service *ControlPlaneService) GetSubjectUsage(
	ctx context.Context,
	principal contracts.Principal,
) (contracts.SubjectUsage, error) {
	if principal.TenantRef == "" || principal.SubjectRef == "" {
		return contracts.SubjectUsage{}, ports.ErrAuthorizationDenied
	}
	return service.store.GetSubjectUsage(ctx, principal.TenantRef, principal.SubjectRef)
}

func (service *ControlPlaneService) GetSubjectCapacity(ctx context.Context, principal contracts.Principal) (contracts.SubjectCapacity, error) {
	if principal.TenantRef == "" || principal.SubjectRef == "" {
		return contracts.SubjectCapacity{}, ports.ErrAuthorizationDenied
	}
	capacity, err := service.store.GetSubjectCapacity(ctx, principal.TenantRef, principal.SubjectRef, service.now().UTC())
	capacity.WorkspaceCapacityQueueSupported = err == nil
	return capacity, err
}

// GetPoolCapacity observes the RunnerPools the caller can place Sandboxes
// into or already has Sandboxes in. An application authority sees the pools
// of its enabled granted Profiles and of its Subject's Sandboxes; a tenant
// controller sees those of the enabled Profiles in the Tenant ceiling and of
// every Sandbox of its Tenant; the platform sees every pool.
func (service *ControlPlaneService) GetPoolCapacity(
	ctx context.Context,
	principal contracts.Principal,
) (contracts.PoolCapacityObservation, error) {
	var scope ports.PoolCapacityScope
	switch principal.Kind {
	case contracts.AuthorityKindPlatform:
		scope.AllPools = true
	case contracts.AuthorityKindTenantController:
		if principal.TenantRef == "" {
			return contracts.PoolCapacityObservation{}, ports.ErrAuthorizationDenied
		}
		scope = ports.PoolCapacityScope{TenantRef: principal.TenantRef, TenantCeiling: true}
	default:
		grants := applicationProfileGrants(ctx)
		if grants == nil || principal.TenantRef == "" || principal.SubjectRef == "" {
			return contracts.PoolCapacityObservation{}, ports.ErrAuthorizationDenied
		}
		scope = ports.PoolCapacityScope{
			TenantRef: principal.TenantRef, SubjectRef: principal.SubjectRef, ProfileNames: grants,
		}
	}
	return service.store.GetPoolCapacity(ctx, scope, service.now().UTC())
}

// GetOperation returns one durable mutation observation inside the authenticated Project.
func (service *ControlPlaneService) GetOperation(
	ctx context.Context,
	principal contracts.Principal,
	operationID string,
) (contracts.Operation, error) {
	if principal.Kind == contracts.AuthorityKindTenantController && principal.TenantRef != "" {
		return service.store.GetTenantOperation(ctx, principal.TenantRef, operationID)
	}
	if principal.TenantRef == "" || principal.SubjectRef == "" {
		return contracts.Operation{}, ports.ErrAuthorizationDenied
	}
	return service.store.GetOperation(
		ctx, principal.TenantRef, principal.SubjectRef, operationID,
	)
}

// StartSandbox records running intent for asynchronous reconciliation.
func (service *ControlPlaneService) StartSandbox(
	ctx context.Context,
	principal contracts.Principal,
	sandboxID string,
	idempotencyKey string,
	expectedRevision int64,
	image contracts.ExecutionImage,
) (contracts.Operation, error) {
	operation, _, err := service.StartSandboxOperation(
		ctx, principal, sandboxID, idempotencyKey, expectedRevision,
		contracts.StartSandboxRequest{Image: image},
	)
	return operation, err
}

// StartSandboxOperation records running intent with replay evidence. A
// positive capacity wait bounds how long the start may remain unplaced.
func (service *ControlPlaneService) StartSandboxOperation(
	ctx context.Context,
	principal contracts.Principal,
	sandboxID string,
	idempotencyKey string,
	expectedRevision int64,
	request contracts.StartSandboxRequest,
) (contracts.Operation, bool, error) {
	if err := validateResourceAccount(request.ResourceAccount); err != nil {
		return contracts.Operation{}, false, err
	}
	if request.Image.Reference != "" {
		if err := request.Image.Validate(); err != nil {
			return contracts.Operation{}, false, errors.Join(executionImageFieldError(), err)
		}
	}
	if request.CapacityWaitMilliseconds < 0 ||
		int64(request.CapacityWaitMilliseconds) > contracts.MaximumCapacityWaitMilliseconds {
		return contracts.Operation{}, false,
			invalidField("capacityWaitMilliseconds", "must be an integer between 1 and 3600000")
	}
	var replayed bool
	operation, err := service.setSandboxDesiredState(
		ctx, principal, sandboxID, "start", contracts.SandboxDesiredStateRunning,
		idempotencyKey, expectedRevision, request.Image.LifecycleMetadata(),
		int64(request.CapacityWaitMilliseconds), request.CapacityWaitNotAfter, request.ResourceAccount, &replayed,
	)
	return operation, replayed, err
}

// StopSandbox converges the Sandbox to stopped after durable local generation advance.
func (service *ControlPlaneService) StopSandbox(
	ctx context.Context,
	principal contracts.Principal,
	sandboxID string,
	idempotencyKey string,
	expectedRevision int64,
) (contracts.Operation, error) {
	return service.setSandboxDesiredState(
		ctx, principal, sandboxID, "stop", contracts.SandboxDesiredStateStopped,
		idempotencyKey, expectedRevision, nil, 0, nil, nil, nil,
	)
}

// DeleteSandbox makes deletion dominate future lifecycle and activity admission.
func (service *ControlPlaneService) DeleteSandbox(
	ctx context.Context,
	principal contracts.Principal,
	sandboxID string,
	idempotencyKey string,
	expectedRevision int64,
) (contracts.Operation, error) {
	return service.setSandboxDesiredState(
		ctx, principal, sandboxID, "delete", contracts.SandboxDesiredStateDeleted,
		idempotencyKey, expectedRevision, nil, 0, nil, nil, nil,
	)
}

// RelocateSandbox starts one operator-initiated stopped Workspace transfer.
func (service *ControlPlaneService) RelocateSandbox(
	ctx context.Context,
	principal contracts.Principal,
	sandboxID string,
	idempotencyKey string,
	expectedRevision int64,
	request contracts.RelocateSandboxRequest,
) (contracts.Operation, bool, error) {
	if principal.TenantRef == "" || principal.SubjectRef == "" {
		return contracts.Operation{}, false, ports.ErrAuthorizationDenied
	}
	if err := validateIdempotencyKey(idempotencyKey); err != nil {
		return contracts.Operation{}, false, err
	}
	if expectedRevision < 1 {
		return contracts.Operation{}, false,
			invalidField("If-Match", "must contain a positive revision ETag")
	}
	request.TargetRunnerID = strings.TrimSpace(request.TargetRunnerID)
	request.RunnerPool = strings.TrimSpace(request.RunnerPool)
	if (request.TargetRunnerID == "") == (request.RunnerPool == "") {
		return contracts.Operation{}, false,
			invalidField("body", "must contain exactly one of targetRunnerId or runnerPool")
	}
	if len(request.TargetRunnerID) > 128 {
		return contracts.Operation{}, false, invalidField("targetRunnerId", "must not exceed 128 bytes")
	}
	if request.RunnerPool != "" && !profileNamePattern.MatchString(request.RunnerPool) {
		return contracts.Operation{}, false, invalidField("runnerPool", "must match ^[a-z][a-z0-9-]{0,79}$")
	}
	canonicalRequest, err := json.Marshal(request)
	if err != nil {
		return contracts.Operation{}, false,
			fmt.Errorf("SecondBox Workspace relocation request canonicalization failed: %w", err)
	}
	requestHash := sha256.Sum256(canonicalRequest)
	now := service.now().UTC()
	operation := contracts.Operation{
		ID: service.newID("op"), SandboxID: sandboxID, Kind: "relocate",
		State: contracts.OperationStatePending, RequestID: service.requestID(ctx),
		CreatedAt: now, UpdatedAt: now,
	}
	stored, err := service.store.RelocateSandbox(ctx, ports.WorkspaceRelocationInput{
		Principal: principal, SandboxID: sandboxID,
		TargetRunnerID: request.TargetRunnerID, RunnerPool: request.RunnerPool,
		Operation: operation, RelocationID: service.newID("relocation"),
		ExportCommandID: service.newID("command"),
		FencingToken:    []byte(service.newCredentialMaterial()), Now: now,
		IdempotencyKey: idempotencyKey, RequestHash: hex.EncodeToString(requestHash[:]),
		IdempotencyEnds: service.idempotencyExpiration(now), ExpectedRevision: expectedRevision,
	})
	if err != nil {
		return contracts.Operation{}, false, err
	}
	if err := service.store.AppendAuditEvent(ctx, service.newAudit(
		ctx, principal, "sandbox.relocate", "sandbox", sandboxID, principal.TenantRef, now,
	)); err != nil {
		return contracts.Operation{}, false, err
	}
	return stored, stored.ID != operation.ID, nil
}

// SwitchSandboxProfile repins one stopped Sandbox to the target Profile's
// current revision, keeping its identity, Workspace, and egress-context pin.
// The bool reports an idempotent replay.
func (service *ControlPlaneService) SwitchSandboxProfile(
	ctx context.Context,
	principal contracts.Principal,
	sandboxID string,
	idempotencyKey string,
	expectedRevision int64,
	request contracts.SwitchSandboxProfileRequest,
) (contracts.Sandbox, bool, error) {
	if principal.TenantRef == "" || principal.SubjectRef == "" {
		return contracts.Sandbox{}, false, ports.ErrAuthorizationDenied
	}
	if err := validateIdempotencyKey(idempotencyKey); err != nil {
		return contracts.Sandbox{}, false, err
	}
	if expectedRevision < 1 {
		return contracts.Sandbox{}, false,
			invalidField("If-Match", "must contain a positive revision ETag")
	}
	if !profileNamePattern.MatchString(request.Profile) {
		return contracts.Sandbox{}, false, invalidField("profile", "must match ^[a-z][a-z0-9-]{0,79}$")
	}
	requestHash, err := hashCanonicalRequest(request)
	if err != nil {
		return contracts.Sandbox{}, false, err
	}
	now := service.now().UTC()
	return service.store.SwitchSandboxProfile(ctx, ports.SwitchSandboxProfileInput{
		Principal: principal, SandboxID: sandboxID, Profile: request.Profile,
		ProfileGrants:    applicationProfileGrants(ctx),
		ExpectedRevision: expectedRevision,
		IdempotencyKey:   idempotencyKey, RequestHash: requestHash,
		IdempotencyEnds: service.idempotencyExpiration(now),
		AuditEvent: service.newAudit(
			ctx, principal, "sandbox.profile.switched", "sandbox", sandboxID, principal.TenantRef, now,
		),
		Now: now,
	})
}

func (service *ControlPlaneService) setSandboxDesiredState(
	ctx context.Context,
	principal contracts.Principal,
	sandboxID string,
	kind string,
	desiredState string,
	idempotencyKey string,
	expectedRevision int64,
	requestMetadata map[string]string,
	capacityWaitMilliseconds int64,
	capacityWaitNotAfter *time.Time,
	resourceAccount *contracts.ResourceAccount,
	replayed *bool,
) (contracts.Operation, error) {
	if principal.TenantRef == "" {
		return contracts.Operation{}, ports.ErrAuthorizationDenied
	}
	if err := validateIdempotencyKey(idempotencyKey); err != nil {
		return contracts.Operation{}, err
	}
	if expectedRevision < 1 {
		return contracts.Operation{}, invalidField("If-Match", "must contain a positive revision ETag")
	}
	requestHashWithWait := func(wait contracts.CapacityWaitBound) (string, error) {
		return hashCanonicalRequest(struct {
			Kind                     string                      `json:"kind"`
			Metadata                 map[string]string           `json:"metadata"`
			CapacityWaitMilliseconds contracts.CapacityWaitBound `json:"capacityWaitMilliseconds,omitempty"`
			ResourceAccountKey       string                      `json:"resourceAccountKey,omitempty"`
			CapacityWaitNotAfter     *time.Time                  `json:"capacityWaitNotAfter,omitempty"`
		}{kind, requestMetadata, wait, resourceAccount.AccountKey(), capacityWaitNotAfter})
	}
	hashWait := contracts.CapacityWaitBound(0)
	if capacityWaitNotAfter != nil {
		hashWait = contracts.CapacityWaitBound(capacityWaitMilliseconds)
	}
	requestHash, err := requestHashWithWait(hashWait)
	legacyCapacityWaitHash := requestHashWithWait
	if capacityWaitNotAfter != nil {
		legacyCapacityWaitHash = nil
	}
	if err != nil {
		return contracts.Operation{}, err
	}
	now := service.now().UTC()
	operation := contracts.Operation{
		ID: service.newID("op"), SandboxID: sandboxID, Kind: kind,
		State: contracts.OperationStatePending, RequestID: service.requestID(ctx),
		RequestMetadata: cloneMetadata(requestMetadata), CreatedAt: now, UpdatedAt: now,
	}
	if capacityWaitMilliseconds > 0 {
		deadline := now.Add(time.Duration(capacityWaitMilliseconds) * time.Millisecond)
		operation.CapacityWaitDeadline = &deadline
	}
	audit := service.newAudit(
		ctx, principal, "sandbox."+kind, "sandbox", sandboxID, principal.TenantRef, now,
	)
	if resourceAccount != nil {
		audit.Details["requestedResourceAccountKey"] = resourceAccount.Key
	}
	storedOperation, err := service.store.SetSandboxDesiredState(ctx, ports.LifecycleIntentInput{
		Principal: principal, SandboxID: sandboxID, DesiredState: desiredState,
		Operation: operation, Now: now, ResourceAccount: resourceAccount,
		IdempotencyKey: idempotencyKey, RequestHash: requestHash, LegacyCapacityWaitHash: legacyCapacityWaitHash, CapacityWaitNotAfter: capacityWaitNotAfter,
		IdempotencyEnds: service.idempotencyExpiration(now), ExpectedRevision: expectedRevision,
		AuditEvent: audit,
	})
	if err != nil {
		return contracts.Operation{}, service.auditResourceAccountRefusal(ctx, audit, err)
	}
	if replayed != nil {
		*replayed = storedOperation.ID != operation.ID
	}
	return storedOperation, nil
}

func validateResourceAccount(account *contracts.ResourceAccount) error {
	if account == nil {
		return nil
	}
	if !contracts.ValidResourceAccountKey(account.Key) {
		return invalidField("resourceAccount.key", "must be a URL-safe resource account key of at most 256 characters")
	}
	if !account.Limits.MaxActiveInstances.Valid(0) || !account.Limits.MaxVCPUCount.Valid(0) || !account.Limits.MaxMemoryBytes.Valid(0) {
		return invalidField("resourceAccount.limits", "must contain nonnegative exact JSON integers or null")
	}
	return nil
}

func (service *ControlPlaneService) auditResourceAccountRefusal(ctx context.Context, event contracts.AuditEvent, err error) error {
	var refused *ports.ResourceAccountQuotaError
	if !errors.As(err, &refused) {
		return err
	}
	refusal := refused.Refusal
	event.Outcome = "denied"
	event.Details["reason"] = "resource_account_quota_exceeded"
	event.Details["resourceAccountKey"] = refusal.AccountKey
	event.Details["axis"] = refusal.Axis
	event.Details["used"] = fmt.Sprint(refusal.Used)
	event.Details["requested"] = fmt.Sprint(refusal.Requested)
	event.Details["limit"] = fmt.Sprint(refusal.Limit)
	if auditErr := service.store.AppendAuditEvent(ctx, event); auditErr != nil {
		return auditErr
	}
	return err
}

// MutateSandbox exposes one exact HTTP lifecycle action with replay evidence.
func (service *ControlPlaneService) MutateSandbox(
	ctx context.Context,
	principal contracts.Principal,
	sandboxID string,
	kind string,
	idempotencyKey string,
	expectedRevision int64,
) (contracts.Operation, bool, error) {
	desiredState := contracts.SandboxDesiredStateStopped
	switch kind {
	case "drain", "stop":
	case "delete":
		desiredState = contracts.SandboxDesiredStateDeleted
	default:
		return contracts.Operation{}, false, errors.New("SecondBox lifecycle action is invalid")
	}
	var replayed bool
	operation, err := service.setSandboxDesiredState(
		ctx, principal, sandboxID, kind, desiredState, idempotencyKey,
		expectedRevision, nil, 0, nil, nil, &replayed,
	)
	return operation, replayed, err
}

// AcquireSandboxLease creates profile-bounded authority for useful activity.
func (service *ControlPlaneService) AcquireSandboxLease(
	ctx context.Context,
	principal contracts.Principal,
	sandboxID string,
	generation int64,
	idempotencyKey string,
	durationSeconds int64,
	replaceActive ...bool,
) (contracts.Lease, error) {
	if len(replaceActive) > 1 {
		return contracts.Lease{}, errors.New("SecondBox Lease replace-active option is ambiguous")
	}
	takeover := len(replaceActive) == 1 && replaceActive[0]
	if principal.TenantRef == "" || principal.SubjectRef == "" {
		return contracts.Lease{}, ports.ErrAuthorizationDenied
	}
	if generation < 1 {
		return contracts.Lease{}, invalidField("SecondBox-Generation", "must contain a positive integer")
	}
	if err := validateIdempotencyKey(idempotencyKey); err != nil {
		return contracts.Lease{}, err
	}
	policy, _, err := service.store.GetSandboxLifecyclePolicy(
		ctx, principal.TenantRef, principal.SubjectRef, sandboxID,
	)
	if err != nil {
		return contracts.Lease{}, err
	}
	if durationSeconds < 1 || durationSeconds > 86400 || durationSeconds > policy.LeaseSeconds {
		return contracts.Lease{}, invalidField("durationSeconds", fmt.Sprintf("must be between 1 and %d under the pinned lifecycle policy", min(policy.LeaseSeconds, 86400)))
	}
	requestHash, err := hashCanonicalRequest(struct {
		DurationSeconds int64 `json:"durationSeconds"`
		ReplaceActive   bool  `json:"replaceActive,omitempty"`
	}{DurationSeconds: durationSeconds, ReplaceActive: takeover})
	if err != nil {
		return contracts.Lease{}, err
	}
	now := service.now().UTC()
	return service.store.AcquireLease(ctx, ports.LeaseInput{
		Lease:     contracts.Lease{ID: service.newID("lea")},
		TenantRef: principal.TenantRef, SandboxID: sandboxID, Generation: generation,
		SubjectRef: principal.SubjectRef,
		ExpiresAt:  now.Add(time.Duration(durationSeconds) * time.Second), Now: now,
		IdempotencyKey: idempotencyKey, RequestHash: requestHash,
		IdempotencyEnds: service.idempotencyExpiration(now),
		ReplaceActive:   takeover,
	})
}

// GetSandboxLease returns one Lease inside the authenticated Project.
func (service *ControlPlaneService) GetSandboxLease(
	ctx context.Context,
	principal contracts.Principal,
	leaseID string,
) (contracts.Lease, error) {
	if principal.TenantRef == "" || principal.SubjectRef == "" {
		return contracts.Lease{}, ports.ErrAuthorizationDenied
	}
	return service.store.GetLeaseByID(ctx, principal.TenantRef, principal.SubjectRef, leaseID)
}

// RenewSandboxLease renews only current, active generation authority.
func (service *ControlPlaneService) RenewSandboxLease(
	ctx context.Context,
	principal contracts.Principal,
	leaseID string,
	idempotencyKey string,
	durationSeconds int64,
) (contracts.Lease, error) {
	if principal.TenantRef == "" || principal.SubjectRef == "" {
		return contracts.Lease{}, ports.ErrAuthorizationDenied
	}
	if err := validateIdempotencyKey(idempotencyKey); err != nil {
		return contracts.Lease{}, err
	}
	lease, err := service.store.GetLeaseByID(
		ctx, principal.TenantRef, principal.SubjectRef, leaseID,
	)
	if err != nil {
		return contracts.Lease{}, err
	}
	if lease.SubjectRef != principal.SubjectRef {
		return contracts.Lease{}, ports.ErrLeaseNotFound
	}
	policy, _, err := service.store.GetSandboxLifecyclePolicy(
		ctx, principal.TenantRef, principal.SubjectRef, lease.SandboxID,
	)
	if err != nil {
		return contracts.Lease{}, err
	}
	if durationSeconds < 1 || durationSeconds > 86400 || durationSeconds > policy.LeaseSeconds {
		return contracts.Lease{}, invalidField("durationSeconds", fmt.Sprintf("must be between 1 and %d under the pinned lifecycle policy", min(policy.LeaseSeconds, 86400)))
	}
	requestHash, err := hashCanonicalRequest(struct {
		DurationSeconds int64 `json:"durationSeconds"`
	}{DurationSeconds: durationSeconds})
	if err != nil {
		return contracts.Lease{}, err
	}
	now := service.now().UTC()
	return service.store.RenewLease(ctx, ports.LeaseInput{
		Lease: lease, TenantRef: principal.TenantRef, SandboxID: lease.SandboxID,
		SubjectRef: principal.SubjectRef,
		Generation: lease.Generation,
		ExpiresAt:  now.Add(time.Duration(durationSeconds) * time.Second), Now: now,
		IdempotencyKey: idempotencyKey, RequestHash: requestHash,
		IdempotencyEnds: service.idempotencyExpiration(now),
	})
}

// ReleaseSandboxLease ends bounded authority without deleting the Sandbox.
func (service *ControlPlaneService) ReleaseSandboxLease(
	ctx context.Context,
	principal contracts.Principal,
	leaseID string,
	idempotencyKey string,
) (contracts.Lease, error) {
	if principal.TenantRef == "" || principal.SubjectRef == "" {
		return contracts.Lease{}, ports.ErrAuthorizationDenied
	}
	if err := validateIdempotencyKey(idempotencyKey); err != nil {
		return contracts.Lease{}, err
	}
	lease, err := service.store.GetLeaseByID(
		ctx, principal.TenantRef, principal.SubjectRef, leaseID,
	)
	if err != nil {
		return contracts.Lease{}, err
	}
	if lease.SubjectRef != principal.SubjectRef {
		return contracts.Lease{}, ports.ErrLeaseNotFound
	}
	requestHash, err := hashCanonicalRequest(struct {
		LeaseID string `json:"leaseId"`
	}{LeaseID: leaseID})
	if err != nil {
		return contracts.Lease{}, err
	}
	now := service.now().UTC()
	return service.store.ReleaseLease(ctx, ports.LeaseInput{
		Lease: lease, TenantRef: principal.TenantRef, SandboxID: lease.SandboxID,
		SubjectRef: principal.SubjectRef,
		Generation: lease.Generation,
		Now:        now, IdempotencyKey: idempotencyKey, RequestHash: requestHash,
		IdempotencyEnds: service.idempotencyExpiration(now),
	})
}

// ReportGuestLiveness persists runner-reported guest health without renewing useful activity.
func (service *ControlPlaneService) ReportGuestLiveness(
	ctx context.Context,
	principal contracts.Principal,
	sandboxID string,
	generation int64,
	liveness string,
) (contracts.Instance, error) {
	if principal.TenantRef == "" || principal.SubjectRef == "" {
		return contracts.Instance{}, ports.ErrAuthorizationDenied
	}
	return service.store.PingGuest(ctx, ports.GenerationInput{
		TenantRef: principal.TenantRef, SandboxID: sandboxID,
		SubjectRef: principal.SubjectRef,
		Generation: generation, Now: service.now().UTC(),
	}, liveness)
}

// InspectSandbox returns current persisted guest and session evidence for one generation.
func (service *ControlPlaneService) InspectSandbox(
	ctx context.Context,
	principal contracts.Principal,
	sandboxID string,
	generation int64,
) (contracts.SandboxInspection, error) {
	if principal.TenantRef == "" || principal.SubjectRef == "" {
		return contracts.SandboxInspection{}, ports.ErrAuthorizationDenied
	}
	if generation < 1 {
		return contracts.SandboxInspection{}, invalidField("SecondBox-Generation", "must contain a positive integer")
	}
	return service.store.ReadSandboxInspection(ctx, ports.GenerationInput{
		TenantRef: principal.TenantRef, SandboxID: sandboxID,
		SubjectRef: principal.SubjectRef,
		Generation: generation, Now: service.now().UTC(),
	})
}

// PingSandbox returns persisted health evidence without changing activity or liveness.
func (service *ControlPlaneService) PingSandbox(
	ctx context.Context,
	principal contracts.Principal,
	sandboxID string,
	generation int64,
) (contracts.PingResult, error) {
	inspection, err := service.InspectSandbox(ctx, principal, sandboxID, generation)
	if err != nil {
		return contracts.PingResult{}, err
	}
	return contracts.PingResult{
		SandboxID: sandboxID, Generation: generation,
		Healthy: inspection.GuestHealthy, ObservedAt: inspection.ObservedAt,
	}, nil
}

// TouchSandbox records only explicit useful client activity.
func (service *ControlPlaneService) TouchSandbox(
	ctx context.Context,
	principal contracts.Principal,
	sandboxID string,
	generation int64,
	leaseID string,
	idempotencyKey string,
) (contracts.TouchResult, error) {
	if principal.TenantRef == "" || principal.SubjectRef == "" {
		return contracts.TouchResult{}, ports.ErrAuthorizationDenied
	}
	if generation < 1 {
		return contracts.TouchResult{}, invalidField("SecondBox-Generation", "must contain a positive integer")
	}
	if err := validateIdempotencyKey(idempotencyKey); err != nil {
		return contracts.TouchResult{}, err
	}
	requestHash, err := hashCanonicalRequest(struct {
		Generation int64  `json:"generation"`
		LeaseID    string `json:"leaseId"`
	}{Generation: generation, LeaseID: leaseID})
	if err != nil {
		return contracts.TouchResult{}, err
	}
	touchedAt, err := service.store.TouchActivity(ctx, ports.ActivityInput{
		GenerationInput: ports.GenerationInput{
			TenantRef: principal.TenantRef, SandboxID: sandboxID,
			SubjectRef: principal.SubjectRef,
			Generation: generation, Now: service.now().UTC(),
		},
		LeaseID:        leaseID,
		IdempotencyKey: idempotencyKey, RequestHash: requestHash,
	})
	if err != nil {
		return contracts.TouchResult{}, err
	}
	return contracts.TouchResult{
		SandboxID: sandboxID, Generation: generation, LastActivityAt: touchedAt,
	}, nil
}

// WaitSandbox blocks until the persisted Sandbox reaches one requested state.
func (service *ControlPlaneService) WaitSandbox(
	ctx context.Context,
	principal contracts.Principal,
	sandboxID string,
	request contracts.WaitSandboxRequest,
) (contracts.Sandbox, error) {
	if principal.TenantRef == "" || principal.SubjectRef == "" {
		return contracts.Sandbox{}, ports.ErrAuthorizationDenied
	}
	if request.DeadlineMilliseconds < 1 || request.DeadlineMilliseconds > 60000 {
		return contracts.Sandbox{}, invalidField("deadlineMilliseconds", "must be between 1 and 60000")
	}
	if len(request.States) < 1 || len(request.States) > 10 {
		return contracts.Sandbox{}, invalidField("states", "must contain between 1 and 10 values")
	}
	requested := make(map[string]struct{}, len(request.States))
	for _, state := range request.States {
		if !validSandboxState(state) {
			return contracts.Sandbox{}, invalidField("states", "must contain only Sandbox states")
		}
		if _, duplicate := requested[state]; duplicate {
			return contracts.Sandbox{}, invalidField("states", "must be unique")
		}
		requested[state] = struct{}{}
	}
	deadline := time.NewTimer(time.Duration(request.DeadlineMilliseconds) * time.Millisecond)
	defer deadline.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		sandbox, err := service.store.GetSandbox(
			ctx, principal.TenantRef, principal.SubjectRef, sandboxID,
		)
		if err != nil {
			return contracts.Sandbox{}, err
		}
		if _, reached := requested[sandbox.State]; reached {
			return sandbox, nil
		}
		select {
		case <-ctx.Done():
			return contracts.Sandbox{}, ctx.Err()
		case <-deadline.C:
			return contracts.Sandbox{}, ports.ErrWaitExpired
		case <-poll.C:
		}
	}
}

// OpenActivitySession admits generation-bound exec, file, PTY, or port work.
func (service *ControlPlaneService) OpenActivitySession(
	ctx context.Context,
	principal contracts.Principal,
	sandboxID string,
	generation int64,
	leaseID string,
	kind string,
) (contracts.ActivitySession, error) {
	if principal.TenantRef == "" || principal.SubjectRef == "" {
		return contracts.ActivitySession{}, ports.ErrAuthorizationDenied
	}
	now := service.now().UTC()
	return service.store.OpenActivitySession(ctx, ports.ActivityInput{
		GenerationInput: ports.GenerationInput{
			TenantRef: principal.TenantRef, SandboxID: sandboxID, Generation: generation, Now: now,
			SubjectRef: principal.SubjectRef,
		},
		Session: contracts.ActivitySession{ID: service.newID("act"), Kind: kind},
		LeaseID: leaseID,
	})
}

// CloseActivitySession releases idle suppression for completed useful work.
func (service *ControlPlaneService) CloseActivitySession(
	ctx context.Context,
	principal contracts.Principal,
	sandboxID string,
	generation int64,
	sessionID string,
) (contracts.ActivitySession, error) {
	if principal.TenantRef == "" || principal.SubjectRef == "" {
		return contracts.ActivitySession{}, ports.ErrAuthorizationDenied
	}
	return service.store.CloseActivitySession(ctx, ports.ActivityInput{
		GenerationInput: ports.GenerationInput{
			TenantRef: principal.TenantRef, SandboxID: sandboxID,
			SubjectRef: principal.SubjectRef,
			Generation: generation, Now: service.now().UTC(),
		},
		Session: contracts.ActivitySession{ID: sessionID},
	})
}

// Ready proves the database authority is reachable.
func (service *ControlPlaneService) Ready(ctx context.Context) error {
	return service.store.Ping(ctx)
}

// Metrics returns only fixed-cardinality state, outcome, timing, and transport signals.
func (service *ControlPlaneService) Metrics(ctx context.Context) (contracts.MetricsSnapshot, error) {
	snapshot, err := service.store.ReadMetricsSnapshot(ctx)
	if err != nil {
		return contracts.MetricsSnapshot{}, err
	}
	metrics := service.liveDataPlane.MetricsSnapshot()
	snapshot.LiveDataPlaneDroppedRouteNotFoundFrames = metrics.DroppedRouteNotFoundFrames
	return snapshot, nil
}

func (service *ControlPlaneService) adminIdempotency(
	principal contracts.Principal,
	operation string,
	targetID string,
	idempotencyKey string,
	request any,
	now time.Time,
) (ports.AdminIdempotencyInput, error) {
	if idempotencyKey == "" {
		return ports.AdminIdempotencyInput{}, invalidField("Idempotency-Key", "is required")
	}
	if err := validateIdempotencyKey(idempotencyKey); err != nil {
		return ports.AdminIdempotencyInput{}, err
	}
	requestHash, err := hashCanonicalRequest(request)
	if err != nil {
		return ports.AdminIdempotencyInput{}, err
	}
	return ports.AdminIdempotencyInput{
		TenantRef: principal.TenantRef, Operation: operation, TargetID: targetID,
		Key: idempotencyKey, RequestHash: requestHash,
		Now: now.UTC(), Ends: service.idempotencyExpiration(now),
	}, nil
}

func (service *ControlPlaneService) newAudit(
	ctx context.Context,
	principal contracts.Principal,
	action string,
	resourceKind string,
	resourceID string,
	projectID string,
	now time.Time,
) contracts.AuditEvent {
	tenantRef, subjectRef := principal.TenantRef, principal.SubjectRef
	if tenantRef == "" {
		tenantRef = projectID
	}
	if tenantRef == "" {
		tenantRef = "secondbox"
	}
	if subjectRef == "" {
		subjectRef = principal.ID
	}
	if subjectRef == "" {
		subjectRef = "secondbox"
	}
	return contracts.AuditEvent{
		ID: service.newID("aud"), TenantRef: tenantRef,
		SubjectRef: subjectRef, ActorKind: principal.Kind,
		ActorID: principal.ID, Action: action, ResourceKind: resourceKind,
		ResourceID: resourceID, Outcome: "accepted", RequestID: service.requestID(ctx),
		Details: map[string]string{}, CreatedAt: now,
	}
}

func invalidRequest(err error) error {
	return errors.Join(ports.ErrInvalidRequest, err)
}

// invalidField names the public request input that made a request invalid.
func invalidField(field, reason string) error {
	return &ports.InvalidFieldError{Field: field, Reason: reason}
}

// executionImageFieldError names the refused client-selected execution image.
func executionImageFieldError() error {
	return invalidField("image.reference", "must be a fully qualified tag or sha256 digest reference of at most 512 bytes")
}

func validateProfileRevisionSpec(spec contracts.ProfileRevisionSpec) error {
	if !profileNamePattern.MatchString(spec.Pool) {
		return invalidField("spec.pool", "must match ^[a-z][a-z0-9-]{0,79}$")
	}
	if spec.Architecture != "amd64" && spec.Architecture != "arm64" {
		return invalidField("spec.architecture", "must be amd64 or arm64")
	}
	if spec.Resources.VCPUCount < 1 || spec.Resources.MemoryBytes < 1 || spec.Resources.WorkspaceBytes < 1 ||
		spec.Resources.ConcurrentOperations < 1 {
		return invalidField("spec.resources", "must have positive vcpuCount, memoryBytes, workspaceBytes, and concurrentOperations")
	}
	for _, axis := range []struct {
		name  string
		value int64
	}{
		{"memoryBytes", spec.Resources.MemoryBytes}, {"workspaceBytes", spec.Resources.WorkspaceBytes},
	} {
		if axis.value%(1<<20) != 0 {
			return ports.ResourceAlignmentError("spec.resources." + axis.name)
		}
	}
	if spec.ResourceCeiling != nil {
		if spec.Startup.Mode == contracts.StartupModeSnapshotResume {
			return invalidField("spec.resourceCeiling", "must be omitted when spec.startup.mode is snapshot_resume")
		}
		if len(spec.ResourceCeiling) != 3 {
			return invalidField("spec.resourceCeiling", "must state exactly vcpuCount, memoryBytes, and workspaceBytes")
		}
		for _, axis := range []struct {
			name    string
			minimum int64
		}{
			{"vcpuCount", spec.Resources.VCPUCount}, {"memoryBytes", spec.Resources.MemoryBytes}, {"workspaceBytes", spec.Resources.WorkspaceBytes},
		} {
			bound, present := spec.ResourceCeiling[axis.name]
			if bound != nil && axis.name != "vcpuCount" && *bound%(1<<20) != 0 {
				return ports.ResourceAlignmentError("spec.resourceCeiling." + axis.name)
			}
			if !present || (bound != nil && *bound < axis.minimum) {
				return invalidField("spec.resourceCeiling."+axis.name, "must be explicit null or at least spec.resources."+axis.name)
			}
		}
	}
	if spec.Startup.Mode != contracts.StartupModeColdBoot &&
		spec.Startup.Mode != contracts.StartupModeSnapshotResume {
		return invalidField("spec.startup.mode", "must be cold_boot or snapshot_resume")
	}
	if spec.Lifecycle.InitialState != contracts.SandboxDesiredStateStopped &&
		spec.Lifecycle.InitialState != contracts.SandboxDesiredStateRunning {
		return invalidField("spec.lifecycle.initialState", "must be stopped or running")
	}
	if spec.Lifecycle.DrainGraceSeconds < 1 || !spec.Lifecycle.IdleSeconds.Valid(1) ||
		!spec.Lifecycle.MaximumDurationSeconds.Valid(1) || spec.Lifecycle.LeaseSeconds < 1 {
		return invalidField("spec.lifecycle", "must have positive drainGraceSeconds and leaseSeconds and positive or null idleSeconds and maximumDurationSeconds")
	}
	if err := (contracts.SandboxLifecycleLimits{IdleSeconds: spec.Lifecycle.IdleSeconds, MaximumDurationSeconds: spec.Lifecycle.MaximumDurationSeconds}).Validate(); err != nil {
		return errors.Join(invalidField("spec.lifecycle", "must have idleSeconds and maximumDurationSeconds representable as durations"), err)
	}
	if spec.LifecycleCeiling != nil {
		if err := spec.LifecycleCeiling.Validate(); err != nil {
			return errors.Join(invalidField("spec.lifecycleCeiling", "must have null or positive representable idleSeconds and maximumDurationSeconds"), err)
		}
		if !spec.Lifecycle.IdleSeconds.Within(spec.LifecycleCeiling.IdleSeconds) || !spec.Lifecycle.MaximumDurationSeconds.Within(spec.LifecycleCeiling.MaximumDurationSeconds) {
			return invalidField("spec.lifecycle", "must have idleSeconds and maximumDurationSeconds within spec.lifecycleCeiling")
		}
	}
	if !spec.Retention.SnapshotRetentionSeconds.Valid(1) || int64(spec.Retention.SnapshotRetentionSeconds) > int64((1<<63-1)/time.Second) || !spec.Retention.SnapshotLimit.Valid(0) {
		return invalidField("spec.retention", "must have a nonnegative or null snapshotLimit and a positive representable or null snapshotRetentionSeconds")
	}
	if !spec.Execution.MaximumDeadlineMilliseconds.Valid(1) || int64(spec.Execution.MaximumDeadlineMilliseconds) > int64((1<<63-1)/time.Millisecond) || spec.Execution.MaximumBufferedOutputBytes < 1 ||
		spec.Execution.MaximumBufferedOutputBytes > runnercontrol.MaximumBufferedExecBytes ||
		spec.Execution.StreamWindowBytes < 4096 || spec.Execution.MaximumTransferBytes < 1 ||
		spec.Execution.TerminalDetachSeconds < 0 {
		return invalidField("spec.execution", "must have positive representable limits, streamWindowBytes of at least 4096, and nonnegative terminalDetachSeconds")
	}
	if spec.Execution.DataPlaneTransport != contracts.DataPlaneTransportProxied &&
		spec.Execution.DataPlaneTransport != contracts.DataPlaneTransportDirect {
		return invalidField("spec.execution.dataPlaneTransport", "must be proxied or direct")
	}
	if spec.Network.Mode != "deny_all" && spec.Network.Mode != "allow_list" {
		return invalidField("spec.network.mode", "must be deny_all or allow_list")
	}
	if spec.Network.RequiresTenantEgressContext == nil {
		return invalidField("spec.network.requiresTenantEgressContext", "is required")
	}
	if policy := spec.AttributedExecution; policy != nil {
		if policy.MaximumConnections < 1 || policy.MaximumConnections > 4096 {
			return invalidField("spec.attributedExecution.maximumConnections", "must be between 1 and 4096")
		}
	}
	// With the default connection count validated above, a refused grant is
	// always attributable to the ceiling.
	if _, err := spec.AttributedConnectionGrant(); err != nil {
		if spec.AttributedExecution == nil {
			return errors.Join(invalidField("spec.attributedExecutionCeiling", "requires spec.attributedExecution"), err)
		}
		return errors.Join(invalidField("spec.attributedExecutionCeiling.maximumConnections", "must be between spec.attributedExecution.maximumConnections and 4096"), err)
	}
	if policy := spec.AttributedExecution; policy != nil {
		gateway, err := networkpolicycontract.NormalizeLogicalGatewayName(policy.Gateway)
		if err != nil || gateway != policy.Gateway {
			return invalidField("spec.attributedExecution.gateway", "must be a canonical logical gateway name")
		}
		if !*spec.Network.RequiresTenantEgressContext {
			return invalidField("spec.network.requiresTenantEgressContext", "must be true when spec.attributedExecution is set")
		}
	}
	if spec.Network.Mode == "deny_all" && len(spec.Network.Destinations) != 0 {
		return invalidField("spec.network.destinations", "must be empty when spec.network.mode is deny_all")
	}
	if len(spec.Network.Destinations) > 128 {
		return invalidField("spec.network.destinations", "must not exceed 128 entries")
	}
	if len(spec.Ports) > 32 {
		return invalidField("spec.ports", "must not exceed 32 entries")
	}
	if len(spec.Ports) > 0 && spec.Execution.StreamWindowBytes < contracts.PortTunnelMaximumMessageBytes {
		return invalidField("spec.execution.streamWindowBytes", fmt.Sprintf("must be at least %d when spec.ports is not empty", contracts.PortTunnelMaximumMessageBytes))
	}
	for _, port := range spec.Ports {
		if port.Name == "" || port.Port < 1 || port.Port > 65535 ||
			(port.Protocol != "tcp" && port.Protocol != "http") ||
			!port.MaximumSessions.Valid(1) || port.MaximumSessionSeconds < 1 {
			return invalidField("spec.ports", "must each have a name, a port from 1 to 65535, protocol tcp or http, positive or null maximumSessions, and positive maximumSessionSeconds")
		}
	}
	return nil
}

func validateSandboxMetadata(metadata map[string]string) error {
	if metadata == nil {
		return invalidField("metadata", "is required")
	}
	if len(metadata) > 32 {
		return invalidField("metadata", "must not exceed 32 entries")
	}
	for key, value := range metadata {
		if strings.TrimSpace(key) == "" || len(key) > 128 || len(value) > 1024 {
			return invalidField("metadata", "must have non-blank keys of at most 128 bytes and values of at most 1024 bytes")
		}
	}
	return validateReservedSandboxName(metadata)
}

// validateReservedSandboxName bounds the reserved name so that it identifies one
// Sandbox unambiguously. Uniqueness is the database's to enforce; this rejects
// the names that could never resolve in the first place.
func validateReservedSandboxName(metadata map[string]string) error {
	name, present := metadata[contracts.SandboxNameMetadataKey]
	if !present {
		return nil
	}
	if name != strings.TrimSpace(name) || name == "" {
		return invalidField("metadata", contracts.SandboxNameMetadataKey+" must not be blank or surrounded by whitespace")
	}
	if strings.HasPrefix(name, contracts.SandboxIDPrefix) {
		return invalidField("metadata", fmt.Sprintf("%s must not begin with %q, which identifies a Sandbox", contracts.SandboxNameMetadataKey, contracts.SandboxIDPrefix))
	}
	return nil
}

func validateIdempotencyKey(key string) error {
	if len(key) < 8 || len(key) > 200 || !idempotencyKeyPattern.MatchString(key) {
		return invalidField("Idempotency-Key", "must contain 8 to 200 characters from A-Z a-z 0-9 . _ ~ : + / = -")
	}
	return nil
}

func hashCanonicalRequest(request any) (string, error) {
	canonical, err := json.Marshal(request)
	if err != nil {
		return "", fmt.Errorf("SecondBox request canonicalization failed: %w", err)
	}
	hash := sha256.Sum256(canonical)
	return hex.EncodeToString(hash[:]), nil
}

func validSandboxState(state string) bool {
	switch state {
	case contracts.SandboxStateCreating,
		contracts.SandboxStateStopped,
		contracts.SandboxStateStarting,
		contracts.SandboxStateReady,
		contracts.SandboxStateDraining,
		contracts.SandboxStateStopping,
		contracts.SandboxStateFailed,
		contracts.SandboxStateDeleting,
		contracts.SandboxStateDeleted:
		return true
	default:
		return false
	}
}

func boundedLimit(limit int) int {
	if limit < 1 {
		return 100
	}
	if limit > 200 {
		return 200
	}
	return limit
}

func sortedUnique(values []string) []string {
	unique := make(map[string]bool, len(values))
	for _, value := range values {
		unique[value] = true
	}
	result := make([]string, 0, len(unique))
	for value := range unique {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func cloneMetadata(metadata map[string]string) map[string]string {
	cloned := make(map[string]string, len(metadata))
	for key, value := range metadata {
		cloned[key] = value
	}
	return cloned
}
