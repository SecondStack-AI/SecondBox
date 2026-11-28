package integration_test

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	runnerv1 "github.com/SecondStack-AI/SecondBox/gen/runner/v1"
	"github.com/SecondStack-AI/SecondBox/internal/lifecycle"
	"github.com/SecondStack-AI/SecondBox/internal/ports"
	"github.com/SecondStack-AI/SecondBox/internal/subjectcleanup"
	"github.com/SecondStack-AI/SecondBox/pkg/contracts"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestStartCapacityWaitExpiryReleasesTheWorkspaceWithoutPlacing covers a start
// that its caller bounded and its home Runner never placed. While deferred it
// holds the Workspace mutation slot until cancellation or expiry. When the
// caller leaves it pending, expiry must fail the
// Operation with a typed retryable problem, release the slot, and leave the
// Sandbox wanted stopped, so that the Runner returning later boots nothing.
func TestStartCapacityWaitExpiryReleasesTheWorkspaceWithoutPlacing(t *testing.T) {
	fixture := newTeardownFixture(t)
	sandboxID, stopped := createStoppedFixtureSandbox(t, fixture, "capacity-wait")
	const capacityWait = 1500
	request := contracts.StartSandboxRequest{Image: testExecutionImage(), CapacityWaitMilliseconds: capacityWait}
	key := "capacity-wait-start-" + sandboxID
	admittedAt := time.Now().UTC()
	operation, replayed, err := fixture.controlPlane.StartSandboxOperation(
		t.Context(), fixture.principal, sandboxID, key, stopped.Revision, request,
	)
	if err != nil || replayed {
		t.Fatalf("bounded start replayed=%t error=%v", replayed, err)
	}
	// Each replay must preserve the first accepted operation and deadline.
	if _, replayed, err := fixture.controlPlane.StartSandboxOperation(
		t.Context(), fixture.principal, sandboxID, key, stopped.Revision, request,
	); err != nil || !replayed {
		t.Fatalf("identical bounded start replayed=%t error=%v", replayed, err)
	}
	changed := request
	changed.CapacityWaitMilliseconds = capacityWait + 1
	if repeated, replayed, err := fixture.controlPlane.StartSandboxOperation(
		t.Context(), fixture.principal, sandboxID, key, stopped.Revision, changed,
	); err != nil || !replayed || repeated.ID != operation.ID || repeated.CapacityWaitDeadline == nil || operation.CapacityWaitDeadline == nil || !repeated.CapacityWaitDeadline.Equal(operation.CapacityWaitDeadline.Truncate(time.Microsecond)) {
		t.Fatalf("start with refreshed wait replayed=%t operation=%+v err=%v", replayed, repeated, err)
	}

	setFixtureRunnerState(t, fixture, "offline")
	fixture.runLifecycle(t, sandboxID, lifecycle.ActionStartInstance)
	dueAt, scheduled := fixture.sandboxDueAt(t, sandboxID)
	if !scheduled {
		t.Fatal("deferred bounded start left the Sandbox unscheduled")
	}
	deadline := admittedAt.Add(capacityWait * time.Millisecond)
	if dueAt.After(deadline.Add(time.Second)) {
		t.Fatalf("deferred bounded start is due at %s, after its capacity wait ends near %s", dueAt, deadline)
	}
	deferred, err := fixture.controlPlane.GetSandbox(t.Context(), fixture.principal, sandboxID)
	if err != nil {
		t.Fatal(err)
	}
	// The deferred start's accepted running intent reserves compute quota.
	deferredUsage, err := fixture.controlPlane.GetSubjectCapacity(t.Context(), fixture.principal)
	if err != nil {
		t.Fatal(err)
	}
	for passes := 0; ; passes++ {
		if passes == deferralPasses {
			t.Fatalf("bounded start was still pending after %d reconciliation passes", passes)
		}
		fixture.runLifecycle(t, sandboxID, lifecycle.ActionStartInstance)
		current, err := fixture.controlPlane.GetOperation(t.Context(), fixture.principal, operation.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.State != contracts.OperationStatePending {
			operation = current
			break
		}
	}
	if operation.State != contracts.OperationStateFailed || operation.Error == nil ||
		operation.Error.Code != "capacity_wait_expired" || !operation.Error.Retryable {
		t.Fatalf("expired bounded start Operation = %#v error=%#v", operation, operation.Error)
	}
	if operation.CompletedAt == nil || operation.CompletedAt.Before(deadline) {
		t.Fatalf("bounded start failed at %v, before its capacity wait ended at %s", operation.CompletedAt, deadline)
	}
	expired, err := fixture.controlPlane.GetSandbox(t.Context(), fixture.principal, sandboxID)
	if err != nil {
		t.Fatal(err)
	}
	if expired.State != contracts.SandboxStateStopped ||
		expired.DesiredState != contracts.SandboxDesiredStateStopped ||
		expired.Revision <= deferred.Revision {
		t.Fatalf("expired start left Sandbox %s/%s at revision %d (deferred at %d)",
			expired.State, expired.DesiredState, expired.Revision, deferred.Revision)
	}
	var mutationState string
	if err := fixture.pool.QueryRow(t.Context(), `
		SELECT workspace.mutation_state FROM secondbox.sandboxes AS sandbox
		JOIN secondbox.workspaces AS workspace ON workspace.id=sandbox.workspace_id
		WHERE sandbox.id=$1`, sandboxID,
	).Scan(&mutationState); err != nil {
		t.Fatal(err)
	}
	if mutationState != "" {
		t.Fatalf("expired start kept the Workspace mutation %q", mutationState)
	}
	if _, scheduled := fixture.sandboxDueAt(t, sandboxID); scheduled {
		t.Fatal("expired start left the Sandbox scheduled for reconciliation")
	}
	expiredUsage, err := fixture.controlPlane.GetSubjectCapacity(t.Context(), fixture.principal)
	if err != nil {
		t.Fatal(err)
	}
	if expiredUsage.Usage.ActiveInstances != deferredUsage.Usage.ActiveInstances-1 ||
		expiredUsage.Usage.VCPUCount != deferredUsage.Usage.VCPUCount-expired.Resources.VCPUCount {
		t.Fatalf("expiry left compute usage at %#v, want one Instance below the deferred %#v",
			expiredUsage.Usage, deferredUsage.Usage)
	}

	// The Runner coming back must not boot the abandoned start.
	setFixtureRunnerState(t, fixture, "ready")
	if _, scheduled := fixture.sandboxDueAt(t, sandboxID); scheduled {
		t.Fatal("returned Runner rescheduled the expired start")
	}
	if count := sandboxAssignmentCount(t, fixture, sandboxID); count != 0 {
		t.Fatalf("expired start placed %d Assignments, want none", count)
	}

	// An unbounded retry under a new key places normally.
	if _, err := fixture.controlPlane.StartSandbox(
		t.Context(), fixture.principal, sandboxID, "capacity-wait-retry-"+sandboxID,
		expired.Revision, testExecutionImage(),
	); err != nil {
		t.Fatal(err)
	}
	fixture.runLifecycle(t, sandboxID, lifecycle.ActionStartInstance)
	started, err := fixture.controlPlane.GetSandbox(t.Context(), fixture.principal, sandboxID)
	if err != nil {
		t.Fatal(err)
	}
	if started.State != contracts.SandboxStateStarting {
		t.Fatalf("retried start left the Sandbox %q, want starting", started.State)
	}
}

// TestStartPlacedWithinItsCapacityWaitIsUnaffected pins the other side of the
// bound: a placeable start places on its first pass whatever bound it carries.
func TestStartPlacedWithinItsCapacityWaitIsUnaffected(t *testing.T) {
	fixture := newTeardownFixture(t)
	sandboxID, stopped := createStoppedFixtureSandbox(t, fixture, "capacity-wait-placed")
	operation, _, err := fixture.controlPlane.StartSandboxOperation(
		t.Context(), fixture.principal, sandboxID, "capacity-wait-placed-"+sandboxID, stopped.Revision,
		contracts.StartSandboxRequest{Image: testExecutionImage(), CapacityWaitMilliseconds: 60_000},
	)
	if err != nil {
		t.Fatal(err)
	}
	fixture.runLifecycle(t, sandboxID, lifecycle.ActionStartInstance)
	started, err := fixture.controlPlane.GetSandbox(t.Context(), fixture.principal, sandboxID)
	if err != nil {
		t.Fatal(err)
	}
	if started.State != contracts.SandboxStateStarting || sandboxAssignmentCount(t, fixture, sandboxID) != 1 {
		t.Fatalf("bounded placeable start left the Sandbox %q", started.State)
	}
	current, err := fixture.controlPlane.GetOperation(t.Context(), fixture.principal, operation.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Error != nil {
		t.Fatalf("placed bounded start Operation carries error %#v", current.Error)
	}
}

// TestCreateCapacityWaitBoundsTheInitialStart covers a Profile whose initial
// state is running. Its create Operation stays pending through the Workspace
// create and the start that follows, which keeps that Operation, so the
// create's bound is what ends a start the home Runner never places.
func TestCreateCapacityWaitBoundsTheInitialStart(t *testing.T) {
	fixture := newTeardownFixture(t)
	setFixtureProfileInitialState(t, fixture, contracts.SandboxDesiredStateRunning)
	const capacityWait = 1500
	admittedAt := time.Now().UTC()
	operation, created, err := fixture.controlPlane.CreateSandboxOperation(
		t.Context(), fixture.principal,
		"capacity-create-running-"+strconv.FormatInt(integrationIdentitySequence.Add(1), 10),
		contracts.CreateSandboxRequest{Image: testExecutionImage(),
			Profile:                  fixture.profileName,
			Metadata:                 map[string]string{"fixture": "create-capacity-wait"},
			CapacityWaitMilliseconds: capacityWait,
		},
	)
	if err != nil || !created {
		t.Fatalf("bounded create created=%t error=%v", created, err)
	}
	sandboxID := operation.SandboxID
	fixture.completeWorkspaceCreate(t, sandboxID, operation.ID)
	pending, err := fixture.controlPlane.GetOperation(t.Context(), fixture.principal, operation.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pending.State != contracts.OperationStatePending {
		t.Fatalf("running-initial create Operation after its Workspace = %q, want pending", pending.State)
	}

	setFixtureRunnerState(t, fixture, "offline")
	for passes := 0; ; passes++ {
		if passes == deferralPasses {
			t.Fatalf("bounded create was still pending after %d reconciliation passes", passes)
		}
		fixture.runLifecycle(t, sandboxID, lifecycle.ActionStartInstance)
		current, err := fixture.controlPlane.GetOperation(t.Context(), fixture.principal, operation.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.State != contracts.OperationStatePending {
			operation = current
			break
		}
	}
	if operation.State != contracts.OperationStateFailed || operation.Error == nil ||
		operation.Error.Code != "capacity_wait_expired" {
		t.Fatalf("expired bounded create Operation = %#v error=%#v", operation, operation.Error)
	}
	if deadline := admittedAt.Add(capacityWait * time.Millisecond); operation.CompletedAt.Before(deadline) {
		t.Fatalf("bounded create failed at %s, before its capacity wait ended at %s", operation.CompletedAt, deadline)
	}
	expired, err := fixture.controlPlane.GetSandbox(t.Context(), fixture.principal, sandboxID)
	if err != nil {
		t.Fatal(err)
	}
	if expired.State != contracts.SandboxStateStopped ||
		expired.DesiredState != contracts.SandboxDesiredStateStopped ||
		expired.Workspace.State != "ready" {
		t.Fatalf("expired create left Sandbox %s/%s with Workspace %q",
			expired.State, expired.DesiredState, expired.Workspace.State)
	}
	setFixtureRunnerState(t, fixture, "ready")
	if count := sandboxAssignmentCount(t, fixture, sandboxID); count != 0 {
		t.Fatalf("expired create placed %d Assignments, want none", count)
	}
	// The Sandbox survives the failed create and starts like any stopped one.
	if _, err := fixture.controlPlane.StartSandbox(
		t.Context(), fixture.principal, sandboxID, "capacity-create-retry-"+sandboxID,
		expired.Revision, testExecutionImage(),
	); err != nil {
		t.Fatal(err)
	}
	fixture.runLifecycle(t, sandboxID, lifecycle.ActionStartInstance)
	started, err := fixture.controlPlane.GetSandbox(t.Context(), fixture.principal, sandboxID)
	if err != nil {
		t.Fatal(err)
	}
	if started.State != contracts.SandboxStateStarting {
		t.Fatalf("start after the expired create left the Sandbox %q, want starting", started.State)
	}
}

// setFixtureProfileInitialState rewrites the initial state of the fixture
// Profile's current revision, which every later create in the fixture reads.
func setFixtureProfileInitialState(t *testing.T, fixture *teardownFixture, state string) {
	t.Helper()
	tag, err := fixture.pool.Exec(t.Context(), `
		UPDATE secondbox.profile_revisions AS revision
		SET spec_json=jsonb_set(revision.spec_json,'{lifecycle,initialState}',to_jsonb($2::text))
		FROM secondbox.profiles AS profile
		WHERE profile.name=$1 AND revision.id=profile.current_revision_id`,
		fixture.profileName, state,
	)
	if err != nil {
		t.Fatal(err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("Profile %s initial state update changed %d rows", fixture.profileName, tag.RowsAffected())
	}
}

// createStoppedFixtureSandbox creates one Sandbox and completes its Workspace,
// leaving it stopped and holding no Instance.
func createStoppedFixtureSandbox(
	t *testing.T,
	fixture *teardownFixture,
	label string,
) (string, contracts.Sandbox) {
	t.Helper()
	operation, created, err := fixture.controlPlane.CreateSandboxOperation(
		t.Context(), fixture.principal,
		"capacity-create-"+label+"-"+strconv.FormatInt(integrationIdentitySequence.Add(1), 10),
		contracts.CreateSandboxRequest{Image: testExecutionImage(),
			Profile:  fixture.profileName,
			Metadata: map[string]string{"fixture": "start-capacity-wait"},
		},
	)
	if err != nil || !created {
		t.Fatalf("create Sandbox created=%t error=%v", created, err)
	}
	fixture.completeWorkspaceCreate(t, operation.SandboxID, operation.ID)
	current, err := fixture.controlPlane.GetSandbox(t.Context(), fixture.principal, operation.SandboxID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != contracts.SandboxStateStopped {
		t.Fatalf("created Sandbox state = %q, want stopped", current.State)
	}
	return operation.SandboxID, current
}

// TestStartCapacityWaitExpiresWhileImagePreparationIsQueued covers a placeable
// home Runner whose execution image never finishes preparing. The start must
// still end at its bound rather than wait for the preparation.
func TestStartCapacityWaitExpiresWhileImagePreparationIsQueued(t *testing.T) {
	fixture := newTeardownFixture(t)
	sandboxID, stopped := createStoppedFixtureSandbox(t, fixture, "capacity-wait-preparing")
	const capacityWait = 1500
	admittedAt := time.Now().UTC()
	operation, _, err := fixture.controlPlane.StartSandboxOperation(
		t.Context(), fixture.principal, sandboxID, "capacity-wait-preparing-"+sandboxID, stopped.Revision,
		contracts.StartSandboxRequest{Image: testExecutionImage(), CapacityWaitMilliseconds: capacityWait},
	)
	if err != nil {
		t.Fatal(err)
	}
	for passes := 0; ; passes++ {
		if passes == deferralPasses {
			t.Fatalf("bounded start was still pending after %d reconciliation passes", passes)
		}
		fixture.reconcileWithoutPreparation(t, sandboxID, time.Now().UTC())
		current, err := fixture.controlPlane.GetOperation(t.Context(), fixture.principal, operation.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.State != contracts.OperationStatePending {
			operation = current
			break
		}
	}
	requireExpiredStartReleased(t, fixture, sandboxID, operation, admittedAt.Add(capacityWait*time.Millisecond))
}

// TestStartCapacityWaitExpiresWhenThePlacementPassCrossesTheDeadline covers a
// pass that passes the lifecycle deadline check and reaches placement after
// the deadline. The scheduler refuses the placement under the Sandbox lock,
// and lifecycle must expire the start, not leave it pending.
func TestStartCapacityWaitExpiresWhenThePlacementPassCrossesTheDeadline(t *testing.T) {
	fixture := newTeardownFixture(t)
	sandboxID, stopped := createStoppedFixtureSandbox(t, fixture, "capacity-wait-crossing")
	const capacityWait = 1500
	admittedAt := time.Now().UTC()
	operation, _, err := fixture.controlPlane.StartSandboxOperation(
		t.Context(), fixture.principal, sandboxID, "capacity-wait-crossing-"+sandboxID, stopped.Revision,
		contracts.StartSandboxRequest{Image: testExecutionImage(), CapacityWaitMilliseconds: capacityWait},
	)
	if err != nil {
		t.Fatal(err)
	}
	// The first pass queues the image preparation, which then completes.
	fixture.reconcileWithoutPreparation(t, sandboxID, time.Now().UTC())
	if !completeTestImagePreparation(t, fixture.pool, sandboxID, time.Now().UTC()) {
		t.Fatal("bounded start queued no image preparation")
	}
	deadline := admittedAt.Add(capacityWait * time.Millisecond)
	time.Sleep(time.Until(deadline.Add(200 * time.Millisecond)))
	// The pass observes a time before the deadline; placement reads the real
	// clock, which is already past it.
	fixture.reconcileWithoutPreparation(t, sandboxID, deadline.Add(-100*time.Millisecond))
	current, err := fixture.controlPlane.GetOperation(t.Context(), fixture.principal, operation.ID)
	if err != nil {
		t.Fatal(err)
	}
	requireExpiredStartReleased(t, fixture, sandboxID, current, deadline)
}

// reconcileWithoutPreparation runs one lifecycle pass at now once the Sandbox
// is due, leaving any queued image preparation as it is.
func (fixture *teardownFixture) reconcileWithoutPreparation(t *testing.T, sandboxID string, now time.Time) {
	t.Helper()
	fixture.deferOtherSandboxes(t, sandboxID)
	dueAt, scheduled := fixture.sandboxDueAt(t, sandboxID)
	if !scheduled {
		t.Fatalf("Sandbox %s is not scheduled for reconciliation", sandboxID)
	}
	if wait := time.Until(dueAt); wait > 0 {
		time.Sleep(wait)
	}
	if now.Before(dueAt) {
		if _, err := fixture.pool.Exec(t.Context(), `
			UPDATE secondbox.sandboxes SET next_reconcile_at=$2 WHERE id=$1`, sandboxID, now,
		); err != nil {
			t.Fatal(err)
		}
	}
	decision, found, err := fixture.reconciler.RunOnce(t.Context(), now, ports.LifecycleWakeTriggerNotify)
	if err != nil || !found || decision.Action != lifecycle.ActionStartInstance {
		t.Fatalf("lifecycle pass for %s = %#v found=%t error=%v", sandboxID, decision, found, err)
	}
}

func requireExpiredStartReleased(
	t *testing.T,
	fixture *teardownFixture,
	sandboxID string,
	operation contracts.Operation,
	deadline time.Time,
) {
	t.Helper()
	if operation.State != contracts.OperationStateFailed || operation.Error == nil ||
		operation.Error.Code != "capacity_wait_expired" {
		t.Fatalf("bounded start Operation = %#v error=%#v, want capacity_wait_expired", operation, operation.Error)
	}
	if operation.CompletedAt == nil || operation.CompletedAt.Before(deadline) {
		t.Fatalf("bounded start failed at %v, before its capacity wait ended at %s", operation.CompletedAt, deadline)
	}
	expired, err := fixture.controlPlane.GetSandbox(t.Context(), fixture.principal, sandboxID)
	if err != nil {
		t.Fatal(err)
	}
	if expired.DesiredState != contracts.SandboxDesiredStateStopped {
		t.Fatalf("expired start left the Sandbox wanted %q", expired.DesiredState)
	}
	var mutationState string
	if err := fixture.pool.QueryRow(t.Context(), `
		SELECT workspace.mutation_state FROM secondbox.sandboxes AS sandbox
		JOIN secondbox.workspaces AS workspace ON workspace.id=sandbox.workspace_id
		WHERE sandbox.id=$1`, sandboxID,
	).Scan(&mutationState); err != nil {
		t.Fatal(err)
	}
	if mutationState != "" {
		t.Fatalf("expired start kept the Workspace mutation %q", mutationState)
	}
	if count := sandboxAssignmentCount(t, fixture, sandboxID); count != 0 {
		t.Fatalf("expired start placed %d Assignments, want none", count)
	}
}

func TestStopCancelsStartWaitingForRunnerCapacity(t *testing.T) {
	fixture := newTeardownFixture(t)
	sandboxID, stopped := createStoppedFixtureSandbox(t, fixture, "capacity-wait-cancel")
	start, _, err := fixture.controlPlane.StartSandboxOperation(t.Context(), fixture.principal, sandboxID, "capacity-wait-cancel-start-"+sandboxID, stopped.Revision, contracts.StartSandboxRequest{Image: testExecutionImage(), CapacityWaitMilliseconds: 60_000})
	if err != nil {
		t.Fatal(err)
	}
	setFixtureRunnerState(t, fixture, "offline")
	fixture.runLifecycle(t, sandboxID, lifecycle.ActionStartInstance)
	waiting, err := fixture.controlPlane.GetSandbox(t.Context(), fixture.principal, sandboxID)
	if err != nil {
		t.Fatal(err)
	}
	before, err := fixture.controlPlane.GetSubjectCapacity(t.Context(), fixture.principal)
	if err != nil {
		t.Fatal(err)
	}
	stop, err := fixture.controlPlane.StopSandbox(t.Context(), fixture.principal, sandboxID, "capacity-wait-cancel-stop-"+sandboxID, waiting.Revision)
	if err != nil || stop.State != contracts.OperationStateSucceeded {
		t.Fatalf("stop=%#v error=%v", stop, err)
	}
	cancelled, err := fixture.controlPlane.GetOperation(t.Context(), fixture.principal, start.ID)
	if err != nil || cancelled.State != contracts.OperationStateCancelled || cancelled.Error == nil || cancelled.Error.Code != "start_cancelled" {
		t.Fatalf("start=%#v error=%v", cancelled, err)
	}
	current, err := fixture.controlPlane.GetSandbox(t.Context(), fixture.principal, sandboxID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != contracts.SandboxStateStopped || current.DesiredState != contracts.SandboxDesiredStateStopped || current.Generation != waiting.Generation {
		t.Fatalf("cancelled Sandbox=%#v", current)
	}
	var mutationKind, mutationState string
	if err := fixture.pool.QueryRow(t.Context(), `SELECT w.mutation_kind,w.mutation_state FROM secondbox.workspaces w JOIN secondbox.sandboxes s ON s.workspace_id=w.id WHERE s.id=$1`, sandboxID).Scan(&mutationKind, &mutationState); err != nil {
		t.Fatal(err)
	}
	if mutationKind != "" || mutationState != "" {
		t.Fatalf("cancelled start retains mutation %q/%q", mutationKind, mutationState)
	}
	after, err := fixture.controlPlane.GetSubjectCapacity(t.Context(), fixture.principal)
	if err != nil {
		t.Fatal(err)
	}
	if after.Usage.ActiveInstances != before.Usage.ActiveInstances-1 || after.Usage.VCPUCount != before.Usage.VCPUCount-current.Resources.VCPUCount {
		t.Fatalf("cancelled usage=%#v before=%#v", after.Usage, before.Usage)
	}
	fixture.runLifecycle(t, sandboxID, lifecycle.ActionWait)
	setFixtureRunnerState(t, fixture, "ready")
	if _, scheduled := fixture.sandboxDueAt(t, sandboxID); scheduled {
		t.Fatal("Runner return rescheduled cancelled start")
	}
	if assignments := sandboxAssignmentCount(t, fixture, sandboxID); assignments != 0 {
		t.Fatalf("cancelled start placed %d Assignments", assignments)
	}
}

// The API exposes the operation ID. Its placement deadline is internal,
// so verify the persisted deadline as well as the HTTP replay response.
func TestCapacityWaitHTTPReplayPreservesAdmission(t *testing.T) {
	for _, kind := range []string{"create", "start"} {
		for _, legacy := range []bool{false, true} {
			name := fmt.Sprintf("%s-legacy-%t", kind, legacy)
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				plane, db := newControlPlaneFixture(t, generousQuota())
				admin := fixtureAdmin(t, plane)
				_, subject, credential := createProjectAccountAndCredential(t, plane, admin, "replay-"+name)
				principal := authenticateCredential(t, plane, credential)
				profile := createGrantedProfile(t, plane, db, admin, subject, "replay-"+name)
				spec := profile.CurrentRevision.Spec
				spec.RequireResourceAccount = !legacy
				if kind == "create" {
					spec.Lifecycle.InitialState = "running"
				}
				if _, _, err := plane.ReviseProfileAtRevisionIdempotent(ctx, admin, profile.Name, "replay-policy", contracts.ReviseProfileRequest{Spec: spec}, profile.Revision); err != nil {
					t.Fatal(err)
				}
				server := contractServer(t, persistedHTTPHandler(t, plane, db))
				defer server.Close()
				pool, err := pgxpool.New(ctx, integrationDatabaseURL)
				if err != nil {
					t.Fatal(err)
				}
				defer pool.Close()
				key := "capacity-replay-" + name
				path, revision := "/v1/sandboxes", ""
				body := map[string]any{"capacityWaitMilliseconds": 20000}
				account := contracts.ResourceAccount{Key: "actor:first", Limits: contracts.ResourceAccountLimits{MaxActiveInstances: 1, MaxVCPUCount: contracts.Unlimited, MaxMemoryBytes: contracts.Unlimited}}
				if !legacy {
					body["resourceAccount"] = account
				}
				var legacyCanonical string
				if kind == "create" {
					body["profile"] = profile.Name
					body["metadata"] = map[string]string{}
					legacyCanonical = fmt.Sprintf(`{"profile":%q,"metadata":{},"capacityWaitMilliseconds":20000}`, profile.Name)
				} else {
					stopped, _, err := plane.CreateSandbox(ctx, principal, "stopped-"+name, contracts.CreateSandboxRequest{Profile: profile.Name, Metadata: map[string]string{}})
					if err != nil {
						t.Fatal(err)
					}
					completeFixtureSandboxCreation(t, stopped.ID)
					stopped, err = plane.GetSandbox(ctx, principal, stopped.ID)
					if err != nil {
						t.Fatal(err)
					}
					path += "/" + stopped.ID + ":start"
					revision = strconv.FormatInt(stopped.Revision, 10)
					legacyCanonical = `{"kind":"start","metadata":{},"capacityWaitMilliseconds":20000}`
				}
				post := func() *http.Response {
					return lifecycleHTTPRequest(t, server.URL, credential, http.MethodPost, path, key, revision, "", body)
				}
				accepted := func(replayed bool) contracts.Operation {
					r := post()
					if r.StatusCode != http.StatusAccepted || r.Header.Get("Idempotency-Replayed") != strconv.FormatBool(replayed) {
						t.Fatalf("expected replay=%t, status=%d body=%s", replayed, r.StatusCode, readResponse(t, r))
					}
					var op contracts.Operation
					decodeResponseJSON(t, r, &op)
					return op
				}
				first := accepted(false)
				deadline := func() time.Time {
					var value time.Time
					if err := pool.QueryRow(ctx, `SELECT capacity_wait_deadline FROM secondbox.operations WHERE id=$1`, first.ID).Scan(&value); err != nil {
						t.Fatal(err)
					}
					return value
				}
				original := deadline()
				if !original.Equal(first.CreatedAt.Truncate(time.Microsecond).Add(20 * time.Second)) {
					t.Fatalf("original deadline %s for operation created %s", original, first.CreatedAt)
				}
				if legacy {
					// The release before wait-independent hashing stored this SHA only.
					hash := fmt.Sprintf("%x", sha256.Sum256([]byte(legacyCanonical)))
					result, err := pool.Exec(ctx, `UPDATE secondbox.idempotency_records SET request_hash=$1 WHERE tenant_ref=$2 AND subject_ref=$3 AND idempotency_key=$4`, hash, principal.TenantRef, principal.SubjectRef, key)
					if err != nil || result.RowsAffected() != 1 {
						t.Fatalf("seed pre-upgrade identity: %v %v", result, err)
					}
				}
				for _, wait := range []int{10000, 45000, 0} {
					if wait == 0 {
						delete(body, "capacityWaitMilliseconds")
					} else {
						body["capacityWaitMilliseconds"] = wait
					}
					if !legacy {
						account.Limits.MaxActiveInstances = 0
						body["resourceAccount"] = account
					}
					again := accepted(true)
					if again.ID != first.ID || !deadline().Equal(original) {
						t.Fatalf("wait %d replaced admitted operation or deadline", wait)
					}
				}
				body["image"] = testExecutionImage()
				assertProblem(t, post(), http.StatusConflict, "idempotency_conflict")
				delete(body, "image")
				account.Key = "actor:other"
				body["resourceAccount"] = account
				assertProblem(t, post(), http.StatusConflict, "idempotency_conflict")
				if !legacy {
					usage, err := plane.GetResourceAccountUsage(ctx, principal, "actor:first")
					if err != nil || usage.ActiveInstances != 1 || usage.Allocations[0].SandboxID != first.SandboxID {
						t.Fatalf("replay charge=%+v err=%v", usage, err)
					}
				}
			})
		}
	}
}

func TestStartCapacityNotAfterRejectsDelayedFirstSubmission(t *testing.T) {
	fixture := newTeardownFixture(t)
	sandboxID, stopped := createStoppedFixtureSandbox(t, fixture, "capacity-not-after")
	notAfter := time.Now().UTC().Add(-time.Second)
	request := contracts.StartSandboxRequest{
		CapacityWaitMilliseconds: 300000, CapacityWaitNotAfter: &notAfter,
	}
	key := "capacity-not-after-start-" + sandboxID
	_, _, err := fixture.controlPlane.StartSandboxOperation(
		t.Context(), fixture.principal, sandboxID, key, stopped.Revision, request,
	)
	var fieldError *ports.InvalidFieldError
	if !errors.As(err, &fieldError) || fieldError.Field != "capacityWaitNotAfter" {
		t.Fatalf("expired first submission returned %v", err)
	}
	current, err := fixture.controlPlane.GetSandbox(t.Context(), fixture.principal, sandboxID)
	if err != nil || current.Revision != stopped.Revision || current.DesiredState != contracts.SandboxDesiredStateStopped {
		t.Fatalf("expired first submission mutated Sandbox: %+v, err=%v", current, err)
	}

	notAfter = time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond)
	operation, replayed, err := fixture.controlPlane.StartSandboxOperation(
		t.Context(), fixture.principal, sandboxID, key, stopped.Revision, request,
	)
	if err != nil || replayed || operation.CapacityWaitDeadline == nil || !operation.CapacityWaitDeadline.Equal(notAfter) {
		t.Fatalf("bounded first submission: operation=%+v replayed=%t err=%v", operation, replayed, err)
	}
	repeated, replayed, err := fixture.controlPlane.StartSandboxOperation(
		t.Context(), fixture.principal, sandboxID, key, stopped.Revision, request,
	)
	if err != nil || !replayed || repeated.ID != operation.ID || repeated.CapacityWaitDeadline == nil || !repeated.CapacityWaitDeadline.Equal(notAfter) {
		t.Fatalf("bounded replay: operation=%+v replayed=%t err=%v", repeated, replayed, err)
	}
	for _, budget := range []contracts.CapacityWaitBound{request.CapacityWaitMilliseconds + 1, 0} {
		request.CapacityWaitMilliseconds = budget
		if _, _, err := fixture.controlPlane.StartSandboxOperation(
			t.Context(), fixture.principal, sandboxID, key, stopped.Revision, request,
		); !errors.Is(err, ports.ErrIdempotencyConflict) {
			t.Fatalf("replay with budget %d returned %v", budget, err)
		}
	}

	waiting, err := fixture.controlPlane.GetSandbox(t.Context(), fixture.principal, sandboxID)
	if err != nil {
		t.Fatal(err)
	}
	stop, err := fixture.controlPlane.StopSandbox(t.Context(), fixture.principal, sandboxID, key+"-stop", waiting.Revision)
	if err != nil || stop.State != contracts.OperationStateSucceeded {
		t.Fatalf("stop of queued start: operation=%+v error=%v", stop, err)
	}
	cancelled, err := fixture.controlPlane.GetOperation(t.Context(), fixture.principal, operation.ID)
	if err != nil || cancelled.State != contracts.OperationStateCancelled || cancelled.WorkspaceCapacityQueue != nil {
		t.Fatalf("cancelled queued start: operation=%+v error=%v", cancelled, err)
	}
}

func TestQueuedResidentStartUsesPinnedProfileAndExistingDisk(t *testing.T) {
	fixture := newTeardownFixture(t)
	sandboxID, stopped := createStoppedFixtureSandbox(t, fixture, "queue-resident")
	ctx := t.Context()
	// The physical disk ceiling advertised per Instance is too small for this Workspace.
	if _, err := fixture.pool.Exec(ctx, `UPDATE secondbox.runners
		SET capacity_json=jsonb_set(capacity_json,'{DiskBytes}',to_jsonb($2::bigint)),
		    capabilities_json=capabilities_json || jsonb_build_array($3::text)
		WHERE id=$1`, fixture.runnerID, stopped.Resources.WorkspaceBytes, contracts.RunnerCapabilityPhysicalStorageAdmission); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Minute)
	start, replayed, err := fixture.controlPlane.StartSandboxOperation(
		ctx, fixture.principal, sandboxID, "queue-resident-start", stopped.Revision,
		contracts.StartSandboxRequest{CapacityWaitMilliseconds: 60_000, CapacityWaitNotAfter: &deadline},
	)
	if err != nil || replayed {
		t.Fatalf("enqueue resident start replayed=%t: %v", replayed, err)
	}
	if _, err := fixture.pool.Exec(ctx, `UPDATE secondbox.profiles SET state='disabled' WHERE name=$1`, fixture.profileName); err != nil {
		t.Fatal(err)
	}
	fixture.deferOtherSandboxes(t, sandboxID)
	if _, _, err := fixture.reconciler.RunOnce(ctx, time.Now(), ports.LifecycleWakeTriggerNotify); err != nil {
		t.Fatal(err)
	}
	waiting, err := fixture.controlPlane.GetOperation(ctx, fixture.principal, start.ID)
	if err != nil || waiting.WorkspaceCapacityQueue == nil || waiting.WorkspaceCapacityQueue.Reason != "runner_capacity" {
		t.Fatalf("resident start did not honor the per-Instance disk ceiling: %+v, %v", waiting, err)
	}
	// Legacy logical accounting already reserves all disk for this Workspace.
	if _, err := fixture.pool.Exec(ctx, `UPDATE secondbox.runners
		SET capabilities_json=capabilities_json - $2::text WHERE id=$1`,
		fixture.runnerID, contracts.RunnerCapabilityPhysicalStorageAdmission); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fixture.reconciler.RunOnce(ctx, time.Now(), ports.LifecycleWakeTriggerNotify); err != nil {
		t.Fatal(err)
	}
	current, err := fixture.controlPlane.GetSandbox(ctx, fixture.principal, sandboxID)
	if err != nil || current.DesiredState != contracts.SandboxDesiredStateRunning {
		t.Fatalf("resident start did not acquire compute: %+v, %v", current, err)
	}
	admitted, err := fixture.controlPlane.GetOperation(ctx, fixture.principal, start.ID)
	if err != nil || admitted.WorkspaceCapacityQueue != nil || admitted.Error != nil {
		t.Fatalf("resident start remains queued or failed: %+v, %v", admitted, err)
	}
}

func TestQueuedSnapshotCloneWaitsForItsHomeRunner(t *testing.T) {
	fixture := newTeardownFixture(t)
	sourceID, stopped := createStoppedFixtureSandbox(t, fixture, "queue-snapshot-source")
	ctx := t.Context()
	snapshot, _, err := fixture.controlPlane.CreateSandboxSnapshot(
		ctx, fixture.principal, sourceID, "queue-clone-source", stopped.Revision,
		contracts.CreateSnapshotRequest{Name: "fifo-clone-source", Metadata: map[string]string{}},
	)
	if err != nil || snapshot.Snapshot == nil {
		t.Fatalf("create source Snapshot: %+v, %v", snapshot, err)
	}
	if _, err := fixture.pool.Exec(ctx, `UPDATE secondbox.snapshots SET state='ready' WHERE id=$1`, snapshot.Snapshot.ID); err != nil {
		t.Fatal(err)
	}
	setFixtureProfileInitialState(t, fixture, "running")
	seedFixtureHomeRunner(t, fixture.poolName, fixture.runnerID+"-alternate")
	setFixtureRunnerState(t, fixture, "offline")
	deadline := time.Now().Add(time.Minute)
	request := contracts.CreateSandboxRequest{
		Profile: fixture.profileName, SourceSnapshotID: snapshot.Snapshot.ID, Image: testExecutionImage(),
		Metadata:                 map[string]string{},
		CapacityWaitMilliseconds: 60_000, CapacityWaitNotAfter: &deadline,
	}
	if _, err := fixture.pool.Exec(ctx, `UPDATE secondbox.runners SET pool_name='other-pool' WHERE id=$1`, fixture.runnerID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fixture.controlPlane.CreateSandboxOperation(ctx, fixture.principal, "queue-cross-pool-clone", request); !errors.Is(err, ports.ErrSnapshotUnavailable) {
		t.Fatalf("cross-pool clone returned %v, want a synchronous Snapshot refusal", err)
	}
	if _, err := fixture.pool.Exec(ctx, `UPDATE secondbox.runners SET pool_name=$2 WHERE id=$1`, fixture.runnerID, fixture.poolName); err != nil {
		t.Fatal(err)
	}
	expiring, created, err := fixture.controlPlane.CreateSandboxOperation(ctx, fixture.principal, "queue-clone-expiring", request)
	if err != nil || !created {
		t.Fatalf("enqueue expiring clone created=%t: %v", created, err)
	}
	if _, err := fixture.pool.Exec(ctx, `UPDATE secondbox.operations
		SET capacity_wait_deadline=clock_timestamp()-interval '1 second' WHERE id=$1`, expiring.ID); err != nil {
		t.Fatal(err)
	}
	fixture.deferOtherSandboxes(t, expiring.SandboxID)
	if _, _, err := fixture.reconciler.RunOnce(ctx, time.Now(), ports.LifecycleWakeTriggerNotify); err != nil {
		t.Fatal(err)
	}
	expired, err := fixture.controlPlane.GetOperation(ctx, fixture.principal, expiring.ID)
	if err != nil || expired.State != contracts.OperationStateFailed || expired.Error == nil || expired.Error.Code != "capacity_wait_expired" {
		t.Fatalf("expired clone Operation: %+v, %v", expired, err)
	}
	failed, err := fixture.controlPlane.GetSandbox(ctx, fixture.principal, expiring.SandboxID)
	if err != nil || failed.State != contracts.SandboxStateDeleted || failed.Workspace.State != "deleted" {
		t.Fatalf("expired unhomed clone Sandbox: %+v, %v", failed, err)
	}
	clone, created, err := fixture.controlPlane.CreateSandboxOperation(ctx, fixture.principal, "queue-snapshot-clone", request)
	if err != nil || !created {
		t.Fatalf("enqueue clone created=%t: %v", created, err)
	}
	fixture.deferOtherSandboxes(t, clone.SandboxID)
	if _, _, err := fixture.reconciler.RunOnce(ctx, time.Now(), ports.LifecycleWakeTriggerNotify); err != nil {
		t.Fatal(err)
	}
	waiting, err := fixture.controlPlane.GetOperation(ctx, fixture.principal, clone.ID)
	if err != nil || waiting.WorkspaceCapacityQueue == nil || waiting.WorkspaceCapacityQueue.Reason != "runner_capacity" || waiting.WorkspaceCapacityQueue.Ahead != 0 {
		t.Fatalf("clone did not wait for its home Runner: %+v, %v", waiting, err)
	}
	fleet, err := fixture.store.ReadRunnerFleet(ctx, fixture.poolName, time.Now())
	if err != nil || fleet.Demand.Instances != 0 {
		t.Fatalf("pinned offline clone provoked fleet demand: %+v, %v", fleet.Demand, err)
	}
	setFixtureRunnerState(t, fixture, "ready")
	if _, _, err := fixture.reconciler.RunOnce(ctx, time.Now(), ports.LifecycleWakeTriggerNotify); err != nil {
		t.Fatal(err)
	}
	command := fixture.pendingLocalWorkspaceCommand(t, clone.SandboxID)
	if command.Kind != runnerv1.LocalWorkspaceCommandKind_LOCAL_WORKSPACE_COMMAND_KIND_CLONE_FROM_SNAPSHOT ||
		command.SnapshotId != snapshot.Snapshot.ID || command.Correlation.GetRunnerId() != fixture.runnerID {
		t.Fatalf("clone command did not target the Snapshot's home Runner: %+v", command)
	}
	admitted, err := fixture.controlPlane.GetOperation(ctx, fixture.principal, clone.ID)
	if err != nil || admitted.WorkspaceCapacityQueue != nil || admitted.Error != nil {
		t.Fatalf("clone remains queued or failed: %+v, %v", admitted, err)
	}
}

func (fixture *teardownFixture) reconcileWorkspaceCapacityQueue(t *testing.T, limit int) {
	t.Helper()
	if _, err := fixture.store.ClaimLifecycleBatch(t.Context(), "fifo-test", time.Now(), time.Minute, limit, ports.LifecycleWakeTriggerNotify); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceCapacitySweepVisitsIndependentPoolsAndReportsScalableDemand(t *testing.T) {
	blocked := newTeardownFixture(t)
	available := newTeardownFixture(t)
	setFixtureProfileInitialState(t, blocked, "running")
	setFixtureProfileInitialState(t, available, "running")
	setFixtureRunnerState(t, blocked, "offline")
	deadline := time.Now().Add(time.Minute)
	enqueue := func(fixture *teardownFixture) contracts.Operation {
		t.Helper()
		op, _, err := fixture.controlPlane.CreateSandboxOperation(t.Context(), fixture.principal, "queue-independent-pool", contracts.CreateSandboxRequest{
			Profile: fixture.profileName, Image: testExecutionImage(), Metadata: map[string]string{},
			CapacityWaitMilliseconds: 60_000, CapacityWaitNotAfter: &deadline,
		})
		if err != nil {
			t.Fatal(err)
		}
		return op
	}
	first := enqueue(blocked)
	second := enqueue(available)
	blocked.reconcileWorkspaceCapacityQueue(t, 1)
	if blocked.poolName < available.poolName {
		current, err := available.controlPlane.GetOperation(t.Context(), available.principal, second.ID)
		if err != nil || current.WorkspaceCapacityQueue == nil {
			t.Fatalf("batch size one did not bound live pool selection: %+v, %v", current, err)
		}
	}
	blocked.reconcileWorkspaceCapacityQueue(t, 1)
	for _, test := range []struct {
		fixture *teardownFixture
		op      contracts.Operation
		queued  bool
	}{{blocked, first, true}, {available, second, false}} {
		current, err := test.fixture.controlPlane.GetOperation(t.Context(), test.fixture.principal, test.op.ID)
		if err != nil || (current.WorkspaceCapacityQueue != nil) != test.queued {
			t.Fatalf("operation %s in pool %s: %+v, %v", test.op.ID, test.fixture.poolName, current, err)
		}
		fleet, err := test.fixture.store.ReadRunnerFleet(t.Context(), test.fixture.poolName, time.Now())
		if err != nil || (fleet.Demand.Instances == 1) != test.queued {
			t.Fatalf("pool %s demand = %+v, %v", test.fixture.poolName, fleet.Demand, err)
		}
	}
	pending, err := blocked.controlPlane.GetSandbox(t.Context(), blocked.principal, first.SandboxID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := blocked.controlPlane.StopSandbox(t.Context(), blocked.principal, first.SandboxID, "clear-queue-pool-test", pending.Revision); err != nil {
		t.Fatal(err)
	}

}

func TestWorkspaceCapacityFleetExcludesAccountQuotaWait(t *testing.T) {
	fixture := newTeardownFixture(t)
	setFixtureProfileInitialState(t, fixture, "running")
	account := contracts.ResourceAccount{Key: "human:fleet-quota", Limits: contracts.ResourceAccountLimits{
		MaxActiveInstances: 1, MaxVCPUCount: contracts.Unlimited, MaxMemoryBytes: contracts.Unlimited,
	}}
	request := contracts.CreateSandboxRequest{
		Profile: fixture.profileName, Image: testExecutionImage(), Metadata: map[string]string{}, ResourceAccount: &account,
	}
	first, _, err := fixture.controlPlane.CreateSandboxOperation(t.Context(), fixture.principal, "fleet-quota-held", request)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Minute)
	request.CapacityWaitMilliseconds = 60_000
	request.CapacityWaitNotAfter = &deadline
	second, _, err := fixture.controlPlane.CreateSandboxOperation(t.Context(), fixture.principal, "fleet-quota-waiter", request)
	if err != nil {
		t.Fatal(err)
	}
	fixture.reconcileWorkspaceCapacityQueue(t, 8)
	waiting, err := fixture.controlPlane.GetOperation(t.Context(), fixture.principal, second.ID)
	if err != nil || waiting.WorkspaceCapacityQueue == nil || waiting.WorkspaceCapacityQueue.Reason != "resource_account_quota" {
		t.Fatalf("quota waiter: %+v, %v", waiting, err)
	}
	fleet, err := fixture.store.ReadRunnerFleet(t.Context(), fixture.poolName, time.Now())
	if err != nil || fleet.Demand.Instances != 1 {
		t.Fatalf("expected only legacy create %s in demand: %+v, %v", first.ID, fleet.Demand, err)
	}
	pending, err := fixture.controlPlane.GetSandbox(t.Context(), fixture.principal, second.SandboxID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.controlPlane.StopSandbox(t.Context(), fixture.principal, second.SandboxID, "clear-quota-fleet-test", pending.Revision); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceCapacityRevocationAfterGrantPreventsFurtherWork(t *testing.T) {
	for _, prepared := range []bool{false, true} {
		t.Run(fmt.Sprintf("image_prepared=%t", prepared), func(t *testing.T) {
			testWorkspaceCapacityRevocationAfterGrant(t, prepared)
		})
	}
}

func testWorkspaceCapacityRevocationAfterGrant(t *testing.T, prepared bool) {
	fixture := newTeardownFixture(t)
	setFixtureProfileInitialState(t, fixture, "running")
	controller := contracts.Principal{Kind: contracts.AuthorityKindTenantController, ID: "fifo-revocation-controller", TenantRef: fixture.tenantRef}
	if _, err := fixture.pool.Exec(t.Context(), `UPDATE secondbox.tenants SET allowed_profile_grants_json=allowed_profile_grants_json || jsonb_build_array($2::text) WHERE ref=$1`, fixture.tenantRef, fixture.profileName); err != nil {
		t.Fatal(err)
	}
	credential, _, err := fixture.controlPlane.CreateApplicationAuthority(t.Context(), controller, "fifo-revocation-authority",
		contracts.CreateApplicationAuthorityRequest{SubjectRef: fixture.subjectRef, Scopes: []string{"sandbox:lifecycle"},
			ProfileGrants: []string{fixture.profileName}, Metadata: map[string]string{}, ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	principal := contracts.Principal{Kind: "service_account", ID: credential.Authority.ID, TenantRef: fixture.tenantRef, SubjectRef: fixture.subjectRef}
	deadline := time.Now().Add(time.Minute)
	op, _, err := fixture.controlPlane.CreateSandboxOperation(t.Context(), principal, "revoke-after-grant", contracts.CreateSandboxRequest{
		Profile: fixture.profileName, Image: testExecutionImage(), Metadata: map[string]string{},
		CapacityWaitMilliseconds: 60_000, CapacityWaitNotAfter: &deadline,
	})
	if err != nil {
		t.Fatal(err)
	}
	fixture.reconcileWorkspaceCapacityQueue(t, 8)
	grant, err := fixture.controlPlane.GetOperation(t.Context(), fixture.principal, op.ID)
	if err != nil || grant.State != contracts.OperationStatePending || grant.WorkspaceCapacityQueue != nil {
		t.Fatalf("create grant: %+v, %v", grant, err)
	}
	if prepared {
		fixture.completeWorkspaceCreate(t, op.SandboxID, op.ID)
		fixture.reconcileWithoutPreparation(t, op.SandboxID, time.Now())
		if !completeTestImagePreparation(t, fixture.pool, op.SandboxID, time.Now()) {
			t.Fatal("expected an authorized image preparation before revocation")
		}
	}
	if _, _, err := fixture.controlPlane.RevokeApplicationAuthority(t.Context(), controller, principal.ID, "revoke-fifo-grant", credential.Authority.Revision); err != nil {
		t.Fatal(err)
	}
	if !prepared {
		// The Workspace command was authorized at grant and its receipt may still commit.
		fixture.completeWorkspaceCreate(t, op.SandboxID, op.ID)
	}
	fixture.reconcileWithoutPreparation(t, op.SandboxID, time.Now())
	failed, err := fixture.store.GetOperation(t.Context(), fixture.tenantRef, fixture.subjectRef, op.ID)
	if err != nil || failed.State != contracts.OperationStateFailed || failed.Error == nil || failed.Error.Code != "authorization_denied" {
		t.Fatalf("revoked activation: %+v, %v", failed, err)
	}
	current, err := fixture.store.GetSandbox(t.Context(), fixture.tenantRef, fixture.subjectRef, op.SandboxID)
	if err != nil || current.Workspace.State != "ready" || current.Instance != nil || current.DesiredState != "stopped" {
		t.Fatalf("revocation should keep the Workspace and release compute: %+v, %v", current, err)
	}
	var issued bool
	if err := fixture.pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM secondbox.lifecycle_effects WHERE sandbox_id=$1 AND kind='prepare_image')`, op.SandboxID).Scan(&issued); err != nil || issued != prepared {
		t.Fatalf("revoked activation authorized preparation: %t, %v", issued, err)
	}
}

func TestWorkspaceCapacityGrantedCloneKeepsRunnerSlotAgainstLegacyStart(t *testing.T) {
	fixture := newTeardownFixture(t)
	ctx := t.Context()
	source, stopped := createStoppedFixtureSandbox(t, fixture, "fifo-clone-reservation")
	resident, residentStopped := createStoppedFixtureSandbox(t, fixture, "legacy-start")
	snapshot, _, err := fixture.controlPlane.CreateSandboxSnapshot(ctx, fixture.principal, source, "fifo-clone-reservation-snapshot", stopped.Revision,
		contracts.CreateSnapshotRequest{Name: "fifo-clone-reservation", Metadata: map[string]string{}})
	if err != nil || snapshot.Snapshot == nil {
		t.Fatalf("create source Snapshot: %+v, %v", snapshot, err)
	}
	fixture.recordLocalWorkspaceSuccess(t, fixture.pendingLocalWorkspaceCommand(t, source), uint64(stopped.Resources.WorkspaceBytes))
	if _, err := fixture.pool.Exec(ctx, `UPDATE secondbox.runners SET capacity_json=jsonb_set(capacity_json,'{Instances}','1') WHERE id=$1`, fixture.runnerID); err != nil {
		t.Fatal(err)
	}
	setFixtureProfileInitialState(t, fixture, "running")
	deadline := time.Now().Add(time.Minute)
	clone, _, err := fixture.controlPlane.CreateSandboxOperation(ctx, fixture.principal, "fifo-clone-reservation", contracts.CreateSandboxRequest{
		Profile: fixture.profileName, SourceSnapshotID: snapshot.Snapshot.ID, Image: testExecutionImage(),
		Metadata: map[string]string{}, CapacityWaitMilliseconds: 60_000, CapacityWaitNotAfter: &deadline,
	})
	if err != nil {
		t.Fatal(err)
	}
	fixture.reconcileWorkspaceCapacityQueue(t, 8)
	command := fixture.pendingLocalWorkspaceCommand(t, clone.SandboxID)
	legacy, _, err := fixture.controlPlane.StartSandboxOperation(ctx, fixture.principal, resident, "legacy-start-after-grant", residentStopped.Revision,
		contracts.StartSandboxRequest{Image: testExecutionImage(), CapacityWaitMilliseconds: 60_000})
	if err != nil {
		t.Fatal(err)
	}
	fixture.runLifecycle(t, resident, lifecycle.ActionStartInstance)
	current, err := fixture.controlPlane.GetSandbox(ctx, fixture.principal, resident)
	if err != nil || current.Instance != nil {
		t.Fatalf("legacy start %s took the granted clone slot: %+v, %v", legacy.ID, current, err)
	}
	fixture.recordLocalWorkspaceSuccess(t, command, command.LogicalCapacityBytes)
	fixture.runLifecycle(t, clone.SandboxID, lifecycle.ActionStartInstance)
	if assignment := fixture.pendingCommand(t, clone.SandboxID, "assignment").GetAssignment(); assignment.Correlation.OperationId != clone.ID {
		t.Fatalf("clone slot assigned to another operation: %+v", assignment.Correlation)
	}
}

func TestSubjectCleanupWithdrawsQueuedCloneBeforeDeletingSnapshot(t *testing.T) {
	fixture := newTeardownFixture(t)
	ctx := t.Context()
	source, stopped := createStoppedFixtureSandbox(t, fixture, "fifo-cleanup-source")
	snapshot, _, err := fixture.controlPlane.CreateSandboxSnapshot(ctx, fixture.principal, source, "fifo-cleanup-snapshot", stopped.Revision,
		contracts.CreateSnapshotRequest{Name: "fifo-cleanup-snapshot", Metadata: map[string]string{}})
	if err != nil || snapshot.Snapshot == nil {
		t.Fatalf("create source Snapshot: %+v, %v", snapshot, err)
	}
	fixture.recordLocalWorkspaceSuccess(t, fixture.pendingLocalWorkspaceCommand(t, source), uint64(stopped.Resources.WorkspaceBytes))
	setFixtureRunnerState(t, fixture, "offline")
	setFixtureProfileInitialState(t, fixture, "running")
	deadline := time.Now().Add(time.Minute)
	clone, _, err := fixture.controlPlane.CreateSandboxOperation(ctx, fixture.principal, "fifo-cleanup-clone", contracts.CreateSandboxRequest{
		Profile: fixture.profileName, SourceSnapshotID: snapshot.Snapshot.ID, Image: testExecutionImage(),
		Metadata: map[string]string{}, CapacityWaitMilliseconds: 60_000, CapacityWaitNotAfter: &deadline,
	})
	if err != nil {
		t.Fatal(err)
	}
	controller := contracts.Principal{Kind: "tenant_controller", ID: "fifo-cleanup-controller", TenantRef: fixture.tenantRef}
	subject, err := fixture.controlPlane.GetSubject(ctx, controller, fixture.subjectRef)
	if err != nil {
		t.Fatal(err)
	}
	closed, _, err := fixture.controlPlane.CloseSubject(ctx, controller, fixture.subjectRef, "fifo-cleanup-close", subject.Revision)
	if err != nil {
		t.Fatal(err)
	}
	cleanup, _, err := fixture.controlPlane.CleanupSubject(ctx, controller, fixture.subjectRef, "fifo-cleanup", closed.Revision)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := subjectcleanup.NewWorker(ctx, integrationDatabaseURL, teardownSessionCanceller{}, "fifo-cleanup-worker", time.Minute, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()
	for attempt := range 2 {
		if found, err := worker.RunOnce(ctx, time.Now().Add(time.Duration(attempt)*time.Second)); err != nil || !found {
			t.Fatalf("cleanup %s pass %d: found=%t, %v", cleanup.ID, attempt, found, err)
		}
	}
	cancelled, err := fixture.store.GetOperation(ctx, fixture.tenantRef, fixture.subjectRef, clone.ID)
	if err != nil || cancelled.State != contracts.OperationStateCancelled || cancelled.WorkspaceCapacityQueue != nil {
		t.Fatalf("cleanup left the clone queued: %+v, %v", cancelled, err)
	}
	var state, mutation string
	var pinned bool
	if err := fixture.pool.QueryRow(ctx, `SELECT w.state,w.mutation_kind,
		EXISTS(SELECT 1 FROM secondbox.lifecycle_effects e WHERE e.sandbox_id=w.sandbox_id AND e.kind='clone' AND e.state='queued')
		FROM secondbox.workspaces w WHERE w.sandbox_id=$1`, clone.SandboxID).Scan(&state, &mutation, &pinned); err != nil || state != "deleted" || mutation != "" || pinned {
		t.Fatalf("unplaced Workspace remained live: state=%s mutation=%s pinned=%t, %v", state, mutation, pinned, err)
	}
	setFixtureRunnerState(t, fixture, "ready")
	found, err := fixture.store.QueueExpiredSnapshotDelete(ctx, ports.SnapshotRetentionInput{
		Now: time.Now().Add(3 * time.Second), OperationID: newFixtureID("op"), EffectID: newFixtureID("effect"),
		CommandID: newFixtureID("command"), RequestID: newFixtureID("req"),
		FencingToken: []byte("01234567890123456789012345678901"),
	})
	if err != nil || !found {
		t.Fatalf("cleanup could not delete the former clone source: found=%t, %v", found, err)
	}
}

func TestGrantedWorkspaceCreateExpiresBeforeStorageReceipt(t *testing.T) {
	for _, delivered := range []bool{false, true} {
		t.Run(fmt.Sprintf("delivered=%t", delivered), func(t *testing.T) {
			fixture := newTeardownFixture(t)
			ctx := t.Context()
			setFixtureProfileInitialState(t, fixture, "running")
			if _, err := fixture.pool.Exec(ctx, `UPDATE secondbox.runners SET capacity_json=jsonb_set(capacity_json,'{Instances}','1') WHERE id=$1`, fixture.runnerID); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(time.Minute)
			request := contracts.CreateSandboxRequest{Profile: fixture.profileName, Image: testExecutionImage(),
				Metadata: map[string]string{}, CapacityWaitMilliseconds: 60_000, CapacityWaitNotAfter: &deadline}
			first, _, err := fixture.controlPlane.CreateSandboxOperation(ctx, fixture.principal, "granted-create-expiry", request)
			if err != nil {
				t.Fatal(err)
			}
			fixture.reconcileWorkspaceCapacityQueue(t, 8)
			command := fixture.pendingLocalWorkspaceCommand(t, first.SandboxID)
			if delivered {
				if _, err := fixture.pool.Exec(ctx, `UPDATE secondbox.runner_commands SET state='delivered',
					delivery_count=1,target_connection_id=$2 WHERE assignment_id=$1 AND kind='local-workspace'`,
					command.EffectId, fixture.connectionID); err != nil {
					t.Fatal(err)
				}
			}
			second, _, err := fixture.controlPlane.CreateSandboxOperation(ctx, fixture.principal, "after-granted-expiry", request)
			if err != nil {
				t.Fatal(err)
			}
			fixture.reconcileWorkspaceCapacityQueue(t, 8)
			waiting, err := fixture.controlPlane.GetOperation(ctx, fixture.principal, second.ID)
			if err != nil || waiting.WorkspaceCapacityQueue == nil || waiting.WorkspaceCapacityQueue.Reason != "runner_capacity" {
				t.Fatalf("next create should wait for the grant: %+v, %v", waiting, err)
			}
			if _, err := fixture.pool.Exec(ctx, `UPDATE secondbox.operations SET capacity_wait_deadline=clock_timestamp()-interval '1 second' WHERE id=$1`, first.ID); err != nil {
				t.Fatal(err)
			}
			fixture.reconcileWorkspaceCapacityQueue(t, 8)
			expired, err := fixture.controlPlane.GetOperation(ctx, fixture.principal, first.ID)
			if err != nil || expired.State != contracts.OperationStateFailed || expired.Error == nil || expired.Error.Code != "capacity_wait_expired" {
				t.Fatalf("granted create still holds compute after deadline: %+v, %v", expired, err)
			}
			granted, err := fixture.controlPlane.GetOperation(ctx, fixture.principal, second.ID)
			if err != nil || granted.State != contracts.OperationStatePending || granted.WorkspaceCapacityQueue != nil {
				t.Fatalf("next create did not acquire released compute: %+v, %v", granted, err)
			}
			firstSandbox, err := fixture.controlPlane.GetSandbox(ctx, fixture.principal, first.SandboxID)
			if err != nil {
				t.Fatal(err)
			}
			if delivered {
				if firstSandbox.DesiredState != "stopped" || firstSandbox.Workspace.State != "creating" {
					t.Fatalf("expiry failed to preserve storage authority: %+v", firstSandbox)
				}
			} else if firstSandbox.State != "deleted" || firstSandbox.Workspace.State != "deleted" {
				t.Fatalf("expiry did not withdraw the undelivered create: %+v", firstSandbox)
			}
			fixture.completeWorkspaceCreate(t, second.SandboxID, second.ID)
			fixture.runLifecycle(t, second.SandboxID, lifecycle.ActionStartInstance)
			fixture.pendingCommand(t, second.SandboxID, "assignment")
			deliveries, err := fixture.stateStore.ClaimCommands(ctx, fixture.runnerID, fixture.connectionID, 64, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			var assignmentDelivered bool
			for _, delivery := range deliveries {
				if assignment := delivery.Message.GetAssignment(); assignment != nil && assignment.GetCorrelation().GetOperationId() == second.ID {
					assignmentDelivered = true
				}
			}
			if !assignmentDelivered {
				t.Fatal("expired activation still blocked another Workspace's assignment delivery")
			}
			if delivered {
				fixture.recordLocalWorkspaceSuccess(t, command, command.LogicalCapacityBytes)
				stopped, err := fixture.controlPlane.GetSandbox(ctx, fixture.principal, first.SandboxID)
				if err != nil || stopped.State != "stopped" || stopped.DesiredState != "stopped" || stopped.Workspace.State != "ready" || stopped.Instance != nil {
					t.Fatalf("late receipt did not settle a stopped Workspace: %+v, %v", stopped, err)
				}
			}
		})
	}
}

func TestExpiredUnplacedCreateFreesSandboxQuotaAndReplays(t *testing.T) {
	fixture := newTeardownFixture(t)
	ctx := t.Context()
	if _, err := fixture.pool.Exec(ctx, `UPDATE secondbox.subject_quotas SET max_sandboxes=1 WHERE tenant_ref=$1 AND subject_ref=$2`, fixture.tenantRef, fixture.subjectRef); err != nil {
		t.Fatal(err)
	}
	setFixtureProfileInitialState(t, fixture, "running")
	setFixtureRunnerState(t, fixture, "offline")
	deadline := time.Now().Add(time.Minute)
	request := contracts.CreateSandboxRequest{Profile: fixture.profileName, Image: testExecutionImage(), Metadata: map[string]string{},
		CapacityWaitMilliseconds: 60_000, CapacityWaitNotAfter: &deadline}
	first, _, err := fixture.controlPlane.CreateSandboxOperation(ctx, fixture.principal, "expired-unplaced-first", request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.pool.Exec(ctx, `UPDATE secondbox.operations SET capacity_wait_deadline=clock_timestamp()-interval '1 second' WHERE id=$1`, first.ID); err != nil {
		t.Fatal(err)
	}
	fixture.reconcileWorkspaceCapacityQueue(t, 8)
	setFixtureRunnerState(t, fixture, "ready")
	second, created, err := fixture.controlPlane.CreateSandboxOperation(ctx, fixture.principal, "expired-unplaced-replacement", request)
	if err != nil || !created || second.SandboxID == first.SandboxID {
		t.Fatalf("replacement did not fit the single-Sandbox quota: %+v, created=%t, %v", second, created, err)
	}
	replayed, created, err := fixture.controlPlane.CreateSandboxOperation(ctx, fixture.principal, "expired-unplaced-first", request)
	if err != nil || created || replayed.ID != first.ID || replayed.State != contracts.OperationStateFailed ||
		replayed.Error == nil || replayed.Error.Code != "capacity_wait_expired" {
		t.Fatalf("expected the same expired Operation on replay: %+v, created=%t, %v", replayed, created, err)
	}
	fixture.reconcileWorkspaceCapacityQueue(t, 8)
}

func TestWorkspaceCapacityGrantHonorsNewRequiredResourceAccount(t *testing.T) {
	fixture := newTeardownFixture(t)
	ctx := t.Context()
	setFixtureProfileInitialState(t, fixture, "running")
	admin := fixtureAdmin(t, fixture.controlPlane)
	profile, err := fixture.controlPlane.GetProfile(ctx, admin, fixture.profileName)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Minute)
	request := contracts.CreateSandboxRequest{Profile: fixture.profileName, Image: testExecutionImage(), Metadata: map[string]string{},
		CapacityWaitMilliseconds: 60_000, CapacityWaitNotAfter: &deadline}
	first, _, err := fixture.controlPlane.CreateSandboxOperation(ctx, fixture.principal, "fifo-account-required-after-enqueue", request)
	if err != nil {
		t.Fatal(err)
	}
	spec := profile.CurrentRevision.Spec
	spec.RequireResourceAccount = true
	if _, _, err := fixture.controlPlane.ReviseProfileAtRevisionIdempotent(ctx, admin, fixture.profileName, "fifo-require-account",
		contracts.ReviseProfileRequest{Spec: spec}, profile.Revision); err != nil {
		t.Fatal(err)
	}
	fixture.reconcileWorkspaceCapacityQueue(t, 8)
	refused, err := fixture.controlPlane.GetOperation(ctx, fixture.principal, first.ID)
	if err != nil || refused.State != contracts.OperationStateFailed || refused.Error == nil || refused.Error.Code != "invalid_request" {
		t.Fatalf("new account policy did not settle queued create: %+v, %v", refused, err)
	}
	request.ResourceAccount = &contracts.ResourceAccount{Key: "human:fifo-policy-account",
		Limits: contracts.ResourceAccountLimits{MaxActiveInstances: 1, MaxVCPUCount: contracts.Unlimited, MaxMemoryBytes: contracts.Unlimited}}
	second, _, err := fixture.controlPlane.CreateSandboxOperation(ctx, fixture.principal, "fifo-with-required-account", request)
	if err != nil {
		t.Fatal(err)
	}
	fixture.reconcileWorkspaceCapacityQueue(t, 8)
	granted, err := fixture.controlPlane.GetOperation(ctx, fixture.principal, second.ID)
	if err != nil || granted.State != contracts.OperationStatePending || granted.WorkspaceCapacityQueue != nil {
		t.Fatalf("attributed create did not proceed after earlier refusal: %+v, %v", granted, err)
	}
}

func TestDeletingGrantedCreateCannotStarveCapacityExpirations(t *testing.T) {
	fixture := newTeardownFixture(t)
	ctx := t.Context()
	setFixtureProfileInitialState(t, fixture, "running")
	deadline := time.Now().Add(time.Minute)
	request := contracts.CreateSandboxRequest{
		Profile: fixture.profileName, Image: testExecutionImage(), Metadata: map[string]string{},
		CapacityWaitMilliseconds: 60_000, CapacityWaitNotAfter: &deadline,
	}
	first, _, err := fixture.controlPlane.CreateSandboxOperation(ctx, fixture.principal, "delete-granted-create", request)
	if err != nil {
		t.Fatal(err)
	}
	fixture.reconcileWorkspaceCapacityQueue(t, 8)
	command := fixture.pendingLocalWorkspaceCommand(t, first.SandboxID)
	if _, err := fixture.pool.Exec(ctx, `UPDATE secondbox.runner_commands SET state='delivered',
		delivery_count=1,target_connection_id=$2 WHERE assignment_id=$1 AND kind='local-workspace'`,
		command.EffectId, fixture.connectionID); err != nil {
		t.Fatal(err)
	}
	granted, err := fixture.controlPlane.GetSandbox(ctx, fixture.principal, first.SandboxID)
	if err != nil {
		t.Fatal(err)
	}
	deletion, err := fixture.controlPlane.DeleteSandbox(ctx, fixture.principal, first.SandboxID, "delete-while-storage-creates", granted.Revision)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := fixture.controlPlane.CreateSandboxOperation(ctx, fixture.principal, "expire-beside-pending-delete", request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.pool.Exec(ctx, `UPDATE secondbox.operations
		SET capacity_wait_deadline=clock_timestamp()-CASE WHEN id=$1 THEN interval '2 seconds' ELSE interval '1 second' END
		WHERE id IN ($1,$2)`, first.ID, second.ID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		fixture.reconcileWorkspaceCapacityQueue(t, 1)
	}
	for _, id := range []string{first.ID, second.ID} {
		expired, err := fixture.controlPlane.GetOperation(ctx, fixture.principal, id)
		if err != nil || expired.State != contracts.OperationStateFailed || expired.Error == nil || expired.Error.Code != "capacity_wait_expired" {
			t.Fatalf("expected bounded expiry for %s: %+v, %v", id, expired, err)
		}
	}
	pending, err := fixture.controlPlane.GetSandbox(ctx, fixture.principal, first.SandboxID)
	if err != nil || pending.DesiredState != "deleted" || pending.Workspace.State != "creating" {
		t.Fatalf("expiry discarded deletion or late receipt authority: %+v, %v", pending, err)
	}
	fixture.recordLocalWorkspaceSuccess(t, command, command.LogicalCapacityBytes)
	fixture.runLifecycle(t, first.SandboxID, lifecycle.ActionDelete)
	fixture.completeWorkspaceDelete(t, first.SandboxID)
	done, err := fixture.controlPlane.GetOperation(ctx, fixture.principal, deletion.ID)
	if err != nil || done.State != contracts.OperationStateSucceeded {
		t.Fatalf("deletion did not complete after the late receipt: %+v, %v", done, err)
	}
}
