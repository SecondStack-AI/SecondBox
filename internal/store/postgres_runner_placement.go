package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/SecondStack-AI/SecondBox/internal/ports"
	"github.com/SecondStack-AI/SecondBox/internal/store/rowlock"
	"github.com/SecondStack-AI/SecondBox/pkg/contracts"
	"github.com/jackc/pgx/v5"
)

type runnerPlacementOptions struct {
	exactRunnerID            string
	excludedRunnerID         string
	excludedRunnerIDs        []string
	requireWorkspaceTransfer bool
	residentWorkspace        bool
	unavailable              error
	errorPrefix              string
	requiredEgressContext    *string
}

type runnerPlacementCandidate struct {
	id                      string
	poolName                string
	state                   string
	drainPhase              string
	activeConnectionID      string
	backendKind             string
	architectures           []string
	capabilities            []string
	protocolVersions        []string
	materializations        []placementMaterialization
	supportedEgressContexts []string
	allocatable             runnerCapacity
	reportedReserved        runnerCapacity
	storagePressureStatus   string
}

// placementMaterialization mirrors the scheduler's materialization snapshot
// shape recorded in artifact_cache_json.
type placementMaterialization struct {
	BackendKind     string `json:"backendKind"`
	Architecture    string `json:"architecture"`
	RuntimeDigest   string `json:"runtimeDigest"`
	ToolchainDigest string `json:"toolchainDigest"`
	Digest          string `json:"digest"`
}

