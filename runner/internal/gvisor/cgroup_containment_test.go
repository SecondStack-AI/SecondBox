//go:build linux

package gvisor

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SecondStack-AI/SecondBox/runner/internal/runnercontrol"
	runnerprotocol "github.com/SecondStack-AI/SecondBox/runner/internal/runnerprotocol"
)

// fakeCgroupTree writes memory.max for each cgroup in limits under a
// temporary root; an empty value leaves the level without the file, as the
// real root has none.
func fakeCgroupTree(t *testing.T, limits map[string]string, branch string) string {
	t.Helper()
	root := t.TempDir()
	for cgroup, limit := range limits {
		directory := filepath.Join(root, cgroup)
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
		if limit != "" {
			if err := os.WriteFile(filepath.Join(directory, "memory.max"), []byte(limit+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.MkdirAll(filepath.Join(root, branch), 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}

func readBranchControl(t *testing.T, root, branch, control string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(root, branch, control))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(content))
}

// TestAssertSandboxBranchLimitsReservesRunnerMemoryUnderTightestAncestor
// proves the branch limit follows the tightest ancestor - a host slice cap
// above the runner's resolved parent - and keeps the runner reserve free.
func TestAssertSandboxBranchLimitsReservesRunnerMemoryUnderTightestAncestor(t *testing.T) {
	parent := "/secondbox.slice/secondbox-x.slice/secondbox-x-gvisor.slice"
	branch := filepath.Join(parent, sandboxCgroupDirectory(0))
	root := fakeCgroupTree(t, map[string]string{
		"/":                                  "",
		"/secondbox.slice":                   "8589934592",
		"/secondbox.slice/secondbox-x.slice": "max",
		parent:                               "17179869184",
	}, branch)
	if err := assertSandboxBranchLimits(root, parent, branch, 512<<20); err != nil {
		t.Fatal(err)
	}
	if got := readBranchControl(t, root, branch, "memory.max"); got != "8053063680" {
		t.Fatalf("branch memory.max = %s", got)
	}
	if got := readBranchControl(t, root, branch, "memory.swap.max"); got != "0" {
		t.Fatalf("branch memory.swap.max = %s", got)
	}
	if got := readBranchControl(t, root, branch, "cpu.weight"); got != sandboxBranchCPUWeight {
		t.Fatalf("branch cpu.weight = %s", got)
	}
}

// TestAssertSandboxBranchLimitsFollowsPodLimit proves a Kubernetes pod
// limit, as the resolved parent itself, bounds the branch.
func TestAssertSandboxBranchLimitsFollowsPodLimit(t *testing.T) {
	parent := "/kubepods.slice/kubepods-pod1234.slice"
	branch := filepath.Join(parent, sandboxCgroupDirectory(2))
	root := fakeCgroupTree(t, map[string]string{
		"/":               "",
		"/kubepods.slice": "max",
		parent:            "4294967296",
	}, branch)
	if err := assertSandboxBranchLimits(root, parent, branch, 1<<30); err != nil {
		t.Fatal(err)
	}
	if got := readBranchControl(t, root, branch, "memory.max"); got != "3221225472" {
		t.Fatalf("pod branch memory.max = %s", got)
	}
}

// TestAssertSandboxBranchLimitsLeavesUnlimitedAncestryUnlimited proves a
// host without any ancestor limit, including a namespaced visible root,
// keeps the branch unlimited while swap and CPU weight still apply.
func TestAssertSandboxBranchLimitsLeavesUnlimitedAncestryUnlimited(t *testing.T) {
	for name, limits := range map[string]map[string]string{
		"real root":       {"/": "", "/system.slice": "max"},
		"namespaced root": {"/": "max", "/system.slice": "max"},
	} {
		t.Run(name, func(t *testing.T) {
			branch := "/system.slice/" + sandboxCgroupDirectory(0)
			root := fakeCgroupTree(t, limits, branch)
			if err := os.WriteFile(filepath.Join(root, branch, "memory.max"), []byte("1234\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := assertSandboxBranchLimits(root, "/system.slice", branch, 512<<20); err != nil {
				t.Fatal(err)
			}
			if got := readBranchControl(t, root, branch, "memory.max"); got != "max" {
				t.Fatalf("unlimited branch memory.max = %s", got)
			}
			if got := readBranchControl(t, root, branch, "memory.swap.max"); got != "0" {
				t.Fatalf("unlimited branch memory.swap.max = %s", got)
			}
		})
	}
}

// TestAssertSandboxBranchLimitsRejectsReserveOverflow proves readiness
// fails explicitly when the reserve leaves no room for sandboxes.
func TestAssertSandboxBranchLimitsRejectsReserveOverflow(t *testing.T) {
	branch := "/secondbox.slice/" + sandboxCgroupDirectory(0)
	for _, limit := range []string{"536870912", "268435456"} {
		root := fakeCgroupTree(t, map[string]string{"/": "", "/secondbox.slice": limit}, branch)
		err := assertSandboxBranchLimits(root, "/secondbox.slice", branch, 512<<20)
		if err == nil || !strings.Contains(err.Error(), "runner memory reserve") {
			t.Fatalf("limit %s: err = %v", limit, err)
		}
		if _, statErr := os.Stat(filepath.Join(root, branch, "memory.max")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("limit %s: branch was written despite the overflow", limit)
		}
	}
}

func TestAssertSandboxBranchLimitsRejectsMalformedAncestorLimit(t *testing.T) {
	branch := "/secondbox.slice/" + sandboxCgroupDirectory(0)
	root := fakeCgroupTree(t, map[string]string{"/": "", "/secondbox.slice": "8G"}, branch)
	if err := assertSandboxBranchLimits(root, "/secondbox.slice", branch, 512<<20); err == nil {
		t.Fatal("malformed ancestor memory limit was accepted")
	}
}

// TestClassifySupervisorExitRequiresOOMCounterIncrease proves only an
// increased Instance oom_kill counter reports resource exhaustion.
func TestClassifySupervisorExitRequiresOOMCounterIncrease(t *testing.T) {
	counter := func(value uint64) *uint64 { return &value }
	exhaustion := runnerprotocol.InstanceObservedTerminationReason_INSTANCE_OBSERVED_TERMINATION_REASON_RESOURCE_EXHAUSTION
	internal := runnerprotocol.InstanceObservedTerminationReason_INSTANCE_OBSERVED_TERMINATION_REASON_INTERNAL_FAILURE
	for name, test := range map[string]struct {
		baseline, observed *uint64
		want               runnerprotocol.InstanceObservedTerminationReason
	}{
		"increase":           {counter(0), counter(3), exhaustion},
		"unchanged":          {counter(2), counter(2), internal},
		"regressed":          {counter(4), counter(1), internal},
		"missing baseline":   {nil, counter(1), internal},
		"missing observed":   {counter(0), nil, internal},
		"missing both sides": {nil, nil, internal},
	} {
		if got := classifySupervisorExit(test.baseline, test.observed); got != test.want {
			t.Errorf("%s: reason = %v, want %v", name, got, test.want)
		}
	}
}

// TestPublishSupervisorExitClassifiesInstanceOOM proves the readiness
// baseline and the post-exit counter drive the published reason.
func TestPublishSupervisorExitClassifiesInstanceOOM(t *testing.T) {
	events := map[string]string{}
	original := readInstanceCgroupEvidenceFile
	readInstanceCgroupEvidenceFile = func(path string) ([]byte, error) {
		content, exists := events[path]
		if !exists {
			return nil, os.ErrNotExist
		}
		return []byte(content), nil
	}
	t.Cleanup(func() { readInstanceCgroupEvidenceFile = original })

	for name, test := range map[string]struct {
		before, after string
		want          runnerprotocol.InstanceObservedTerminationReason
	}{
		"oom kill": {
			"low 0\nhigh 0\nmax 4\noom 1\noom_kill 0\noom_group_kill 0\n",
			"low 0\nhigh 0\nmax 9\noom 2\noom_kill 3\noom_group_kill 1\n",
			runnerprotocol.InstanceObservedTerminationReason_INSTANCE_OBSERVED_TERMINATION_REASON_RESOURCE_EXHAUSTION,
		},
		"no oom kill": {
			"oom_kill 0\n", "oom_kill 0\n",
			runnerprotocol.InstanceObservedTerminationReason_INSTANCE_OBSERVED_TERMINATION_REASON_INTERNAL_FAILURE,
		},
		"cgroup gone": {
			"oom_kill 0\n", "",
			runnerprotocol.InstanceObservedTerminationReason_INSTANCE_OBSERVED_TERMINATION_REASON_INTERNAL_FAILURE,
		},
	} {
		t.Run(name, func(t *testing.T) {
			fence := &runnerprotocol.AssignmentFence{
				AssignmentId: "assignment-" + name, SandboxId: "sandbox-oom",
				InstanceId: "instance-" + name, SandboxGeneration: 1, FencingToken: []byte{1},
			}
			eventsPath := filepath.Join("/sys/fs/cgroup", instanceCgroupPath(0, fence.InstanceId), "memory.events")
			events[eventsPath] = test.before
			active := &activeAssignment{
				fence: cloneFence(fence), correlation: &runnerprotocol.Correlation{},
				backendRef: "gvisor:test", handles: &SupervisorHandles{}, done: make(chan struct{}),
			}
			backend := &AssignmentBackend{
				assignments:       map[string]*activeAssignment{fence.AssignmentId: active},
				instanceTerminals: make(chan runnercontrol.BackendInstanceTerminal, 1),
			}
			if err := backend.MarkAssignmentReady(fence); err != nil {
				t.Fatal(err)
			}
			if test.after == "" {
				delete(events, eventsPath)
			} else {
				events[eventsPath] = test.after
			}
			close(active.done)
			backend.observeExit(active)
			terminal := <-backend.instanceTerminals
			if terminal.Reason != test.want || terminal.EvidenceDigest == "" {
				t.Fatalf("terminal = %#v", terminal)
			}
		})
	}
}