// selectRunnerForPlacement ranks an unlocked snapshot, then locks and
// revalidates one candidate at a time. Every durable home writer uses the
// selected Runner row as its admission serialization point.
func selectRunnerForPlacement(
	ctx context.Context,
	tx pgx.Tx,
	spec contracts.ProfileRevisionSpec,
	options runnerPlacementOptions,
) (string, error) {
	rows, err := tx.Query(ctx, `
		SELECT id,pool_name,state,drain_phase,active_connection_id,backend_kind,
		       architectures_json,capabilities_json,protocol_versions_json,
		       capacity_json,reserved_capacity_json,artifact_cache_json,
		       supported_egress_contexts_json,
		       COALESCE(storage_pressure_json->>'status','')
		FROM secondbox.runners
		WHERE pool_name=$1
		  AND ($2='' OR id=$2)
		  AND ($3='' OR id<>$3)
		  AND NOT(id=ANY(COALESCE($4::text[],'{}'::text[])))
		ORDER BY id`,
		spec.Pool, options.exactRunnerID, options.excludedRunnerID, options.excludedRunnerIDs,
	)
	if err != nil {
		return "", fmt.Errorf("%s candidates failed: %w", options.errorPrefix, err)
	}
	candidates := make([]runnerPlacementCandidate, 0)
	contextCompatibleSnapshot := false
	contextMismatchSnapshot := false
	for rows.Next() {
		candidate, scanErr := scanRunnerPlacementCandidate(
			rows, options.errorPrefix, options.requireWorkspaceTransfer,
		)
		if scanErr != nil {
			rows.Close()
			return "", fmt.Errorf("%s candidate scan failed: %w", options.errorPrefix, scanErr)
		}
		compatible := runnerPlacementCompatible(candidate, spec, options, candidate.reportedReserved)
		if compatible {
			contextCompatibleSnapshot = true
		}
		withoutContext := options
		withoutContext.requiredEgressContext = nil
		contextMismatch := options.requiredEgressContext != nil &&
			runnerPlacementCompatible(candidate, spec, withoutContext, candidate.reportedReserved)
		contextMismatchSnapshot = contextMismatchSnapshot || contextMismatch
		if options.exactRunnerID != "" || compatible {
			candidates = append(candidates, candidate)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", fmt.Errorf("%s candidate iteration failed: %w", options.errorPrefix, err)
	}
	rows.Close()

	if options.exactRunnerID != "" {
		if len(candidates) == 0 {
			return "", options.unavailable
		}
		selected, locked, contextMismatch, err := lockRunnerPlacementCandidate(
			ctx, tx, candidates[0], spec, options, false,
		)
		if err != nil {
			return "", err
		}
		if locked && selected != "" {
			return selected, nil
		}
		if locked && contextMismatch {
			return "", ports.ErrEgressContextUnavailable
		}
		return "", options.unavailable
	}

	lockedCandidates := 0
	lockedContextMismatch := false
	for _, snapshot := range candidates {
		selected, locked, contextMismatch, err := lockRunnerPlacementCandidate(
			ctx, tx, snapshot, spec, options, true,
		)
		if err != nil {
			return "", err
		}
		if !locked {
			continue
		}
		lockedCandidates++
		lockedContextMismatch = lockedContextMismatch || contextMismatch
		if selected != "" {
			return selected, nil
		}
	}
	if lockedCandidates == 0 && len(candidates) > 0 {
		// A compatible fleet must not become unavailable merely because every
		// candidate was momentarily locked. Wait for the first ranked candidate
		// and revalidate so the worst case preserves the old bounded contention.
		selected, locked, contextMismatch, err := lockRunnerPlacementCandidate(
			ctx, tx, candidates[0], spec, options, false,
		)
		if err != nil {
			return "", err
		}
		if locked && selected != "" {
			return selected, nil
		}
		lockedContextMismatch = lockedContextMismatch || contextMismatch
	}
	if !contextCompatibleSnapshot && (contextMismatchSnapshot || lockedContextMismatch) {
		return "", ports.ErrEgressContextUnavailable
	}
	return "", options.unavailable
}

func lockRunnerPlacementCandidate(
	ctx context.Context,
	tx pgx.Tx,
	snapshot runnerPlacementCandidate,
	spec contracts.ProfileRevisionSpec,
	options runnerPlacementOptions,
	skipLocked bool,
) (string, bool, bool, error) {
	lockClause := "FOR UPDATE"
	if skipLocked {
		lockClause += " SKIP LOCKED"
	}
	candidate, err := scanRunnerPlacementCandidate(tx.QueryRow(ctx, `
			SELECT id,pool_name,state,drain_phase,active_connection_id,backend_kind,
			       architectures_json,capabilities_json,protocol_versions_json,
			       capacity_json,reserved_capacity_json,artifact_cache_json,
			       supported_egress_contexts_json,
			       COALESCE(storage_pressure_json->>'status','')
			FROM secondbox.runners
			WHERE id=$1
			`+lockClause, snapshot.id),
		options.errorPrefix,
		options.requireWorkspaceTransfer,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, fmt.Errorf("%s candidate lock failed: %w", options.errorPrefix, err)
	}
	var durableReserved runnerCapacity
	if !options.residentWorkspace && !contains(candidate.capabilities, contracts.RunnerCapabilityPhysicalStorageAdmission) {
		durableReserved, err = durableHomeReservation(ctx, tx, candidate.id)
		if err != nil {
			return "", true, false, fmt.Errorf("%s durable reservation failed: %w", options.errorPrefix, err)
		}
	}
	effectiveReserved := maxRunnerPlacementCapacity(
		candidate.reportedReserved,
		durableReserved,
	)
	assignedCompute, pendingCompute, err := runnerHomeComputeReservations(ctx, tx, candidate.id, "")
	if err != nil {
		return "", true, false, fmt.Errorf("%s compute reservation failed: %w", options.errorPrefix, err)
	}
	// Assigned compute overlaps the Runner report; pending running intents do
	// not. The same Runner row lock serializes home binding and assignment.
	effectiveReserved = maxRunnerPlacementCapacity(effectiveReserved, assignedCompute)
	effectiveReserved.VCPUCount += pendingCompute.VCPUCount
	effectiveReserved.MemoryBytes += pendingCompute.MemoryBytes
	effectiveReserved.Instances += pendingCompute.Instances
	effectiveReserved.Operations += pendingCompute.Operations
	if runnerPlacementCompatible(candidate, spec, options, effectiveReserved) {
		return candidate.id, true, false, nil
	}
	withoutContext := options
	withoutContext.requiredEgressContext = nil
	contextMismatch := options.requiredEgressContext != nil &&
		runnerPlacementCompatible(candidate, spec, withoutContext, effectiveReserved)
	return "", true, contextMismatch, nil
}

func scanRunnerPlacementCandidate(
	scanner interface{ Scan(dest ...any) error },
	errorPrefix string,
	decodeProtocolVersions bool,
) (runnerPlacementCandidate, error) {
	var candidate runnerPlacementCandidate
	var architecturesJSON, capabilitiesJSON, versionsJSON, capacityJSON, reservedJSON, cacheJSON, egressContextsJSON []byte
	if err := scanner.Scan(
		&candidate.id, &candidate.poolName, &candidate.state,
		&candidate.drainPhase, &candidate.activeConnectionID, &candidate.backendKind,
		&architecturesJSON, &capabilitiesJSON, &versionsJSON,
		&capacityJSON, &reservedJSON, &cacheJSON, &egressContextsJSON,
		&candidate.storagePressureStatus,
	); err != nil {
		return runnerPlacementCandidate{}, err
	}
	materializations, err := decodeArtifactCacheEvidence(cacheJSON)
	if err != nil {
		return runnerPlacementCandidate{}, fmt.Errorf("%s %w", errorPrefix, err)
	}
	candidate.materializations = materializations
	for _, item := range []struct {
		name  string
		value []byte
		dest  any
	}{
		{name: "architectures", value: architecturesJSON, dest: &candidate.architectures},
		{name: "capabilities", value: capabilitiesJSON, dest: &candidate.capabilities},
		{name: "capacity", value: capacityJSON, dest: &candidate.allocatable},
		{name: "reservation", value: reservedJSON, dest: &candidate.reportedReserved},
		{name: "egress contexts", value: egressContextsJSON, dest: &candidate.supportedEgressContexts},
	} {
		if err := json.Unmarshal(item.value, item.dest); err != nil {
			return runnerPlacementCandidate{}, fmt.Errorf("%s %s decoding failed: %w", errorPrefix, item.name, err)
		}
	}
	if decodeProtocolVersions {
		if err := json.Unmarshal(versionsJSON, &candidate.protocolVersions); err != nil {
			return runnerPlacementCandidate{}, fmt.Errorf(
				"%s protocol versions decoding failed: %w",
				errorPrefix,
				err,
			)
		}
	}
	return candidate, nil
}

func runnerPlacementCompatible(
	candidate runnerPlacementCandidate,
	spec contracts.ProfileRevisionSpec,
	options runnerPlacementOptions,
	reserved runnerCapacity,
) bool {
	if candidate.poolName != spec.Pool || candidate.state != "ready" ||
		candidate.drainPhase != "active" || candidate.activeConnectionID == "" ||
		!contains(candidate.architectures, spec.Architecture) ||
		!contains(candidate.capabilities, "compute") ||
		!contains(candidate.capabilities, "local-workspace") {
		return false
	}
	// The Runner refuses every new Workspace while its storage pressure denies
	// admission or cannot be measured.
	if contracts.StoragePressureRefusesAdmission(candidate.storagePressureStatus) {
		return false
	}
	if options.requireWorkspaceTransfer &&
		(!contains(candidate.capabilities, "storage") ||
			!contains(candidate.capabilities, "workspace-relocation") ||
			!supportsProtocolGeneration(candidate.protocolVersions, 2)) {
		return false
	}
	if options.requiredEgressContext != nil &&
		!contains(candidate.supportedEgressContexts, *options.requiredEgressContext) {
		return false
	}
	// A Sandbox never leaves its home Runner, so the startup mode and attributed
	// execution a Profile pins have to be satisfiable by the Runner chosen here,
	// at creation, and by every later Instance assignment onto that same Runner.
	if spec.Startup.Mode == contracts.StartupModeSnapshotResume &&
		!contains(candidate.capabilities, contracts.RunnerCapabilitySnapshotResume) {
		return false
	}
	if spec.AttributedExecution != nil &&
		!contains(candidate.capabilities, contracts.RunnerCapabilityPerExecAttribution) {
		return false
	}
	// A Sandbox is homed permanently, so the home must already hold a verified
	// execution bundle for the Profile architecture on its sealed backend. The
	// bundle itself is whatever release the Runner runs, now and after upgrades.
	if !placementHasMaterialization(candidate, spec) {
		return false
	}
	physicalStorage := contains(candidate.capabilities, contracts.RunnerCapabilityPhysicalStorageAdmission)
	individualDiskLimit := candidate.allocatable.DiskBytes
	if physicalStorage && candidate.backendKind == "firecracker" && candidate.allocatable.Instances > 0 {
		// Firecracker advertises one Workspace ceiling per concurrent Instance.
		individualDiskLimit /= candidate.allocatable.Instances
	}
	diskFits := (physicalStorage && individualDiskLimit >= spec.Resources.WorkspaceBytes) ||
		(!physicalStorage && candidate.allocatable.DiskBytes-reserved.DiskBytes >= spec.Resources.WorkspaceBytes)
	return candidate.allocatable.VCPUCount-reserved.VCPUCount >= spec.Resources.VCPUCount &&
		candidate.allocatable.MemoryBytes-reserved.MemoryBytes >= spec.Resources.MemoryBytes &&
		diskFits &&
		candidate.allocatable.Instances-reserved.Instances >= 1 &&
		candidate.allocatable.Operations-reserved.Operations >= spec.Resources.ConcurrentOperations
}

// decodeArtifactCacheEvidence reads a runner's artifact cache. The legacy
// bare digest-array shape means "no proven materializations" and keeps the
// candidate incompatible until it re-registers; the current shape is an
// object carrying at least one recognized evidence field with its exact
// type. Anything else — null, an empty object, unknown-only fields, or a
// wrong field type — is corrupted evidence and surfaces as an error rather
// than reading as ordinary unavailability.
func decodeArtifactCacheEvidence(cacheJSON []byte) ([]placementMaterialization, error) {
	trimmed := bytes.TrimSpace(cacheJSON)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("artifact cache evidence is empty")
	}
	if trimmed[0] == '[' {
		var legacyDigests []string
		if err := json.Unmarshal(trimmed, &legacyDigests); err != nil {
			return nil, fmt.Errorf("artifact cache evidence is malformed: %w", err)
		}
		return nil, nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &raw); err != nil || raw == nil {
		return nil, fmt.Errorf("artifact cache evidence is malformed: %w", err)
	}
	recognized := false
	var materializations []placementMaterialization
	if digests, exists := raw["artifactDigests"]; exists {
		var decoded []string
		if err := json.Unmarshal(digests, &decoded); err != nil || decoded == nil {
			return nil, fmt.Errorf("artifact cache digest evidence must be an array: %w", err)
		}
		recognized = true
	}
	if entries, exists := raw["materializations"]; exists {
		if err := json.Unmarshal(entries, &materializations); err != nil || materializations == nil {
			return nil, fmt.Errorf("artifact cache materialization evidence must be an array: %w", err)
		}
		for _, entry := range materializations {
			if entry.BackendKind == "" || entry.Architecture == "" ||
				entry.RuntimeDigest == "" || entry.ToolchainDigest == "" || entry.Digest == "" {
				return nil, fmt.Errorf("artifact cache materialization entry is incomplete")
			}
		}
		recognized = true
	}
	if !recognized {
		return nil, fmt.Errorf("artifact cache evidence carries no recognized fields")
	}
	return materializations, nil
}

func placementHasMaterialization(candidate runnerPlacementCandidate, spec contracts.ProfileRevisionSpec) bool {
	if candidate.backendKind == "" {
		return false
	}
	for _, materialization := range candidate.materializations {
		if materialization.BackendKind == candidate.backendKind &&
			materialization.Architecture == spec.Architecture &&
			materialization.Digest != "" {
			return true
		}
	}
	return false
}

func supportsProtocolGeneration(versions []string, minimum uint64) bool {
	for _, version := range versions {
		parsed, err := strconv.ParseUint(version, 10, 32)
		if err == nil && parsed >= minimum {
			return true
		}
	}
	return false
}

func durableHomeReservation(ctx context.Context, tx pgx.Tx, runnerID string) (runnerCapacity, error) {
	var reserved runnerCapacity
	if err := tx.QueryRow(ctx, `
		WITH reservations AS (
		  SELECT workspace.logical_capacity_bytes
		  FROM secondbox.workspaces AS workspace
		  JOIN secondbox.sandboxes AS sandbox ON sandbox.id=workspace.sandbox_id
		  WHERE workspace.home_runner_id=$1 AND sandbox.state<>'deleted'
		  UNION ALL
		  SELECT relocation.logical_capacity_bytes
		  FROM secondbox.workspace_relocations AS relocation
		  WHERE relocation.target_runner_id=$1
		    AND relocation.state IN ('queued','source_sealed','aborting')
		  UNION ALL
		  SELECT archive.logical_capacity_bytes
		  FROM secondbox.workspace_archives AS archive
		  WHERE archive.target_runner_id=$1
		    AND archive.state IN ('restore_queued','restore_queued_sent')
		)
		SELECT COALESCE(sum(logical_capacity_bytes),0)
		FROM reservations`, runnerID,
	).Scan(&reserved.DiskBytes); err != nil {
		return runnerCapacity{}, err
	}
	return reserved, nil
}

func runnerHomeComputeReservations(ctx context.Context, tx pgx.Tx, runnerID, beforeOperationID string) (runnerCapacity, runnerCapacity, error) {
	var assigned, pending runnerCapacity
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(s.vcpu_count),0),COALESCE(sum(s.memory_bytes),0),count(*),
 COALESCE(sum((p.spec_json->'resources'->>'concurrentOperations')::bigint),0)
 FROM secondbox.assignments a JOIN secondbox.sandboxes s ON s.id=a.sandbox_id
 JOIN secondbox.profile_revisions p ON p.id=a.profile_revision_id
 WHERE a.runner_id=$1 AND a.state NOT IN ('fenced','released','failed_terminal')`, runnerID).Scan(&assigned.VCPUCount, &assigned.MemoryBytes, &assigned.Instances, &assigned.Operations); err != nil {
		return assigned, pending, err
	}
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(s.vcpu_count),0),COALESCE(sum(s.memory_bytes),0),count(*),
 COALESCE(sum((p.spec_json->'resources'->>'concurrentOperations')::bigint),0)
 FROM secondbox.sandboxes s JOIN secondbox.workspaces w ON w.id=s.workspace_id
 JOIN secondbox.profile_revisions p ON p.id=s.profile_revision_id
 LEFT JOIN secondbox.operations pending_operation ON pending_operation.id=w.mutation_operation_id
 LEFT JOIN secondbox.operations requested_operation ON requested_operation.id=$2
 WHERE s.desired_state='running' AND s.current_instance_id=''
 AND s.state IN ('creating','stopped','starting','failed') AND COALESCE(s.lifecycle_failure_class,'')=''
 AND pending_operation.admission_sequence IS NULL
 AND w.mutation_kind IN ('create','clone','start','archive_restore') AND w.mutation_state='queued'
 AND ($2='' OR w.mutation_kind<>'start' OR
  (pending_operation.created_at,pending_operation.id)<(requested_operation.created_at,requested_operation.id))
 AND (w.home_runner_id=$1 OR EXISTS(SELECT 1 FROM secondbox.workspace_archives archive
  WHERE archive.workspace_id=w.id AND archive.target_runner_id=$1 AND archive.state IN ('restore_queued','restore_queued_sent')))`, runnerID, beforeOperationID).Scan(&pending.VCPUCount, &pending.MemoryBytes, &pending.Instances, &pending.Operations); err != nil {
		return assigned, pending, err
	}
	vcpu, memory, instances, operations, err := rowlock.RunnerWorkspaceCapacityGrants(ctx, tx, runnerID, beforeOperationID)
	pending.VCPUCount += vcpu
	pending.MemoryBytes += memory
	pending.Instances += instances
	pending.Operations += operations
	return assigned, pending, err
}

func maxRunnerPlacementCapacity(left, right runnerCapacity) runnerCapacity {
	return runnerCapacity{
		VCPUCount:   max(left.VCPUCount, right.VCPUCount),
		MemoryBytes: max(left.MemoryBytes, right.MemoryBytes),
		DiskBytes:   max(left.DiskBytes, right.DiskBytes),
		Instances:   max(left.Instances, right.Instances),
		Operations:  max(left.Operations, right.Operations),
	}
}
